# polymath-go-quiz
constant leaner - quiz service

### Phase 1
 
- ~~add HTTP handlers that displays the first quiz question in a simple HTML page.~~
- ~~Once you can open it in a browser, add answer submission and question progression~~
- ~~Build a Quiz object containing the existing questions and set its starting status to the first question.~~
- ~~Render the current question prompt and options as simple HTML.~~ (radio buttons deferred to Phase 2)
- ~~Add an HTML form whose submit button sends the answer.~~ (submits to `POST /` instead of `POST /answer`; the route name is deferred to Phase 2)
- ~~Add a handler that reads the submitted answer, updates Spec.UserAnswer, and increments SubmissionId.~~
- ~~Reuse isAnswerCorrect and update Status.Phase and Status.Feedback in the answer handler.~~
- ~~Increment Status.CurrentQuestion and either show the next question or set Status.Phase to QuizPhaseDone.~~
- ~~Remove the CLI input loop and time.Sleep from main.~~
- ~~Initialize the quiz once and start http.ListenAndServe on a port such as 8080.~~
- ~~Run go run ., open http://localhost:8083, and verify the full quiz flow in a browser.~~
- ~~Add focused httptest cases for the initial page, correct answer, incorrect answer, and finished state.~~

Added beyond the original plan:

- ~~Show the last answer's feedback and the final `Phase: Done` on the completion page, each message in its own paragraph.~~
- ~~Use Post/Redirect/Get: `POST /` records the answer and redirects (303) to `GET /`, so a refresh no longer resubmits the form or skips a question.~~
- ~~Keep the previous answer's feedback in `Status.LastResult` so it survives the redirect.~~
- ~~Add `POST /restart` and a "Restart quiz" button on the completion page.~~
- ~~Guard the shared quiz state with a mutex.~~
- ~~Share one `*Quiz` (with its mutex) across handlers instead of copying it, so every handler sees the same submission and restart state.~~
- ~~Protect `POST /` and `POST /restart` with a CSRF token: a random token is generated at startup, embedded in both forms as a hidden field, and checked in constant time (403 if missing or wrong).~~
- ~~Validate that the submitted answer is one of the current question's options (case-insensitive). An invalid answer returns 400 and re-renders the question with "Please choose one of the listed options." without advancing the quiz.~~
- ~~The `Pending` phase is deliberately not displayed.~~
- ~~Known limitations (addressed in Phase 2): one global quiz was shared by every visitor, and the CSRF token was one per server process. Phase 2 gives each quiz its own ID and removes the form routes and the CSRF token.~~

### Phase 2

- ~~Spec scope: describe a new JSON API (`GET /quiz`, `POST /answers`, `POST /restart`) that the HTML page also uses, rather than the existing HTML form routes. It fits oapi-codegen far better.~~
- ~~HTML page: keep it, served by the same server and calling the same quiz logic.~~
- ~~Quiz ownership: add a quiz/session ID instead of one global quiz shared by every visitor. It changes every endpoint's shape, so decide it before writing the spec.~~
- ~~Server style: oapi-codegen strict-server on plain net/http, which gives typed responses, including redirects.~~
- ~~Layout: cmd/quiz-server for startup, internal/quiz for the logic, internal/web for the handlers and embedded HTML, internal/api for generated code.~~
- ~~Generated files: commit the OpenAPI spec and the generated Go code. One `go:generate` or Makefile target runs TypeSpec and then oapi-codegen, so a plain `go build` works without Node.~~
- ~~Phase 1 leftovers: the radio-button options and `POST /answer` were deferred to this phase. The page now uses radio buttons, and the JSON API's `POST /answers` replaces the old route name.~~

#### Tasks

1. ~~Move startup into cmd/quiz-server and the quiz logic, HTTP handling, and embedded HTML into the internal packages above.~~
2. ~~Add the quiz/session ID to the quiz state and handlers.~~
3. ~~Define the quiz API in TypeSpec.~~
4. ~~Generate the OpenAPI specification from TypeSpec.~~
5. ~~Use oapi-codegen to generate the Go server types and strict-server interface from OpenAPI.~~
6. ~~Integrate the quiz logic with the generated server, port the existing tests, and verify the endpoints with tests.~~
7. ~~Point the HTML page at the JSON API, use radio buttons for the options, and re-check the full flow in a browser.~~

### Phase 3

