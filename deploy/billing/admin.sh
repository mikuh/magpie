#!/usr/bin/env bash
# The ephemeral link is a credential. Only display it in a private terminal.
set -euo pipefail
target=${1:?Usage: admin.sh SSH_ALIAS}
[[ $target =~ ^[a-zA-Z0-9_][a-zA-Z0-9_.@-]*$ ]] || exit 2
[[ -t 1 ]] || { echo 'Open this in a private terminal.' >&2; exit 1; }
# A shared SSH master can keep a forward open after the terminal exits.
opts=(-S none -o ControlMaster=no -o ControlPersist=no)
opts+=(-o StrictHostKeyChecking=yes -o ExitOnForwardFailure=yes -o ServerAliveInterval=30)
if [[ -n ${MAGPIE_SSH_CONFIG:-} ]]; then opts+=(-F "$MAGPIE_SSH_CONFIG"); fi
exec ssh "${opts[@]}" -T -L 127.0.0.1:3430:127.0.0.1:3430 "$target" '
  set -eu
  cd -P /opt/magpie-billing/current
  echo "Private administrator link. Ctrl-C closes the tunnel."
  docker compose --env-file compose.env exec -T app sed -n "/magpie web on/{p;q;}" /tmp/web-startup </dev/null
  cat >/dev/null
'
