#!/usr/bin/env bash
set -euo pipefail

uid="$(id -u)"
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/${uid}}"

if [[ -z "${DISPLAY:-}" ]]; then
  for xsocket in /tmp/.X11-unix/X0 /tmp/.X11-unix/X1; do
    if [[ -S "${xsocket}" ]]; then
      export DISPLAY=":${xsocket##*/X}"
      break
    fi
  done
fi

if [[ -n "${PIHUB_PC_FLAGS:-}" ]]; then
  # shellcheck disable=SC2086
  exec "${HOME}/.local/bin/pihub-pc" $PIHUB_PC_FLAGS
fi

exec "${HOME}/.local/bin/pihub-pc"
