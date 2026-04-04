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
	WaylandVirtualRefresh      int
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

func main() {
	cfg := pcConfig{}
	flag.StringVar(&cfg.Display, "display", ":0.0", "X11 display (example: :0.0)")
	flag.IntVar(&cfg.Width, "width", 1280, "capture width")
	flag.IntVar(&cfg.Height, "height", 720, "capture height")
	flag.IntVar(&cfg.FPS, "fps", 30, "capture fps")
	flag.StringVar(&cfg.CaptureBackend, "capture-backend", "auto", "capture backend: auto|x11|wayland")
	flag.StringVar(&cfg.WaylandDisplay, "wayland-display", envOrDefault("WAYLAND_DISPLAY", "wayland-0"), "Wayland display name (example: wayland-0)")
	flag.StringVar(&cfg.WaylandOutput, "wayland-output", "", "Wayland output name; empty means auto-detect active Hyprland monitor")
	flag.BoolVar(&cfg.WaylandEnsureVirtualOutput, "wayland-ensure-virtual-output", false, "create and use a Hyprland headless virtual output when using Wayland")
	flag.BoolVar(&cfg.WaylandRemoveVirtualOutput, "wayland-remove-virtual-output", true, "remove auto-created Hyprland virtual output when sender stops")
	flag.IntVar(&cfg.WaylandVirtualRefresh, "wayland-virtual-refresh", 60, "refresh rate for auto-created Hyprland virtual output")
	flag.StringVar(&cfg.TargetHost, "target-host", "192.168.50.1", "Raspberry Pi IP")
	flag.IntVar(&cfg.HDMIPort, "hdmi-port", 5000, "Raspberry Pi HDMI ingest port")
	flag.IntVar(&cfg.WebPort, "web-port", 5001, "Raspberry Pi web relay ingest port")
	flag.StringVar(&cfg.VideoCodec, "codec", "libx264", "ffmpeg video codec")
	flag.StringVar(&cfg.Preset, "preset", "ultrafast", "ffmpeg encode preset")
	flag.BoolVar(&cfg.FallbackTestsrc, "fallback-testsrc", true, "when capture fails, temporarily send a test pattern")
	flag.IntVar(&cfg.FallbackSeconds, "fallback-seconds", 5, "test pattern duration in seconds after capture failure")
	flag.BoolVar(&cfg.EnsureVirtualScreen, "ensure-virtual-screen", false, "try to add a virtual monitor via xrandr")
	flag.StringVar(&cfg.VirtualOutput, "virtual-output", "HDMI-1", "xrandr output name for virtual mode")
	flag.Parse()

	if cfg.WaylandVirtualRefresh <= 0 {
		cfg.WaylandVirtualRefresh = 60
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
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	log.Printf("starting sender (%s): %dx%d@%dfps -> %s (HDMI:%d Web:%d)", backend, cfg.Width, cfg.Height, cfg.FPS, cfg.TargetHost, cfg.HDMIPort, cfg.WebPort)
	for {
		err := runFFmpeg(ctx, cfg, backend)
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
	if backend == "wayland" {
		return runWaylandPipeline(ctx, cfg)
	}
	return runX11FFmpeg(ctx, cfg)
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
	log.Printf("wayland capture output=%s display=%s", outputName, cfg.WaylandDisplay)
	hdmiURL := udpOutURL(cfg.TargetHost, cfg.HDMIPort)
	webURL := udpOutURL(cfg.TargetHost, cfg.WebPort)
	gop := strconv.Itoa(cfg.FPS * 2)

	pipeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	wfCmd := exec.CommandContext(pipeCtx, "wf-recorder",
		"-o", outputName,
		"--file", "-",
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
		"-c:v", "copy",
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
		type hyprMonitor struct {
			Name    string `json:"name"`
			Focused bool   `json:"focused"`
		}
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
	return "", noop, fmt.Errorf("wayland output could not be determined; pass --wayland-output explicitly")
}

func ensureHyprlandVirtualOutput(cfg pcConfig) (string, func(), error) {
	if _, err := exec.LookPath("hyprctl"); err != nil {
		return "", func() {}, fmt.Errorf("hyprctl is required for --wayland-ensure-virtual-output")
	}

	beforeNames, err := listHyprMonitorNames(cfg)
	if err != nil {
		return "", func() {}, err
	}

	if _, err := runHyprctl(cfg, "output", "create", "headless"); err != nil {
		return "", func() {}, fmt.Errorf("failed to create Hyprland headless output: %w", err)
	}

	createdName := ""
	createdByThisProcess := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		nowNames, listErr := listHyprMonitorNames(cfg)
		if listErr == nil {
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

	modeRule := fmt.Sprintf("%s,%dx%d@%d,0x0,1", createdName, cfg.Width, cfg.Height, cfg.WaylandVirtualRefresh)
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

func listHyprMonitorNames(cfg pcConfig) ([]string, error) {
	out, err := runHyprctl(cfg, "-j", "monitors")
	if err != nil {
		return nil, err
	}

	type hyprMonitor struct {
		Name string `json:"name"`
	}
	var monitors []hyprMonitor
	if err := json.Unmarshal(out, &monitors); err != nil {
		return nil, fmt.Errorf("failed to parse hyprctl monitors json: %w", err)
	}

	names := make([]string, 0, len(monitors))
	for _, m := range monitors {
		name := strings.TrimSpace(m.Name)
		if name != "" {
			names = append(names, name)
		}
	}
	return names, nil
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
	if backend == "x11" || backend == "wayland" {
		return backend
	}
	if strings.EqualFold(os.Getenv("XDG_SESSION_TYPE"), "wayland") || os.Getenv("HYPRLAND_INSTANCE_SIGNATURE") != "" {
		return "wayland"
	}
	return "x11"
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
	modeName := fmt.Sprintf("%dx%d_60.00", width, height)
	cvtOut, err := exec.Command("cvt", strconv.Itoa(width), strconv.Itoa(height), "60").Output()
	if err != nil {
		return fmt.Errorf("cvt failed: %w", err)
	}
	lines := strings.Split(string(cvtOut), "\n")
	if len(lines) < 2 {
		return fmt.Errorf("unexpected cvt output")
	}
	parts := strings.Fields(lines[1])
	if len(parts) < 3 {
		return fmt.Errorf("cannot parse cvt modeline")
	}
	newModeArgs := append([]string{"--newmode", modeName}, parts[2:]...)

	_ = exec.Command("xrandr", newModeArgs...).Run()
	_ = exec.Command("xrandr", "--addmode", output, modeName).Run()
	if err := exec.Command("xrandr", "--output", output, "--mode", modeName).Run(); err != nil {
		return fmt.Errorf("xrandr --output failed: %w", err)
	}
	return nil
}
