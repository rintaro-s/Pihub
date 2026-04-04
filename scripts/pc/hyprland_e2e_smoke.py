#!/usr/bin/env python3
"""PiHub Hyprland-oriented smoke test.

This script performs repeatable local checks without requiring a real Hyprland session.
It intentionally forces Wayland capture failure and verifies fallback streaming end-to-end.
"""

from __future__ import annotations

import argparse
import json
import os
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from typing import Any, Callable
from urllib import error, request


class TestFailure(Exception):
    pass


def log(msg: str) -> None:
    print(f"[INFO] {msg}")


def ok(msg: str) -> None:
    print(f"[PASS] {msg}")


def warn(msg: str) -> None:
    print(f"[WARN] {msg}")


def fail(msg: str) -> None:
    print(f"[FAIL] {msg}")


def require_command(name: str) -> None:
    if shutil.which(name) is None:
        raise TestFailure(f"missing command: {name}")


def find_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def run_cmd(cmd: list[str], cwd: Path, timeout: int = 180) -> subprocess.CompletedProcess[str]:
    log("run: " + " ".join(cmd))
    return subprocess.run(
        cmd,
        cwd=str(cwd),
        text=True,
        capture_output=True,
        timeout=timeout,
        check=False,
    )


def run_cmd_plain(cmd: list[str], timeout: int = 30) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        cmd,
        text=True,
        capture_output=True,
        timeout=timeout,
        check=False,
    )


def http_json(method: str, url: str, payload: dict[str, Any] | None = None, timeout: float = 5.0) -> tuple[int, dict[str, Any]]:
    data: bytes | None = None
    headers: dict[str, str] = {}
    if payload is not None:
        data = json.dumps(payload).encode("utf-8")
        headers["Content-Type"] = "application/json"

    req = request.Request(url=url, method=method, data=data, headers=headers)
    try:
        with request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            if not raw.strip():
                return int(resp.status), {}
            try:
                return int(resp.status), json.loads(raw)
            except json.JSONDecodeError:
                return int(resp.status), {"raw": raw}
    except error.HTTPError as exc:
        raw = exc.read().decode("utf-8", errors="replace")
        try:
            parsed = json.loads(raw)
        except json.JSONDecodeError:
            parsed = {"raw": raw}
        return int(exc.code), parsed
    except error.URLError as exc:
        return 0, {"error": str(exc.reason)}


def http_get(url: str, timeout: float = 5.0) -> tuple[int, dict[str, str], bytes]:
    req = request.Request(url=url, method="GET")
    with request.urlopen(req, timeout=timeout) as resp:
        body = resp.read()
        headers = {k.lower(): v for k, v in resp.headers.items()}
        return int(resp.status), headers, body


def wait_until(name: str, fn: Callable[[], bool], timeout_sec: float, interval_sec: float = 0.5) -> None:
    deadline = time.monotonic() + timeout_sec
    while time.monotonic() < deadline:
        try:
            if fn():
                ok(name)
                return
        except Exception:
            pass
        time.sleep(interval_sec)
    raise TestFailure(f"timeout: {name}")


def start_process(cmd: list[str], log_path: Path, env: dict[str, str] | None = None) -> tuple[subprocess.Popen[str], Any]:
    f = log_path.open("w", encoding="utf-8")
    proc = subprocess.Popen(
        cmd,
        stdout=f,
        stderr=subprocess.STDOUT,
        text=True,
        preexec_fn=os.setsid,
        env=env,
    )
    return proc, f