- Questions file: YAML, because it is easy to edit by hand and allows comments. The default file is embedded, so a plain `go run` still works; a `-questions` flag loads another file. The existing `ValidateQuestions` checks it at startup.
- Load test: a separate Go tool, `cmd/quiz-load`, that hits a server URL. It is too slow for CI, so a short smoke run of the tool is a normal test.
- Load test sessions: each user starts one quiz and then repeats answer-all and restart. The store holds at most 10000 quizzes by default, but a run that fills every slot still measures only the 503, so load runs raise or remove the cap with -max-sessions when they need headroom.
- DoS hardening: `-max-connections` caps simultaneously open connections (default 4096) so a flood cannot exhaust file descriptors, and server logs never keep client addresses: connection errors go through an `ErrorLog` that masks them, and the address carried by a timed-out body read is redacted before it can reach a log line. A general per-client request rate limit is left to a reverse proxy in production (for example nginx `limit_req`), because the app already bounds what one client can do: quiz creation is rate limited per address, each address may keep only a limited number of quizzes in the store at once — finished or not (`-max-quizzes-per-address`, default 10) — so even at the highest allowed creation rate one address cannot fill the store and lock out everyone else: a creation past the cap drops that address's expired quizzes first and then its oldest finished one to make room, so cycling create-and-finish fills no extra slots, a visitor who has finished everything can always start another quiz, and an unfinished (restarted included) quiz is never dropped this way — the store rejects excess sessions, and open connections are capped — globally, and per client address too (`-max-connections-per-address`, default 128), so one visitor cannot hold a large share of the connection pool with many source ports. Connections from a configured `-trusted-proxy` are exempt from that last cap: behind a proxy each connection stands in for many visitors, so they compete only for the global cap. Every per-client limit identifies a visitor by address-family rules: IPv4 stays per individual address (NAT shares it legitimately), while an IPv6 client is counted as its whole /64 — the unit providers assign to one customer — so rotating addresses inside a single allocation cannot multiply allowances; an IPv4-mapped IPv6 address counts as the plain IPv4 client it carries.

#### Tasks

1. ~~Load the quiz questions from a YAML file instead of the code.~~
2. ~~Stop one client from filling the quiz store: a security check filled all 1000 slots in 0.33 s, which blocked new visitors with 503 for an hour and logged nothing. Limit how fast one IP can create quizzes (configurable with a flag, so the load test can raise or turn it off; behind a proxy, trust `X-Forwarded-For` only from that proxy, since clients can forge it), expire quizzes after 10-15 minutes without use (reset on each use), and log when the store is full.~~
3. ~~Add a load test: 1000 simultaneous users for 120 seconds, each repeating answer-all and restart with random answers and random pauses, each cycle lasting at most 10 seconds. Report status counts, errors, and p50/p95/p99 latency; fail on any 5xx, transport error, or wrong state. The first run records a latency baseline, and a p99 limit is set from it. Run it against a fresh server, or set headroom with a `-max-sessions` flag, because the test uses all 1000 slots and one leftover quiz would cause 503s.~~
4. ~~Add a soak test: run the load test for an hour or more and watch memory and goroutine counts, to catch slow leaks such as sessions that cleanup never removes.~~
5. ~~Add a stress and spike test: raise the load until the server breaks, and jump from 0 to 2000 users at once, to find the limit and check that the server fails gracefully (503, not a crash).~~
6. ~~Run `govulncheck` in CI, pinned to a version (for example `@v1.10.0`) like the other CI tools, so a newly published vulnerability in Go or a dependency fails the next build.~~ (Done with v1.11.0, pinned by commit hash like the other tools; go.mod now requires Go 1.27.5, the first release with fixes for all stdlib vulnerabilities the scan found.)
7. ~~Harden against the DoS findings the load tests did not already cover: cap concurrent connections (for example `netutil.LimitListener`), so a connection flood cannot exhaust the file-descriptor limit on a host with a low `ulimit -n`; add a general per-client request rate limit, or document that a reverse proxy provides one and the connection cap; and keep client addresses out of the logs by logging the rejection reason without the raw error text. (The existing read/write/idle timeouts already stop slow-client and flood attacks.)~~

### Phase 4

- HTTPS: TLS is the deployment's job, for example a reverse proxy in front of the server; the app itself serves plain HTTP. The quiz ID in the URL is the only key to a quiz, so a real deployment must not skip it.

#### Tasks

