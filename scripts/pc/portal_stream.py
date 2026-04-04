#!/usr/bin/env python3
"""Portal-based desktop stream sender for PiHub.

This script requests screen capture via XDG Desktop Portal (ScreenCast),
receives a PipeWire node, and sends H.264 MPEG-TS over UDP to two targets.
"""

from __future__ import annotations

import argparse
import os
import signal
import sys
import uuid
from pathlib import Path

import gi

gi.require_version("Gio", "2.0")
gi.require_version("Gst", "1.0")
gi.require_version("GstBase", "1.0")
from gi.repository import Gio, GLib
from gi.repository import Gst
from gi.repository import GstBase

PORTAL_NAME = "org.freedesktop.portal.Desktop"
PORTAL_PATH = "/org/freedesktop/portal/desktop"
SCREENCAST_IFACE = "org.freedesktop.portal.ScreenCast"
REQUEST_IFACE = "org.freedesktop.portal.Request"
SESSION_IFACE = "org.freedesktop.portal.Session"

SOURCE_TYPE_MONITOR = 1
SOURCE_TYPE_WINDOW = 2
SOURCE_TYPE_VIRTUAL = 4
CURSOR_MODE_EMBEDDED = 2

SOURCE_TYPES_DEFAULT = SOURCE_TYPE_MONITOR | SOURCE_TYPE_WINDOW | SOURCE_TYPE_VIRTUAL
SOURCE_TYPES_NO_VIRTUAL = SOURCE_TYPE_MONITOR | SOURCE_TYPE_WINDOW
PERSIST_MODE_UNTIL_REVOKED = 2
RESTORE_TOKEN_PATH = Path.home() / ".config" / "pihub" / "portal_restore_token"


def source_type_name(source_type: int) -> str:
    if source_type == SOURCE_TYPE_MONITOR:
        return "monitor"
    if source_type == SOURCE_TYPE_WINDOW:
        return "window"
    if source_type == SOURCE_TYPE_VIRTUAL:
        return "virtual"
    return f"unknown({source_type})"


class PortalError(RuntimeError):
    pass


def load_restore_token() -> str:
    try:
        token = RESTORE_TOKEN_PATH.read_text(encoding="utf-8").strip()
        return token
    except Exception:
        return ""


def save_restore_token(token: str) -> None:
    token = (token or "").strip()
    if not token:
        return
    try:
        RESTORE_TOKEN_PATH.parent.mkdir(parents=True, exist_ok=True)
        RESTORE_TOKEN_PATH.write_text(token + "\n", encoding="utf-8")
    except Exception:
        pass


def make_token(prefix: str) -> str:
    return f"{prefix}{uuid.uuid4().hex}"


def unwrap(value):
    if isinstance(value, GLib.Variant):
        return unwrap(value.unpack())
    if isinstance(value, dict):
        return {k: unwrap(v) for k, v in value.items()}
    if isinstance(value, tuple):
        return tuple(unwrap(v) for v in value)
    if isinstance(value, list):
        return [unwrap(v) for v in value]
    return value


def request_path_for_token(conn: Gio.DBusConnection, handle_token: str) -> str:
    unique_name = conn.get_unique_name() or ""
    if not unique_name:
        raise PortalError("failed to get DBus unique name")
    sender = unique_name.lstrip(":").replace(".", "_")
    return f"/org/freedesktop/portal/desktop/request/{sender}/{handle_token}"


