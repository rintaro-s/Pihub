package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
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
	ListenAddr       string
	ListenPort       int
	HDMIInPort       int
	WebInPort        int
	WebStreamPort    int
	WebRoot          string
	AutoStartStream  bool
	AutoStartMiracast bool
}

type managedProcess struct {
	mu     sync.Mutex
	name   string
	cmd    *exec.Cmd
	cancel context.CancelFunc
}

func (p *managedProcess) start(name string, command string, args ...string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != nil && p.cmd.Process != nil {
		return fmt.Errorf("%s is already running", p.name)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		cancel()
		return err
	}
	p.name = name
	p.cmd = cmd
	p.cancel = cancel
	go func() {
		err := cmd.Wait()
		if err != nil {
			log.Printf("%s exited: %v", name, err)
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		p.cmd = nil
		p.cancel = nil
		p.name = ""
	}()
	return nil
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

type server struct {
	cfg      piConfig
	hdmi     managedProcess
	webRelay managedProcess
	miracast managedProcess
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
	flag.StringVar(&cfg.WebRoot, "web-root", "/var/lib/pihub", "working dir for runtime artifacts")
	flag.BoolVar(&cfg.AutoStartStream, "auto-start-stream", true, "start HDMI/web relay on boot")
	flag.BoolVar(&cfg.AutoStartMiracast, "auto-start-miracast", false, "start miracast service on boot")
	flag.Parse()

	if err := os.MkdirAll(cfg.WebRoot, 0o755); err != nil {
		log.Fatalf("failed to create web root: %v", err)
	}

	s := &server{cfg: cfg}
	if cfg.AutoStartStream {
		if err := s.startStream(); err != nil {
			log.Printf("stream auto-start failed: %v", err)
		}
	}
	if cfg.AutoStartMiracast {
		if err := s.startMiracast(); err != nil {
			log.Printf("miracast auto-start failed: %v", err)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/viewer", s.handleViewer)
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/wifi/scan", s.handleWifiScan)
	mux.HandleFunc("/api/wifi/connect", s.handleWifiConnect)
	mux.HandleFunc("/api/stream/start", s.handleStreamStart)
	mux.HandleFunc("/api/stream/stop", s.handleStreamStop)
	mux.HandleFunc("/api/miracast/start", s.handleMiracastStart)
	mux.HandleFunc("/api/miracast/stop", s.handleMiracastStop)

	httpServer := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.ListenAddr, cfg.ListenPort),
		Handler:           logMiddleware(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	go func() {
		<-ctx.Done()
		_ = s.stopStream()
		_ = s.stopMiracast()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	log.Printf("PiHub control UI listening on %s", httpServer.Addr)
	if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server failed: %v", err)
	}
}

func (s *server) startStream() error {
	hdmiInput := fmt.Sprintf("udp://0.0.0.0:%d?fifo_size=1000000&overrun_nonfatal=1", s.cfg.HDMIInPort)
	webInput := fmt.Sprintf("udp://0.0.0.0:%d?fifo_size=1000000&overrun_nonfatal=1", s.cfg.WebInPort)
	webURL := fmt.Sprintf("http://0.0.0.0:%d/stream.mjpg", s.cfg.WebStreamPort)

	webErr := error(nil)
	if err := s.webRelay.start(
		"web-relay",
		"ffmpeg",
		"-hide_banner",
		"-loglevel", "warning",
		"-fflags", "nobuffer",
		"-flags", "low_delay",
		"-i", webInput,
		"-an",
		"-vf", "scale=1280:-2,fps=20",
		"-q:v", "7",
		"-f", "mpjpeg",
		"-listen", "1",
		webURL,
	); err != nil {
		webErr = fmt.Errorf("start web relay: %w", err)
	}
	hdmiErr := s.startHdmiPlayer(hdmiInput)
	if hdmiErr != nil && webErr != nil {
		return fmt.Errorf("hdmi: %v; web: %v", hdmiErr, webErr)
	}
	if hdmiErr != nil {
		log.Printf("hdmi playback failed, keeping web relay running: %v", hdmiErr)
		return nil
	}
	if webErr != nil {
		log.Printf("web relay failed, keeping hdmi playback running: %v", webErr)
		return nil
	}
	return nil
}

func (s *server) startHdmiPlayer(input string) error {
	if _, err := exec.LookPath("mpv"); err == nil {
		return s.hdmi.start(
			"hdmi-player",
			"mpv",
			"--no-terminal",
			"--really-quiet",
			"--fs",
			"--vo=gpu",
			"--gpu-context=drm",
			"--hwdec=auto-safe",
			"--profile=low-latency",
			input,
		)
	}

	if ffplayPath, err := exec.LookPath("ffplay"); err == nil {
		return s.startCommandWithEnv(
			"hdmi-player",
			ffplayPath,
			[]string{"SDL_VIDEODRIVER=kmsdrm", "SDL_AUDIODRIVER=dummy"},
			"-hide_banner",
			"-loglevel", "warning",
			"-fflags", "nobuffer",
			"-flags", "low_delay",
			"-framedrop",
			"-fs",
			input,
		)
	}

	return fmt.Errorf("neither mpv nor ffplay was found")
}

func (s *server) startCommandWithEnv(name string, command string, extraEnv []string, args ...string) error {
	s.hdmi.mu.Lock()
	defer s.hdmi.mu.Unlock()
	if s.hdmi.cmd != nil && s.hdmi.cmd.Process != nil {
		return fmt.Errorf("%s is already running", s.hdmi.name)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), extraEnv...)
	if err := cmd.Start(); err != nil {
		cancel()
		return err
	}
	s.hdmi.name = name
	s.hdmi.cmd = cmd
	s.hdmi.cancel = cancel
	go func() {
		err := cmd.Wait()
		if err != nil {
			log.Printf("%s exited: %v", name, err)
		}
		s.hdmi.mu.Lock()
		defer s.hdmi.mu.Unlock()
		s.hdmi.cmd = nil
		s.hdmi.cancel = nil
		s.hdmi.name = ""
	}()
	return nil
}

func (s *server) stopStream() error {
	var firstErr error
	if err := s.hdmi.stop(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := s.webRelay.stop(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (s *server) startMiracast() error {
	if _, err := exec.LookPath("miracle-wifid"); err != nil {
		return fmt.Errorf("miracle-wifid not found")
	}
	if _, err := exec.LookPath("miracle-sinkctl"); err != nil {
		return fmt.Errorf("miracle-sinkctl not found")
	}
	if err := s.miracast.start("miracast", "bash", "-lc", "miracle-wifid --log-level info & sleep 2; miracle-sinkctl run"); err != nil {
		return err
	}
	return nil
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
:root {
  --bg: #f6f4ef;
  --panel: #ffffff;
  --ink: #17212b;
  --accent: #0f766e;
  --warn: #a16207;
}
body {
  margin: 0;
  font-family: "Noto Sans JP", sans-serif;
  background: radial-gradient(circle at 15% 20%, #fff8dc, transparent 40%), linear-gradient(135deg, #f6f4ef, #ebe7de);
  color: var(--ink);
}
main {
  max-width: 980px;
  margin: 24px auto;
  padding: 0 16px;
}
.card {
  background: var(--panel);
  border-radius: 16px;
  box-shadow: 0 8px 30px rgba(23, 33, 43, 0.08);
  padding: 16px;
  margin-bottom: 14px;
}
button {
  border: 0;
  border-radius: 10px;
  padding: 10px 14px;
  background: var(--accent);
  color: #fff;
  font-weight: 700;
  cursor: pointer;
}
button.secondary { background: #334155; }
button.warn { background: var(--warn); }
input, select {
  width: 100%;
  margin: 8px 0;
  padding: 10px;
  border: 1px solid #cbd5e1;
  border-radius: 8px;
  box-sizing: border-box;
}
.row { display: flex; gap: 10px; flex-wrap: wrap; }
pre {
  background: #0b1622;
  color: #d0e3ff;
  border-radius: 10px;
  padding: 12px;
  overflow: auto;
}
.small { font-size: 13px; color: #475569; }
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
    <div class="row">
      <button id="scan">Wi-Fi再スキャン</button>
    </div>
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
	page := fmt.Sprintf(`<!doctype html>
<html lang="ja">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>PiHub Viewer</title>
<style>
body { margin: 0; background: #0b0f14; color: #fff; font-family: "Noto Sans JP", sans-serif; }
header { padding: 10px; background: #111827; }
img { width: 100vw; height: calc(100vh - 52px); object-fit: contain; background: #000; }
</style>
</head>
<body>
<header>PiHub Viewer - %s</header>
<img src="%s" alt="PiHub stream" />
</body>
</html>`, html.EscapeString(httpAddress), html.EscapeString(httpAddress))
	io.WriteString(w, page)
}

func (s *server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"time":             time.Now().Format(time.RFC3339),
		"hdmi_running":     s.hdmi.running(),
		"web_relay_running": s.webRelay.running(),
		"stream_running":   s.hdmi.running() && s.webRelay.running(),
		"miracast_running": s.miracast.running(),
		"wifi_connected":   wifiConnected(),
		"ips":              listIPs(),
		"viewer_url":       fmt.Sprintf("http://%s:%d/viewer", detectPrimaryIP(), s.cfg.ListenPort),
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
	cmd := exec.Command("nmcli", "-t", "-f", "SSID,SIGNAL,SECURITY", "dev", "wifi", "list", "--rescan", "yes")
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
		parts := strings.Split(line, ":")
		if len(parts) < 3 {
			continue
		}
		ssid := strings.TrimSpace(parts[0])
		signal := strings.TrimSpace(parts[1])
		security := strings.TrimSpace(strings.Join(parts[2:], ":"))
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
	_ = exec.Command("nmcli", "connection", "delete", "id", ssid).Run()

	args := []string{"dev", "wifi", "connect", ssid}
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
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		if strings.HasPrefix(iface.Name, "lo") {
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
