#!/usr/bin/env bash
set -euo pipefail

TARGET_HOST="${1:-192.168.50.1}"
FPS="${2:-30}"
WIDTH="${3:-1280}"
HEIGHT="${4:-720}"

if ! command -v ffmpeg >/dev/null 2>&1; then
  echo "ffmpeg is required"
  exit 1
fi

echo "Sending test pattern to ${TARGET_HOST} (HDMI:5000, WEB:5001)"
exec ffmpeg \
  -hide_banner \
  -loglevel warning \
  -re \
  -f lavfi -i "testsrc2=size=${WIDTH}x${HEIGHT}:rate=${FPS}" \
  -map 0:v:0 \
  -an \
  -c:v libx264 \
  -preset ultrafast \
  -tune zerolatency \
  -pix_fmt yuv420p \
  -g "$((FPS*2))" \
  -keyint_min "$((FPS*2))" \
  -f tee "[f=mpegts]udp://${TARGET_HOST}:5000?pkt_size=1316|[f=mpegts]udp://${TARGET_HOST}:5001?pkt_size=1316"
