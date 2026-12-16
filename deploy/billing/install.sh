#!/usr/bin/env bash
# Run from the top of the extracted git archive, in a private directory.
set -Eeuo pipefail
umask 077
root=/opt/magpie-billing
revision=${1:?missing commit}
domain=${2:-}
[[ $revision =~ ^[0-9a-f]{40}$ ]] || exit 2
[[ $EUID = 0 ]] || { echo 'Use a root SSH alias for this installation.' >&2; exit 1; }
for tool in docker openssl curl flock ss; do command -v "$tool" >/dev/null || { echo "Missing $tool" >&2; exit 1; }; done
docker compose version
docker info >/dev/null
# No environment variables supplied by a login shell should override the
# selected release. Compose reads exactly the per-release env file.
unset RELEASE DOMAIN COMPOSE_FILE COMPOSE_PROFILES COMPOSE_PROJECT_NAME
exec 9>/run/lock/magpie-billing.lock
flock -n 9 || { echo 'Another deployment is active.' >&2; exit 1; }

if [[ -s $root/domain ]]; then
  installed=$(cat "$root/domain")
  [[ -z $domain || $domain = "$installed" ]] || { echo 'Existing installation uses a different domain.' >&2; exit 1; }
  domain=$installed
fi
[[ $domain =~ ^[a-z0-9][a-z0-9.-]+[.][a-z]+$ ]] || { echo 'Supply a DNS name on first installation.' >&2; exit 2; }
if [[ ! -e $root/domain ]]; then
  [[ ! -e $root && ! -L $root ]] || { echo "Inspect existing $root before installing." >&2; exit 1; }
  if [[ -n $(ss -Hln 'sport = :80 or sport = :443 or sport = :3430') ]] ||
     [[ -n $(docker ps -aq --filter label=com.docker.compose.project=magpie-billing) ]] ||
     [[ -n $(docker volume ls -q --filter name=^magpie-billing_) ]]; then
    echo 'Port 80, 443, 3430 or project name is in use. Existing services were left alone.' >&2
    exit 1
  fi
  install -d -m 700 "$root" "$root/secrets" "$root/releases" "$root/backups"
  install -d -m 700 -o 65532 -g 65532 "$root/config"
  openssl rand -hex 32 > "$root/secrets/postgres-password"
  openssl rand -hex 32 > "$root/secrets/ledger-password"
  printf 'postgresql://magpie:%s@db:5432/magpie?sslmode=disable\n' "$(cat "$root/secrets/ledger-password")" > "$root/secrets/ledger-url"
  # The host directory is root-only. Compose mounts individual files
  # into the intended container, where postgres and app run as different UIDs.
  chmod 0444 "$root/secrets/"*
  printf '%s\n' "$domain" > "$root/domain"
fi
for file in postgres-password ledger-password ledger-url; do
  [[ -s $root/secrets/$file ]] || { echo 'A secret is missing. Restore from backup.' >&2; exit 1; }
done

previous=$(readlink -f "$root/current" 2>/dev/null || true)
[[ -d $previous ]] || previous=
# Stable across updates, including the first upgrade from a private-only web UI.
admin_secret=$root/secrets/admin-password
if [[ ! -e $admin_secret ]]; then
  if [[ -n $previous ]] && grep -q 'MAGPIE_ADMIN_PASSWORD_FILE:' "$previous/compose.yaml"; then
    echo 'The administrator password is missing. Restore it before updating.' >&2
    exit 1
  fi
  openssl rand -hex 16 > "$admin_secret.new"
  chown 65532:65532 "$admin_secret.new"
  chmod 0400 "$admin_secret.new"
  mv "$admin_secret.new" "$admin_secret"
fi
grep -qxE '[0-9a-f]{32}' "$admin_secret" || { echo 'Invalid administrator password file.' >&2; exit 1; }
# A separate application secret derives recoverable organization keys.
# Losing it must never silently replace it during an ordinary update.
billing_key=$root/secrets/billing-key
if [[ ! -e $billing_key ]]; then
  if [[ -n $previous ]] && grep -q 'MAGPIE_BILLING_KEY_FILE:' "$previous/compose.yaml"; then
    echo 'The billing key file is missing. Restore it before updating.' >&2
    exit 1
  fi
  openssl rand -hex 32 > "$billing_key.new"
  chown 65532:65532 "$billing_key.new"
  chmod 0400 "$billing_key.new"
  mv "$billing_key.new" "$billing_key"
fi
[[ $(stat -c %s "$billing_key") =~ ^6[45]$ ]] && grep -qxE '[0-9a-f]{64}' "$billing_key" || {
  echo 'Invalid billing key file.' >&2
  exit 1
}
release=$root/releases/$revision
if [[ -n $previous ]]; then
  docker volume inspect magpie-billing_database >/dev/null
  test -d "$root/config/magpie"