def call_request(conn: Gio.DBusConnection, method: str, parameters: GLib.Variant, handle_token: str) -> dict:
    expected_path = request_path_for_token(conn, handle_token)
    loop = GLib.MainLoop()
    result: dict = {"code": None, "data": {}}

    def on_signal(_conn, _sender, _path, _iface, _signal, params):
        code, data = params.unpack()
        result["code"] = int(code)
        result["data"] = unwrap(data)
        loop.quit()

    def on_timeout():
        if result["code"] is None:
            result["code"] = -1
            result["data"] = {"error": "portal request timed out"}
            loop.quit()
        return False

    sub_id = conn.signal_subscribe(
        None,
        REQUEST_IFACE,
        "Response",
        expected_path,
        None,
        Gio.DBusSignalFlags.NONE,
        on_signal,
    )
    try:
        reply = conn.call_sync(
            PORTAL_NAME,
            PORTAL_PATH,
            SCREENCAST_IFACE,
            method,
            parameters,
            GLib.VariantType.new("(o)"),
            Gio.DBusCallFlags.NONE,
            -1,
            None,
        )
        request_path = reply.unpack()[0]
        if isinstance(request_path, str) and request_path and request_path != expected_path:
            conn.signal_unsubscribe(sub_id)
            sub_id = conn.signal_subscribe(
                None,
                REQUEST_IFACE,
                "Response",
                request_path,
                None,
                Gio.DBusSignalFlags.NONE,
                on_signal,
            )

        GLib.timeout_add_seconds(120, on_timeout)
        loop.run()
    finally:
        conn.signal_unsubscribe(sub_id)

    code = int(result.get("code") or 0)
    if code != 0:
        raise PortalError(f"portal request failed (code={code}): {result.get('data')}")
    return result.get("data") or {}


def create_session(conn: Gio.DBusConnection) -> str:
    handle_token = make_token("handle_")
    opts = {
        "handle_token": GLib.Variant("s", handle_token),
        "session_handle_token": GLib.Variant("s", make_token("session_")),
    }
    data = call_request(conn, "CreateSession", GLib.Variant("(a{sv})", (opts,)), handle_token)
    session_handle = data.get("session_handle")
    if not isinstance(session_handle, str) or not session_handle:
        raise PortalError(f"invalid session_handle: {session_handle}")
    return session_handle


def select_sources(conn: Gio.DBusConnection, session_handle: str, source_types: int, restore_token: str = "") -> None:
    handle_token = make_token("select_")
    opts = {
        "handle_token": GLib.Variant("s", handle_token),
        "types": GLib.Variant("u", source_types),
        "multiple": GLib.Variant("b", False),
        "cursor_mode": GLib.Variant("u", CURSOR_MODE_EMBEDDED),
        "persist_mode": GLib.Variant("u", PERSIST_MODE_UNTIL_REVOKED),
    }
    if restore_token:
        opts["restore_token"] = GLib.Variant("s", restore_token)
    _ = call_request(conn, "SelectSources", GLib.Variant("(oa{sv})", (session_handle, opts)), handle_token)


def start_session(conn: Gio.DBusConnection, session_handle: str) -> tuple[int, int, tuple[int, int], str]:
    handle_token = make_token("start_")
    opts = {"handle_token": GLib.Variant("s", handle_token)}
    data = call_request(conn, "Start", GLib.Variant("(osa{sv})", (session_handle, "", opts)), handle_token)
    streams = data.get("streams", [])
    if not streams:
        raise PortalError("portal start returned no streams")

    first = streams[0]
    if not isinstance(first, (tuple, list)) or len(first) < 2:
        raise PortalError(f"portal start stream format error: {first}")

    node_id = int(first[0])
    if node_id <= 0:
        raise PortalError(f"invalid PipeWire node id: {node_id}")

    props = first[1] if isinstance(first[1], dict) else {}
    source_type = int(props.get("source_type", 0) or 0)
    size = props.get("size", (0, 0))
    width = int(size[0]) if isinstance(size, (tuple, list)) and len(size) >= 1 else 0
    height = int(size[1]) if isinstance(size, (tuple, list)) and len(size) >= 2 else 0
    new_restore_token = str(data.get("restore_token") or "").strip()
    return node_id, source_type, (width, height), new_restore_token


