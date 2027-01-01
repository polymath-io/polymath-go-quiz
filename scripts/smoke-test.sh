#!/usr/bin/env bash
# Smoke-tests the quiz container end-to-end — the same checks the CI image job
# runs, so a person and CI verify the same thing. With no argument it builds
# polymath-go-quiz:smoke from this repo's Dockerfile; pass an image name (e.g.
# the tag CI just built and scanned) to test exactly that existing image — in
# that case nothing is built, so CI tests precisely what the scanner saw.
#
# Checks: the image config (non-root uid 65532, exec-form ENTRYPOINT), then a
# running server: /healthz, the web page, creating a quiz, embedded questions in
# the startup log, a clean exit code from `docker stop`, a mounted questions
# file with QUIZ_QUESTIONS and JSON logs, the /readyz drain window while a
# shutdown delay is configured, and a flag beating its environment variable.
# Each stage runs its own uniquely named container (PID plus a random suffix) and
# only containers this invocation actually started are tracked for cleanup — a
# name collision with a leftover from an interrupted run can never delete it.
# When a check fails, the end-of-run report prints the state and logs of the
# container that failed, not whichever one happened to start last. Every stage publishes the same
# host port, so each stage stops its own container before the next starts —
# otherwise docker refuses the bind.
#
# Port 18083 by default; set SMOKE_PORT if that one is taken. Plain "docker"
# works on GitHub-hosted runners (the runner user is in the docker group); where
# the daemon socket needs root, e.g. this PC, sudo is used automatically.
set -u
cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1

IMG="${1:-polymath-go-quiz:smoke}"
# PID plus randomness: two invocations sharing a container name is practically impossible.
SUF="$$-$RANDOM"
A="quiz-smoke-a-$SUF" B="quiz-smoke-b-$SUF" C="quiz-smoke-c-$SUF"
CREATED="" # names docker run succeeded for; cleanup removes only these
PORT="${SMOKE_PORT:-18083}"
URL="http://127.0.0.1:$PORT"
fails=0
bad="" # containers whose stage failed; their logs are dumped at the end

# Probe the daemon once instead of checking sudo on every call.
if docker info >/dev/null 2>&1; then DOCKER=(docker); else DOCKER=(sudo docker); fi
d() { "${DOCKER[@]}" "$@"; }

TMP=$(mktemp -d)
chmod 755 "$TMP"
cleanup() { for n in $CREATED; do d rm -f "$n" >/dev/null 2>&1; done; rm -rf "$TMP"; }
trap cleanup EXIT

ok() { if [[ "$2" == *"$3"* ]]; then echo "PASS  $1"; else echo "FAIL  $1: got [$2], want [$3]"; fails=$((fails+1)); fi; }
start() { # start <name> [docker options...] -- [server flags...]; returns nonzero if the container never ran or never came up, so callers skip that stage's checks
  local n="$1"; shift
  local o=(); while [ "$1" != "--" ]; do o+=("$1"); shift; done; shift
  local err=""
  if ! err=$(d run -d --name "$n" --read-only --cap-drop ALL -p "127.0.0.1:$PORT:8083" "${o[@]}" "$IMG" "$@" 2>&1); then
    echo "FAIL  container failed to start: ${err//$'\n'/ }"
    fails=$((fails+1)); return 1 # run failed: $n may belong to a pre-existing container — never delete it
  fi
  CREATED="${CREATED:+$CREATED }$n" # from here on this container is ours, whatever happens next
  for _ in $(seq 50); do curl -sf -m 1 "$URL/healthz" >/dev/null && return 0; sleep 0.1; done
  echo "FAIL  server did not start"; d logs "$n" 2>&1; fails=$((fails+1))
  d stop -t 2 "$n" >/dev/null 2>&1 # free the port for the next stage
  return 1
}
code() { curl -s -m 2 -o /dev/null -w '%{http_code}' "$@"; }
# True only once a stopped container is really gone from the running set — a
# failed `docker stop` can still leave a container reporting exit code 0.
is_stopped() { [ "$(d inspect "$1" --format '{{.State.Running}}' 2>/dev/null)" = false ]; }

