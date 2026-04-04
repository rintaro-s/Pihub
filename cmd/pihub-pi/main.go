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
	"strconv"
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
	mu        sync.Mutex
	name      string
	cmd       *exec.Cmd
	cancel    context.CancelFunc
	command   string
	args      []string
	lastStart time.Time
	lastExit  time.Time
	lastErr   string
	restarts  uint64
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
		p.lastErr = err.Error()
		p.lastExit = time.Now()
		cancel()
		return err
	}

	p.name = name
	p.cmd = cmd
	p.cancel = cancel
	p.command = command
	p.args = append([]string(nil), args...)
	p.lastStart = time.Now()
	p.restarts++
	p.lastErr = ""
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
		p.lastExit = time.Now()
		if err != nil && !errors.Is(err, context.Canceled) {
			p.lastErr = err.Error()
		}
		p.cmd = nil
		p.cancel = nil
		p.name = ""
	}
}

func (p *managedProcess) stop() error {
	p.mu.Lock()
	if p.cancel == nil {
		p.mu.Unlock()
		return nil
	}
	cancel := p.cancel
	p.cancel = nil
	p.cmd = nil
	p.name = ""
	p.lastErr = "stopped by request"
	p.lastExit = time.Now()
	p.mu.Unlock()
	cancel()
	return nil
}

func (p *managedProcess) running() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cmd != nil && p.cmd.Process != nil
}

func (p *managedProcess) status() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	running := p.cmd != nil && p.cmd.Process != nil
	pid := 0
	if running {
		pid = p.cmd.Process.Pid
	}
	return map[string]any{
		"running":      running,
		"pid":          pid,
		"restarts":     p.restarts,
		"started_at":   formatTime(p.lastStart),
		"last_exit_at": formatTime(p.lastExit),
		"last_error":   p.lastErr,
		"command":      p.command,
		"args":         append([]string(nil), p.args...),
	}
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
	mu           sync.Mutex
	name         string
	cmd          *exec.Cmd
	cancel       context.CancelFunc
	hub          *mjpegHub
	lastStart    time.Time
	lastExit     time.Time
	lastErr      string
	restarts     uint64
	framePumpErr string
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
		r.lastErr = err.Error()
		r.lastExit = time.Now()
		cancel()
		return err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		r.lastErr = err.Error()
		r.lastExit = time.Now()
		cancel()
		return err
	}

	r.name = "web-relay"
	r.cmd = cmd
	r.cancel = cancel
	r.lastStart = time.Now()
	r.restarts++
	r.lastErr = ""
	r.framePumpErr = ""
	go func() {
		if err := pumpMJPEGFrames(stdout, r.hub); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("web relay frame pump exited: %v", err)
			r.setFramePumpErr(err.Error())
			return
		}
		r.setFramePumpErr("")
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
		r.lastExit = time.Now()
		if err != nil && !errors.Is(err, context.Canceled) {
			r.lastErr = err.Error()
		}
		r.cmd = nil
		r.cancel = nil
		r.name = ""
	}
}

func (r *mjpegRelay) stop() error {
	r.mu.Lock()
	if r.cancel == nil {
		r.mu.Unlock()
		return nil
	}
	cancel := r.cancel
	r.cancel = nil
	r.cmd = nil
	r.name = ""
	r.lastErr = "stopped by request"
	r.lastExit = time.Now()
	r.mu.Unlock()
	cancel()
	return nil
}

func (r *mjpegRelay) running() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cmd != nil && r.cmd.Process != nil
}

func (r *mjpegRelay) setFramePumpErr(v string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.framePumpErr = v
}

func (r *mjpegRelay) status() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	running := r.cmd != nil && r.cmd.Process != nil
	pid := 0
	if running {
		pid = r.cmd.Process.Pid
	}
	return map[string]any{
		"running":          running,
		"pid":              pid,
		"restarts":         r.restarts,
		"started_at":       formatTime(r.lastStart),
		"last_exit_at":     formatTime(r.lastExit),
		"last_error":       r.lastErr,
		"frame_pump_error": r.framePumpErr,
	}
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
	startedAt    time.Time
	eventsMu     sync.Mutex
	events       []string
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

