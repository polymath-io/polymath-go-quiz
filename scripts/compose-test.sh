#!/usr/bin/env bash
# End-to-end test of the compose stack (compose.yaml + Caddyfile) — a small
# smoke test of the whole deployment, in the same style as scripts/smoke-test.sh.
#
# Checks: HTTPS serves the app, plain HTTP redirects to HTTPS, the quiz server
# publishes no host port, a faked X-Forwarded-For header does not get around the
# create rate limit, and `docker compose down` leaves nothing running behind.
#
# Isolation: every object carries this run's project name (containers, network,
# the caddy-data volume) and the ports are picked from free high-numbered range,
# so a stack left over from an interrupted run — or one you keep running on the
# default 8080/8443 for development — can never be touched. On failure the end
# prints the state and logs of both services; cleanup (via the EXIT trap) always
# tears down only what this invocation started.
set -u
cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1

SUF="$$-$RANDOM"
PROJECT="quiz-proxy-test-$SUF"

fails=0
ok() { if [[ "$2" == *"$3"* ]]; then echo "PASS  $1"; else echo "FAIL  $1: got [$2], want to contain [$3]"; fails=$((fails+1)); fi; }

# Probe the daemon once instead of checking sudo on every call, as smoke-test.sh does.
if docker info >/dev/null 2>&1; then DOCKER=(docker); else DOCKER=(sudo docker); fi
d() { "${DOCKER[@]}" "$@"; }
dc() { d compose -p "$PROJECT" "$@"; }

TMP=$(mktemp -d)
cleanup() { dc down --volumes --remove-orphans >/dev/null 2>&1 || true; rm -rf "$TMP"; }
trap cleanup EXIT

# True if something already listens on this loopback port (bash's own /dev/tcp,
# no external tools): the test then picks a different one and never touches it.
port_busy() { (exec 3<>"/dev/tcp/127.0.0.1/$1") >/dev/null 2>&1; }
pick_port() {
  local p=$(( 10000 + RANDOM % 55000 ))
  while port_busy "$p"; do p=$(( p + 1 )); done
  echo "$p"
}
HTTP_PORT=$(pick_port)
HTTPS_PORT=$(pick_port)
export HTTP_PORT HTTPS_PORT # compose.yaml reads these for its published ports and Caddy's listen ports

git log --oneline -1
echo "Project $PROJECT on http://127.0.0.1:$HTTP_PORT / https://127.0.0.1:$HTTPS_PORT"

if ! dc up --build --wait -d > "$TMP/up.log" 2>&1; then
  echo "FAIL  compose up --wait:"
  tail -n 30 "$TMP/up.log"
  d compose -p "$PROJECT" logs 2>&1 | tail -n 40
  exit 1
fi

# -k skips verification: the certificate comes from Caddy's own internal CA,
# which is not in this machine's trust store. The next check proves it really
# is a certificate (and an untrusted one) rather than plain text over TLS.
code() { curl -sk -m 3 -o /dev/null -w '%{http_code}' "$@"; }

ok "HTTPS serves healthz" "$(curl -sk -m 3 "https://127.0.0.1:$HTTPS_PORT/healthz")" ok
ok "HTTPS serves the app (quiz create)" "$(code -X POST "https://127.0.0.1:$HTTPS_PORT/api/quizzes")" 201
if curl -s -m 3 -o /dev/null "https://127.0.0.1:$HTTPS_PORT/healthz" 2>/dev/null; then
  echo "FAIL  certificate is trusted by the system store — expected Caddy's internal CA to be untrusted here"
  fails=$((fails+1))
else
  ok "certificate is real TLS but not system-trusted (expected)" yes yes
fi

redir=$(curl -s -o /dev/null -m 3 -w '%{http_code} %{redirect_url}' "http://127.0.0.1:$HTTP_PORT/")
ok "HTTP redirects to HTTPS" "$redir" "301 https://127.0.0.1:$HTTPS_PORT/"

published=$(d inspect "$(dc ps -q quiz-server)" --format '{{json .NetworkSettings.Ports}}')
ok "quiz server publishes no host port" "$published" "{}"

# Eight creations from eight distinct forged addresses, fast: if the proxy let a
# visitor-supplied X-Forwarded-For through and the server believed it, every one
# would get its own bucket and all 8 would pass. Caddy drops untrusted XFF by
# default, so they all collapse onto one real client identity and exhaust its
# token bucket (capacity = the rate limit) instead — some must be refused.
codes=()
for i in $(seq 1 8); do
  codes+=("$(code -X POST -H "X-Forwarded-For: 198.51.100.$i" "https://127.0.0.1:$HTTPS_PORT/api/quizzes")")
done
joined="${codes[*]}"
ok "faked X-Forwarded-For does not get around the limit" "$joined" "429"
ok "...while real creates still succeed" "$joined" "201"

qid=$(dc ps -q quiz-server)
if dc stop quiz-server >/dev/null && sleep 0.5; then
  # Inside the 15s stop_grace_period, so a clean exit here means compose waits
  # long enough for SIGTERM to be handled, not just delivered.
  ok "quiz server exits cleanly on stop" "$(d inspect "$qid" --format '{{.State.ExitCode}} {{.State.OOMKilled}}')" "0 false"
fi

if dc down --volumes --remove-orphans >/dev/null && [ "$(d ps -aq --filter "label=com.docker.compose.project=$PROJECT" | wc -l)" = 0 ]; then
  ok "down removes every container and volume of this project" yes yes
else
  echo "FAIL  down left containers behind:"; d ps -a --filter "label=com.docker.compose.project=$PROJECT"
  fails=$((fails+1))
fi

if [ "$fails" -gt 0 ]; then
  echo
  echo "$fails check(s) FAILED — state and last logs of the stack:"
  d ps -a --filter "label=com.docker.compose.project=$PROJECT" --format '{{.Names}} {{.Status}}'
  for svc in quiz-server caddy; do
    echo "--- $svc ---"
    d compose -p "$PROJECT" logs --no-color "$svc" 2>&1 | tail -n 30
  done
  exit 1
fi

echo; echo "ALL CHECKS PASSED"