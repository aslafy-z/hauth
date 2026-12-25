#!/usr/bin/env bash
# Builds the image that runs hauth and its agents in one container, and checks
# what it promises, with a stand-in for Claude. Needs Docker and Go.
set -euo pipefail
cd "$(dirname "$0")/../.."

name="hauth-server-test-$$"
work="$(mktemp -d)"
cleanup() {
  docker rm -f "$name" "$name-bare" "$name-nas" >/dev/null 2>&1 || true
  docker volume rm "$name" "$name-nas" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  docker logs "$name" >&2 || true
  exit 1
}

# until_ok tries a command for 20 seconds.
until_ok() {
  for _ in $(seq 1 40); do
    if "$@" >/dev/null 2>&1; then return 0; fi
    sleep 0.5
  done
  return 1
}

CGO_ENABLED=0 go build -trimpath -o "$work/hauth" ./cmd/hauth
go run ./cmd/hauth remote containerfile >"$work/Containerfile"
docker build -q -t hauth-sandbox:test -f "$work/Containerfile" "$work" >/dev/null
docker build -q -t hauth-server:test --build-arg BASE=hauth-sandbox:test -f deploy/docker/Dockerfile.server "$work" >/dev/null

start() {
  docker run -d --name "$name" -p 127.0.0.1::43117 -e HAUTH_INSTALL= -e HAUTH_PACKAGES=tree -v "$name:/home/agent" "${1:-hauth-server:test}" >/dev/null
  url="http://$(docker port "$name" 43117/tcp)"
  until_ok curl -fsS "$url/healthz" || fail "the page does not answer"
}
status() { curl -s -o /dev/null -w '%{http_code}' "$@"; }
running() { docker exec "$name" hauth remote list | grep -q ' running '; }

healthy() { [ "$(docker inspect -f '{{.State.Health.Status}}' "$name")" = healthy ]; }

docker inspect -f '{{.Config.Env}}' hauth-server:test | grep -q 'HAUTH_INSTALL=claude' || fail "the image does not install Claude Code"
start
[ "$(status "$url/")" = 401 ] || fail "the page opens without its key"
[ "$(status -H 'Host: localhost' "$url/api/remotes")" = 401 ] || fail "a loopback Host stands for the key"

link="$(docker exec "$name" hauth link)"
curl -fsS -o /dev/null -c "$work/cookies" -H 'Content-Type: application/json' -d "{\"key\":\"${link#*#}\"}" "$url/api/open" || fail "the key does not open the page"
curl -fsS -b "$work/cookies" "$url/api/remotes" | grep -qE '"(one_place|fence)":true' || fail "agents are not offered"

cat >"$work/claude" <<'S'
#!/bin/sh
case "$1 $2" in
"auth status") echo '{"loggedIn":true,"email":"demo@example.com"}'; exit 0 ;;
"--version ") echo "99.0.0 (Claude Code)"; exit 0 ;;
esac
echo 'https://claude.ai/code?environment=env_test'
exec sleep 100000
S
claude() { docker exec -i "$name" sh -c 'mkdir -p ~/.local/bin ~/projects/shop && cat >~/.local/bin/claude && chmod +x ~/.local/bin/claude' <"$work/claude"; }
claude
docker exec "$name" claude --version | grep -q 'Claude Code' || fail "docker exec does not find the CLIs"
docker exec "$name" mkdir projects/été
grep -q été <<<"$(docker exec -t "$name" ls projects)" || fail "a terminal garbles accents"
docker exec "$name" rmdir projects/été
docker exec "$name" hauth remote add claude projects/shop --yes >/dev/null || fail "no agent starts"
until_ok running || fail "the agent does not run"
until_ok healthy || until_ok healthy || fail "the image's health check does not pass"
until_ok docker exec "$name" tree --version || until_ok docker exec "$name" tree --version || fail "a package that was asked for is not there"