1. ~~Add `Cache-Control: no-store` and `X-Content-Type-Options: nosniff` to the API's JSON responses, so a shared proxy cannot keep a copy of a quiz state.~~
2. Keep responses small, or document the risk: a slow client that never reads a response larger than the OS network buffers holds a server goroutine until `WriteTimeout` (10 s). Check this once the YAML file can make the question list long.
3. ~~Add an automated browser test (Playwright) that runs the full quiz flow in CI: start, answer, finish, reload, restart, unknown and malformed quiz IDs, and markup in a prompt shown as text.~~ (See “Browser tests” below; runs in CI’s `browser` job.)
4. ~~Add fuzz tests (`go test -fuzz`) for request bodies, quiz IDs, and the YAML questions loader.~~ (Three targets; their seed inputs run with plain `go test`.)
5. ~~Run `golangci-lint` in CI, pinned to a version like the other CI tools.~~ (Done with v2.16.0, pinned by commit hash like the other tools; rules live in `.golangci.yml`.)
6. ~~Add a "how to run" section to the README: start the server, open the page, regenerate the API code, and run the tests and the load test.~~ (See below.)
7. ~~Add diagrams to the README as Mermaid blocks, which GitHub renders and which stay editable as text: the request flow (browser, page script, JSON API, validation, quiz store), the quiz lifecycle (start, answer, done, restart, expiry), the code generation pipeline (TypeSpec to OpenAPI to oapi-codegen), and the CI workflow.~~ (See below.)

## How to run

**Requirements:** Go 1.27.5 or newer (`go.mod` requires it; with `GOTOOLCHAIN=auto`, an older Go downloads it automatically). There are no other runtime dependencies: the questions are embedded in the binary, so a plain run works out of the box. Node.js is needed only for regenerating the API code.

### Start the server

```bash
go run ./cmd/quiz-server
```

The server listens on `:8083`; open <http://localhost:8083/> in a browser. Useful flags:

| Flag | Default | Purpose |
| --- | --- | --- |
| `-addr` | `:8083` | Address to listen on, a host:port pair; useful for running more than one server side by side |
| `-log-format` | `text` | Log output format: `text` keeps the plain lines the server writes today, `json` writes JSON lines on stderr so a log collector can search them |
| `-questions` | embedded questions | Path to a YAML questions file to load instead of the embedded set |
| `-create-rate-limit` | 5 | Quiz creations per second per client address; zero or less disables limiting |
| `-trusted-proxy` | none | Comma-separated IPs or CIDRs of reverse proxies whose `X-Forwarded-For` header is honored. Clients can forge that header, so trust it only for a real reverse proxy in front of the app — and list every hop between client and server, including the load balancer's own address: each listed entry is skipped while the header is scanned from its right end, and the first unlisted entry identifies the visitor for every per-client limit |
| `-max-sessions` | 10000 | How many open quizzes the store holds at once |
| `-max-quizzes-per-address` | 10 | How many quizzes one client address may keep in the store at once, finished or not; creating past the cap drops expired ones first, then the oldest finished one to make room (429 only when every stored quiz is unfinished). Raise it where many visitors share an address (NAT, a family behind one router). Zero or less removes the cap |
| `-max-quizzes-per-ipv6-48` | 50 | How many quizzes one IPv6 /48 subnet may hold in the store at once, finished or not; creating past the cap drops that subnet's expired quizzes first, then the visitor's own oldest finished one, and otherwise refuses with 429, never touching another subnet's live quizzes. One IPv6 allocation spans thousands of addresses, so this stops a single visitor from filling the store across its whole allocation. Zero or less removes the cap |
| `-max-connections` | 4096 | Cap on simultaneously open connections; excess clients wait for a free slot instead of exhausting file descriptors. Zero or less removes the cap |
| `-max-connections-per-address` | 128 | Cap on connections one client address may hold open at once; raise it where many visitors share one source address (NAT, offices). Zero or less removes the per-address cap |
| `-shutdown-delay` | `0s` | How long to keep serving after the first SIGTERM or SIGINT while `/readyz` reports shutting down, then shut down gracefully as usual; zero shuts down immediately. Useful behind a load balancer that needs a moment to drain |
| `-metrics-addr` | none | Address to serve Prometheus metrics (`/metrics`) on; empty serves no metrics endpoint at all. The endpoint has no access control of its own, so bind it where only your monitoring tools can reach it — a loopback or private-network address such as `127.0.0.1:9091`; `:9091` would expose it on every interface, and a shared interface needs a firewall or an authenticating proxy in front of it |

