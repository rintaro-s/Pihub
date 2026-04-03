package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

type piConfig struct {
	ListenAddr        string
	ListenPort        int
	HDMIInPort        int
	WebInPort         int
	WebStreamPort     int
	WebPreviewWidth   int
	WebPreviewFPS     int
	WebRoot           string
	AutoStartStream   bool
	AutoStartMiracast bool
}

type managedProcess struct {
	mu     sync.Mutex
	name   string
	cmd    *exec.Cmd
	cancel context.CancelFunc
}

func (p *managedProcess) start(name string, command string, env []string, args ...string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != nil && p.cmd.Process != nil {
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return err
	}

	p.name = name
	p.cmd = cmd
	p.cancel = cancel
	go p.wait(name, cmd)
	return nil
}

func (p *managedProcess) wait(name string, cmd *exec.Cmd) {
	err := cmd.Wait()
	if err != nil {
		log.Printf("%s exited: %v", name, err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd == cmd {
		p.cmd = nil
		p.cancel = nil
		p.name = ""
	}
}

func (p *managedProcess) stop() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancel == nil {
		return nil
	}
	p.cancel()
	p.cancel = nil
	p.cmd = nil
	p.name = ""
	return nil
}

func (p *managedProcess) running() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cmd != nil && p.cmd.Process != nil
}

type mjpegHub struct {
	mu          sync.Mutex
	cond        *sync.Cond
	frame       []byte
	placeholder []byte
	version     uint64
	lastAt      time.Time
	realFrames  uint64
	realBytes   uint64
}

func newMJPEGHub() *mjpegHub {
	hub := &mjpegHub{}
	hub.cond = sync.NewCond(&hub.mu)
	hub.placeholder = createPlaceholderJPEG(1280, 720)
	hub.frame = append([]byte(nil), hub.placeholder...)
	hub.version = 1
	hub.lastAt = time.Time{}
	return hub
}

func (h *mjpegHub) publish(frame []byte) {
	if len(frame) == 0 {
		return
	}
	h.mu.Lock()
	h.frame = append(h.frame[:0], frame...)
	h.version++
	h.lastAt = time.Now()
	h.realFrames++
	h.realBytes += uint64(len(frame))
	h.cond.Broadcast()
	h.mu.Unlock()
}

func (h *mjpegHub) snapshot() []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.frame) == 0 {
		return append([]byte(nil), h.placeholder...)
	}
	return append([]byte(nil), h.frame...)
}

func (h *mjpegHub) lastFrameAt() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastAt
}

func (h *mjpegHub) liveStats() (bool, uint64, uint64, time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	hasReal := h.realFrames > 0
	return hasReal, h.realFrames, h.realBytes, h.lastAt
}

func (h *mjpegHub) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/stream.mjpg" {
		http.NotFound(w, r)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
	w.Header().Set("Connection", "close")
	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=frame")

	go func() {
		<-r.Context().Done()
		h.mu.Lock()
		h.cond.Broadcast()
		h.mu.Unlock()
	}()

	lastVersion := uint64(0)
	for {
		h.mu.Lock()
		for h.version == lastVersion && r.Context().Err() == nil {
			h.cond.Wait()
		}
		if r.Context().Err() != nil {
			h.mu.Unlock()
			return
		}
		frame := append([]byte(nil), h.frame...)
		lastVersion = h.version
		h.mu.Unlock()

		if len(frame) == 0 {
			continue
		}
		if _, err := fmt.Fprintf(w, "--frame\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(frame)); err != nil {
			return
		}
		if _, err := w.Write(frame); err != nil {
			return
		}
		if _, err := w.Write([]byte("\r\n")); err != nil {
			return
		}
		flusher.Flush()
	}
}

type mjpegRelay struct {
	mu     sync.Mutex
	name   string
	cmd    *exec.Cmd
	cancel context.CancelFunc
	hub    *mjpegHub
}

func (r *mjpegRelay) start(input string, width, fps int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cmd != nil && r.cmd.Process != nil {
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner",
		"-loglevel", "warning",
		"-fflags", "nobuffer+discardcorrupt",
		"-flags", "low_delay",
		"-analyzeduration", "0",
		"-probesize", "32",
		"-i", input,
		"-an",
		"-vf", fmt.Sprintf("scale=%d:-2,fps=%d", width, fps),
		"-f", "image2pipe",
		"-vcodec", "mjpeg",
		"-q:v", "7",
		"pipe:1",
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		cancel()
		return err
	}

	r.name = "web-relay"
	r.cmd = cmd
	r.cancel = cancel
	go func() {
		if err := pumpMJPEGFrames(stdout, r.hub); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("web relay frame pump exited: %v", err)
		}
	}()
	go r.wait("web-relay", cmd)
	return nil
}