fi
if [[ ! -e $release ]]; then
  install -d -m 700 "$release"
  install -m 0644 deploy/billing/{compose.yaml,Caddyfile,init.sql} "$release/"
  printf 'DOMAIN=%s\nRELEASE=%s\n' "$domain" "$revision" > "$release/compose.env"
fi
compose() {
  docker compose --project-name magpie-billing --env-file "$1/compose.env" -f "$1/compose.yaml" "${@:2}"
}
compose "$release" config -q
if ! docker image inspect "magpie-billing:$revision" >/dev/null 2>&1; then
  docker build -f deploy/billing/Dockerfile --build-arg "RELEASE=$revision" -t "magpie-billing:$revision" .
fi
# Finish builds, downloads, validation and backups before replacing the app.
compose "$release" pull --policy missing db edge
compose "$release" run --rm --no-deps -T --entrypoint caddy edge validate --config /etc/caddy/Caddyfile
compose "$release" up -d --wait --wait-timeout 120 --no-recreate db
compose "$release" exec -T db psql -U postgres -d magpie -Atc "SELECT rolcanlogin AND NOT rolsuper FROM pg_roles WHERE rolname='magpie'" </dev/null | grep -x t >/dev/null
if [[ -n $previous && $previous != "$release" ]]; then
  backup=$root/backups/$(date -u +%Y%m%dT%H%M%SZ)
  install -d -m 700 "$backup"
  compose "$release" exec -T db pg_dump -U postgres -Fc magpie > "$backup/ledger.dump"
  compose "$release" exec -T db pg_restore -l < "$backup/ledger.dump" >/dev/null
  tar -czf "$backup/config.tgz" -C "$root" config
fi

activate() {
  compose "$1" up -d --no-deps --wait --wait-timeout 150 app || return 1
  # Check a real billing read before switching HTTPS. Never place the web
  # token in argv, the build context or the deployment log.
  local key
  key=$(compose "$1" exec -T app sed -n '/magpie web on/{s/.*?k=\([0-9a-f]\{32\}\).*/\1/p;q;}' /tmp/web-startup </dev/null) || return 1
  [[ $key =~ ^[0-9a-f]{32}$ ]] || return 1
  printf 'cookie = "magpie_web_3430=%s"\n' "$key" |
    curl --noproxy '*' -fsS --max-time 20 --config - http://127.0.0.1:3430/api/billing |
    grep '"backend":"postgres"' >/dev/null || return 1
  unset key
  compose "$1" up -d --no-deps --wait --wait-timeout 60 edge
}
probe() {
  curl --noproxy '*' -sS -o /dev/null --connect-timeout 4 --max-time 8 --resolve "$domain:443:127.0.0.1" -w '%{http_code}' "https://$domain$1"
}
verify() {
  local attempt
  for attempt in {1..36}; do
    if [[ $(probe /organization/ 2>/dev/null) == 200 ]]; then break; fi
    if ((attempt % 6 == 0)); then echo 'Waiting for a trusted HTTPS certificate and the portal.'; fi
    sleep 5
  done
  [[ $(probe /organization/) == 200 ]] || return 1
  [[ $(probe /organization/api/overview) == 401 ]] || return 1
  [[ $(probe /v1/models) == 401 ]] || return 1
  [[ $(probe /api/billing) == 404 ]] || return 1
  [[ $(probe /v1/magpie/admin/) == 404 ]] || return 1
  if grep -q 'MAGPIE_ADMIN_PASSWORD_FILE:' "$1/compose.yaml"; then
    [[ $(probe /admin/) == 200 ]] || return 1
    [[ $(probe /admin/api/billing) == 404 ]] || return 1
    [[ $(probe /admin/api/state) == 404 ]] || return 1
  fi
}
rollback() {
  local status=$?
  trap - EXIT
  trap '' HUP INT TERM
  if (( status == 0 )); then return; fi
  echo 'Deployment interrupted or verification failed. Closing public ingress.' >&2
  compose "$release" stop edge
  if [[ -n $previous && $previous != "$release" ]]; then
    echo 'Restoring the previous application and edge, keeping all ledger writes.' >&2
    if activate "$previous" && verify "$previous"; then
      echo 'The previous version passed verification.' >&2
    else
      compose "$previous" stop edge
      echo 'Recovery failed. Inspect the containers before reopening the public endpoint.' >&2
    fi
  fi
  exit "$status"
}

# Both releases use the same internal DNS name. Keep the old edge
# from serving a candidate until its authenticated billing probe passes.
trap rollback EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
if [[ $previous != "$release" ]]; then
  compose "$release" stop edge
fi
activate "$release"
verify "$release"
ln -sfn "$release" "$root/.next"
mv -Tf "$root/.next" "$root/current"
trap - EXIT HUP INT TERM
printf 'Verified %s at https://%s/organization/\n' "$revision" "$domain"
