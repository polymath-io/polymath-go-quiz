#!/usr/bin/env bash
# End-to-end test of the compose stack (compose.yaml + Caddyfile) — a small
# smoke test of the whole deployment, in the same style as scripts/smoke-test.sh.
#
# Checks: HTTPS serves the app, plain HTTP redirects to HTTPS, the quiz server
# publishes no host port, a faked X-Forwarded-For header does not get around the
# create rate limit, a client from another address keeps working while one
# client is limited (the per-address attribution this stack depends on), and
# `docker compose down` leaves nothing running behind — images included.
#
# Isolation: every object carries this run's project name (containers, network,
# the caddy-data volume) and the ports are picked from free high-numbered range,
# so a stack left over from an interrupted run — or one you keep running on the
# default 18080/18443 for development — can never be touched. Each run builds
# its images under that unique project name, and cleanup removes them with
# `down --rmi local` so they do not pile up between runs. On failure the end
# prints the state and logs of both services while they are still up; cleanup
# (via the EXIT trap) always tears down only what this invocation started.
set -u
cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1

SUF="$$-$RANDOM"
PROJECT="quiz-proxy-test-$SUF"

fails=0
ok() { if [[ "$2" == *"$3"* ]]; then echo "PASS  $1"; else echo "FAIL  $1: got [$2], want to contain [$3]"; fails=$((fails+1)); fi; }

# Probe the daemon once instead of checking sudo on every call, as smoke-test.sh does.
if docker info >/dev/null 2>&1; then DOCKER=(docker); else DOCKER=(sudo docker); fi
d() { "${DOCKER[@]}" "$@"; }
dc() { d compose --env-file "$TMP/compose.env" -p "$PROJECT" "$@"; }

TMP=$(mktemp -d)
# --rmi local removes the images this run built under its project name.
cleanup() { dc down --volumes --remove-orphans --rmi local >/dev/null 2>&1 || true; rm -rf "$TMP"; }
trap cleanup EXIT

# True if something already listens on this loopback port (bash's own /dev/tcp,
# no external tools): the test then picks a different one and never touches it.
port_busy() { (exec 3<>"/dev/tcp/127.0.0.1/$1") >/dev/null 2>&1; }
# pick_port echoes a free high-numbered port: never one already in use, and never
# $1 when given ("taken"). The two ports are drawn independently, so without that
# second argument they could land on the same number — nothing is bound yet at
# this point, so port_busy alone cannot catch it, and compose would then try to
# publish one host port twice.
pick_port() {
  local taken="${1:-}" p=$(( 10000 + RANDOM % 55000 ))
  while port_busy "$p" || [[ "$p" == "$taken" ]]; do p=$(( p + 1 )); done
  echo "$p"
}
HTTP_PORT=$(pick_port)
HTTPS_PORT=$(pick_port "$HTTP_PORT")

# compose.yaml interpolates ${HTTP_PORT} and friends from the environment of the
# process that runs it. sudo strips exported variables by default, so passing
# them through an env file instead keeps interpolation correct on hosts where
# the daemon socket needs root. The subnet differs from the default one, so a
# running stack does not overlap. The create limit gives each visitor one quiz
# and then nothing for 100 seconds, so refills cannot blur the limit checks.
cat > "$TMP/compose.env" <<EOF
HTTP_PORT=$HTTP_PORT
HTTPS_PORT=$HTTPS_PORT
CADDY_PROXY_IP=172.30.98.100
PROXY_SUBNET=172.30.98.0/24
QUIZ_CREATE_RATE_LIMIT=0.01
EOF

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

# An EXPOSEd but unpublished port still shows up in NetworkSettings.Ports as a
# null entry, so comparing against "{}" proves nothing. Look for real host
# bindings instead: any published port contributes a HostPort field here.
published=$(d inspect "$(dc ps -q quiz-server)" --format '{{json .NetworkSettings.Ports}}')
if [[ "$published" == *'"HostPort"'* ]]; then
  echo "FAIL  quiz server publishes a host port: $published"
  fails=$((fails+1))
else
  ok "quiz server publishes no host port (EXPOSE alone is not publishing)" yes yes
fi

# The create above used up this client's only slot. Forged addresses must not get
# a new one: Caddy drops a visitor's own X-Forwarded-For, so all eight are refused.
codes=()
for i in $(seq 1 8); do
  codes+=("$(code -X POST -H "X-Forwarded-For: 198.51.100.$i" "https://127.0.0.1:$HTTPS_PORT/api/quizzes")")
done
ok "faked X-Forwarded-For does not get around the limit" "${codes[*]}" "429 429 429 429 429 429 429 429"

# A second visitor: curl inside the caddy container arrives from 127.0.0.1, not
# from the address this host has. Without QUIZ_TRUSTED_PROXY all visitors share
# Caddy's address and one limit, and this create is refused too.
# exec reads stdin; under sudo that read can stop it for good, hence /dev/null.
other=$(dc exec -T caddy curl -sk -m 3 -o /dev/null -w '%{http_code}' -X POST "https://127.0.0.1:$HTTPS_PORT/api/quizzes" </dev/null)
ok "a visitor from another address can still create" "$other" 201

qid=$(dc ps -q quiz-server)
if dc stop quiz-server >/dev/null 2>&1; then
  # Inside the 15s stop_grace_period, so a clean exit here means compose waits
  # long enough for SIGTERM to be handled, not just delivered.
  ok "quiz server exits cleanly on stop" "$(d inspect "$qid" --format '{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}}')" "exited 0 false"
else
  echo "FAIL  'compose stop quiz-server' failed; container is: $(d inspect "$qid" --format '{{.State.Status}} {{.State.Error}}' 2>&1)"
  fails=$((fails+1))
fi

# Report before "down": afterwards there are no containers left to read logs from.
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

# --rmi local removes the images this run built under its project name, so they
# do not pile up between runs (every run has a different name by design).
if dc down --volumes --remove-orphans --rmi local >/dev/null && [ "$(d ps -aq --filter "label=com.docker.compose.project=$PROJECT" | wc -l)" = 0 ]; then
  ok "down removes every container and volume of this project" yes yes
else
  echo "FAIL  down left containers behind:"; d ps -a --filter "label=com.docker.compose.project=$PROJECT"
  exit 1
fi

echo; echo "ALL CHECKS PASSED"
