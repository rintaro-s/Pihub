#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"

if [[ "${EUID}" -eq 0 ]]; then
  if [[ -n "${SUDO_USER:-}" ]]; then
    TARGET_USER="${SUDO_USER}"
    TARGET_UID="$(id -u "${TARGET_USER}")"
    TARGET_HOME="$(getent passwd "${TARGET_USER}" | cut -d: -f6)"
    echo "This script is user-scope. Re-running as ${TARGET_USER}."
    exec sudo -u "${TARGET_USER}" -H env \
      HOME="${TARGET_HOME}" \
      XDG_RUNTIME_DIR="/run/user/${TARGET_UID}" \
      XDG_SESSION_TYPE="${XDG_SESSION_TYPE:-}" \
      WAYLAND_DISPLAY="${WAYLAND_DISPLAY:-}" \
      HYPRLAND_INSTANCE_SIGNATURE="${HYPRLAND_INSTANCE_SIGNATURE:-}" \
      DBUS_SESSION_BUS_ADDRESS="${DBUS_SESSION_BUS_ADDRESS:-}" \
      bash "${SCRIPT_DIR}/setup_pc.sh"
  fi
  echo "Do not run setup_pc.sh as root. Run as your desktop user."
  exit 1
fi

if ! command -v go >/dev/null 2>&1; then
  echo "Go is required. Install Go 1.22+ first."
  exit 1
fi

if ! command -v ffmpeg >/dev/null 2>&1; then
  echo "ffmpeg is required. Install ffmpeg first."
  exit 1
fi

if ! command -v python3 >/dev/null 2>&1; then
  echo "python3 is required."
  exit 1
fi

if ! command -v gst-launch-1.0 >/dev/null 2>&1; then
  echo "gstreamer (gst-launch-1.0) is required."
  exit 1
fi

if ! gst-inspect-1.0 pipewiresrc >/dev/null 2>&1; then
  echo "gstreamer pipewire plugin (pipewiresrc) is required."
  exit 1
fi

if ! gst-inspect-1.0 x264enc >/dev/null 2>&1; then
  echo "gstreamer x264 encoder plugin (x264enc) is required."
  exit 1
fi

if ! python3 - <<'PY' >/dev/null 2>&1
import gi
from gi.repository import Gio  # noqa: F401
PY
then
  echo "python3-gi (Gio introspection) is required."
  exit 1
fi

echo "[1/4] Build PC sender"
cd "${ROOT_DIR}"
mkdir -p "${HOME}/.local/bin"
go build -o "${HOME}/.local/bin/pihub-pc" ./cmd/pihub-pc
chmod +x "${HOME}/.local/bin/pihub-pc"
install -m 0755 "${ROOT_DIR}/scripts/pc/launch_sender.sh" "${HOME}/.local/bin/pihub-pc-launch"
install -m 0755 "${ROOT_DIR}/scripts/pc/portal_stream.py" "${HOME}/.local/bin/pihub-pc-portal-stream"

echo "[2/4] Create config"
mkdir -p "${HOME}/.config/pihub"
cat >"${HOME}/.config/pihub/pihub-pc.env" <<'EOF'
PIHUB_PC_FLAGS="--capture-backend portal --width 1280 --height 720 --fps 30 --target-host 192.168.50.1 --hdmi-port 5000 --web-port 5001 --fallback-testsrc=false"
EOF

echo "[3/4] Install user service"
mkdir -p "${HOME}/.config/systemd/user"
install -m 0644 "${ROOT_DIR}/deploy/systemd/pihub-pc.service" "${HOME}/.config/systemd/user/pihub-pc.service"

if systemctl --user show-environment >/dev/null 2>&1; then
  systemctl --user import-environment DISPLAY XDG_SESSION_TYPE XDG_CURRENT_DESKTOP XDG_RUNTIME_DIR DBUS_SESSION_BUS_ADDRESS || true
  if command -v dbus-update-activation-environment >/dev/null 2>&1; then
    dbus-update-activation-environment --systemd DISPLAY XDG_SESSION_TYPE XDG_CURRENT_DESKTOP XDG_RUNTIME_DIR DBUS_SESSION_BUS_ADDRESS || true
  fi

  systemctl --user daemon-reload
  systemctl --user enable pihub-pc.service
  systemctl --user restart pihub-pc.service
else
  echo "[WARN] systemctl --user is not available in this shell."
  echo "Run these after logging into your desktop session:"
  echo "  systemctl --user daemon-reload"
  echo "  systemctl --user enable pihub-pc.service"
  echo "  systemctl --user restart pihub-pc.service"
fi

echo "[4/4] Completed"
cat <<'EOF'
PC setup complete.
- sender status: systemctl --user status pihub-pc.service
- LAN接続先Pi: 192.168.50.1 (デフォルト)
- XDG Portal の画面共有ダイアログで共有対象を選択してください
EOF
