#!/usr/bin/env bash
# Runs the start and stop scripts of the Coder templates in a container, with
# releases of hauth served from a folder. Needs Docker, Go and the image that
# test-server.sh builds.
set -euo pipefail
cd "$(dirname "$0")/../.."

name="hauth-coder-test-$$"
work="$PWD/dist/test-coder"
mkdir -p "$work"
trap 'docker rm -f "$name" >/dev/null 2>&1 || true' EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# script prints a script of a template as Coder runs it.
script() {
  awk -v name="$2" '
    $0 == "resource \"coder_script\" \"" name "\" {" { inside = 1 }
    inside && $1 == "EOT" { exit }
    body { sub(/^    /, ""); gsub(/\$\$\{/, "${"); print }
    inside && /<<-EOT$/ { body = 1 }
  ' "deploy/coder-template-$1/main.tf"
}
script hauth hauth >"$work/start.sh"
script hauth hauth_stop >"$work/stop.sh"
script hapi-hauth hauth_stop >"$work/stop-hapi.sh"
for file in start stop stop-hapi; do
  [ -s "$work/$file.sh" ] || fail "no script for $file in the template"
done

release() {
  mkdir -p "$work/$1"
  CGO_ENABLED=0 go build -trimpath -ldflags "-X github.com/aslafy-z/hauth/internal/version.Version=$1" -o "$work/$1/hauth" ./cmd/hauth
  tar -czf "$work/$1/hauth_$1_linux_$(go env GOARCH).tar.gz" -C "$work/$1" hauth
  (cd "$work/$1" && sha256sum -- *.tar.gz >checksums.txt)
}
release 1.0.0
release 1.1.0

# Stands for the network: only what the install script asks for.
cat >"$work/curl" <<'EOF'
#!/bin/bash
out=/dev/stdout
for a; do
  [ "${prev:-}" = -o ] && out=$a
  prev=$a url=$a
  [[ $a == https://* ]] && break
done
case "$url" in
  http://127.0.0.1*) exec /usr/bin/curl "$@" ;;
  */install.sh) exec cat /t/install.sh >"$out" ;;
esac
[ -e /tmp/offline ] && exit 6
v=$(cat /tmp/latest)
[[ $url == */download/v* ]] && v=${url#*/download/v} v=${v%%/*}
echo "${url##*/}" >>/tmp/fetched
exec cat "/t/$v/${url##*/}" >"$out"
EOF
# Stands for HAPI, with a second hauth as its hub.
cat >"$work/hapi" <<'EOF'
#!/bin/bash
case "$1" in
  hub) HOME=/tmp/hub exec /t/1.1.0/hauth agent --listen 127.0.0.1:3006 ;;
  runner) exec sleep 600 ;;
esac
EOF
cp install.sh deploy/docker/hapi/start-hapi.sh "$work/"
chmod -R a+rX "$work"
chmod a+x "$work/curl" "$work/hapi"

docker run -d --name "$name" --init --network none --entrypoint sleep -v "$work:/t:ro" -e HAUTH_INSTALL= hauth-sandbox:test 600 >/dev/null
box() { docker exec -e PATH="/tmp/bin:/usr/bin:/bin" "$@"; }
box "$name" sh -c 'mkdir -p /tmp/bin && ln -s /t/curl /t/hapi /tmp/bin && echo 1.0.0 >/tmp/latest'
start() { said="$(box "$@" "$name" bash /t/start.sh 2>&1)" || fail "the start script: $said"; }
says() { [[ $said == *"$1"* ]]; }
version() { box "$name" sh -c '"$HOME/.local/bin/hauth" version' | cut -d' ' -f2; }
stopped() { ! box "$name" curl -fsS http://127.0.0.1:43117/healthz >/dev/null 2>&1; }

start
says "hauth is ready" || fail "not ready: $said"
[ "$(version)" = 1.0.0 ] || fail "installed $(version)"
start
says "already running" || fail "started twice: $said"

box "$name" bash /t/stop.sh
stopped || fail "still there after the stop script"
box "$name" sh -c 'tail -n 1 "$HOME/.hauth-agent.log"' | grep -q "stopping" || fail "not a clean stop"
box "$name" bash /t/stop.sh || fail "stopping what is stopped"

box "$name" sh -c 'echo 1.1.0 >/tmp/latest; : >/tmp/fetched'
start
[ "$(version)" = 1.1.0 ] || fail "not updated: $(version)"
box "$name" bash /t/stop.sh

box "$name" sh -c ': >/tmp/fetched'
start
[ "$(box "$name" cat /tmp/fetched)" = checksums.txt ] || fail "downloaded again what is there"
box "$name" bash /t/stop.sh

start -e HAUTH_VERSION=1.0.0
[ "$(version)" = 1.0.0 ] || fail "not the version asked for: $(version)"
box "$name" bash /t/stop.sh

box "$name" touch /tmp/offline
start
says "could not be installed or updated" || fail "no word about the failed update: $said"
if stopped; then fail "does not start without network"; fi
box "$name" bash /t/stop.sh

said="$(box -e AGENT_HARNESS=all -e HAUTH_BIN=/t/1.1.0/hauth "$name" bash /t/start-hapi.sh 2>&1)" || fail "the start of HAPI: $said"
says "HAPI hub is ready" || fail "no HAPI: $said"
if stopped; then fail "no hauth beside HAPI: $said"; fi
box "$name" bash /t/stop-hapi.sh
stopped || fail "still there after the stop script of HAPI"
echo "PASS"