func (r *mjpegRelay) wait(name string, cmd *exec.Cmd) {
	err := cmd.Wait()
	if err != nil {
		log.Printf("%s exited: %v", name, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cmd == cmd {
		r.cmd = nil
		r.cancel = nil
		r.name = ""
	}
}

func (r *mjpegRelay) stop() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel == nil {
		return nil
	}
	r.cancel()
	r.cancel = nil
	r.cmd = nil
	r.name = ""
	return nil
}

func (r *mjpegRelay) running() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cmd != nil && r.cmd.Process != nil
}

func pumpMJPEGFrames(reader io.Reader, hub *mjpegHub) error {
	buffer := make([]byte, 0, 128*1024)
	temp := make([]byte, 32*1024)
	startMarker := []byte{0xff, 0xd8}
	endMarker := []byte{0xff, 0xd9}

	for {
		n, err := reader.Read(temp)
		if n > 0 {
			buffer = append(buffer, temp[:n]...)
			for {
				start := bytes.Index(buffer, startMarker)
				if start < 0 {
					if len(buffer) > 2*1024*1024 {
						buffer = buffer[:0]
					}
					break
				}
				if start > 0 {
					buffer = buffer[start:]
				}
				end := bytes.Index(buffer[2:], endMarker)
				if end < 0 {
					break
				}
				frame := append([]byte(nil), buffer[:end+4]...)
				hub.publish(frame)
				buffer = buffer[end+4:]
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

type server struct {
	cfg          piConfig
	hdmi         managedProcess
	webRelay     mjpegRelay
	streamHub    *mjpegHub
	streamServer *http.Server
	miracast     managedProcess
	streamMu     sync.Mutex
	streamWanted bool
}

type wifiNetwork struct {
	SSID     string `json:"ssid"`
	Signal   string `json:"signal"`
	Security string `json:"security"`
}

type wifiConnectReq struct {
	SSID     string `json:"ssid"`
	Password string `json:"password"`
}

func main() {
	cfg := piConfig{}
	flag.StringVar(&cfg.ListenAddr, "listen-addr", "0.0.0.0", "listen address")
	flag.IntVar(&cfg.ListenPort, "listen-port", 8080, "control/UI HTTP port")
	flag.IntVar(&cfg.HDMIInPort, "hdmi-in-port", 5000, "UDP ingest port for HDMI")
	flag.IntVar(&cfg.WebInPort, "web-in-port", 5001, "UDP ingest port for web relay")
	flag.IntVar(&cfg.WebStreamPort, "web-stream-port", 8090, "HTTP MJPEG stream port")
	flag.IntVar(&cfg.WebPreviewWidth, "web-preview-width", 960, "web preview width")
	flag.IntVar(&cfg.WebPreviewFPS, "web-preview-fps", 10, "web preview fps")
	flag.StringVar(&cfg.WebRoot, "web-root", "/var/lib/pihub", "working dir for runtime artifacts")
	flag.BoolVar(&cfg.AutoStartStream, "auto-start-stream", true, "start HDMI/web relay on boot")
	flag.BoolVar(&cfg.AutoStartMiracast, "auto-start-miracast", false, "start miracast service on boot")
	flag.Parse()

	if cfg.WebPreviewWidth <= 0 {
		cfg.WebPreviewWidth = 960
	}
	if cfg.WebPreviewFPS <= 0 {
		cfg.WebPreviewFPS = 10
	}

	if err := os.MkdirAll(cfg.WebRoot, 0o755); err != nil {
		log.Fatalf("failed to create web root: %v", err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	srv := &server{cfg: cfg, streamHub: newMJPEGHub()}
	srv.webRelay.hub = srv.streamHub
	srv.startStreamServer()
	srv.startStreamSupervisor(ctx)

	if cfg.AutoStartStream {
		if err := srv.startStream(); err != nil {
			log.Printf("stream auto-start failed: %v", err)
		}
	}
	if cfg.AutoStartMiracast {
		if err := srv.startMiracast(); err != nil {
			log.Printf("miracast auto-start failed: %v", err)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", srv.handleIndex)
	mux.HandleFunc("/viewer", srv.handleViewer)
	mux.HandleFunc("/api/status", srv.handleStatus)
	mux.HandleFunc("/api/wifi/scan", srv.handleWifiScan)
	mux.HandleFunc("/api/wifi/connect", srv.handleWifiConnect)
	mux.HandleFunc("/api/stream/start", srv.handleStreamStart)
	mux.HandleFunc("/api/stream/stop", srv.handleStreamStop)
	mux.HandleFunc("/api/miracast/start", srv.handleMiracastStart)
	mux.HandleFunc("/api/miracast/stop", srv.handleMiracastStop)

	controlServer := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.ListenAddr, cfg.ListenPort),
		Handler:           logMiddleware(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		<-ctx.Done()
		_ = srv.stopStream()
		_ = srv.stopMiracast()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if srv.streamServer != nil {
			_ = srv.streamServer.Shutdown(shutdownCtx)
		}
		_ = controlServer.Shutdown(shutdownCtx)
	}()

	log.Printf("PiHub control UI listening on %s", controlServer.Addr)
	if err := controlServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server failed: %v", err)
	}
}

func (s *server) startStream() error {
	s.setStreamWanted(true)
	hdmiInput := fmt.Sprintf("udp://0.0.0.0:%d?fifo_size=65536&buffer_size=262144&overrun_nonfatal=1", s.cfg.HDMIInPort)
	webInput := fmt.Sprintf("udp://0.0.0.0:%d?fifo_size=65536&buffer_size=262144&overrun_nonfatal=1", s.cfg.WebInPort)

	webErr := s.webRelay.start(webInput, s.cfg.WebPreviewWidth, s.cfg.WebPreviewFPS)
	hdmiErr := s.startHdmiPlayer(hdmiInput)

	if hdmiErr != nil && webErr != nil {
		return fmt.Errorf("hdmi: %v; web: %v", hdmiErr, webErr)
	}
	if hdmiErr != nil {
		log.Printf("hdmi playback failed, keeping web relay running: %v", hdmiErr)
	}
	if webErr != nil {
		log.Printf("web relay failed, keeping hdmi playback running: %v", webErr)
	}
	return nil
}

func (s *server) startStreamServer() {
	if s.streamServer != nil {
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/stream.mjpg", s.handleMJPEGStream)
	mux.HandleFunc("/snapshot.jpg", s.handleSnapshot)
	s.streamServer = &http.Server{
		Addr:              fmt.Sprintf("%s:%d", s.cfg.ListenAddr, s.cfg.WebStreamPort),
		Handler:           logMiddleware(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		log.Printf("PiHub MJPEG stream listening on %s", s.streamServer.Addr)
		if err := s.streamServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Printf("stream server failed: %v", err)
		}
	}()
}

func (s *server) handleMJPEGStream(w http.ResponseWriter, r *http.Request) {
	s.streamHub.serveHTTP(w, r)
}

func (s *server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	frame := s.streamHub.snapshot()
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
	w.Header().Set("Content-Type", "image/jpeg")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(frame)
}

func (s *server) startHdmiPlayer(input string) error {
	if mpvPath, err := exec.LookPath("mpv"); err == nil {
		return s.hdmi.start("hdmi-player", mpvPath, []string{
			"XDG_RUNTIME_DIR=/run/pihub",
			"SDL_VIDEODRIVER=kmsdrm",
			"SDL_AUDIODRIVER=dummy",
		},
			"--no-terminal",
			"--msg-level=all=info",
			"--cache=no",
			"--demuxer-readahead-secs=0",
			"--demuxer-max-bytes=1MiB",
			"--demuxer-max-back-bytes=64KiB",
			"--video-sync=display-desync",
			"--framedrop=vo",
			"--fs",
			"--vo=drm",
			"--hwdec=no",
			"--profile=low-latency",
			input,
		)
	}

	if ffplayPath, err := exec.LookPath("ffplay"); err == nil {
		return s.hdmi.start("hdmi-player", ffplayPath, []string{
			"XDG_RUNTIME_DIR=/run/pihub",
			"SDL_VIDEODRIVER=kmsdrm",
			"SDL_AUDIODRIVER=dummy",
		},
			"-hide_banner",
			"-loglevel", "warning",
			"-fflags", "nobuffer+discardcorrupt",
			"-flags", "low_delay",
			"-analyzeduration", "0",
			"-probesize", "32",
			"-sync", "video",
			"-framedrop",
			"-fs",
			input,
		)
	}

	return fmt.Errorf("neither mpv nor ffplay was found")
}

func (s *server) stopStream() error {
	s.setStreamWanted(false)
	var firstErr error
	if err := s.hdmi.stop(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := s.webRelay.stop(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (s *server) setStreamWanted(wanted bool) {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	s.streamWanted = wanted
}

func (s *server) isStreamWanted() bool {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	return s.streamWanted
}

func (s *server) startStreamSupervisor(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !s.isStreamWanted() {
					continue
				}
				if !s.webRelay.running() {
					webInput := fmt.Sprintf("udp://0.0.0.0:%d?fifo_size=65536&buffer_size=262144&overrun_nonfatal=1", s.cfg.WebInPort)
					if err := s.webRelay.start(webInput, s.cfg.WebPreviewWidth, s.cfg.WebPreviewFPS); err != nil {
						log.Printf("stream supervisor: web relay restart failed: %v", err)
					}
				}
				if !s.hdmi.running() {
					hdmiInput := fmt.Sprintf("udp://0.0.0.0:%d?fifo_size=65536&buffer_size=262144&overrun_nonfatal=1", s.cfg.HDMIInPort)
					if err := s.startHdmiPlayer(hdmiInput); err != nil {
						log.Printf("stream supervisor: hdmi player restart failed: %v", err)
					}
				}
			}
		}
	}()
}

func (s *server) startMiracast() error {
	if _, err := exec.LookPath("miracle-wifid"); err != nil {
		return fmt.Errorf("miracle-wifid not found")
	}
	if _, err := exec.LookPath("miracle-sinkctl"); err != nil {
		return fmt.Errorf("miracle-sinkctl not found")
	}
	return s.miracast.start("miracast", "bash", nil, "-lc", "miracle-wifid --log-level info & sleep 2; miracle-sinkctl run")
}

func (s *server) stopMiracast() error {
	return s.miracast.stop()
}

func (s *server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	io.WriteString(w, `<!doctype html>
<html lang="ja">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>PiHub Setup</title>
<style>
:root { --bg:#f6f4ef; --panel:#fff; --ink:#17212b; --accent:#0f766e; --warn:#a16207; }
body { margin:0; font-family:"Noto Sans JP", sans-serif; background:radial-gradient(circle at 15% 20%, #fff8dc, transparent 40%), linear-gradient(135deg, #f6f4ef, #ebe7de); color:var(--ink); }
main { max-width:980px; margin:24px auto; padding:0 16px; }
.card { background:var(--panel); border-radius:16px; box-shadow:0 8px 30px rgba(23,33,43,.08); padding:16px; margin-bottom:14px; }
button { border:0; border-radius:10px; padding:10px 14px; background:var(--accent); color:#fff; font-weight:700; cursor:pointer; }
button.secondary { background:#334155; }
button.warn { background:var(--warn); }
input, select { width:100%; margin:8px 0; padding:10px; border:1px solid #cbd5e1; border-radius:8px; box-sizing:border-box; }
.row { display:flex; gap:10px; flex-wrap:wrap; }
pre { background:#0b1622; color:#d0e3ff; border-radius:10px; padding:12px; overflow:auto; }
.small { font-size:13px; color:#475569; }
</style>
</head>
<body>
<main>
	<div class="card">
		<h1>PiHub 初回セットアップ</h1>
		<p class="small">LANでPiと接続されたPCから、この画面でWi-Fi接続と映像制御ができます。</p>
	</div>
	<div class="card">
		<h2>Wi-Fi接続</h2>
		<div class="row"><button id="scan">Wi-Fi再スキャン</button></div>
		<select id="ssid"></select>
		<input id="pass" type="password" placeholder="Wi-Fiパスワード" />
		<button id="connect">Wi-Fi接続</button>
	</div>
	<div class="card">
		<h2>映像モード</h2>
		<div class="row">
			<button id="streamStart">PC映像を開始</button>
			<button id="streamStop" class="secondary">PC映像を停止</button>
			<button id="mcStart">Miracast開始</button>
			<button id="mcStop" class="warn">Miracast停止</button>
			<button onclick="location.href='/viewer'">Webビューアを開く</button>
		</div>
	</div>
	<div class="card">
		<h2>状態</h2>
		<pre id="status">loading...</pre>
	</div>
</main>
<script>
async function jget(path, opts) {
	const r = await fetch(path, opts || {});
	const t = await r.text();
	try { return JSON.parse(t); } catch { return { raw: t }; }
}
async function refreshNetworks() {
	const data = await jget('/api/wifi/scan');
	const ssid = document.getElementById('ssid');
	ssid.innerHTML = '';
	(data.networks || []).forEach(n => {
		const o = document.createElement('option');
		o.value = n.ssid;
		o.textContent = (n.ssid || '(hidden)') + ' (' + n.signal + '%) ' + n.security;
		ssid.appendChild(o);
	});
}
async function refreshStatus() {
	const data = await jget('/api/status');
	document.getElementById('status').textContent = JSON.stringify(data, null, 2);
}
document.getElementById('scan').onclick = async () => { await refreshNetworks(); await refreshStatus(); };
document.getElementById('connect').onclick = async () => {
	const ssid = document.getElementById('ssid').value;
	const password = document.getElementById('pass').value;
	await jget('/api/wifi/connect', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ ssid, password })});
	await refreshStatus();
};
document.getElementById('streamStart').onclick = async () => { await jget('/api/stream/start', { method: 'POST' }); await refreshStatus(); };
document.getElementById('streamStop').onclick = async () => { await jget('/api/stream/stop', { method: 'POST' }); await refreshStatus(); };
document.getElementById('mcStart').onclick = async () => { await jget('/api/miracast/start', { method: 'POST' }); await refreshStatus(); };
document.getElementById('mcStop').onclick = async () => { await jget('/api/miracast/stop', { method: 'POST' }); await refreshStatus(); };
refreshNetworks();
refreshStatus();
setInterval(refreshStatus, 3000);
</script>
</body>
</html>`)
}

func (s *server) handleViewer(w http.ResponseWriter, r *http.Request) {
	httpAddress := fmt.Sprintf("http://%s:%d/stream.mjpg", detectPrimaryIP(), s.cfg.WebStreamPort)
	snapshotAddress := fmt.Sprintf("http://%s:%d/snapshot.jpg", detectPrimaryIP(), s.cfg.WebStreamPort)
	page := fmt.Sprintf(`<!doctype html>
<html lang="ja">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>PiHub Viewer</title>
<style>
body { margin:0; background:#0b0f14; color:#fff; font-family:"Noto Sans JP", sans-serif; }
header { padding:10px; background:#111827; }
img { width:100vw; height:calc(100vh - 52px); object-fit:contain; background:#000; }
</style>
</head>
<body>
<header id="title">PiHub Viewer - %s</header>
<img id="live" src="%s" alt="PiHub stream" />
<script>
const streamURL = %q;
const snapshotURL = %q;
const live = document.getElementById('live');
const title = document.getElementById('title');
let loaded = false;
live.onload = () => { loaded = true; title.textContent = 'PiHub Viewer - LIVE'; };
live.onerror = () => {
	title.textContent = 'PiHub Viewer - SNAPSHOT (stream error)';
	live.src = snapshotURL + '?t=' + Date.now();
	setInterval(() => { live.src = snapshotURL + '?t=' + Date.now(); }, 1000);
};
setTimeout(() => {
	if (!loaded) {
		title.textContent = 'PiHub Viewer - SNAPSHOT (no live frame yet)';
		live.src = snapshotURL + '?t=' + Date.now();
		setInterval(() => { live.src = snapshotURL + '?t=' + Date.now(); }, 1000);
	}
}, 3000);
</script>
</body>
</html>`, html.EscapeString(httpAddress), html.EscapeString(httpAddress), httpAddress, snapshotAddress)
	io.WriteString(w, page)
}

func (s *server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	hasReal, realFrames, realBytes, lastFrameAt := s.streamHub.liveStats()
	lastFrameText := ""
	if !lastFrameAt.IsZero() {
		lastFrameText = lastFrameAt.Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"time":              time.Now().Format(time.RFC3339),
		"hdmi_running":      s.hdmi.running(),
		"web_relay_running": s.webRelay.running(),
		"stream_running":    s.hdmi.running() && s.webRelay.running(),
		"miracast_running":  s.miracast.running(),
		"wifi_connected":    wifiConnected(),
		"ips":               listIPs(),
		"has_live_frame":    hasReal,
		"real_frames":       realFrames,
		"real_bytes":        realBytes,
		"last_frame_at":     lastFrameText,
		"viewer_url":        fmt.Sprintf("http://%s:%d/viewer", detectPrimaryIP(), s.cfg.ListenPort),
		"snapshot_url":      fmt.Sprintf("http://%s:%d/snapshot.jpg", detectPrimaryIP(), s.cfg.WebStreamPort),
	})
}

func (s *server) handleWifiScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	nets, err := scanWiFi()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"networks": nets})
}

func (s *server) handleWifiConnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	defer r.Body.Close()
	var req wifiConnectReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if strings.TrimSpace(req.SSID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ssid required"})
		return
	}
	if err := connectWiFi(req.SSID, req.Password); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "connected"})
}

