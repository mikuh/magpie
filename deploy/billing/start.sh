#!/bin/sh
set -eu
umask 077
mkdir -p "$HOME" "$XDG_CACHE_HOME" "$XDG_DATA_HOME" "$XDG_STATE_HOME"
test -s "$MAGPIE_BILLING_DATABASE_URL_FILE"
# Fail the candidate before switching traffic if Compose did not mount
# the private derivation key for the unprivileged application user.
test -r "$MAGPIE_BILLING_KEY_FILE" && test -s "$MAGPIE_BILLING_KEY_FILE" || exit 1
# A public upstream update would replace the billing fork.
/magpie update auto off >/dev/null
# The web CLI prints a sign-in URL on stdout. Keep it out of container
# logs. This file is in private tmpfs and is replaced on every restart.
exec /magpie web --gateway --addr 0.0.0.0:3430 --no-open > /tmp/web-startup
