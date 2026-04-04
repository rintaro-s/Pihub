#!/usr/bin/env bash
set -euo pipefail

uid="$(id -u)"
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/${uid}}"

if [[ -z "${HYPRLAND_INSTANCE_SIGNATURE:-}" && -d /tmp/hypr ]]; then
  latest_hypr="$(ls -1dt /tmp/hypr/* 2>/dev/null | head -n 1 || true)"
  if [[ -n "${latest_hypr}" && -d "${latest_hypr}" ]]; then
    export HYPRLAND_INSTANCE_SIGNATURE="$(basename "${latest_hypr}")"
  fi
fi

if [[ -z "${WAYLAND_DISPLAY:-}" ]]; then
  newest_socket="$(ls -1t "${XDG_RUNTIME_DIR}"/wayland-* 2>/dev/null | head -n 1 || true)"
  if [[ -n "${newest_socket}" ]]; then
    export WAYLAND_DISPLAY="$(basename "${newest_socket}")"
  fi
fi

if [[ -z "${DISPLAY:-}" ]]; then
  for xsocket in /tmp/.X11-unix/X0 /tmp/.X11-unix/X1; do
    if [[ -S "${xsocket}" ]]; then
      export DISPLAY=":${xsocket##*/X}"
      break
    fi
  done
fi

if [[ -n "${WAYLAND_DISPLAY:-}" ]]; then
  for _ in $(seq 1 30); do
    if [[ -S "${XDG_RUNTIME_DIR}/${WAYLAND_DISPLAY}" ]]; then
      break
    fi
    sleep 1
  done
fi

if [[ -n "${PIHUB_PC_FLAGS:-}" ]]; then
  if [[ -n "${HYPRLAND_INSTANCE_SIGNATURE:-}" && "${PIHUB_UNSAFE_MONITOR_CONTROL:-0}" != "1" ]]; then
    PIHUB_PC_FLAGS="${PIHUB_PC_FLAGS} --wayland-allow-monitor-control=false --wayland-ensure-virtual-output=false --wayland-remove-virtual-output=false"
  fi
  # shellcheck disable=SC2086
  exec "${HOME}/.local/bin/pihub-pc" $PIHUB_PC_FLAGS
fi

exec "${HOME}/.local/bin/pihub-pc"
