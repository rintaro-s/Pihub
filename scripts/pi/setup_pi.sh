#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"

if [[ "${EUID}" -ne 0 ]]; then
  echo "Run as root: sudo $0"
  exit 1
fi

find_go_bin() {
  local candidate

  candidate="$(command -v go 2>/dev/null || true)"
  if [[ -n "${candidate}" ]]; then
    echo "${candidate}"
    return
  fi

  for candidate in /usr/local/go/bin/go /usr/bin/go /bin/go; do
    if [[ -x "${candidate}" ]]; then
      echo "${candidate}"
      return
    fi
  done

  if [[ -n "${SUDO_USER:-}" ]]; then
    candidate="$(sudo -u "${SUDO_USER}" sh -lc 'command -v go 2>/dev/null || true' 2>/dev/null || true)"
    if [[ -n "${candidate}" && -x "${candidate}" ]]; then
      echo "${candidate}"
      return
    fi
  fi

  echo ""
}

echo "[1/7] Install required packages"
apt-get update
BASE_PACKAGES=(
  ffmpeg \
  chromium \
  mpv \
  network-manager \
  wireguard \
  wireguard-tools
)

DEBIAN_FRONTEND=noninteractive apt-get install -y "${BASE_PACKAGES[@]}"

if DEBIAN_FRONTEND=noninteractive apt-get install -y --dry-run miraclecast >/dev/null 2>&1; then
  DEBIAN_FRONTEND=noninteractive apt-get install -y miraclecast
else
  echo "[WARN] miraclecast package not found. Miracast will be disabled unless manually installed."
fi

echo "[2/7] Build PiHub binary"
cd "${ROOT_DIR}"
GO_BIN="$(find_go_bin)"
if [[ -z "${GO_BIN}" ]]; then
  echo "go compiler not found. Install Go or export PATH so sudo can see it."
  exit 1
fi
"${GO_BIN}" build -o /usr/local/bin/pihub-pi ./cmd/pihub-pi
chmod +x /usr/local/bin/pihub-pi

echo "[3/7] Create runtime dirs"
mkdir -p /opt/pihub /var/lib/pihub /etc/default

echo "[4/7] Configure LAN plug-and-play profile"
if ! nmcli -t -f NAME connection show | grep -q '^pihub-eth0$'; then
  nmcli connection add type ethernet ifname eth0 con-name pihub-eth0
fi
nmcli connection modify pihub-eth0 ipv4.method shared ipv4.addresses 192.168.50.1/24 ipv6.method ignore autoconnect yes
nmcli connection up pihub-eth0 || true

echo "[5/7] Install service files"
install -m 0644 "${ROOT_DIR}/deploy/systemd/pihub-pi.service" /etc/systemd/system/pihub-pi.service
install -m 0644 "${ROOT_DIR}/deploy/systemd/pihub-kiosk.service" /etc/systemd/system/pihub-kiosk.service

echo 'PIHUB_PI_FLAGS="--listen-port 8080 --hdmi-in-port 5000 --web-in-port 5001 --web-stream-port 8090 --auto-start-stream=true --auto-start-miracast=false"' >/etc/default/pihub-pi

echo "[6/7] Enable services"
systemctl daemon-reload
systemctl enable pihub-pi.service
systemctl restart pihub-pi.service
systemctl enable pihub-kiosk.service || true

echo "[7/7] Print next steps"
cat <<'EOF'
Pi setup complete.
- PCからLANで接続すると、PC側がDHCPでIP取得し、Piは 192.168.50.1 で応答します。
- 初回設定UI: http://192.168.50.1:8080/
- HDMI表示は kiosk service が有効な環境で自動表示されます。
EOF
