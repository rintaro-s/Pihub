#!/usr/bin/env bash
set -euo pipefail

if [[ "${EUID}" -ne 0 ]]; then
  echo "Run as root: sudo $0"
  exit 1
fi

if [[ $# -lt 3 ]]; then
  echo "Usage: sudo $0 <PI_PUBLIC_KEY> <PI_ENDPOINT_IP> <PC_VPN_IP_CIDR> [WG_IFACE]"
  echo "Example: sudo $0 AbCd... 192.168.50.1 10.44.0.2/24 wg0"
  exit 1
fi

PI_PUBLIC_KEY="$1"
PI_ENDPOINT_IP="$2"
PC_ADDR="$3"
WG_IFACE="${4:-wg0}"
WG_PORT="51820"

apt-get update
DEBIAN_FRONTEND=noninteractive apt-get install -y wireguard wireguard-tools

mkdir -p /etc/wireguard
chmod 700 /etc/wireguard

if [[ ! -f /etc/wireguard/${WG_IFACE}.key ]]; then
  wg genkey | tee /etc/wireguard/${WG_IFACE}.key | wg pubkey >/etc/wireguard/${WG_IFACE}.pub
fi
PC_PRIVATE_KEY="$(cat /etc/wireguard/${WG_IFACE}.key)"
PC_PUBLIC_KEY="$(cat /etc/wireguard/${WG_IFACE}.pub)"

cat >/etc/wireguard/${WG_IFACE}.conf <<EOF
[Interface]
Address = ${PC_ADDR}
PrivateKey = ${PC_PRIVATE_KEY}

[Peer]
PublicKey = ${PI_PUBLIC_KEY}
Endpoint = ${PI_ENDPOINT_IP}:${WG_PORT}
AllowedIPs = 10.44.0.0/24
PersistentKeepalive = 25
EOF

chmod 600 /etc/wireguard/${WG_IFACE}.conf
systemctl enable wg-quick@${WG_IFACE}
systemctl restart wg-quick@${WG_IFACE}

echo "PC WireGuard configured. Add this peer to Pi /etc/wireguard/wg0.conf:"
cat <<EOF
[Peer]
PublicKey = ${PC_PUBLIC_KEY}
AllowedIPs = ${PC_ADDR}
EOF