func (s *server) handleStreamStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if err := s.startStream(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "stream_started"})
}

func (s *server) handleStreamStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if err := s.stopStream(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "stream_stopped"})
}

func (s *server) handleMiracastStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if err := s.startMiracast(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "miracast_started"})
}

func (s *server) handleMiracastStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if err := s.stopMiracast(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "miracast_stopped"})
}

func scanWiFi() ([]wifiNetwork, error) {
	cmd := exec.Command("nmcli", "-t", "--separator", "|", "-f", "SSID,SIGNAL,SECURITY", "dev", "wifi", "list", "--rescan", "yes")
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	nets := make([]wifiNetwork, 0, len(lines))
	seen := map[string]bool{}
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 3)
		if len(parts) < 3 {
			continue
		}
		ssid := strings.TrimSpace(parts[0])
		signal := strings.TrimSpace(parts[1])
		security := strings.TrimSpace(parts[2])
		if seen[ssid] {
			continue
		}
		seen[ssid] = true
		nets = append(nets, wifiNetwork{SSID: ssid, Signal: signal, Security: security})
	}
	return nets, nil
}

func connectWiFi(ssid, password string) error {
	ssid = strings.TrimSpace(ssid)
	if ssid == "" {
		return fmt.Errorf("ssid required")
	}
	args := []string{"--wait", "15", "dev", "wifi", "connect", ssid}
	if strings.TrimSpace(password) != "" {
		args = append(args, "password", password)
	}
	cmd := exec.Command("nmcli", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("nmcli failed: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

func wifiConnected() bool {
	cmd := exec.Command("nmcli", "-t", "-f", "TYPE,STATE", "connection", "show", "--active")
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "wifi:activated")
}

func listIPs() []string {
	ips := []string{}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ips
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || strings.HasPrefix(iface.Name, "lo") {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP.IsLoopback() {
				continue
			}
			if v4 := ipNet.IP.To4(); v4 != nil {
				ips = append(ips, fmt.Sprintf("%s=%s", iface.Name, v4.String()))
			}
		}
	}
	return ips
}

func detectPrimaryIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1"
	}
	priority := []string{"eth0", "end0", "wlan0"}
	for _, name := range priority {
		for _, iface := range ifaces {
			if iface.Name != name || iface.Flags&net.FlagUp == 0 {
				continue
			}
			addrs, _ := iface.Addrs()
			for _, addr := range addrs {
				ipNet, ok := addr.(*net.IPNet)
				if !ok {
					continue
				}
				if ip := ipNet.IP.To4(); ip != nil {
					return ip.String()
				}
			}
		}
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			if ip := ipNet.IP.To4(); ip != nil {
				return ip.String()
			}
		}
	}
	return "127.0.0.1"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func logMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s", r.Method, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}