def stop_process(proc: subprocess.Popen[str] | None) -> None:
    if proc is None:
        return
    if proc.poll() is not None:
        return
    try:
        os.killpg(proc.pid, signal.SIGTERM)
    except ProcessLookupError:
        return
    try:
        proc.wait(timeout=5)
    except subprocess.TimeoutExpired:
        try:
            os.killpg(proc.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        proc.wait(timeout=5)


def tail_log(path: Path, lines: int = 80) -> str:
    if not path.exists():
        return "(no log file)"
    content = path.read_text(encoding="utf-8", errors="replace").splitlines()
    return "\n".join(content[-lines:])


def verify_status_fields(status: dict[str, Any]) -> None:
    required = [
        "stream_wanted",
        "stream_health",
        "status_message",
        "has_live_frame",
        "real_frames",
        "debug",
    ]
    missing = [k for k in required if k not in status]
    if missing:
        raise TestFailure(f"status missing keys: {missing}")
    ok("status includes debug keys")


def detect_hyprland_output() -> tuple[bool, str, str]:
    wayland_display = os.environ.get("WAYLAND_DISPLAY", "").strip()
    xdg_runtime = os.environ.get("XDG_RUNTIME_DIR", "").strip()
    if not wayland_display or not xdg_runtime:
        return False, "", "WAYLAND_DISPLAY/XDG_RUNTIME_DIR is not set"
    if shutil.which("hyprctl") is None:
        return False, "", "hyprctl not found"

    res = run_cmd_plain(["hyprctl", "-j", "monitors"], timeout=8)
    if res.returncode != 0:
        return False, "", f"hyprctl monitors failed: {res.stderr.strip() or res.stdout.strip()}"

    try:
        monitors = json.loads(res.stdout)
    except json.JSONDecodeError:
        return False, "", "hyprctl monitors output was not JSON"

    if not isinstance(monitors, list) or len(monitors) == 0:
        return False, "", "no monitor found in hyprctl output"

    focused = next((m for m in monitors if isinstance(m, dict) and m.get("focused") and m.get("name")), None)
    chosen = focused.get("name") if focused else monitors[0].get("name")
    if not isinstance(chosen, str) or not chosen.strip():
        return False, "", "monitor name was empty"
    return True, wayland_display, chosen.strip()


def get_hypr_monitors() -> list[dict[str, Any]]:
    res = run_cmd_plain(["hyprctl", "-j", "monitors"], timeout=8)
    if res.returncode != 0:
        raise TestFailure(f"hyprctl monitors failed: {res.stderr.strip() or res.stdout.strip()}")
    try:
        data = json.loads(res.stdout)
    except json.JSONDecodeError as exc:
        raise TestFailure(f"hyprctl monitors json parse failed: {exc}") from exc
    if not isinstance(data, list):
        raise TestFailure("hyprctl monitors did not return a list")
    out: list[dict[str, Any]] = []
    for item in data:
        if isinstance(item, dict):
            out.append(item)
    return out


def create_headless_monitor(max_attempts: int = 5) -> str:
    for attempt in range(1, max_attempts + 1):
        before = get_hypr_monitors()
        before_names = {str(m.get("name", "")).strip() for m in before if str(m.get("name", "")).strip()}

        res = run_cmd_plain(["hyprctl", "output", "create", "headless"], timeout=8)
        if res.returncode != 0:
            warn(f"headless create attempt {attempt}/{max_attempts} failed: {res.stderr.strip() or res.stdout.strip()}")
            time.sleep(0.5)
            continue

        deadline = time.monotonic() + 6.0
        while time.monotonic() < deadline:
            now = get_hypr_monitors()
            now_names = [str(m.get("name", "")).strip() for m in now if str(m.get("name", "")).strip()]
            created = [n for n in now_names if n not in before_names]
            if created:
                return created[0]

            # Fallback heuristic when monitor list ordering races.
            headless_now = sorted([n for n in now_names if n.startswith("HEADLESS-")])
            headless_before = sorted([n for n in before_names if n.startswith("HEADLESS-")])
            if len(headless_now) > len(headless_before):
                for n in reversed(headless_now):
                    if n not in headless_before:
                        return n
            time.sleep(0.2)

        warn(f"headless create attempt {attempt}/{max_attempts} timed out waiting monitor registration")

    raise TestFailure("failed to create Hyprland headless output")


def remove_monitor(name: str) -> None:
    res = run_cmd_plain(["hyprctl", "output", "remove", name], timeout=8)
    if res.returncode != 0:
        msg = (res.stderr.strip() or res.stdout.strip() or "").lower()
        if "not found" in msg:
            return
        raise TestFailure(f"failed to remove monitor {name}: {res.stderr.strip() or res.stdout.strip()}")


def configure_monitor(name: str, width: int, height: int, refresh: int) -> None:
    rule = f"{name},{width}x{height}@{refresh},0x0,1"
    res = run_cmd_plain(["hyprctl", "keyword", "monitor", rule], timeout=8)
    if res.returncode != 0:
        raise TestFailure(f"failed to configure monitor {name}: {res.stderr.strip() or res.stdout.strip()}")


def wait_monitor_present(name: str, timeout_sec: float = 5.0) -> dict[str, Any]:
    deadline = time.monotonic() + timeout_sec
    while time.monotonic() < deadline:
        for m in get_hypr_monitors():
            m_name = str(m.get("name", "")).strip()
            if m_name == name:
                return m
        time.sleep(0.2)
    raise TestFailure(f"monitor did not appear in hyprctl list: {name}")


def capture_output_to_file(output_name: str, out_path: Path, seconds: float) -> str:
    wf_cmd = [
        "wf-recorder",
        "-o",
        output_name,
        "-f",
        str(out_path),
        "--codec",
        "libx264",
        "--pixel-format",
        "yuv420p",
        "--framerate",
        "20",
    ]
    proc = subprocess.Popen(
        wf_cmd,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        preexec_fn=os.setsid,
        env=os.environ.copy(),
    )
    try:
        time.sleep(max(1.5, seconds))
        if proc.poll() is None:
            try:
                os.killpg(proc.pid, signal.SIGINT)
            except ProcessLookupError:
                pass
        try:
            output, _ = proc.communicate(timeout=8)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            output, _ = proc.communicate(timeout=5)
        return output or ""
    finally:
        if proc.poll() is None:
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass


def probe_video(path: Path) -> tuple[int, int, int]:
    if not path.exists():
        raise TestFailure(f"capture file missing: {path}")
    if path.stat().st_size < 4096:
        raise TestFailure(f"capture file too small: {path.stat().st_size} bytes")

    res = run_cmd_plain(
        [
            "ffprobe",
            "-v",
            "error",
            "-count_frames",
            "-select_streams",
            "v:0",
            "-show_entries",
            "stream=width,height,nb_read_frames",
            "-of",
            "json",
            str(path),
        ],
        timeout=15,
    )
    if res.returncode != 0:
        raise TestFailure(f"ffprobe failed: {res.stderr.strip() or res.stdout.strip()}")
    try:
        parsed = json.loads(res.stdout)
    except json.JSONDecodeError as exc:
        raise TestFailure(f"ffprobe json parse failed: {exc}") from exc

    streams = parsed.get("streams")
    if not isinstance(streams, list) or len(streams) == 0:
        raise TestFailure("ffprobe found no video stream")
    stream0 = streams[0] if isinstance(streams[0], dict) else {}
    width = int(stream0.get("width") or 0)
    height = int(stream0.get("height") or 0)
    frames = int(stream0.get("nb_read_frames") or 0)
    if width <= 0 or height <= 0:
        raise TestFailure(f"invalid stream size: {width}x{height}")
    if frames < 8:
        raise TestFailure(f"too few captured frames: {frames}")
    return width, height, frames


def verify_virtual_monitor_capture(
    rounds: int,
    capture_seconds: float,
    create_retries: int,
    round_retries: int,
    tmpdir: Path,
) -> None:
    if shutil.which("hyprctl") is None:
        raise TestFailure("hyprctl not found")
    if shutil.which("wf-recorder") is None:
        raise TestFailure("wf-recorder not found")
    if shutil.which("ffprobe") is None:
        raise TestFailure("ffprobe not found")

    for i in range(1, rounds + 1):
        log(f"virtual-monitor check round {i}/{rounds}")
        last_error: TestFailure | None = None

        for attempt in range(1, max(1, round_retries) + 1):
            output_name = ""
            capture_file = tmpdir / f"virtual-monitor-capture-{i}.mkv"
            wf_log = ""
            try:
                output_name = create_headless_monitor(max_attempts=create_retries)
                ok(f"headless monitor created: {output_name} (attempt {attempt}/{round_retries})")

                configure_monitor(output_name, 1280, 720, 60)
                info = wait_monitor_present(output_name, timeout_sec=6)
                width = int(info.get("width") or 0)
                height = int(info.get("height") or 0)
                if width <= 0 or height <= 0:
                    raise TestFailure(f"monitor resolution invalid after create: {width}x{height}")
                ok(f"headless monitor visible in hyprctl: {output_name} {width}x{height}")

                # Give Hyprland/wf-recorder one beat to settle after output creation.
                time.sleep(0.5)
                if capture_file.exists():
                    capture_file.unlink()
                wf_log = capture_output_to_file(output_name, capture_file, capture_seconds)
                p_w, p_h, frames = probe_video(capture_file)
                ok(f"capture verified: {capture_file.name} {p_w}x{p_h} frames={frames}")
                last_error = None
                break
            except TestFailure as exc:
                last_error = exc
                log_path = tmpdir / f"virtual-monitor-capture-{i}.attempt-{attempt}.wf.log"
                log_path.write_text(wf_log, encoding="utf-8", errors="replace")
                warn(f"round {i} attempt {attempt}/{round_retries} failed: {exc}; wf log={log_path}")
            finally:
                if output_name:
                    try:
                        remove_monitor(output_name)
                        ok(f"headless monitor removed: {output_name}")
                    except TestFailure as cleanup_exc:
                        warn(str(cleanup_exc))

        if last_error is not None:
            raise TestFailure(f"virtual-monitor round {i} failed after {round_retries} attempts: {last_error}")


def monitor_name_set() -> set[str]:
    return {str(m.get("name", "")).strip() for m in get_hypr_monitors() if str(m.get("name", "")).strip()}


def verify_app_managed_virtual_output(bin_pc: Path, wayland_display: str, tmpdir: Path) -> None:
    before = monitor_name_set()
    app_log = tmpdir / "pihub-pc-app-managed-virtual.log"
    proc: subprocess.Popen[str] | None = None
    proc_file = None
    created_name = ""
    hdmi_port = find_free_port()
    web_port = find_free_port()

    try:
        cmd = [
            str(bin_pc),
            "--capture-backend",
            "wayland",
            "--wayland-display",
            wayland_display,
            "--wayland-ensure-virtual-output=true",
            "--wayland-remove-virtual-output=true",
            "--width",
            "960",
            "--height",
            "540",
            "--fps",
            "15",
            "--target-host",
            "127.0.0.1",
            "--hdmi-port",
            str(hdmi_port),
            "--web-port",
            str(web_port),
            "--fallback-testsrc=false",
        ]

        proc, proc_file = start_process(cmd, app_log, env=os.environ.copy())

        def app_created_virtual_output() -> bool:
            nonlocal created_name
            if proc is not None and proc.poll() is not None:
                return False
            now = monitor_name_set()
            created = sorted([n for n in now if n not in before and n.startswith("HEADLESS-")])
            if created:
                created_name = created[-1]
                return True
            return False

        wait_until("app created virtual output", app_created_virtual_output, timeout_sec=10)
        ok(f"app-managed virtual output created: {created_name}")
    finally:
        stop_process(proc)
        if proc_file is not None:
            proc_file.close()

    if not created_name:
        raise TestFailure(f"app-managed virtual output was not created; see log: {app_log}")

    def app_removed_virtual_output() -> bool:
        now = monitor_name_set()
        return created_name not in now

    wait_until("app removed virtual output", app_removed_virtual_output, timeout_sec=8)
    ok(f"app-managed virtual output removed: {created_name}")


def main() -> int:
    parser = argparse.ArgumentParser(description="PiHub Hyprland E2E smoke test")
    parser.add_argument("--repo", default=str(Path(__file__).resolve().parents[2]), help="PiHub repo root")
    parser.add_argument("--timeout", type=float, default=35.0, help="wait timeout for live frame")
    parser.add_argument(
        "--require-real-wayland",
        action="store_true",
        help="fail test if live Hyprland capture probe cannot be executed or fails",
    )
    parser.add_argument(
        "--require-virtual-monitor",
        action="store_true",
        help="fail test if headless virtual monitor creation/capture probe cannot be executed or fails",
    )
    parser.add_argument(
        "--virtual-monitor-rounds",
        type=int,
        default=3,
        help="number of virtual monitor create/capture/remove rounds",
    )
    parser.add_argument(
        "--virtual-monitor-capture-seconds",
        type=float,
        default=4.0,
        help="seconds to capture each virtual monitor round",
    )
    parser.add_argument(
        "--virtual-monitor-create-retries",
        type=int,
        default=5,
        help="max retries for each virtual monitor creation",
    )
    parser.add_argument(
        "--virtual-monitor-round-retries",
        type=int,
        default=3,
        help="retries for each virtual monitor round (create+capture+remove)",
    )
    parser.add_argument(
        "--skip-virtual-monitor-check",
        action="store_true",
        help="skip virtual monitor creation/capture verification",
    )
    parser.add_argument(
        "--only-virtual-monitor-check",
        action="store_true",
        help="run only virtual monitor creation/capture checks and exit",
    )
    parser.add_argument(
        "--skip-app-managed-virtual-check",
        action="store_true",
        help="skip verification that pihub-pc itself creates/removes virtual output",
    )
    args = parser.parse_args()

    repo = Path(args.repo).resolve()
    if not (repo / "go.mod").exists():
        fail(f"invalid repo root: {repo}")
        return 2

    log(f"repo: {repo}")

    try:
        require_command("go")
        require_command("ffmpeg")
    except TestFailure as exc:
        fail(str(exc))
        return 2

    if shutil.which("wf-recorder") is None:
        warn("wf-recorder not found (expected in non-Hyprland environments); fallback path will be tested")
    else:
        ok("wf-recorder detected")

    if shutil.which("hyprctl") is None:
        warn("hyprctl not found; this host may not be running Hyprland")
    else:
        ok("hyprctl detected")

    tmpdir = Path(tempfile.mkdtemp(prefix="pihub-hyprland-smoke-"))
    pi_log = tmpdir / "pihub-pi.log"
    pc_log = tmpdir / "pihub-pc.log"
    pi_proc: subprocess.Popen[str] | None = None
    pc_proc: subprocess.Popen[str] | None = None
    pc_real_proc: subprocess.Popen[str] | None = None
    pi_log_file = None
    pc_log_file = None
    pc_real_log_file = None

    try:
        bin_pi = tmpdir / "pihub-pi"
        bin_pc = tmpdir / "pihub-pc"

        res = run_cmd(["go", "build", "-o", str(bin_pi), "./cmd/pihub-pi"], repo)
        if res.returncode != 0:
            raise TestFailure(f"go build pihub-pi failed\n{res.stdout}\n{res.stderr}")
        ok("build pihub-pi")

        res = run_cmd(["go", "build", "-o", str(bin_pc), "./cmd/pihub-pc"], repo)
        if res.returncode != 0:
            raise TestFailure(f"go build pihub-pc failed\n{res.stdout}\n{res.stderr}")
        ok("build pihub-pc")

        if not args.skip_app_managed_virtual_check:
            can_probe_vm, wayland_display, vm_reason = detect_hyprland_output()
            if not can_probe_vm:
                msg = f"app-managed virtual-output check skipped: {vm_reason}"
                if args.require_virtual_monitor:
                    raise TestFailure(msg)
                warn(msg)
            else:
                verify_app_managed_virtual_output(bin_pc, wayland_display, tmpdir)
                ok("app-managed virtual-output check completed")

        if not args.skip_virtual_monitor_check:
            can_probe_vm, _, vm_reason = detect_hyprland_output()
            if not can_probe_vm:
                msg = f"virtual-monitor probe skipped: {vm_reason}"
                if args.require_virtual_monitor:
                    raise TestFailure(msg)
                warn(msg)
            else:
                verify_virtual_monitor_capture(
                    rounds=max(1, args.virtual_monitor_rounds),
                    capture_seconds=max(1.5, args.virtual_monitor_capture_seconds),
                    create_retries=max(1, args.virtual_monitor_create_retries),
                    round_retries=max(1, args.virtual_monitor_round_retries),
                    tmpdir=tmpdir,
                )
                ok("virtual monitor creation/capture checks completed")

        if args.only_virtual_monitor_check:
            ok("only-virtual-monitor-check mode completed")
            print(f"[INFO] logs saved in: {tmpdir}")
            return 0

        ports = {find_free_port() for _ in range(8)}
        while len(ports) < 4:
            ports.add(find_free_port())
        listen_port, hdmi_port, web_port, web_stream_port = sorted(list(ports))[:4]
        web_root = tmpdir / "webroot"
        web_root.mkdir(parents=True, exist_ok=True)

        base_url = f"http://127.0.0.1:{listen_port}"
        status_url = f"{base_url}/api/status"

        pi_cmd = [
            str(bin_pi),
            "--listen-addr",
            "127.0.0.1",
            "--listen-port",
            str(listen_port),
            "--hdmi-in-port",
            str(hdmi_port),
            "--web-in-port",
            str(web_port),
            "--web-stream-port",
            str(web_stream_port),
            "--web-root",
            str(web_root),
            "--web-preview-width",
            "640",
            "--web-preview-fps",
            "8",
            "--auto-start-stream=true",
            "--auto-start-miracast=false",
        ]
        log("start pihub-pi")
        pi_proc, pi_log_file = start_process(pi_cmd, pi_log)

        wait_until(
            "pi status endpoint reachable",
            lambda: http_json("GET", status_url)[0] == 200,
            timeout_sec=20,
        )

        code, st = http_json("GET", status_url)
        if code != 200:
            raise TestFailure(f"status http={code}: {st}")
        verify_status_fields(st)

        code, data = http_json("POST", f"{base_url}/api/stream/set", {"enabled": False})
        if code != 200 or data.get("enabled") is not False:
            raise TestFailure(f"stream switch OFF failed: http={code} body={data}")
        ok("stream switch OFF")

        code, st = http_json("GET", status_url)
        if code != 200 or st.get("stream_wanted") is not False:
            raise TestFailure(f"stream_wanted not false after OFF: http={code} body={st}")
        ok("status reflects stream OFF")

        code, data = http_json("POST", f"{base_url}/api/stream/set", {"enabled": True})
        if code != 200 or data.get("enabled") is not True:
            raise TestFailure(f"stream switch ON failed: http={code} body={data}")
        ok("stream switch ON")

        pc_cmd = [
            str(bin_pc),
            "--capture-backend",
            "wayland",
            "--wayland-display",
            "wayland-nope",
            "--wayland-output",
            "NO_SUCH_OUTPUT",
            "--target-host",
            "127.0.0.1",
            "--hdmi-port",
            str(hdmi_port),
            "--web-port",
            str(web_port),
            "--width",
            "640",
            "--height",
            "360",
            "--fps",
            "15",
            "--fallback-testsrc=true",
            "--fallback-seconds",
            "8",
        ]
        log("start pihub-pc (forced wayland failure + fallback)")
        pc_proc, pc_log_file = start_process(pc_cmd, pc_log)

        def live_arrived() -> bool:
            code2, st2 = http_json("GET", status_url)
            if code2 != 200:
                return False
            return bool(st2.get("has_live_frame")) and int(st2.get("real_frames", 0)) > 5

        wait_until("live frame arrived via fallback stream", live_arrived, timeout_sec=args.timeout)

        code, st = http_json("GET", status_url)
        if code != 200:
            raise TestFailure(f"status fetch failed after live: http={code}")
        if st.get("stream_health") not in ("live", "stale", "waiting_input"):
            raise TestFailure(f"unexpected stream_health: {st.get('stream_health')}")
        ok(f"stream health reported as {st.get('stream_health')}")

        snap_url = f"http://127.0.0.1:{web_stream_port}/snapshot.jpg"
        code2, headers2, body2 = http_get(snap_url)
        if code2 != 200:
            raise TestFailure(f"snapshot http={code2}")
        ctype = headers2.get("content-type", "")
        if "image/jpeg" not in ctype:
            raise TestFailure(f"snapshot unexpected content-type: {ctype}")
        if len(body2) < 1000:
            raise TestFailure(f"snapshot too small: {len(body2)} bytes")
        ok("snapshot endpoint returns jpeg")

        viewer_url = f"{base_url}/viewer"
        code3, headers3, body3 = http_get(viewer_url)
        if code3 != 200:
            raise TestFailure(f"viewer http={code3}")
        if b"PiHub Viewer" not in body3:
            raise TestFailure("viewer html does not contain expected title")
        ok("viewer endpoint reachable")

        j_code, j_data = http_json("GET", f"{base_url}/api/debug/journal?lines=30")
        if j_code == 200:
            logs = str(j_data.get("logs", ""))
            if len(logs.strip()) == 0:
                raise TestFailure("journal endpoint returned empty logs")
            ok("journal endpoint returned logs")
        elif j_code == 500 and "error" in j_data:
            warn(f"journal endpoint returned expected service error in local run: {j_data['error']}")
        else:
            raise TestFailure(f"journal endpoint unexpected response: http={j_code} body={j_data}")

        can_probe, wayland_display, output_or_reason = detect_hyprland_output()
        if not can_probe:
            message = f"real-wayland probe skipped: {output_or_reason}"
            if args.require_real_wayland:
                raise TestFailure(message)
            warn(message)
        else:
            baseline_code, baseline_status = http_json("GET", status_url)
            if baseline_code != 200:
                raise TestFailure(f"cannot read baseline status before real-wayland probe: {baseline_status}")
            baseline_frames = int(baseline_status.get("real_frames", 0))

            real_log = tmpdir / "pihub-pc-real-wayland.log"
            pc_real_cmd = [
                str(bin_pc),
                "--capture-backend",
                "wayland",
                "--wayland-display",
                wayland_display,
                "--wayland-output",
                output_or_reason,
                "--target-host",
                "127.0.0.1",
                "--hdmi-port",
                str(hdmi_port),
                "--web-port",
                str(web_port),
                "--width",
                "960",
                "--height",
                "540",
                "--fps",
                "20",
                "--fallback-testsrc=false",
            ]
            log("start pihub-pc (real wayland capture probe)")
            pc_real_proc, pc_real_log_file = start_process(pc_real_cmd, real_log, env=os.environ.copy())

            def real_capture_flowing() -> bool:
                if pc_real_proc is not None and pc_real_proc.poll() is not None:
                    return False
                c, s = http_json("GET", status_url)
                if c != 200:
                    return False
                return int(s.get("real_frames", 0)) > baseline_frames + 15

            try:
                wait_until("real wayland capture produced additional frames", real_capture_flowing, timeout_sec=18)
                ok(f"real-wayland probe succeeded on output={output_or_reason} display={wayland_display}")
            except TestFailure as probe_exc:
                message = f"real-wayland probe failed: {probe_exc}"
                if args.require_real_wayland:
                    raise TestFailure(message)
                warn(message)
            finally:
                stop_process(pc_real_proc)
                if pc_real_log_file is not None:
                    pc_real_log_file.close()
                    pc_real_log_file = None
                pc_real_proc = None

        ok("all smoke checks completed")
        print(f"[INFO] logs saved in: {tmpdir}")
        return 0

    except TestFailure as exc:
        fail(str(exc))
        print("[INFO] ---- pihub-pi log tail ----")
        print(tail_log(pi_log, 120))
        print("[INFO] ---- pihub-pc log tail ----")
        print(tail_log(pc_log, 120))
        print(f"[INFO] logs saved in: {tmpdir}")
        return 1
    except Exception as exc:
        fail(f"unexpected exception: {exc}")
        print("[INFO] ---- pihub-pi log tail ----")
        print(tail_log(pi_log, 120))
        print("[INFO] ---- pihub-pc log tail ----")
        print(tail_log(pc_log, 120))
        print(f"[INFO] logs saved in: {tmpdir}")
        return 1
    finally:
        stop_process(pc_real_proc)
        stop_process(pc_proc)
        stop_process(pi_proc)
        if pc_real_log_file is not None:
            pc_real_log_file.close()
        if pc_log_file is not None:
            pc_log_file.close()
        if pi_log_file is not None:
            pi_log_file.close()


if __name__ == "__main__":
    sys.exit(main())
