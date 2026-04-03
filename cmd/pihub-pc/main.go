package main

import (
	"encoding/json"
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type pcConfig struct {
	Display             string
	Width               int
	Height              int
	FPS                 int
	CaptureBackend      string
	WaylandDisplay      string
	WaylandOutput       string
	TargetHost          string
	HDMIPort            int
	WebPort             int
	VideoCodec          string
	Preset              string
	FallbackTestsrc     bool
	FallbackSeconds     int
	EnsureVirtualScreen bool
	VirtualOutput       string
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
	outputName, err := resolveWaylandOutput(cfg)
	if err != nil {
		return err
	}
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

func resolveWaylandOutput(cfg pcConfig) (string, error) {
	if strings.TrimSpace(cfg.WaylandOutput) != "" {
		return strings.TrimSpace(cfg.WaylandOutput), nil
	}
	if _, err := exec.LookPath("hyprctl"); err == nil {
		type hyprMonitor struct {
			Name    string `json:"name"`
			Focused bool   `json:"focused"`
		}
		out, err := exec.Command("hyprctl", "-j", "monitors").Output()
		if err == nil {
			var monitors []hyprMonitor
			if jsonErr := json.Unmarshal(out, &monitors); jsonErr == nil {
				for _, monitor := range monitors {
					if monitor.Focused && strings.TrimSpace(monitor.Name) != "" {
						return monitor.Name, nil
					}
				}
				if len(monitors) > 0 && strings.TrimSpace(monitors[0].Name) != "" {
					return monitors[0].Name, nil
				}
			}
		}
	}
	return "", fmt.Errorf("wayland output could not be determined; pass --wayland-output explicitly")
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