func createPlaceholderJPEG(width, height int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: color.RGBA{R: 10, G: 14, B: 20, A: 255}}, image.Point{}, draw.Src)
	stripeHeight := height / 8
	colors := []color.RGBA{
		{R: 210, G: 60, B: 60, A: 255},
		{R: 230, G: 150, B: 40, A: 255},
		{R: 230, G: 210, B: 60, A: 255},
		{R: 90, G: 170, B: 90, A: 255},
		{R: 70, G: 140, B: 210, A: 255},
		{R: 120, G: 90, B: 200, A: 255},
	}
	for i, c := range colors {
		y0 := (i + 1) * stripeHeight
		y1 := y0 + stripeHeight/2
		if y1 > height {
			y1 = height
		}
		draw.Draw(img, image.Rect(width/6, y0, width*5/6, y1), &image.Uniform{C: c}, image.Point{}, draw.Src)
	}
	center := image.Rect(width/4, height/3, width*3/4, height*2/3)
	draw.Draw(img, center, &image.Uniform{C: color.RGBA{R: 245, G: 245, B: 245, A: 255}}, image.Point{}, draw.Src)
	buf := &bytes.Buffer{}
	_ = jpeg.Encode(buf, img, &jpeg.Options{Quality: 80})
	return buf.Bytes()
}