def open_pipewire_fd(conn: Gio.DBusConnection, session_handle: str) -> int:
    empty_opts: dict[str, GLib.Variant] = {}
    res, out_fd_list = conn.call_with_unix_fd_list_sync(
        PORTAL_NAME,
        PORTAL_PATH,
        SCREENCAST_IFACE,
        "OpenPipeWireRemote",
        GLib.Variant("(oa{sv})", (session_handle, empty_opts)),
        GLib.VariantType.new("(h)"),
        Gio.DBusCallFlags.NONE,
        -1,
        None,
        None,
    )
    fd_index = int(res.unpack()[0])
    pw_fd = int(out_fd_list.get(fd_index))
    if pw_fd < 0:
        raise PortalError("failed to obtain PipeWire FD from portal")
    return pw_fd


def close_session(conn: Gio.DBusConnection, session_handle: str) -> None:
    try:
        conn.call_sync(
            PORTAL_NAME,
            session_handle,
            SESSION_IFACE,
            "Close",
            None,
            None,
            Gio.DBusCallFlags.NONE,
            -1,
            None,
        )
    except Exception:
        pass


def run_gstreamer(pw_fd: int, node_id: int, host: str, hdmi_port: int, web_port: int, width: int, height: int, fps: int) -> int:
    Gst.init(None)
    gop = max(10, fps)
    bitrate_kbps = max(1200, min(6000, (width * height * fps) // 9000))
    pipeline_desc = (
        f"pipewiresrc name=pwsrc fd={pw_fd} path={node_id} do-timestamp=true keepalive-time=1000 "
        "! queue max-size-buffers=1 leaky=0 "
        "! identity name=frameprobe signal-handoffs=true silent=true "
        "! videoconvert "
        "! videoscale "
        "! videorate "
        f"! video/x-raw,format=I420,framerate={fps}/1,width={width},height={height} "
        f"! x264enc tune=zerolatency speed-preset=veryfast pass=cbr bitrate={bitrate_kbps} cabac=false sliced-threads=true "
        "byte-stream=true aud=true option-string=repeat-headers=1:scenecut=0:rc-lookahead=0:sync-lookahead=0 "
        f"key-int-max={gop} bframes=0 "
        "! h264parse config-interval=-1 "
        "! video/x-h264,profile=baseline,stream-format=byte-stream,alignment=au "
        "! mpegtsmux alignment=7 "
        "! tee name=t "
        f"t. ! queue max-size-buffers=1000 max-size-time=500000000 ! udpsink host={host} port={hdmi_port} sync=false async=false "
        f"t. ! queue max-size-buffers=1000 max-size-time=500000000 ! udpsink host={host} port={web_port} sync=false async=false"
    )

    pipeline = Gst.parse_launch(pipeline_desc)

    src = pipeline.get_by_name("pwsrc")
    if src is not None:
        try:
            GstBase.BaseSrc.set_live(src, True)
        except Exception:
            pass

    frame_probe = pipeline.get_by_name("frameprobe")
    frame_count = {"n": 0}

    def on_handoff(_elem, _buf):
        frame_count["n"] += 1
        return None

    if frame_probe is not None:
        frame_probe.connect("handoff", on_handoff)

    bus = pipeline.get_bus()
    bus.add_signal_watch()

    loop = GLib.MainLoop()
    exit_code = {"code": 0}

    def on_message(_bus, message):
        mtype = message.type
        if mtype == Gst.MessageType.ERROR:
            err, dbg = message.parse_error()
            print(f"gstreamer error: {err}; debug={dbg}", file=sys.stderr)
            exit_code["code"] = 1
            loop.quit()
        elif mtype == Gst.MessageType.EOS:
            loop.quit()
        elif mtype == Gst.MessageType.WARNING:
            warn, dbg = message.parse_warning()
            print(f"gstreamer warning: {warn}; debug={dbg}", file=sys.stderr)
        return True

    def warn_if_no_frames():
        if frame_count["n"] == 0:
            print("gstreamer: waiting for first frame from PipeWire source", file=sys.stderr)
            return True
        return False

    bus.connect("message", on_message)

    def forward_signal(_signum, _frame):
        pipeline.send_event(Gst.Event.new_eos())
        GLib.idle_add(loop.quit)

    signal.signal(signal.SIGINT, forward_signal)
    signal.signal(signal.SIGTERM, forward_signal)

    GLib.timeout_add_seconds(5, warn_if_no_frames)
    ret = pipeline.set_state(Gst.State.PLAYING)
    if ret == Gst.StateChangeReturn.FAILURE:
        print("gstreamer error: failed to set pipeline to PLAYING", file=sys.stderr)
        pipeline.set_state(Gst.State.NULL)
        return 1

    try:
        loop.run()
    finally:
        bus.remove_signal_watch()
        pipeline.set_state(Gst.State.NULL)

    return int(exit_code["code"])


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="Portal PipeWire streamer for PiHub")
    parser.add_argument("--host", required=True)
    parser.add_argument("--hdmi-port", type=int, required=True)
    parser.add_argument("--web-port", type=int, required=True)
    parser.add_argument("--width", type=int, default=1280)
    parser.add_argument("--height", type=int, default=720)
    parser.add_argument("--fps", type=int, default=30)
    return parser.parse_args()


def main() -> int:
    args = parse_args()
    conn = Gio.bus_get_sync(Gio.BusType.SESSION, None)

    session_handle = ""
    pw_fd = -1
    try:
        restore_token = load_restore_token()
        print("portal: creating screencast session", file=sys.stderr)
        session_handle = create_session(conn)
        print("portal: session created", file=sys.stderr)
        print("portal: selecting source options", file=sys.stderr)
        select_sources(conn, session_handle, SOURCE_TYPES_DEFAULT, restore_token)
        print("portal: waiting for screen-share dialog", file=sys.stderr)
        node_id, source_type, source_size, restore_token_new = start_session(conn, session_handle)
        print("portal: share accepted", file=sys.stderr)
        if restore_token_new:
            save_restore_token(restore_token_new)
        print(
            f"portal: selected source_type={source_type_name(source_type)} size={source_size[0]}x{source_size[1]}",
            file=sys.stderr,
        )

        # Some GNOME portal states can return a virtual source with no configured size.
        # That yields black/no-frame output, so retry with monitor/window only.
        if source_type == SOURCE_TYPE_VIRTUAL and (source_size[0] <= 0 or source_size[1] <= 0):
            print("portal: virtual source is 0x0, retrying with monitor/window only", file=sys.stderr)
            close_session(conn, session_handle)
            session_handle = create_session(conn)
            print("portal: retry session created", file=sys.stderr)
            select_sources(conn, session_handle, SOURCE_TYPES_NO_VIRTUAL, restore_token)
            print("portal: waiting for screen-share dialog (retry)", file=sys.stderr)
            node_id, source_type, source_size, restore_token_new = start_session(conn, session_handle)
            print("portal: share accepted (retry)", file=sys.stderr)
            if restore_token_new:
                save_restore_token(restore_token_new)
            print(
                f"portal: selected source_type={source_type_name(source_type)} size={source_size[0]}x{source_size[1]}",
                file=sys.stderr,
            )

        pw_fd = open_pipewire_fd(conn, session_handle)
        print(f"portal stream opened: node={node_id}", file=sys.stderr)
        return run_gstreamer(
            pw_fd=pw_fd,
            node_id=node_id,
            host=args.host,
            hdmi_port=args.hdmi_port,
            web_port=args.web_port,
            width=args.width,
            height=args.height,
            fps=args.fps,
        )
    except Exception as exc:
        print(f"portal stream failed: {exc}", file=sys.stderr)
        return 1
    finally:
        if pw_fd >= 0:
            try:
                os.close(pw_fd)
            except Exception:
                pass
        if session_handle:
            close_session(conn, session_handle)


if __name__ == "__main__":
    raise SystemExit(main())