type toggleReq struct {
	Enabled *bool `json:"enabled"`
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

	srv := &server{cfg: cfg, streamHub: newMJPEGHub(), startedAt: time.Now()}
	srv.webRelay.hub = srv.streamHub
	srv.startStreamServer()
	srv.startStreamSupervisor(ctx)
	srv.addEvent("service boot: control_port=%d stream_port=%d", cfg.ListenPort, cfg.WebStreamPort)

	if cfg.AutoStartStream {
		if err := srv.startStream(); err != nil {
			log.Printf("stream auto-start failed: %v", err)
			srv.addEvent("auto start stream failed: %v", err)
		}
	} else {
		srv.addEvent("auto start stream disabled")
	}
	if cfg.AutoStartMiracast {
		if err := srv.startMiracast(); err != nil {
			log.Printf("miracast auto-start failed: %v", err)
			srv.addEvent("auto start miracast failed: %v", err)
		}
	} else {
		srv.addEvent("auto start miracast disabled")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", srv.handleIndex)
	mux.HandleFunc("/viewer", srv.handleViewer)
	mux.HandleFunc("/api/status", srv.handleStatus)
	mux.HandleFunc("/api/wifi/scan", srv.handleWifiScan)
	mux.HandleFunc("/api/wifi/connect", srv.handleWifiConnect)
	mux.HandleFunc("/api/stream/start", srv.handleStreamStart)
	mux.HandleFunc("/api/stream/stop", srv.handleStreamStop)
	mux.HandleFunc("/api/stream/set", srv.handleStreamSet)
	mux.HandleFunc("/api/miracast/start", srv.handleMiracastStart)
	mux.HandleFunc("/api/miracast/stop", srv.handleMiracastStop)
	mux.HandleFunc("/api/miracast/set", srv.handleMiracastSet)
	mux.HandleFunc("/api/debug/journal", srv.handleDebugJournal)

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
	s.addEvent("stream switch -> on")
	hdmiInput := fmt.Sprintf("udp://0.0.0.0:%d?fifo_size=65536&buffer_size=262144&overrun_nonfatal=1", s.cfg.HDMIInPort)
	webInput := fmt.Sprintf("udp://0.0.0.0:%d?fifo_size=65536&buffer_size=262144&overrun_nonfatal=1", s.cfg.WebInPort)

	webErr := s.webRelay.start(webInput, s.cfg.WebPreviewWidth, s.cfg.WebPreviewFPS)
	hdmiErr := s.startHdmiPlayer(hdmiInput)

	if hdmiErr != nil && webErr != nil {
		s.addEvent("stream start failed: hdmi=%v web=%v", hdmiErr, webErr)
		return fmt.Errorf("hdmi: %v; web: %v", hdmiErr, webErr)
	}
	if hdmiErr != nil {
		log.Printf("hdmi playback failed, keeping web relay running: %v", hdmiErr)
		s.addEvent("hdmi start failed: %v", hdmiErr)
	}
	if webErr != nil {
		log.Printf("web relay failed, keeping hdmi playback running: %v", webErr)
		s.addEvent("web relay start failed: %v", webErr)
	}
	if hdmiErr == nil || webErr == nil {
		s.addEvent("stream start accepted: hdmi_running=%v web_running=%v", s.hdmi.running(), s.webRelay.running())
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
	s.addEvent("stream switch -> off")
	var firstErr error
	if err := s.hdmi.stop(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := s.webRelay.stop(); err != nil && firstErr == nil {
		firstErr = err
	}
	if firstErr != nil {
		s.addEvent("stream stop failed: %v", firstErr)
	} else {
		s.addEvent("stream stopped")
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
						s.addEvent("supervisor web relay restart failed: %v", err)
					} else {
						s.addEvent("supervisor restarted web relay")
					}
				}
				if !s.hdmi.running() {
					hdmiInput := fmt.Sprintf("udp://0.0.0.0:%d?fifo_size=65536&buffer_size=262144&overrun_nonfatal=1", s.cfg.HDMIInPort)
					if err := s.startHdmiPlayer(hdmiInput); err != nil {
						log.Printf("stream supervisor: hdmi player restart failed: %v", err)
						s.addEvent("supervisor hdmi restart failed: %v", err)
					} else {
						s.addEvent("supervisor restarted hdmi player")
					}
				}
			}
		}
	}()
}

