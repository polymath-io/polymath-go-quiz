#!/usr/bin/env bash
# Builds and smoke-tests the quiz container end-to-end — the same checks the CI
# image job runs, so a person and CI verify the same thing. With no argument it
# builds polymath-go-quiz:smoke from this repo's Dockerfile; pass an image name
# (e.g. the tag CI just built) to test that instead — with a warm build cache
# that is instant, and the layers tested are the ones scanned.
#
# Checks: the image config (non-root uid 65532, exec-form ENTRYPOINT), then a
# running server: /healthz, the web page, creating a quiz, embedded questions in
# the startup log, a clean exit code from `docker stop`, a mounted questions
# file with QUIZ_QUESTIONS and JSON logs, the /readyz drain window while a
# shutdown delay is configured, and a flag beating its environment variable.
#
# Port 18083 by default; set SMOKE_PORT if that one is taken. Plain "docker"
# works on GitHub-hosted runners (the runner user is in the docker group); where
# the daemon socket needs root, e.g. this PC, sudo is used automatically.
set -u
cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1

IMG="${1:-polymath-go-quiz:smoke}"
NAME=quiz-smoke
PORT="${SMOKE_PORT:-18083}"
URL="http://127.0.0.1:$PORT"
fails=0

# Probe the daemon once instead of checking sudo on every call.
if docker info >/dev/null 2>&1; then DOCKER=(docker); else DOCKER=(sudo docker); fi
d() { "${DOCKER[@]}" "$@"; }

TMP=$(mktemp -d)
chmod 755 "$TMP"
cleanup() { d rm -f "$NAME" >/dev/null 2>&1; rm -rf "$TMP"; }
trap cleanup EXIT

ok() { if [[ "$2" == *"$3"* ]]; then echo "PASS  $1"; else echo "FAIL  $1: got [$2], want [$3]"; fails=$((fails+1)); fi; }
start() { # docker options ... -- server flags
  d rm -f "$NAME" >/dev/null 2>&1; local o=(); while [ "$1" != "--" ]; do o+=("$1"); shift; done; shift
  d run -d --name "$NAME" --read-only --cap-drop ALL -p "127.0.0.1:$PORT:8083" "${o[@]}" "$IMG" "$@" >/dev/null
  for _ in $(seq 50); do curl -sf -m 1 "$URL/healthz" >/dev/null && return; sleep 0.1; done
  echo "FAIL  server did not start"; d logs "$NAME" 2>&1; fails=$((fails+1))
}
code() { curl -s -m 2 -o /dev/null -w '%{http_code}' "$@"; }

git log --oneline -1
if ! d build -t "$IMG" .; then echo "FAIL  build"; exit 1; fi
echo "PASS  build"
ok "non-root user and entrypoint" "$(d image inspect "$IMG" --format '{{.Config.User}} {{json .Config.Entrypoint}}')" '65532:65532 ["/quiz-server"]'

start --
ok "healthz" "$(curl -s -m 2 "$URL/healthz")" ok
ok "web page" "$(code "$URL/")" 200
ok "create a quiz" "$(code -X POST "$URL/api/quizzes")" 201
ok "embedded questions" "$(d logs "$NAME" 2>&1)" source=embedded

d stop -t 15 "$NAME" >/dev/null
ok "clean exit on docker stop" "code $(d inspect "$NAME" --format '{{.State.ExitCode}}')." "code 0."

printf 'questions:\n  - prompt: "my own?"\n    answer: "4"\n    options: ["3", "4"]\n' > "$TMP/q.yaml"; chmod 644 "$TMP/q.yaml"
start -v "$TMP/q.yaml:/questions.yaml:ro" -e QUIZ_QUESTIONS=/questions.yaml -e QUIZ_LOG_FORMAT=json --
ok "own questions file" "$(curl -s -m 2 -X POST "$URL/api/quizzes")" "my own?"
ok "JSON logs" "$(d logs "$NAME" 2>&1)" '"msg":"server listening"'

start -e QUIZ_SHUTDOWN_DELAY=60s -- -shutdown-delay 4s
ok "readyz before stop" "$(code "$URL/readyz")" 200
d stop -t 20 "$NAME" >/dev/null & sleep 1.5
ok "readyz while stopping" "$(code "$URL/readyz")" 503
ok "still serving while stopping" "$(code "$URL/healthz")" 200
wait $!
ok "flag beats variable, clean exit" "code $(d inspect "$NAME" --format '{{.State.ExitCode}}')." "code 0."

if [ "$fails" -gt 0 ]; then
  echo; echo "$fails check(s) FAILED — container state and last logs for diagnosis:"
  d ps -a --filter "name=$NAME" --format '{{.Names}} {{.Status}}' 2>/dev/null
  d inspect "$NAME" --format 'exit-code={{.State.ExitCode}} error={{.State.Error}} oom-killed={{.State.OOMKilled}}' 2>/dev/null
  d logs "$NAME" 2>&1 | tail -n 30
  exit 1
fi
echo; echo "ALL CHECKS PASSED"