git log --oneline -1
if [ $# -ge 1 ]; then
  echo "Testing existing image $IMG (no build)"
else
  if ! d build -t "$IMG" .; then echo "FAIL  build"; exit 1; fi
  echo "PASS  build"
fi
ok "non-root user and entrypoint" "$(d image inspect "$IMG" --format '{{.Config.User}} {{json .Config.Entrypoint}}')" '65532:65532 ["/quiz-server"]'

f=$fails
if start "$A" --; then
  ok "healthz" "$(curl -s -m 2 "$URL/healthz")" ok
  ok "web page" "$(code "$URL/")" 200
  ok "create a quiz" "$(code -X POST "$URL/api/quizzes")" 201
  ok "embedded questions" "$(d logs "$A" 2>&1)" source=embedded
  if d stop -t 15 "$A" >/dev/null && is_stopped "$A"; then
    ok "clean exit on docker stop" "code $(d inspect "$A" --format '{{.State.ExitCode}}')." "code 0."
  else
    echo "FAIL  clean exit on docker stop: container did not stop cleanly"; fails=$((fails+1))
  fi
fi
[ "$fails" -gt "$f" ] && bad="${bad:+$bad }$A"

printf 'questions:\n  - prompt: "my own?"\n    answer: "4"\n    options: ["3", "4"]\n' > "$TMP/q.yaml"; chmod 644 "$TMP/q.yaml"
f=$fails
if start "$B" -v "$TMP/q.yaml:/questions.yaml:ro" -e QUIZ_QUESTIONS=/questions.yaml -e QUIZ_LOG_FORMAT=json --; then
  ok "own questions file" "$(curl -s -m 2 -X POST "$URL/api/quizzes")" "my own?"
  ok "JSON logs" "$(d logs "$B" 2>&1)" '"msg":"server listening"'
  # Stop it here, not at the end: stage C publishes the same host port.
  d stop -t 15 "$B" >/dev/null
fi
[ "$fails" -gt "$f" ] && bad="${bad:+$bad }$B"

f=$fails
if start "$C" -e QUIZ_SHUTDOWN_DELAY=60s -- -shutdown-delay 4s; then
  ok "readyz before stop" "$(code "$URL/readyz")" 200
  d stop -t 20 "$C" >/dev/null & stop_pid=$!
  sleep 1.5
  ok "readyz while stopping" "$(code "$URL/readyz")" 503
  ok "still serving while stopping" "$(code "$URL/healthz")" 200
  wait "$stop_pid"; stop_rc=$?
  if [ "$stop_rc" -eq 0 ] && is_stopped "$C"; then
    ok "flag beats variable, clean exit" "code $(d inspect "$C" --format '{{.State.ExitCode}}')." "code 0."
  else
    echo "FAIL  flag beats variable, clean exit: stop failed (rc $stop_rc) or container still running"; fails=$((fails+1))
  fi
fi
[ "$fails" -gt "$f" ] && bad="${bad:+$bad }$C"

if [ "$fails" -gt 0 ]; then
  echo
  if [ -n "$bad" ]; then
    echo "$fails check(s) FAILED — state and last logs of the container(s) that failed:"
    for n in $bad; do
      echo "--- $n ---"
      d ps -a --filter "name=$n" --format '{{.Names}} {{.Status}}' 2>/dev/null
      d inspect "$n" --format 'exit-code={{.State.ExitCode}} error={{.State.Error}} oom-killed={{.State.OOMKilled}}' 2>/dev/null
      d logs "$n" 2>&1 | tail -n 30
    done
  else
    echo "$fails check(s) FAILED before any container was started."
  fi
  exit 1
fi
echo; echo "ALL CHECKS PASSED"