func (s *server) startMiracast() error {
	if _, err := exec.LookPath("miracle-wifid"); err != nil {
		s.addEvent("miracast start failed: miracle-wifid not found")
		return fmt.Errorf("miracle-wifid not found")
	}
	if _, err := exec.LookPath("miracle-sinkctl"); err != nil {
		s.addEvent("miracast start failed: miracle-sinkctl not found")
		return fmt.Errorf("miracle-sinkctl not found")
	}
	err := s.miracast.start("miracast", "bash", nil, "-lc", "miracle-wifid --log-level info & sleep 2; miracle-sinkctl run")
	if err != nil {
		s.addEvent("miracast start failed: %v", err)
	} else {
		s.addEvent("miracast switch -> on")
	}
	return err
}

func (s *server) stopMiracast() error {
	err := s.miracast.stop()
	if err != nil {
		s.addEvent("miracast stop failed: %v", err)
	} else {
		s.addEvent("miracast switch -> off")
	}
	return err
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
<title>PiHub Control</title>
<style>
:root {
	--bg-a: #f0ece4;
	--bg-b: #dfe8df;
	--panel: #ffffff;
	--ink: #1f2937;
	--muted: #586477;
	--ok: #0f766e;
	--warn: #b45309;
	--bad: #b42318;
	--line: #d7dee8;
}
body {
	margin: 0;
	font-family: "Noto Sans JP", sans-serif;
	color: var(--ink);
	background:
		radial-gradient(75vw 60vh at 8% 10%, #fff4d8 0%, transparent 50%),
		radial-gradient(90vw 70vh at 95% 85%, #d7f1e8 0%, transparent 55%),
		linear-gradient(140deg, var(--bg-a), var(--bg-b));
}
main {
	max-width: 1080px;
	margin: 20px auto;
	padding: 0 14px 20px;
}
.card {
	background: var(--panel);
	border-radius: 16px;
	border: 1px solid var(--line);
	box-shadow: 0 10px 32px rgba(24, 38, 57, 0.08);
	padding: 14px;
	margin-bottom: 12px;
}
.grid {
	display: grid;
	grid-template-columns: 1fr 1fr;
	gap: 12px;
}
.row {
	display: flex;
	gap: 10px;
	align-items: center;
	flex-wrap: wrap;
}
.small {
	color: var(--muted);
	font-size: 13px;
}
.pill {
	display: inline-block;
	padding: 4px 10px;
	border-radius: 999px;
	font-weight: 700;
	font-size: 12px;
	background: #e2e8f0;
	color: #0f172a;
}
.pill.ok { background: #d1fae5; color: #065f46; }
.pill.warn { background: #ffedd5; color: #9a3412; }
.pill.bad { background: #fee2e2; color: #991b1b; }
.switch-row {
	display: flex;
	justify-content: space-between;
	align-items: center;
	padding: 10px 0;
	border-bottom: 1px dashed var(--line);
}
.switch-row:last-child { border-bottom: none; }
.switch-wrap {
	position: relative;
	display: inline-block;
	width: 60px;
	height: 34px;
}
.switch-wrap input { opacity: 0; width: 0; height: 0; }
.slider {
	position: absolute;
	cursor: pointer;
	top: 0;
	left: 0;
	right: 0;
	bottom: 0;
	background: #cbd5e1;
	transition: .2s;
	border-radius: 999px;
}
.slider:before {
	position: absolute;
	content: "";
	height: 26px;
	width: 26px;
	left: 4px;
	top: 4px;
	background: #fff;
	transition: .2s;
	border-radius: 50%;
	box-shadow: 0 2px 6px rgba(0, 0, 0, .2);
}
input:checked + .slider { background: #0f766e; }
input:checked + .slider:before { transform: translateX(26px); }
input:disabled + .slider { opacity: .5; cursor: wait; }
button {
	border: 0;
	border-radius: 10px;
	padding: 9px 12px;
	font-weight: 700;
	cursor: pointer;
	background: #1f2937;
	color: #fff;
}
button.alt { background: #475569; }
button:disabled { opacity: .5; cursor: wait; }
input, select {
	width: 100%;
	margin: 8px 0;
	padding: 10px;
	border: 1px solid var(--line);
	border-radius: 9px;
	box-sizing: border-box;
	font-size: 15px;
}
.banner {
	padding: 10px 12px;
	border-radius: 10px;
	font-weight: 700;
	margin-bottom: 8px;
	display: none;
}
.banner.ok { display: block; background: #d1fae5; color: #065f46; }
.banner.warn { display: block; background: #ffedd5; color: #9a3412; }
.banner.bad { display: block; background: #fee2e2; color: #991b1b; }
pre {
	margin: 0;
	padding: 12px;
	border-radius: 10px;
	background: #0b1622;
	color: #d0e3ff;
	overflow: auto;
	font-size: 12px;
	line-height: 1.45;
	max-height: 320px;
}
.kv {
	display: grid;
	grid-template-columns: 170px 1fr;
	gap: 6px;
	font-size: 14px;
	margin-top: 8px;
}
.kv div:nth-child(odd) { color: var(--muted); }
@media (max-width: 840px) {
	.grid { grid-template-columns: 1fr; }
	.kv { grid-template-columns: 1fr; }
}
</style>
</head>
<body>
<main>
	<div class="card">
		<h1>PiHub コントロール</h1>
		<p class="small">ライブ映像の状態とプロセス状態を同時に確認できます。問題が出たらこの画面で原因を特定してください。</p>
		<div id="banner" class="banner"></div>
		<div class="row">
			<span>ライブ健全性:</span>
			<span id="health" class="pill">unknown</span>
			<span class="small" id="healthMsg">status loading...</span>
		</div>
	</div>

	<div class="grid">
		<div class="card">
			<h2>映像スイッチ</h2>
			<div class="switch-row">
				<div>
					<div><strong>PC映像ストリーム</strong></div>
					<div class="small">ONでHDMI表示とWeb relayを維持。OFFで両方停止。</div>
				</div>
				<label class="switch-wrap">
					<input type="checkbox" id="streamSwitch" />
					<span class="slider"></span>
				</label>
			</div>
			<div class="switch-row">
				<div>
					<div><strong>Miracast</strong></div>
					<div class="small">必要時のみON。通常のPC送信とは別経路です。</div>
				</div>
				<label class="switch-wrap">
					<input type="checkbox" id="miracastSwitch" />
					<span class="slider"></span>
				</label>
			</div>
			<div class="row" style="margin-top:10px;">
				<button id="refreshNow">状態を今すぐ更新</button>
				<button id="openViewer" class="alt">Webビューアを開く</button>
				<button id="openSnapshot" class="alt">Snapshotを開く</button>
			</div>
		</div>

		<div class="card">
			<h2>Wi-Fi接続</h2>
			<div class="row">
				<button id="scan">Wi-Fi再スキャン</button>
			</div>
			<select id="ssid"></select>
			<input id="pass" type="password" placeholder="Wi-Fiパスワード" />
			<div class="row">
				<button id="connect">Wi-Fi接続</button>
			</div>
		</div>
	</div>

	<div class="grid">
		<div class="card">
			<h2>診断サマリー</h2>
			<div class="kv" id="summary"></div>
		</div>
		<div class="card">
			<h2>最近イベント</h2>
			<pre id="events">loading...</pre>
		</div>
	</div>

	<div class="grid">
		<div class="card">
			<h2>状態JSON</h2>
			<pre id="status">loading...</pre>
		</div>
		<div class="card">
			<h2>サービスログ (journalctl)</h2>
			<div class="row" style="margin-bottom:8px;">
				<button id="refreshLog" class="alt">ログ更新</button>
			</div>
			<pre id="journal">loading...</pre>
		</div>
	</div>
</main>
<script>
let latestStatus = null;
let busy = false;

function setBanner(level, message) {
	const b = document.getElementById('banner');
	b.className = 'banner ' + level;
	b.textContent = message;
}

function setBusy(v) {
	busy = v;
	document.getElementById('streamSwitch').disabled = v;
	document.getElementById('miracastSwitch').disabled = v;
	document.getElementById('connect').disabled = v;
	document.getElementById('scan').disabled = v;
}

async function jreq(path, opts) {
	const controller = new AbortController();
	const timer = setTimeout(function() { controller.abort(); }, 6000);
	try {
		const request = Object.assign({ cache: 'no-store', signal: controller.signal }, opts || {});
		const res = await fetch(path, request);
		const text = await res.text();
		let data;
		try {
			data = JSON.parse(text);
		} catch (_) {
			data = { raw: text };
		}
		if (!res.ok) {
			throw new Error(data.error || ('HTTP ' + res.status));
		}
		return data;
	} finally {
		clearTimeout(timer);
	}
}

async function refreshNetworks() {
	const data = await jreq('/api/wifi/scan');
	const ssid = document.getElementById('ssid');
	ssid.innerHTML = '';
	(data.networks || []).forEach(function(n) {
		const o = document.createElement('option');
		o.value = n.ssid;
		o.textContent = (n.ssid || '(hidden)') + ' (' + n.signal + '%) ' + n.security;
		ssid.appendChild(o);
	});
	if ((data.networks || []).length === 0) {
		const o = document.createElement('option');
		o.value = '';
		o.textContent = '見つかりませんでした';
		ssid.appendChild(o);
	}
}

function healthText(data) {
	if (!data) {
		return { cls: 'warn', pill: 'unknown', msg: '状態取得待ち' };
	}
	if (!data.stream_wanted) {
		return { cls: 'warn', pill: 'stopped', msg: 'ストリームスイッチがOFFです' };
	}
	if (data.stream_health === 'live') {
		return { cls: 'ok', pill: 'live', msg: 'ライブフレーム受信中' };
	}
	if (data.stream_health === 'stale') {
		return { cls: 'warn', pill: 'stale', msg: 'フレームが古いです。PC送信とLANを確認してください' };
	}
	if (data.stream_health === 'waiting_input') {
		return { cls: 'warn', pill: 'waiting', msg: 'プロセス起動中ですが入力が来ていません' };
	}
	if (data.stream_health === 'process_down') {
		return { cls: 'bad', pill: 'down', msg: '再生プロセスが停止しています。ログを確認してください' };
	}
	return { cls: 'warn', pill: 'unknown', msg: '状態未確定' };
}

function renderSummary(data) {
	const d = data.debug || {};
	const p = (d.processes || {});
	const rows = [
		['stream_wanted', String(!!data.stream_wanted)],
		['has_live_frame', String(!!data.has_live_frame)],
		['frame_age_sec', String(data.frame_age_sec || 0)],
		['real_frames', String(data.real_frames || 0)],
		['real_bytes', String(data.real_bytes || 0)],
		['hdmi_running', String(!!data.hdmi_running)],
		['web_relay_running', String(!!data.web_relay_running)],
		['hdmi_restarts', String(((p.hdmi || {}).restarts) || 0)],
		['relay_restarts', String(((p.web_relay || {}).restarts) || 0)],
		['uptime_sec', String(d.uptime_sec || 0)],
		['viewer_url', data.viewer_url || '-'],
		['snapshot_url', data.snapshot_url || '-']
	];
	const box = document.getElementById('summary');
	box.innerHTML = '';
	rows.forEach(function(pair) {
		const k = document.createElement('div');
		k.textContent = pair[0];
		const v = document.createElement('div');
		v.textContent = pair[1];
		box.appendChild(k);
		box.appendChild(v);
	});

	const ev = (d.events || []);
	document.getElementById('events').textContent = ev.length ? ev.join('\n') : 'eventなし';
}

async function refreshStatus() {
	const data = await jreq('/api/status');
	latestStatus = data;
	document.getElementById('status').textContent = JSON.stringify(data, null, 2);
	document.getElementById('streamSwitch').checked = !!data.stream_wanted;
	document.getElementById('miracastSwitch').checked = !!data.miracast_running;

	const h = healthText(data);
	const pill = document.getElementById('health');
	pill.className = 'pill ' + h.cls;
	pill.textContent = h.pill;
	document.getElementById('healthMsg').textContent = h.msg;

	renderSummary(data);
}

async function refreshJournal() {
	try {
		const data = await jreq('/api/debug/journal?lines=120');
		document.getElementById('journal').textContent = data.logs || '(ログなし)';
	} catch (e) {
		document.getElementById('journal').textContent = 'ログ取得失敗: ' + e.message;
	}
}

async function setSwitch(path, enabled, label) {
	if (busy) {
		return;
	}
	setBusy(true);
	try {
		await jreq(path, {
			method: 'POST',
			headers: { 'Content-Type': 'application/json' },
			body: JSON.stringify({ enabled: enabled })
		});
		setBanner('ok', label + (enabled ? ' ON' : ' OFF') + ' に変更しました');
	} catch (e) {
		setBanner('bad', label + ' の変更に失敗: ' + e.message);
	} finally {
		setBusy(false);
		try {
			await refreshStatus();
		} catch (e) {
			setBanner('warn', '状態再取得失敗: ' + e.message);
		}
	}
}

document.getElementById('streamSwitch').addEventListener('change', function(ev) {
	setSwitch('/api/stream/set', !!ev.target.checked, 'ストリーム');
});

document.getElementById('miracastSwitch').addEventListener('change', function(ev) {
	setSwitch('/api/miracast/set', !!ev.target.checked, 'Miracast');
});

document.getElementById('scan').addEventListener('click', async function() {
	try {
		setBusy(true);
		await refreshNetworks();
		setBanner('ok', 'Wi-Fi一覧を更新しました');
	} catch (e) {
		setBanner('bad', 'Wi-Fiスキャン失敗: ' + e.message);
	} finally {
		setBusy(false);
	}
});

document.getElementById('connect').addEventListener('click', async function() {
	const ssid = document.getElementById('ssid').value;
	const password = document.getElementById('pass').value;
	if (!ssid) {
		setBanner('warn', 'SSIDを選択してください');
		return;
	}
	try {
		setBusy(true);
		await jreq('/api/wifi/connect', {
			method: 'POST',
			headers: { 'Content-Type': 'application/json' },
			body: JSON.stringify({ ssid: ssid, password: password })
		});
		setBanner('ok', 'Wi-Fi接続を要求しました');
		await refreshStatus();
	} catch (e) {
		setBanner('bad', 'Wi-Fi接続失敗: ' + e.message);
	} finally {
		setBusy(false);
	}
});

document.getElementById('refreshNow').addEventListener('click', async function() {
	try {
		await refreshStatus();
		await refreshJournal();
		setBanner('ok', '状態を更新しました');
	} catch (e) {
		setBanner('bad', '状態更新失敗: ' + e.message);
	}
});

document.getElementById('refreshLog').addEventListener('click', refreshJournal);

document.getElementById('openViewer').addEventListener('click', function() {
	if (latestStatus && latestStatus.viewer_url) {
		window.open(latestStatus.viewer_url, '_blank');
	}
});

document.getElementById('openSnapshot').addEventListener('click', function() {
	if (latestStatus && latestStatus.snapshot_url) {
		window.open(latestStatus.snapshot_url + '?t=' + Date.now(), '_blank');
	}
});

(async function boot() {
	try {
		await refreshNetworks();
		await refreshStatus();
		await refreshJournal();
		setBanner('ok', 'PiHub UI ready');
	} catch (e) {
		setBanner('bad', '初期化失敗: ' + e.message);
	}
	setInterval(function() {
		refreshStatus().catch(function(e) {
			setBanner('warn', '状態更新エラー: ' + e.message);
		});
	}, 2500);
	setInterval(function() {
		refreshJournal();
	}, 7000);
})();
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
	now := time.Now()
	streamWanted := s.isStreamWanted()
	hasReal, realFrames, realBytes, lastFrameAt := s.streamHub.liveStats()
	frameAgeSec := 0
	if !lastFrameAt.IsZero() {
		frameAgeSec = int(now.Sub(lastFrameAt).Seconds())
		if frameAgeSec < 0 {
			frameAgeSec = 0
		}
	}

	streamHealth := "process_down"
	statusMessage := "stream process not running"
	switch {
	case !streamWanted:
		streamHealth = "stopped"
		statusMessage = "stream switch is off"
	case hasReal && frameAgeSec <= 4:
		streamHealth = "live"
		statusMessage = "live frames are flowing"
	case hasReal && frameAgeSec > 4:
		streamHealth = "stale"
		statusMessage = "frames are stale"
	case !hasReal && (s.hdmi.running() || s.webRelay.running()):
		streamHealth = "waiting_input"
		statusMessage = "stream processes are up but no live frame yet"
	}

	lastFrameText := ""
	if !lastFrameAt.IsZero() {
		lastFrameText = lastFrameAt.Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"time":              now.Format(time.RFC3339),
		"hdmi_running":      s.hdmi.running(),
		"web_relay_running": s.webRelay.running(),
		"stream_running":    s.hdmi.running() && s.webRelay.running(),
		"stream_wanted":     streamWanted,
		"stream_health":     streamHealth,
		"status_message":    statusMessage,
		"miracast_running":  s.miracast.running(),
		"wifi_connected":    wifiConnected(),
		"ips":               listIPs(),
		"has_live_frame":    hasReal,
		"real_frames":       realFrames,
		"real_bytes":        realBytes,
		"last_frame_at":     lastFrameText,
		"frame_age_sec":     frameAgeSec,
		"viewer_url":        fmt.Sprintf("http://%s:%d/viewer", detectPrimaryIP(), s.cfg.ListenPort),
		"snapshot_url":      fmt.Sprintf("http://%s:%d/snapshot.jpg", detectPrimaryIP(), s.cfg.WebStreamPort),
		"debug": map[string]any{
			"uptime_sec": int(now.Sub(s.startedAt).Seconds()),
			"processes": map[string]any{
				"hdmi":      s.hdmi.status(),
				"web_relay": s.webRelay.status(),
				"miracast":  s.miracast.status(),
			},
			"events": s.getEvents(20),
		},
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
		s.addEvent("wifi connect rejected: empty ssid")
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ssid required"})
		return
	}
	if err := connectWiFi(req.SSID, req.Password); err != nil {
		s.addEvent("wifi connect failed for ssid=%q: %v", req.SSID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.addEvent("wifi connect requested for ssid=%q", req.SSID)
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

func (s *server) handleStreamSet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	enabled, err := parseToggle(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.addEvent("api stream set: enabled=%v from=%s", enabled, r.RemoteAddr)
	if enabled {
		err = s.startStream()
	} else {
		err = s.stopStream()
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "enabled": enabled})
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

func (s *server) handleMiracastSet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	enabled, err := parseToggle(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.addEvent("api miracast set: enabled=%v from=%s", enabled, r.RemoteAddr)
	if enabled {
		err = s.startMiracast()
	} else {
		err = s.stopMiracast()
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "enabled": enabled})
}

func (s *server) handleDebugJournal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	lines := 120
	if q := strings.TrimSpace(r.URL.Query().Get("lines")); q != "" {
		v, err := strconv.Atoi(q)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid lines"})
			return
		}
		if v < 20 {
			v = 20
		}
		if v > 400 {
			v = 400
		}
		lines = v
	}
	logs, err := readServiceJournal("pihub-pi", lines)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"service": "pihub-pi", "lines": lines, "logs": logs})
}

func parseToggle(r *http.Request) (bool, error) {
	defer r.Body.Close()
	var req toggleReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		return false, fmt.Errorf("invalid json")
	}
	if req.Enabled == nil {
		return false, fmt.Errorf("enabled is required")
	}
	return *req.Enabled, nil
}

func (s *server) addEvent(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	entry := fmt.Sprintf("%s %s", time.Now().Format(time.RFC3339), msg)
	s.eventsMu.Lock()
	s.events = append(s.events, entry)
	if len(s.events) > 200 {
		s.events = append([]string(nil), s.events[len(s.events)-200:]...)
	}
	s.eventsMu.Unlock()
	log.Printf("event: %s", msg)
}

func (s *server) getEvents(limit int) []string {
	if limit <= 0 {
		limit = 20
	}
	s.eventsMu.Lock()
	defer s.eventsMu.Unlock()
	if len(s.events) == 0 {
		return []string{}
	}
	if limit > len(s.events) {
		limit = len(s.events)
	}
	start := len(s.events) - limit
	out := make([]string, limit)
	copy(out, s.events[start:])
	return out
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

func readServiceJournal(unit string, lines int) (string, error) {
	if _, err := exec.LookPath("journalctl"); err != nil {
		return "", fmt.Errorf("journalctl not found")
	}
	if lines < 20 {
		lines = 20
	}
	if lines > 400 {
		lines = 400
	}
	cmd := exec.Command("journalctl", "-u", unit, "-n", strconv.Itoa(lines), "--no-pager", "--output=short-iso")
	out, err := cmd.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		return "", fmt.Errorf("journalctl failed: %s", detail)
	}
	return string(out), nil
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
	draw.Draw(img, img.Bounds(), &image.Uniform{C: color.RGBA{R: 11, G: 18, B: 26, A: 255}}, image.Point{}, draw.Src)

	headerH := height / 9
	draw.Draw(img, image.Rect(0, 0, width, headerH), &image.Uniform{C: color.RGBA{R: 161, G: 98, B: 7, A: 255}}, image.Point{}, draw.Src)

	panel := image.Rect(width/8, height/4, width*7/8, height*3/4)
	draw.Draw(img, panel, &image.Uniform{C: color.RGBA{R: 31, G: 41, B: 55, A: 255}}, image.Point{}, draw.Src)

	border := color.RGBA{R: 251, G: 191, B: 36, A: 255}
	for i := 0; i < 6; i++ {
		x0 := panel.Min.X - i
		y0 := panel.Min.Y - i
		x1 := panel.Max.X + i
		y1 := panel.Max.Y + i
		draw.Draw(img, image.Rect(x0, y0, x1, y0+1), &image.Uniform{C: border}, image.Point{}, draw.Src)
		draw.Draw(img, image.Rect(x0, y1-1, x1, y1), &image.Uniform{C: border}, image.Point{}, draw.Src)
		draw.Draw(img, image.Rect(x0, y0, x0+1, y1), &image.Uniform{C: border}, image.Point{}, draw.Src)
		draw.Draw(img, image.Rect(x1-1, y0, x1, y1), &image.Uniform{C: border}, image.Point{}, draw.Src)
	}

	for y := panel.Min.Y + 16; y < panel.Max.Y-16; y += 18 {
		for x := panel.Min.X + 16; x < panel.Max.X-16; x += 18 {
			shade := uint8(70)
			if (x+y)%36 == 0 {
				shade = 100
			}
			draw.Draw(img, image.Rect(x, y, x+6, y+6), &image.Uniform{C: color.RGBA{R: shade, G: shade, B: shade, A: 255}}, image.Point{}, draw.Src)
		}
	}

	buf := &bytes.Buffer{}
	_ = jpeg.Encode(buf, img, &jpeg.Options{Quality: 80})
	return buf.Bytes()
}
