#!/usr/bin/env bash
# Transfer exactly the committed source. No working tree, .git or local credentials.
set -euo pipefail
cd "$(dirname "$0")/../.."
target=${1:?Usage: update.sh SSH_ALIAS [DOMAIN]}
domain=${2:-}
[[ $# -le 2 && $target =~ ^[a-zA-Z0-9_][a-zA-Z0-9_.@-]*$ ]] || exit 2
[[ -z $domain || $domain =~ ^[a-z0-9][a-z0-9.-]+[.][a-z]+$ ]] || exit 2
git diff --quiet HEAD -- || { echo 'Commit tracked edits before deployment.' >&2; exit 1; }
revision=$(git rev-parse --verify HEAD)
git cat-file -e "$revision:deploy/billing/install.sh"
[[ $revision =~ ^[0-9a-f]{40}$ ]] || exit 2
# Restrict extraction to a fresh private directory. Keep runtime files
# outside it so Docker never receives server credentials in a build context.
printf 'Sending %s to %s\n' "$revision" "$target"
ssh_opts=(-o StrictHostKeyChecking=yes)
if [[ -n ${MAGPIE_SSH_CONFIG:-} ]]; then ssh_opts+=(-F "$MAGPIE_SSH_CONFIG"); fi
git archive --format=tar.gz "$revision" |
  ssh "${ssh_opts[@]}" -o ConnectTimeout=20 -o ServerAliveInterval=15 "$target" "
    set -eu
    umask 077
    src=\$(mktemp -d /tmp/magpie-source.XXXXXXXX)
    trap 'find \"\$src\" -depth -delete' EXIT
    tar -xzf - -C \"\$src\"
    cd \"\$src\"
    bash deploy/billing/install.sh '$revision' '$domain'
  "
