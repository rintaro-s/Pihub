#!/usr/bin/env bash
set -euo pipefail

OUTPUT="${1:-PIHUB-VIRTUAL}"
WIDTH="${2:-1920}"
HEIGHT="${3:-1080}"
REFRESH="${4:-60}"

if [[ "${WIDTH}" -le 0 || "${HEIGHT}" -le 0 || "${REFRESH}" -le 0 ]]; then
  echo "invalid size/refresh: ${WIDTH}x${HEIGHT}@${REFRESH}"
  exit 1
fi

is_hyprland=0
if [[ -n "${HYPRLAND_INSTANCE_SIGNATURE:-}" || "${XDG_CURRENT_DESKTOP:-}" == *Hyprland* ]]; then
  is_hyprland=1
fi

if [[ "${is_hyprland}" -eq 1 ]]; then
  if ! command -v hyprctl >/dev/null 2>&1; then
    echo "hyprctl not found"
    exit 1
  fi
  if ! command -v python3 >/dev/null 2>&1; then
    echo "python3 not found"
    exit 1
  fi

  before_json="$(hyprctl -j monitors)"
  read -r pos_x pos_y < <(printf '%s\n' "${before_json}" | python3 -c '
import json,sys
ms=json.load(sys.stdin)
right=None
top=None
for m in ms:
    x=int(m.get("x") or 0)
    y=int(m.get("y") or 0)
    w=int(m.get("width") or 0)
    h=int(m.get("height") or 0)
    if w <= 0 or h <= 0:
        continue
    edge=x+w
    right=edge if right is None or edge > right else right
    top=y if top is None or y < top else top
if right is None:
    print("0 0")
else:
    print(f"{right+64} {top}")
')

  if ! hyprctl output create headless "${OUTPUT}" >/dev/null 2>&1; then
    hyprctl output create headless >/dev/null
  fi

  created=""
  for _ in $(seq 1 30); do
    now_json="$(hyprctl -j monitors)"
    created="$(BEFORE_JSON="${before_json}" NOW_JSON="${now_json}" python3 - "${OUTPUT}" <<'PY'
import json
import os
import sys

requested = sys.argv[1].strip()
before = json.loads(os.environ.get("BEFORE_JSON", "[]"))
now = json.loads(os.environ.get("NOW_JSON", "[]"))
before_names = {str(m.get("name", "")).strip() for m in before if str(m.get("name", "")).strip()}
now_names = [str(m.get("name", "")).strip() for m in now if str(m.get("name", "")).strip()]

if requested and requested in now_names and requested not in before_names:
    print(requested)
    raise SystemExit

for n in now_names:
    if n.startswith("HEADLESS-") and n not in before_names:
        print(n)
        raise SystemExit

if requested and requested in now_names:
    print(requested)
PY
)"
    if [[ -n "${created}" ]]; then
      break
    fi
    sleep 0.2
  done

  if [[ -z "${created}" ]]; then
    echo "failed to resolve created headless output"
    exit 1
  fi

  hyprctl keyword monitor "${created},${WIDTH}x${HEIGHT}@${REFRESH},${pos_x}x${pos_y},1" >/dev/null
  echo "Hyprland virtual monitor ready: ${created} ${WIDTH}x${HEIGHT}@${REFRESH} at ${pos_x}x${pos_y}"
  exit 0
fi

if ! command -v xrandr >/dev/null 2>&1; then
  echo "xrandr not found"
  exit 1
fi

query="$(xrandr --query)"
current_line="$(printf '%s\n' "${query}" | grep -m1 ' current ')"
if [[ -z "${current_line}" ]]; then
  echo "failed to parse xrandr current size"
  exit 1
fi

current_w="$(printf '%s\n' "${current_line}" | sed -E 's/.* current ([0-9]+) x ([0-9]+).*/\1/')"
current_h="$(printf '%s\n' "${current_line}" | sed -E 's/.* current ([0-9]+) x ([0-9]+).*/\2/')"
if [[ -z "${current_w}" || -z "${current_h}" ]]; then
  echo "failed to parse current width/height"
  exit 1
fi

new_w=$((current_w + WIDTH))
mm_w=$((WIDTH * 254 / 960))
mm_h=$((HEIGHT * 254 / 960))
if [[ "${mm_w}" -le 0 ]]; then mm_w=1; fi
if [[ "${mm_h}" -le 0 ]]; then mm_h=1; fi

xrandr --fb "${new_w}x${current_h}"
xrandr --delmonitor "${OUTPUT}" >/dev/null 2>&1 || true
xrandr --setmonitor "${OUTPUT}" "${WIDTH}/${mm_w}x${HEIGHT}/${mm_h}+${current_w}+0" none

echo "X11 virtual monitor ready: ${OUTPUT} ${WIDTH}x${HEIGHT}@${REFRESH}"
echo "note: move windows to ${OUTPUT} and capture that region/output in your compositor"