Every flag also reads an environment variable named `QUIZ_` plus the flag name in capitals, with `-` replaced by `_`: `-max-sessions` becomes `QUIZ_MAX_SESSIONS`. The order is command-line flag first, then the variable, then the default — a flag given on the command line always wins over its variable, even when the variable's value would not parse; an empty variable counts as not set, and unknown `QUIZ_` variables are ignored. For example, to listen on port 9090 without typing a flag:

```bash
QUIZ_ADDR=:9090 go run ./cmd/quiz-server
```

### Container image

The multi-stage [Dockerfile](Dockerfile) builds with `CGO_ENABLED=0` into a single static executable, then places it in `gcr.io/distroless/static-debian13`: no shell, no package manager, no C library. Both bases are pinned by digest — the container equivalent of pinning CI actions to a SHA. The image runs as uid 65532 and listens on 8083 (above the privileged range), so root is not needed.

```bash
docker build -t polymath-go-quiz .
docker run --rm -p 8083:8083 polymath-go-quiz
```

To check a container end-to-end — the same checks CI runs — run `scripts/smoke-test.sh`, which builds the image and verifies health, quiz creation, the questions-file mount, JSON logs and graceful shutdown on port 18083 (`SMOKE_PORT` overrides; it uses plain `docker` where it can and falls back to `sudo docker`).

### Docker Compose (HTTPS behind a proxy)

[compose.yaml](compose.yaml) runs the quiz server behind Caddy, serving HTTPS on localhost — useful for trying the app as a visitor would reach it through a real proxy. One command:

```bash
docker compose up -d --build     # then open https://localhost:18443 (accept the cert warning)
scripts/compose-test.sh          # same idea as smoke-test.sh, but for this stack: HTTPS,
                                 # the redirect, no direct access to the server, faked
                                 # X-Forwarded-For not bypassing limits, a limited client
                                 # staying limited while others still create, clean shutdown
```

Only Caddy publishes ports (`127.0.0.1:$HTTP_PORT` and `127.0.0.1:$HTTPS_PORT`, defaults 18080/18443; both variables are overridable to avoid clashing with a running stack). The quiz server stays on an internal network — nothing reaches it except through Caddy, and the server's metrics port is not part of this story either. Caddy is also on a second, normal network, because Docker publishes no ports for a container that is only on internal ones.

