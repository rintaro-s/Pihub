package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type pcConfig struct {
	Display                    string
	Width                      int
	Height                     int
	FPS                        int
	CaptureBackend             string
	WaylandDisplay             string
	WaylandOutput              string
	WaylandEnsureVirtualOutput bool
	WaylandRemoveVirtualOutput bool
	WaylandAllowMonitorControl bool
	WaylandVirtualRefresh      int
	WaylandVirtualGap          int
	TargetHost                 string
	HDMIPort                   int
	WebPort                    int
	VideoCodec                 string
	Preset                     string
	FallbackTestsrc            bool
	FallbackSeconds            int
	EnsureVirtualScreen        bool
	VirtualOutput              string
}

type hyprMonitor struct {
	Name    string `json:"name"`
	Focused bool   `json:"focused"`
	X       int    `json:"x"`
	Y       int    `json:"y"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
}

func main() {
	cfg := pcConfig{}
	flag.StringVar(&cfg.Display, "display", envOrDefault("DISPLAY", ":0.0"), "X11 display (example: :0.0)")
	flag.IntVar(&cfg.Width, "width", 1280, "capture width")
	flag.IntVar(&cfg.Height, "height", 720, "capture height")
	flag.IntVar(&cfg.FPS, "fps", 30, "capture fps")
	flag.StringVar(&cfg.CaptureBackend, "capture-backend", "auto", "capture backend: auto|x11|wayland")
	flag.StringVar(&cfg.WaylandDisplay, "wayland-display", envOrDefault("WAYLAND_DISPLAY", "wayland-0"), "Wayland display name (example: wayland-0)")
	flag.StringVar(&cfg.WaylandOutput, "wayland-output", "", "Wayland output name; empty means auto-detect active Hyprland monitor")
	flag.BoolVar(&cfg.WaylandEnsureVirtualOutput, "wayland-ensure-virtual-output", false, "create and use a Hyprland headless virtual output when using Wayland")
	flag.BoolVar(&cfg.WaylandRemoveVirtualOutput, "wayland-remove-virtual-output", true, "remove auto-created Hyprland virtual output when sender stops")
	flag.BoolVar(&cfg.WaylandAllowMonitorControl, "wayland-allow-monitor-control", false, "allow modifying Hyprland monitor layout (required for auto virtual output create/remove)")
	flag.IntVar(&cfg.WaylandVirtualRefresh, "wayland-virtual-refresh", 60, "refresh rate for auto-created Hyprland virtual output")
	flag.IntVar(&cfg.WaylandVirtualGap, "wayland-virtual-gap", 64, "pixel gap when auto-placing a Hyprland virtual output")
	flag.StringVar(&cfg.TargetHost, "target-host", "192.168.50.1", "Raspberry Pi IP")
	flag.IntVar(&cfg.HDMIPort, "hdmi-port", 5000, "Raspberry Pi HDMI ingest port")
	flag.IntVar(&cfg.WebPort, "web-port", 5001, "Raspberry Pi web relay ingest port")
	flag.StringVar(&cfg.VideoCodec, "codec", "libx264", "ffmpeg video codec")
	flag.StringVar(&cfg.Preset, "preset", "ultrafast", "ffmpeg encode preset")
	flag.BoolVar(&cfg.FallbackTestsrc, "fallback-testsrc", true, "when capture fails, temporarily send a test pattern")
	flag.IntVar(&cfg.FallbackSeconds, "fallback-seconds", 5, "test pattern duration in seconds after capture failure")
	flag.BoolVar(&cfg.EnsureVirtualScreen, "ensure-virtual-screen", false, "try to add a virtual monitor via xrandr")
	flag.StringVar(&cfg.VirtualOutput, "virtual-output", "PIHUB-VIRTUAL", "xrandr monitor name for virtual mode")
	flag.Parse()

	if cfg.WaylandVirtualRefresh <= 0 {
		cfg.WaylandVirtualRefresh = 60
	}
	if cfg.WaylandVirtualGap < 0 {
		cfg.WaylandVirtualGap = 64
	}

	if cfg.EnsureVirtualScreen {
		if resolveCaptureBackend(cfg) == "wayland" {
			log.Printf("virtual monitor setup skipped: xrandr is X11 only")
		} else if err := ensureVirtualScreen(cfg.VirtualOutput, cfg.Width, cfg.Height); err != nil {
			log.Printf("virtual monitor setup skipped: %v", err)
		}
	}

	backend := resolveCaptureBackend(cfg)
	if backend == "wayland" {
		if err := validateWaylandEnv(cfg); err != nil {
			log.Fatalf("invalid wayland environment: %v", err)
		}
		if cfg.WaylandEnsureVirtualOutput && !cfg.WaylandAllowMonitorControl {
			log.Printf("safety: --wayland-ensure-virtual-output requested but monitor control is disabled; ignoring virtual output automation")
			cfg.WaylandEnsureVirtualOutput = false
		}
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	lastGuideAt := time.Time{}

	cleanupVirtualOutput := func() {}
	if backend == "wayland" && cfg.WaylandEnsureVirtualOutput && strings.TrimSpace(cfg.WaylandOutput) == "" {
		name, cleanup, err := ensureHyprlandVirtualOutput(cfg)
		if err != nil {
			log.Printf("virtual output setup failed, fallback to default output capture: %v", err)
			cfg.WaylandEnsureVirtualOutput = false
		}
		if err == nil {
			cfg.WaylandOutput = name
			cfg.WaylandEnsureVirtualOutput = false
			cleanupVirtualOutput = cleanup
			log.Printf("using persistent Hyprland virtual output: %s", name)
		}
	}
	defer cleanupVirtualOutput()

	log.Printf("starting sender (%s): %dx%d@%dfps -> %s (HDMI:%d Web:%d)", backend, cfg.Width, cfg.Height, cfg.FPS, cfg.TargetHost, cfg.HDMIPort, cfg.WebPort)
	for {
		err := runFFmpeg(ctx, cfg, backend)
		if err != nil {
			maybeShowCaptureGuide(err, &lastGuideAt)
		}
		if err != nil && cfg.FallbackTestsrc {
			log.Printf("capture failed, sending fallback test pattern for %ds: %v", cfg.FallbackSeconds, err)
			_ = runFallbackTestsrc(ctx, cfg)
		}
		if ctx.Err() != nil {
			return
		}
		log.Printf("ffmpeg exited: %v, retry in 2s", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func runFFmpeg(ctx context.Context, cfg pcConfig, backend string) error {
	if backend == "auto" {
		return runAutoCapture(ctx, cfg)
	}

	if backend == "wayland" {
		waylandErr := runWaylandPipeline(ctx, cfg)
		if waylandErr == nil {
			return nil
		}

		display := strings.TrimSpace(cfg.Display)
		if display == "" {
			display = strings.TrimSpace(os.Getenv("DISPLAY"))
		}
		if display != "" {
			x11Cfg := cfg
			x11Cfg.Display = display
			log.Printf("wayland capture failed (%v), trying x11 fallback on display %s", waylandErr, display)
			x11Err := runX11FFmpeg(ctx, x11Cfg)
			if x11Err == nil {
				return nil
			}
			return fmt.Errorf("wayland failed: %v; x11 fallback failed: %v", waylandErr, x11Err)
		}

		return waylandErr
	}
	return runX11FFmpeg(ctx, cfg)
}

func runAutoCapture(ctx context.Context, cfg pcConfig) error {
	errs := make([]string, 0, 2)

	display := strings.TrimSpace(cfg.Display)
	if display == "" {
		display = strings.TrimSpace(os.Getenv("DISPLAY"))
	}
	if display != "" {
		x11Cfg := cfg
		x11Cfg.Display = display
		log.Printf("auto capture: trying x11 on display %s", display)
		if err := runX11FFmpeg(ctx, x11Cfg); err == nil {
			return nil
		} else {
			errs = append(errs, fmt.Sprintf("x11=%v", err))
		}
	} else {
		errs = append(errs, "x11=display not set")
	}

	if err := validateWaylandEnv(cfg); err != nil {
		errs = append(errs, fmt.Sprintf("wayland-env=%v", err))
		return fmt.Errorf("auto capture failed: %s", strings.Join(errs, "; "))
	}

	log.Printf("auto capture: trying wayland on %s", cfg.WaylandDisplay)
	if err := runWaylandPipeline(ctx, cfg); err == nil {
		return nil
	} else {
		errs = append(errs, fmt.Sprintf("wayland=%v", err))
	}

	return fmt.Errorf("auto capture failed: %s", strings.Join(errs, "; "))
}

func maybeShowCaptureGuide(err error, lastGuideAt *time.Time) {
	now := time.Now()
	if !lastGuideAt.IsZero() && now.Sub(*lastGuideAt) < 90*time.Second {
		return
	}
	*lastGuideAt = now

	msg := "screen capture failed; PiHub is retrying in auto mode. Open GNOME Network Displays or Discord screen share to continue."
	log.Printf("capture guide: %s err=%v", msg, err)

	if _, lookErr := exec.LookPath("notify-send"); lookErr == nil {
		_ = exec.Command("notify-send", "PiHub capture guide", msg).Run()
	}

	if _, lookErr := exec.LookPath("gnome-network-displays"); lookErr == nil {
		log.Printf("capture guide: launching gnome-network-displays")
		_ = exec.Command("gnome-network-displays").Start()
		return
	}

	if _, lookErr := exec.LookPath("discord"); lookErr == nil {
		log.Printf("capture guide: launching discord")
		_ = exec.Command("discord").Start()
		return
	}
}

func runX11FFmpeg(ctx context.Context, cfg pcConfig) error {
	res := strconv.Itoa(cfg.Width) + "x" + strconv.Itoa(cfg.Height)
	gop := strconv.Itoa(cfg.FPS * 2)
	hdmiURL := udpOutURL(cfg.TargetHost, cfg.HDMIPort)
	webURL := udpOutURL(cfg.TargetHost, cfg.WebPort)

	args := []string{
		"-hide_banner",
		"-loglevel", "warning",
		"-fflags", "nobuffer",
		"-flags", "low_delay",
		"-f", "x11grab",
		"-video_size", res,
		"-framerate", strconv.Itoa(cfg.FPS),
		"-i", cfg.Display,
		"-map", "0:v:0",
		"-an",
		"-c:v", cfg.VideoCodec,
		"-preset", cfg.Preset,
		"-tune", "zerolatency",
		"-bf", "0",
		"-x264-params", "bframes=0:scenecut=0:rc-lookahead=0:sync-lookahead=0",
		"-pix_fmt", "yuv420p",
		"-g", gop,
		"-keyint_min", gop,
		"-muxdelay", "0",
		"-muxpreload", "0",
		"-f", "tee",
		fmt.Sprintf("[f=mpegts]%s|[f=mpegts]%s", hdmiURL, webURL),
	}

	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func runWaylandPipeline(ctx context.Context, cfg pcConfig) error {
	if _, err := exec.LookPath("wf-recorder"); err != nil {
		return fmt.Errorf("wf-recorder not found, install it for Wayland capture")
	}
	outputName, cleanupOutput, err := resolveWaylandOutput(cfg)
	if err != nil {
		return err
	}
	defer cleanupOutput()
	if strings.TrimSpace(outputName) == "" {
		log.Printf("wayland capture output=<default> display=%s", cfg.WaylandDisplay)
	} else {
		log.Printf("wayland capture output=%s display=%s", outputName, cfg.WaylandDisplay)
	}
	hdmiURL := udpOutURL(cfg.TargetHost, cfg.HDMIPort)
	webURL := udpOutURL(cfg.TargetHost, cfg.WebPort)
	gop := strconv.Itoa(cfg.FPS * 2)

	pipeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	wfArgs := []string{}
	if strings.TrimSpace(outputName) != "" {
		wfArgs = append(wfArgs, "-o", outputName)
	}
	wfArgs = append(wfArgs,
		"--file", "-",
		"--no-damage",
		"--muxer=matroska",
		"--codec=libx264",
		"--pixel-format=yuv420p",
		"--framerate", strconv.Itoa(cfg.FPS),
		"-p", "preset="+cfg.Preset,
		"-p", "tune=zerolatency",
		"-p", "bframes=0",
		"-p", "scenecut=0",
		"-p", "rc-lookahead=0",
		"-p", "keyint="+gop,
	)
	wfCmd := exec.CommandContext(pipeCtx, "wf-recorder", wfArgs...)
	wfCmd.Stderr = os.Stderr
	wfCmd.Env = append(os.Environ(), "WAYLAND_DISPLAY="+cfg.WaylandDisplay)
	wfOut, err := wfCmd.StdoutPipe()
	if err != nil {
		return err
	}

	ffCmd := exec.CommandContext(pipeCtx, "ffmpeg",
		"-hide_banner",
		"-loglevel", "warning",
		"-fflags", "nobuffer",
		"-flags", "low_delay",
		"-f", "matroska",
		"-i", "-",
		"-map", "0:v:0",
		"-an",
		"-c:v", "libx264",
		"-preset", cfg.Preset,
		"-tune", "zerolatency",
		"-bf", "0",
		"-x264-params", "bframes=0:scenecut=0:rc-lookahead=0:sync-lookahead=0",
		"-pix_fmt", "yuv420p",
		"-g", gop,
		"-keyint_min", gop,
		"-muxdelay", "0",
		"-muxpreload", "0",
		"-f", "tee",
		fmt.Sprintf("[f=mpegts]%s|[f=mpegts]%s", hdmiURL, webURL),
	)
	ffCmd.Stdout = os.Stdout
	ffCmd.Stderr = os.Stderr
	ffCmd.Stdin = wfOut
	ffCmd.Env = append(os.Environ(), "WAYLAND_DISPLAY="+cfg.WaylandDisplay)

	if err := wfCmd.Start(); err != nil {
		return err
	}
	if err := ffCmd.Start(); err != nil {
		cancel()
		_ = wfCmd.Wait()
		return err
	}

	errCh := make(chan error, 2)
	go func() { errCh <- wfCmd.Wait() }()
	go func() { errCh <- ffCmd.Wait() }()

	firstErr := <-errCh
	cancel()
	secondErr := <-errCh
	if firstErr != nil {
		return firstErr
	}
	return secondErr
}

func runFallbackTestsrc(ctx context.Context, cfg pcConfig) error {
	gop := strconv.Itoa(cfg.FPS * 2)
	res := strconv.Itoa(cfg.Width) + "x" + strconv.Itoa(cfg.Height)
	hdmiURL := udpOutURL(cfg.TargetHost, cfg.HDMIPort)
	webURL := udpOutURL(cfg.TargetHost, cfg.WebPort)
	duration := strconv.Itoa(cfg.FallbackSeconds)

	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner",
		"-loglevel", "warning",
		"-re",
		"-f", "lavfi",
		"-i", "testsrc2=size="+res+":rate="+strconv.Itoa(cfg.FPS),
		"-map", "0:v:0",
		"-an",
		"-c:v", "libx264",
		"-preset", "ultrafast",
		"-tune", "zerolatency",
		"-bf", "0",
		"-x264-params", "bframes=0:scenecut=0:rc-lookahead=0:sync-lookahead=0",
		"-pix_fmt", "yuv420p",
		"-g", gop,
		"-keyint_min", gop,
		"-t", duration,
		"-muxdelay", "0",
		"-muxpreload", "0",
		"-f", "tee",
		fmt.Sprintf("[f=mpegts]%s|[f=mpegts]%s", hdmiURL, webURL),
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func resolveWaylandOutput(cfg pcConfig) (string, func(), error) {
	noop := func() {}
	if strings.TrimSpace(cfg.WaylandOutput) != "" {
		return strings.TrimSpace(cfg.WaylandOutput), noop, nil
	}

	if cfg.WaylandEnsureVirtualOutput {
		name, cleanup, err := ensureHyprlandVirtualOutput(cfg)
		if err != nil {
			return "", noop, err
		}
		return name, cleanup, nil
	}

	if _, err := exec.LookPath("hyprctl"); err == nil {
		out, err := runHyprctl(cfg, "-j", "monitors")
		if err == nil {
			var monitors []hyprMonitor
			if jsonErr := json.Unmarshal(out, &monitors); jsonErr == nil {
				for _, monitor := range monitors {
					if monitor.Focused && strings.TrimSpace(monitor.Name) != "" {
						return monitor.Name, noop, nil
					}
				}
				if len(monitors) > 0 && strings.TrimSpace(monitors[0].Name) != "" {
					return monitors[0].Name, noop, nil
				}
			}
		}
	}
	log.Printf("wayland output auto-detect unavailable; wf-recorder default output will be used")
	return "", noop, nil
}

func ensureHyprlandVirtualOutput(cfg pcConfig) (string, func(), error) {
	if _, err := exec.LookPath("hyprctl"); err != nil {
		return "", func() {}, fmt.Errorf("hyprctl is required for --wayland-ensure-virtual-output")
	}

	beforeMonitors, err := listHyprMonitors(cfg)
	if err != nil {
		return "", func() {}, err
	}
	beforeNames := monitorNames(beforeMonitors)

	if _, err := runHyprctl(cfg, "output", "create", "headless"); err != nil {
		return "", func() {}, fmt.Errorf("failed to create Hyprland headless output: %w", err)
	}

	createdName := ""
	createdByThisProcess := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		nowMonitors, listErr := listHyprMonitors(cfg)
		if listErr == nil {
			nowNames := monitorNames(nowMonitors)
			candidate := findNewHeadlessMonitor(beforeNames, nowNames)
			if candidate != "" {
				createdName = candidate
				createdByThisProcess = true
				break
			}
			candidate = latestHeadlessMonitor(nowNames)
			if candidate != "" {
				createdName = candidate
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
	}

	if strings.TrimSpace(createdName) == "" {
		return "", func() {}, fmt.Errorf("headless output created but monitor name could not be resolved")
	}

	x, y := suggestVirtualPlacement(beforeMonitors, cfg.WaylandVirtualGap)
	modeRule := fmt.Sprintf("%s,%dx%d@%d,%dx%d,1", createdName, cfg.Width, cfg.Height, cfg.WaylandVirtualRefresh, x, y)
	if _, err := runHyprctl(cfg, "keyword", "monitor", modeRule); err != nil {
		return "", func() {}, fmt.Errorf("failed to configure Hyprland virtual output %s: %w", createdName, err)
	}

	cleanup := func() {
		if !cfg.WaylandRemoveVirtualOutput || !createdByThisProcess {
			return
		}
		if _, err := runHyprctl(cfg, "output", "remove", createdName); err != nil {
			log.Printf("failed to remove virtual output %s: %v", createdName, err)
		} else {
			log.Printf("removed virtual output: %s", createdName)
		}
	}

	log.Printf("created Hyprland virtual output: %s", createdName)
	return createdName, cleanup, nil
}

func listHyprMonitors(cfg pcConfig) ([]hyprMonitor, error) {
	out, err := runHyprctl(cfg, "-j", "monitors")
	if err != nil {
		return nil, err
	}
	var monitors []hyprMonitor
	if err := json.Unmarshal(out, &monitors); err != nil {
		return nil, fmt.Errorf("failed to parse hyprctl monitors json: %w", err)
	}
	return monitors, nil
}

func monitorNames(monitors []hyprMonitor) []string {
	names := make([]string, 0, len(monitors))
	for _, m := range monitors {
		name := strings.TrimSpace(m.Name)
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

func suggestVirtualPlacement(monitors []hyprMonitor, gap int) (int, int) {
	if gap < 0 {
		gap = 0
	}
	right := 0
	top := 0
	hasAny := false
	for _, m := range monitors {
		if strings.TrimSpace(m.Name) == "" {
			continue
		}
		if m.Width <= 0 || m.Height <= 0 {
			continue
		}
		edge := m.X + m.Width
		if !hasAny || edge > right {
			right = edge
		}
		if !hasAny || m.Y < top {
			top = m.Y
		}
		hasAny = true
	}
	if !hasAny {
		return 0, 0
	}
	return right + gap, top
}

func findNewHeadlessMonitor(beforeNames, nowNames []string) string {
	beforeSet := map[string]bool{}
	for _, name := range beforeNames {
		beforeSet[name] = true
	}
	for _, name := range nowNames {
		if strings.HasPrefix(name, "HEADLESS-") && !beforeSet[name] {
			return name
		}
	}
	return ""
}

func latestHeadlessMonitor(names []string) string {
	headless := make([]string, 0)
	for _, name := range names {
		if strings.HasPrefix(name, "HEADLESS-") {
			headless = append(headless, name)
		}
	}
	if len(headless) == 0 {
		return ""
	}
	sort.Strings(headless)
	return headless[len(headless)-1]
}

func runHyprctl(cfg pcConfig, args ...string) ([]byte, error) {
	cmd := exec.Command("hyprctl", args...)
	cmd.Env = append(os.Environ(), "WAYLAND_DISPLAY="+cfg.WaylandDisplay)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("hyprctl %s failed: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return out, nil
}

func resolveCaptureBackend(cfg pcConfig) string {
	backend := strings.ToLower(strings.TrimSpace(cfg.CaptureBackend))
	if backend == "x11" || backend == "wayland" || backend == "auto" {
		return backend
	}
	return "auto"
}

func validateWaylandEnv(cfg pcConfig) error {
	if strings.TrimSpace(cfg.WaylandDisplay) == "" {
		return fmt.Errorf("wayland-display is empty")
	}
	xdgRuntime := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR"))
	if xdgRuntime == "" {
		return fmt.Errorf("XDG_RUNTIME_DIR is not set")
	}
	return nil
}

func envOrDefault(key, fallback string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	return v
}

func udpOutURL(host string, port int) string {
	return fmt.Sprintf("udp://%s:%d?pkt_size=1316&fifo_size=65536&buffer_size=131072&overrun_nonfatal=1", host, port)
}

func ensureVirtualScreen(output string, width, height int) error {
	if width <= 0 || height <= 0 {
		return fmt.Errorf("invalid virtual size: %dx%d", width, height)
	}
	if strings.TrimSpace(output) == "" {
		output = "PIHUB-VIRTUAL"
	}
	out, err := exec.Command("xrandr", "--query").CombinedOutput()
	if err != nil {
		return fmt.Errorf("xrandr --query failed: %s", strings.TrimSpace(string(out)))
	}
	currentW, currentH, err := parseXrandrCurrentSize(string(out))
	if err != nil {
		return err
	}
	newW := currentW + width
	if err := exec.Command("xrandr", "--fb", fmt.Sprintf("%dx%d", newW, currentH)).Run(); err != nil {
		return fmt.Errorf("xrandr --fb failed: %w", err)
	}

	_ = exec.Command("xrandr", "--delmonitor", output).Run()
	mmW := pxToMM(width)
	mmH := pxToMM(height)
	geometry := fmt.Sprintf("%d/%dx%d/%d+%d+0", width, mmW, height, mmH, currentW)
	if out, err := exec.Command("xrandr", "--setmonitor", output, geometry, "none").CombinedOutput(); err != nil {
		return fmt.Errorf("xrandr --setmonitor failed: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

func parseXrandrCurrentSize(query string) (int, int, error) {
	for _, line := range strings.Split(query, "\n") {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, " current ") || !strings.Contains(line, " x ") {
			continue
		}
		fields := strings.Fields(line)
		for i := 0; i+3 < len(fields); i++ {
			if fields[i] == "current" && fields[i+2] == "x" {
				w, errW := strconv.Atoi(fields[i+1])
				h, errH := strconv.Atoi(fields[i+3])
				if errW == nil && errH == nil && w > 0 && h > 0 {
					return w, h, nil
				}
			}
		}
	}
	return 0, 0, fmt.Errorf("could not parse current screen size from xrandr")
}

func pxToMM(px int) int {
	if px <= 0 {
		return 1
	}
	mm := int(float64(px) * 25.4 / 96.0)
	if mm <= 0 {
		return 1
	}
	return mm
}
