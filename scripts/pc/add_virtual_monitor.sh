#!/usr/bin/env bash
set -euo pipefail

OUTPUT="${1:-HDMI-1}"
WIDTH="${2:-1920}"
HEIGHT="${3:-1080}"
REFRESH="${4:-60}"

if ! command -v xrandr >/dev/null 2>&1; then
  echo "xrandr not found"
  exit 1
fi
if ! command -v cvt >/dev/null 2>&1; then
  echo "cvt not found (install x11-xserver-utils)"
  exit 1
fi

MODE_NAME="${WIDTH}x${HEIGHT}_${REFRESH}.00"
MODELINE="$(cvt "${WIDTH}" "${HEIGHT}" "${REFRESH}" | awk 'NR==2 {for(i=3;i<=NF;i++) printf $i" "; print ""}')"

xrandr --newmode "${MODE_NAME}" ${MODELINE} || true
xrandr --addmode "${OUTPUT}" "${MODE_NAME}" || true
xrandr --output "${OUTPUT}" --mode "${MODE_NAME}"

echo "Virtual monitor enabled on ${OUTPUT}: ${MODE_NAME}"
