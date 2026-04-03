#!/usr/bin/env bash
set -euo pipefail

uid="$(id -u)"
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/${uid}}"

if [[ -z "${WAYLAND_DISPLAY:-}" ]]; then
  for cand in wayland-1 wayland-0; do
    if [[ -S "${XDG_RUNTIME_DIR}/${cand}" ]]; then
      export WAYLAND_DISPLAY="${cand}"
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
  # shellcheck disable=SC2086
  exec "${HOME}/.local/bin/pihub-pc" $PIHUB_PC_FLAGS
fi

exec "${HOME}/.local/bin/pihub-pc"
