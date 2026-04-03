#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"

if [[ "${EUID}" -ne 0 ]]; then
  echo "Run as root: sudo $0"
  exit 1
fi

echo "[1/7] Install required packages"
apt-get update
DEBIAN_FRONTEND=noninteractive apt-get install -y \
  ffmpeg \
  chromium-browser \
  network-manager \
  wireguard \
  wireguard-tools \
  miraclecast

echo "[2/7] Build PiHub binary"
cd "${ROOT_DIR}"
/usr/bin/env go build -o /usr/local/bin/pihub-pi ./cmd/pihub-pi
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