There is no public domain to prove ownership of `localhost`, so Caddy issues certificates from its own internal CA ([local_certs](https://caddyserver.com/docs/caddyfile/directives#global-options)): browsers will warn about it, and `curl` needs `-k`. The CA and leaf certs live in the `caddy-data` volume, which survives restarts; nothing TLS-related is committed or stored in the repository. Caddy drops untrusted `X-Forwarded-*` headers before forwarding, so a visitor-supplied header cannot impersonate another client — but through the proxy every visitor then shares Caddy's own address, so the stack also tells the server to trust that one address (`QUIZ_TRUSTED_PROXY`, derived from `CADDY_PROXY_IP`) and recover each visitor's real IP for its per-address limits. Other server settings go through `QUIZ_` environment variables as above; add them to the service in compose.yaml if you need any here.

**Your own questions file.** The container has no shell, so mount the YAML instead — the server only reads it, so uid 65532 needs read permission on it (a default `0644` file is enough; add `:z` to the mount on SELinux hosts):

```bash
docker run --rm -p 8083:8083 \
  -v "$PWD/questions.yaml:/questions.yaml:ro" \
  -e QUIZ_QUESTIONS=/questions.yaml \
  polymath-go-quiz
```

**Shutdown.** `docker stop` sends SIGTERM to PID 1 — the exec-form ENTRYPOINT guarantees the binary receives it directly — then SIGKILLs after the grace period (10 s by default). The server's drain is `-shutdown-delay` (default 0) plus up to 10 s for requests in flight, with `/readyz` reporting `shutting down` meanwhile; the delay exists so upstream load balancers can stop sending new quizzes. Worst case therefore reaches the grace period itself even without a delay, so give margin: `docker stop -t 15` with no delay, and `-t <delay seconds + 10>` plus a few more when you set `QUIZ_SHUTDOWN_DELAY` — otherwise SIGKILL cuts the drain short.

**Health checks and metrics.** There is no `HEALTHCHECK` (no shell or curl in the image); poll [`/healthz` and `/readyz`](#health-checks) from your orchestrator instead. Metrics stay off by default; when on, bind `QUIZ_METRICS_ADDR` where only monitoring can reach it and do not publish that port without a firewall or proxy — see [Metrics](#metrics).

### Health checks

The server answers two operational endpoints on its listening port:

- `GET /healthz` returns 200 `ok` while the process runs.
- `GET /readyz` returns 200 `ok`, and 503 `shutting down` once shutdown has started (the first SIGTERM or SIGINT, or `-shutdown-delay` counting down). It never fails because the quiz store is full — visitors with a quiz still need this server, so readiness depends only on the process being up.

Both are plain text with `Cache-Control: no-store` and `X-Content-Type-Options: nosniff`. They bypass the rate limiter, are not part of the JSON API spec, and go through nothing else — the wrapping mux answers them directly.

### Metrics

Set `-metrics-addr` (or `QUIZ_METRICS_ADDR`) to serve Prometheus metrics on a separate listener:

```bash
go run ./cmd/quiz-server -metrics-addr 127.0.0.1:9091
curl http://127.0.0.1:9091/metrics
```

`quiz_http_requests_total{route,status}` counts every request, including rate-limited (429) and validator (400) rejections, under the operation's route name (`POST /api/quizzes`) — never with raw paths, arbitrary methods or quiz IDs, so random visitor input cannot grow the registry. `quiz_http_request_duration_seconds{route}` is a histogram whose buckets start below one millisecond, keeping normal sub-ms latency readable; each scrape touches only the metric locks for microseconds, so answering one never slows quiz requests. `quiz_quizzes_stored` and `quiz_limit{scope}` report how full the store is against its configured caps, and the Go and process collectors cover memory and goroutines.

### Tests

```bash
go test ./...        # unit and contract tests, plus each fuzz target's seed inputs
go test -race ./...  # the same under the race detector
```

Fuzz targets do not run continuously; plain `go test` only exercises their seed inputs. To hunt for new bugs, give one a short budget:

```bash
go test -fuzz=FuzzParseQuestions   -fuzztime=1m ./internal/quiz/
go test -fuzz=FuzzAPIQuizPath      -fuzztime=1m ./internal/web/
go test -fuzz=FuzzSubmitAnswerBody -fuzztime=1m ./internal/web/
```

### Browser tests

The Playwright suite under `e2e/` drives the full quiz flow in Chromium: start, answer through to the end, reload mid-quiz, restart, unknown and malformed quiz IDs, and markup in question text shown as inert text. Every run starts its own server on a free port chosen for that run, so a server left over from an earlier run — or one you keep running on 8083 for development — cannot interfere with the tests or pollute them with leftover state:

```bash
cd e2e
npm ci                        # once; needs Node.js; exact versions from the committed lock file
npx playwright install chromium # once; downloads the browser (~150 MB)
npx playwright test            # or: npm test
```

### Load test

The load test is too slow for CI. Start a server first, then run it against that server, ideally a fresh one: the test uses all store slots, so a leftover quiz would cause 503s (or set headroom with `-max-sessions`). All its traffic comes from one source address, so the per-address limits apply to it too: raise or remove them with `-create-rate-limit`, `-max-quizzes-per-address`, and `-max-connections-per-address` (each accepts zero or less to disable) when every simulated user shares your machine's IP.

```bash
go run ./cmd/quiz-load -url http://localhost:8083 -users 1000 -duration 2m
```

`-url` is the server root, `-users` the number of concurrent users (default 1000), and `-duration` how long the test runs (default 2m). The tool reports status counts, errors, and p50/p95/p99 latency, and fails on any 5xx, transport error, wrong state, or a run in which no request completed at all (a measured-zero pass would hide a wrong URL or a hung server).

### Regenerate the API code

Only needed after editing `api/main.tsp`. The generated `api/openapi.yaml` and `internal/api/api.gen.go` are committed, so a plain `go build` works without Node. To regenerate:

```bash
npm --prefix api install          # once; needs Node.js
go generate ./internal/api        # TypeSpec -> openapi.yaml -> oapi-codegen -> api.gen.go
```

Commit the regenerated files. CI's `generate` job runs the same command and fails when the committed output drifts from `api/main.tsp`.

## Architecture

The diagrams are Mermaid blocks, rendered by GitHub and editable as text.

### Request flow

Every request enters through the connection cap. `/healthz` and `/readyz` are answered by the `WithHealth` wrapper before anything else; every other request is split by a mux into the JSON API under `/api/` or the embedded pages. The API half is checked against the OpenAPI spec before it reaches the generated strict server, which reads and writes the in-memory session store.

```mermaid
flowchart TD
    Client["Browser or quiz-load"] --> Listener["Limited listener:<br/>caps total and per-address connections"]
    Listener --> Server["http.Server:<br/>read/write/idle timeouts,<br/>error logs with client addresses redacted"]
    Server --> Health["/healthz and /readyz (WithHealth):<br/>liveness and readiness; no store, no rate limit,<br/>not part of the API"]
    Server --> Mux{"Path prefix"}
    Mux -->|"/api/"| Headers["Security headers on every response<br/>(Cache-Control no-store, nosniff)"]
    Headers --> RateLimit["Create-rate limiter per client address<br/>(X-Forwarded-For only from trusted proxies)"]
    RateLimit --> Validator["OpenAPI validation:<br/>paths, methods, body size and shape"]
    Validator --> Strict["Generated strict server (oapi-codegen):<br/>routing, typed binding, JSON error bodies"]
    Strict --> Store["QuizStore interface (NewSession / Get / Save):<br/>MemoryStore implementation today — sessions keyed by quiz ID,<br/>store cap, per-address quiz cap with oldest-finished eviction, 15-minute TTL"]
    Store --> Quiz["Per-session quiz state,<br/>guarded by a mutex"]
    Mux -->|"/"| Pages["Pages handler:<br/>embedded app HTML and quiz.js"]
```

### Quiz lifecycle

The quiz ID returned at creation is the only key to a quiz; it appears in every URL from then on. `GET /api/quizzes/{id}` shows the current state, `POST /api/quizzes/{id}/answers` submits an answer for the question named by its `questionNumber` field (400 for anything that is not one of the current options, 409 once the quiz is done or when the number no longer matches the current question — a submission sent twice cannot skip a question), and `POST /api/quizzes/{id}/restart` starts over.

```mermaid
stateDiagram-v2
    [*] --> InProgress: POST /api/quizzes creates a session and returns its ID
    InProgress --> InProgress: an answer that is one of the current question's options
    InProgress --> Done: the last question is answered
    Done --> InProgress: the quiz is restarted
    note right of InProgress
        A session expires 15 minutes after its last use,
        and every answer or restart resets that timer.
    end note
```

### Code generation pipeline

Only the first step needs Node; the committed outputs keep a plain `go build` independent of it.

```mermaid
flowchart LR
    tsp["api/main.tsp<br/>(TypeSpec)"] --> compile["tsp compile<br/>(npm --prefix api run build, Node.js 22)"]
    compile --> spec["api/openapi.yaml<br/>(committed)"]
    spec --> codegen["go tool oapi-codegen<br/>(go generate ./internal/api)"]
    codegen --> gen["internal/api/api.gen.go<br/>strict-server types (committed)"]
    gen --> app["cmd/quiz-server and internal/web<br/>implement the generated interface"]
```

### CI workflow

Six independent jobs run on every push to `main` or `dev` and on every pull request; none depends on another. Each job checks out the code; most install Go from `go.mod`, generate and browser also set up Node.js, and image uses the Docker preinstalled on the runner. Actions are pinned to commit SHAs; govulncheck is installed by the exact commit behind its release tag; the Trivy scanner is pinned by version string and relies on Aqua's immutable releases (from March 2026 onward); each job asks for read-only repository permissions only.

```mermaid
flowchart LR
    Trigger["Push to main or dev,<br/>or a pull request"] --> test
    Trigger --> lint
    Trigger --> browser
    Trigger --> govulncheck
    Trigger --> generate
    Trigger --> image

    test --> checkTest["gofmt check, go vet,<br/>go test -race ./..."]
    lint --> checkLint["golangci-lint, pinned to v2.16.0 by commit:<br/>standard linter set plus six additions (see .golangci.yml)"]
    browser --> checkBrowser["Playwright on Chromium, driven by the e2e suite:<br/>full quiz flow incl. unknown IDs and inert markup"]
    govulncheck --> checkVuln["govulncheck, pinned to v1.11.0 by commit:<br/>fails on any reachable known vulnerability"]
    generate --> checkGen["npm install, go generate ./...,<br/>fails if the generated files changed"]
    image --> checkImage["docker build, Trivy scan (action pinned by SHA,<br/>trivy v0.77.0), then scripts/smoke-test.sh on the running container"]
```