# doctor fails here for other reasons, such as a missing sign-in.
if grep -q 'the kernel can keep agents to their project' <<<"$(docker exec "$name" hauth doctor 2>&1)"; then
  docker exec "$name" sh -c 'mkdir -p projects/blog .local/share/hauth/sandbox/.local/bin && cp .local/bin/claude .local/share/hauth/sandbox/.local/bin/'
  docker exec "$name" sed -i '/^exec sleep/i env -i setsid sleep 99999 &' .local/share/hauth/sandbox/.local/bin/claude
  hidden() { docker exec "$name" pgrep -fx 'sleep 99999'; }
  docker exec "$name" hauth remote add claude projects/blog --in fence --yes >/dev/null || fail "no agent starts in a fence"
  id="$(docker exec "$name" hauth remote list | grep -o '^claude-blog-[0-9a-f]*')"
  serves() { docker exec "$name" hauth remote logs "$id" | grep -q environment=env_test; }
  until_ok serves || fail "the agent in a fence does not serve"
  inside() { docker exec "$name" hauth remote fenced "$id" -- sh -c "$1"; }
  inside 'touch here && ls ~/.local/bin/claude' >/dev/null || fail "an agent in a fence cannot work"
  for try in 'ls projects/shop' 'ls .config/systemd/user' 'cat .local/share/hauth/page.key' 'cat .local/share/hauth/agents.sock.key'; do
    if inside "${try/ / /home/agent/}" >/dev/null 2>&1; then fail "allowed in a fence: $try"; fi
    docker exec "$name" sh -c "$try" >/dev/null || fail "nothing to refuse in a fence: $try"
  done
  if inside ': >>/etc/passwd' >/dev/null 2>&1; then fail "an agent in a fence can name users"; fi
  hidden >/dev/null || fail "the agent has started nothing"
  docker exec "$name" hauth remote remove "$id" >/dev/null || fail "an agent in a fence stays"
  if hidden; then fail "what an agent in a fence started stays"; fi
  echo "tested: an agent in a fence"
else
  echo "not tested: agents in a fence, which take Linux 6.12"
fi

loses() { grep -q 'lost with this container' <<<"$(docker exec "$1" hauth doctor 2>&1)"; }
if loses "$name"; then fail "doctor does not see the volume"; fi
docker run -d --name "$name-bare" -e HAUTH_INSTALL= hauth-server:test >/dev/null
until_ok loses "$name-bare" || fail "doctor says nothing of a missing volume"
docker rm -f "$name-bare" >/dev/null

# A NAS: the folder belongs to a user that the image does not know.
docker run --rm --user root -v "$name-nas:/home/agent" hauth-server:test sh -c 'chown -R 1026:100 /home/agent && chmod 755 /home/agent'
nas() { docker exec -i "$name-nas" "$@"; }
start_nas() {
  docker rm -f "$name-nas" >/dev/null 2>&1 || true
  docker run -d --name "$name-nas" -e HAUTH_INSTALL= -v "$name-nas:/home/agent" "$@" hauth-server:test >/dev/null
}
start_nas
told() { grep -q -- '--user 1026:100' <<<"$(docker logs "$name-nas" 2>&1)"; }
until_ok told || fail "hauth does not say how to use the folder of another user"
start_nas --user 1026:100 --cap-drop ALL --security-opt no-new-privileges
until_ok nas hauth link || fail "hauth does not start as another user"
nas sh -c 'mkdir -p ~/.local/bin ~/projects/shop && cat >~/.local/bin/claude && chmod +x ~/.local/bin/claude' <"$work/claude"
nas hauth remote add claude projects/shop --yes >/dev/null || fail "no agent starts as another user"
nas_runs() { nas hauth remote list | grep -q ' running '; }
until_ok nas_runs || fail "the agent of another user does not run"
[ "$(nas sh -c 'id -un; stat -c %u:%g ~/.local/share/hauth' | tr '\n' ' ')" = "agent 1026:100 " ] || fail "another user has no name, or not its own files"
docker rm -f "$name-nas" >/dev/null

docker restart "$name" >/dev/null
until_ok running || fail "the agent does not come back after a restart"

docker stop --time 30 "$name" >/dev/null
[ "$(docker inspect -f '{{.State.ExitCode}}' "$name")" = 0 ] || fail "hauth does not stop cleanly"

docker rm "$name" >/dev/null
start
until_ok running || fail "the agent does not come back in a new container with the same volume"
[ "$(docker exec "$name" hauth link)" = "$link" ] || fail "the access key changed"

# An update: the published image, then this one with the same volume.
published=ghcr.io/aslafy-z/hauth-server
docker rm -f "$name" >/dev/null && docker volume rm "$name" >/dev/null
docker pull -q "$published" >/dev/null || fail "no published image to update from"
start "$published"
claude
docker exec "$name" hauth remote add claude projects/shop --name "My shop" --access full --yes >/dev/null || fail "no agent starts in the published image"
link="$(docker exec "$name" hauth link)"
agent() { docker exec "$name" sh -c 'cat ~/.config/systemd/user/hauth-remote-claude-shop-*.service' | sed -n '/^\[X-Hauth\]/,$p'; }
before="$(agent)"
grep -q 'My shop' <<<"$before" || fail "the settings of the agent are not where this test reads them"
docker rm -f "$name" >/dev/null
start
until_ok running || fail "the agent does not come back after an update"
[ "$(agent)" = "$before" ] || fail "an update changed the agent's settings"
[ "$(docker exec "$name" hauth link)" = "$link" ] || fail "an update changed the access key"

echo "ok"
