#!/usr/bin/env bash
set -euo pipefail

if [[ "${EUID}" -ne 0 ]]; then
  echo "Run as root: sudo $0"
  exit 1
fi

WG_IFACE="${WG_IFACE:-wg0}"
WG_PORT="${WG_PORT:-51820}"
WG_SUBNET="${WG_SUBNET:-10.44.0.0/24}"
PI_ADDR="${PI_ADDR:-10.44.0.1/24}"

apt-get update
DEBIAN_FRONTEND=noninteractive apt-get install -y wireguard wireguard-tools

mkdir -p /etc/wireguard
chmod 700 /etc/wireguard

if [[ ! -f /etc/wireguard/private.key ]]; then
  wg genkey | tee /etc/wireguard/private.key | wg pubkey >/etc/wireguard/public.key
fi
PRIV_KEY="$(cat /etc/wireguard/private.key)"

cat >/etc/wireguard/${WG_IFACE}.conf <<EOF
[Interface]
Address = ${PI_ADDR}
ListenPort = ${WG_PORT}
PrivateKey = ${PRIV_KEY}
SaveConfig = true

# PC peer is added by: scripts/pc/setup_vpn_client.sh
EOF

chmod 600 /etc/wireguard/${WG_IFACE}.conf
sysctl -w net.ipv4.ip_forward=1
sed -i '/^net.ipv4.ip_forward=/d' /etc/sysctl.conf
echo 'net.ipv4.ip_forward=1' >>/etc/sysctl.conf

systemctl enable wg-quick@${WG_IFACE}
systemctl restart wg-quick@${WG_IFACE}

echo "Pi WireGuard ready. Public key:"
cat /etc/wireguard/public.key
