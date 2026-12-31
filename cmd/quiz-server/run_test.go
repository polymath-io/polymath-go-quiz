package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quiz.com/internal/api"
	"quiz.com/internal/web"
)

// These tests start the real run() — the same wiring main() uses — on an
// ephemeral loopback address and probe it from the outside, pinning every
// setting parseConfig understands to the line of run() that hands it over.
// The port is reserved before starting (run learns it only from cfg.addr),
// readiness comes from polling /healthz instead of sleeping, and stopping
// comes from cancelling the context run() already watches.

// testClient disables connection reuse on purpose. When a response's
// connection is returned to the pool a little late, net/http can dial a spare
// socket for the next request that no request ever uses or closes; such a
// silent connection keeps Server.Shutdown waiting for ReadHeaderTimeout,
// which outlasts these tests' patience for run() exiting. Nothing here
// measures reuse, so not pooling costs nothing.
var testClient = &http.Client{
	Timeout:   5 * time.Second,
	Transport: &http.Transport{DisableKeepAlives: true},
}

// startedServer is one run() instance under test: URLs to visit, cancel to stop
// it, and the channel carrying what run returned when it exited.
type startedServer struct {
	baseURL    string // http:// address of -addr
	metricsURL string // http:// address of -metrics-addr, or "" when unset
	cancel     context.CancelFunc
	done       chan error
}

// startServer parses args through parseConfig exactly as main does, then runs
// run in a goroutine. It returns once the server answers /healthz and cleans up
// by cancelling the context and waiting for run to exit.
func startServer(t *testing.T, args ...string) startedServer {
	t.Helper()

	cfg, err := parseConfig(args, envFrom(nil), io.Discard)
	if err != nil {
		t.Fatalf("parseConfig(%v): %v", args, err)
	}

	limiter, err := web.NewCreateRateLimiter(cfg.createRateLimit, strings.Split(cfg.trustedProxies, ","))
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg, limiter) }()

	srv := startedServer{cancel: cancel, done: done}

	// Cleanup goes in before the first probe below, so a test that fails while
	// waiting for readiness still cancels the context and reaps run() instead of
	// leaking a listening server and its goroutines.
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("run returned %v after cancel", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("run did not exit within 5s of cancel")
		}
	})

	if cfg.addr != "" {
		srv.baseURL = "http://" + cfg.addr
		waitForStatus(t, srv.baseURL+"/healthz", http.StatusOK)
	}
	if cfg.metricsAddr != "" {
		srv.metricsURL = "http://" + cfg.metricsAddr
	}

	return srv
}

// waitForStatus polls url until it answers with status, failing the test after
// a few seconds. Nothing here sleeps longer than it takes to reach readiness;
// connections are dropped after every probe so they cannot hold a slot that a
// later connection-limit test counts.
func waitForStatus(t *testing.T, url string, status int) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := testClient.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == status {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never answered %d within 5s", url, status)
}

// reservePort picks a free loopback port for run to bind and returns it as
// host:port. The probe listener is closed right away — the usual race window
// of testing a server that only learns its own port through cfg.addr.
func reservePort(t *testing.T) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserving a port: %v", err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

// postCreate posts an empty create-quiz request to url, carrying xff as
// X-Forwarded-For when it is set, and returns the response for the caller.
func postCreate(t *testing.T, url string, xff string) *http.Response {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		t.Fatalf("building create request: %v", err)
	}
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}

	resp, err := testClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s (X-Forwarded-For %q): %v", url, xff, err)
	}
	return resp
}

// requireStatus closes resp's body and fails the test unless it carries status.
func requireStatus(t *testing.T, resp *http.Response, status int, what string) {
	t.Helper()
	defer resp.Body.Close()

	if resp.StatusCode != status {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		t.Fatalf("%s: status = %d (%s), want %d", what, resp.StatusCode, strings.TrimSpace(string(body)), status)
	}
}

// TestRunWiresSettingsIntoOneServer proves from the outside that one started
// server carries several settings at once: the questions come from
// -questions, the store holds at most -max-sessions sessions, /healthz answers
// without consulting any of that, and -metrics-addr serves a Prometheus
// endpoint whose gauges report both the configured limit and the quizzes
// actually stored.
func TestRunWiresSettingsIntoOneServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "questions.yaml")
	err := os.WriteFile(path, []byte(`questions:
  - prompt: "from file one?"
    answer: "a"
    options: ["a", "b"]
  - prompt: "from file two?"
    answer: "b"
    options: ["a", "b"]
`), 0o600)
	if err != nil {
		t.Fatalf("writing questions file: %v", err)
	}

	srv := startServer(t,
		"-addr", reservePort(t),
		"-metrics-addr", reservePort(t),
		"-questions", path,
		"-max-sessions", "2",
		"-max-quizzes-per-ipv6-48", "7")

	resp, err := testClient.Get(srv.baseURL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Errorf("GET /healthz = %d %q, want 200 \"ok\"", resp.StatusCode, body)
	}

	first := postCreate(t, srv.baseURL+"/api/quizzes", "")
	defer first.Body.Close()
	if first.StatusCode != http.StatusCreated {
		t.Fatalf("first create: status = %d", first.StatusCode)
	}
	var state api.QuizState
	if err := json.NewDecoder(first.Body).Decode(&state); err != nil {
		t.Fatalf("decoding first quiz: %v", err)
	}
	if state.Question == nil || state.Question.Prompt != "from file one?" || state.TotalQuestions != 2 {
		t.Errorf("quiz from -questions = %+v, want the file's two questions", state)
	}

	requireStatus(t, postCreate(t, srv.baseURL+"/api/quizzes", ""), http.StatusCreated, "second create")
	requireStatus(t, postCreate(t, srv.baseURL+"/api/quizzes", ""), http.StatusServiceUnavailable, "third create past -max-sessions 2")

	scrape, err := testClient.Get(srv.metricsURL + "/metrics")
	if err != nil {
		t.Fatalf("scraping metrics: %v", err)
	}
	defer scrape.Body.Close()
	metrics, _ := io.ReadAll(scrape.Body)
	text := string(metrics)
	for _, want := range []string{`quiz_quizzes_stored 2`, `quiz_limit{scope="sessions"} 2`, `quiz_limit{scope="per_ipv6_48"} 7`, `quiz_http_requests_total{route="POST /api/quizzes",status="201"} 2`} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics output lacks %q", want)
		}
	}
}

// TestRunHonorsTrustedProxyAndCreateRateLimit pins two settings of the same
// server: with -trusted-proxy listing the connection's own address, each
// visitor's X-Forwarded-For is a separate identity for the create rate limit;
// without it everyone shares one address, so a burst past -create-rate-limit
// 2 is refused with 429.
func TestRunHonorsTrustedProxyAndCreateRateLimit(t *testing.T) {
	srv := startServer(t, "-addr", reservePort(t), "-create-rate-limit", "2", "-trusted-proxy", "127.0.0.1")

	// Eight creations from eight distinct forwarded-for addresses all pass:
	// only the trusted proxy's header is believed, and every fresh bucket
	// starts with room for one creation at least.
	for i := 1; i <= 8; i++ {
		requireStatus(t, postCreate(t, srv.baseURL+"/api/quizzes", fmt.Sprintf("203.0.113.%d", i)), http.StatusCreated, fmt.Sprintf("create from X-Forwarded-For 203.0.113.%d", i))
	}

	// Five creations without a forwarded-for header all resolve to the
	// connection's own address; at two per second only the first burst slot
	// pair passes and the rest are refused while the bucket refills.
	codes := map[int]int{}
	for i := 0; i < 5; i++ {
		resp := postCreate(t, srv.baseURL+"/api/quizzes", "")
		codes[resp.StatusCode]++
		resp.Body.Close()
	}
	if codes[http.StatusCreated] != 2 || codes[http.StatusTooManyRequests] != 3 {
		t.Errorf("burst of five from one address: statuses %v, want two 201 and three 429", codes)
	}
}

// TestRunCapsQuizzesPerIPv6_48Subnet starts a server capped at three quizzes
// per IPv6 /48 and visits it with four visitors whose addresses sit in the
// same /48 but in different /64s — one visitor per /64, two refused creations
// short of the subnet's allowance once it is full.
func TestRunCapsQuizzesPerIPv6_48Subnet(t *testing.T) {
	srv := startServer(t, "-addr", reservePort(t), "-trusted-proxy", "127.0.0.1", "-max-quizzes-per-ipv6-48", "3")

	for _, xff := range []string{"2001:db8:0:0::1", "2001:db8:0:1::1", "2001:db8:0:2::1"} {
		requireStatus(t, postCreate(t, srv.baseURL+"/api/quizzes", xff), http.StatusCreated, "create from X-Forwarded-For "+xff)
	}

	requireStatus(t, postCreate(t, srv.baseURL+"/api/quizzes", "2001:db8:0:3::1"), http.StatusTooManyRequests, "fourth create inside the same /48")
}

// TestRunCapsQuizzesPerAddress starts a server with a two-quiz allowance per
// address and the create rate limiter off — both answer 429, so only this limit
// can refuse here — then fills that address's store from the outside: creations
// up to the cap pass, the excess is refused, and the gauges show the configured
// limit with exactly that many quizzes stored. All three stay unfinished, so
// nothing is evictable to make room; -max-sessions stays at its default so an
// over-cap create can never be confused with a store-full 503.
func TestRunCapsQuizzesPerAddress(t *testing.T) {
	srv := startServer(t,
		"-addr", reservePort(t),
		"-metrics-addr", reservePort(t),
		"-create-rate-limit", "0",
		"-max-quizzes-per-address", "2")

	requireStatus(t, postCreate(t, srv.baseURL+"/api/quizzes", ""), http.StatusCreated, "first create")
	requireStatus(t, postCreate(t, srv.baseURL+"/api/quizzes", ""), http.StatusCreated, "second create filling -max-quizzes-per-address 2")
	requireStatus(t, postCreate(t, srv.baseURL+"/api/quizzes", ""), http.StatusTooManyRequests, "third create past the per-address cap")

	scrape, err := testClient.Get(srv.metricsURL + "/metrics")
	if err != nil {
		t.Fatalf("scraping metrics: %v", err)
	}
	defer scrape.Body.Close()
	metrics, _ := io.ReadAll(scrape.Body)
	text := string(metrics)
	for _, want := range []string{`quiz_limit{scope="per_address"} 2`, `quiz_quizzes_stored 2`} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics output lacks %q", want)
		}
	}
}

// TestRunCapsOpenConnections holds one connection past -max-connections 1 and
// checks that a second one waits instead of being served; closing the first
// lets the waiter through, which a server ignoring the cap would have done
// immediately.
func TestRunCapsOpenConnections(t *testing.T) {
	srv := startServer(t, "-addr", reservePort(t), "-max-connections", "1")
	addr := strings.TrimPrefix(srv.baseURL, "http://")

	held, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dialing the first connection: %v", err)
	}
	defer held.Close()

	// A half-sent request keeps the connection open without completing a
	// response, holding its slot well inside any read timeout.
	if _, err := held.Write([]byte("GET /healthz HTTP/1.1\r\nHost: quiz.test\r\n")); err != nil {
		t.Fatalf("writing the held request: %v", err)
	}

	waiter, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err != nil {
		t.Fatalf("dialing the second connection: %v", err)
	}
	defer waiter.Close()

	if _, err := waiter.Write([]byte("GET /healthz HTTP/1.1\r\nHost: quiz.test\r\nConnection: close\r\n\r\n")); err != nil {
		t.Fatalf("writing the waiting request: %v", err)
	}

	buf := make([]byte, 512)
	waiter.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	if _, err := waiter.Read(buf); err == nil {
		t.Fatal("the second connection was served while -max-connections 1 was held; the global cap did not take effect")
	}

	held.Close() // frees the slot, so the blocked Accept can take the waiter in
	waiter.SetReadDeadline(time.Now().Add(2 * time.Second))
	// Parse rather than raw-read: TCP may deliver one response across several reads.
	resp, err := http.ReadResponse(bufio.NewReader(waiter), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("second connection not served after the first closed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("served response status = %d, want 200 OK", resp.StatusCode)
	}
}

// holdConnection opens a connection to addr that keeps its slot. A drop is
// retried, because the readiness probe's connection may still be closing.
func holdConnection(t *testing.T, addr string) {
	t.Helper()

	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dialing the held connection: %v", err)
		}
		conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		if _, err := conn.Read(make([]byte, 1)); errors.Is(err, os.ErrDeadlineExceeded) {
			t.Cleanup(func() { conn.Close() })
			return
		}
		conn.Close()
	}
	t.Fatal("no connection could be held open")
}

// TestRunCapsConnectionsPerAddress checks that a second connection from one
// address is dropped, unless that address is a trusted proxy.
func TestRunCapsConnectionsPerAddress(t *testing.T) {
	for _, proxy := range []string{"", "127.0.0.1"} {
		t.Run("trusted-proxy="+proxy, func(t *testing.T) {
			srv := startServer(t, "-addr", reservePort(t), "-max-connections-per-address", "1", "-trusted-proxy", proxy)
			holdConnection(t, strings.TrimPrefix(srv.baseURL, "http://"))

			resp, err := testClient.Get(srv.baseURL + "/healthz")
			if err == nil {
				resp.Body.Close()
			}
			if served := err == nil; served != (proxy != "") {
				t.Errorf("second connection served = %v (error %v), want %v", served, err, proxy != "")
			}
		})
	}
}

// TestRunKeepsServingThroughShutdownDelay cancels the context and checks that
// the server keeps accepting connections for -shutdown-delay while /readyz
// reports shutting down — including its metrics endpoint, so monitoring still
// sees the drain — before run returns cleanly.
func TestRunKeepsServingThroughShutdownDelay(t *testing.T) {
	srv := startServer(t, "-addr", reservePort(t), "-metrics-addr", reservePort(t), "-shutdown-delay", "3s")

	srv.cancel()
	cancelledAt := time.Now()

	// Well inside the three-second delay: new connections are still accepted.
	// The window stops at half the delay on purpose — even if an iteration
	// overruns it by both of its 250 ms request timeouts, there is still room
	// for the deterministic check below well before the server shuts down.
	client := &http.Client{Timeout: 250 * time.Millisecond, Transport: &http.Transport{DisableKeepAlives: true}}
	drainEnd := cancelledAt.Add(1500 * time.Millisecond)
	sawReadyz, sawMetrics := false, false
	for time.Now().Before(drainEnd) {
		if resp, err := client.Get(srv.baseURL + "/readyz"); err == nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
			resp.Body.Close()
			if resp.StatusCode == http.StatusServiceUnavailable && strings.Contains(string(body), "shutting down") {
				sawReadyz = true
			}
		}
		if resp, err := client.Get(srv.metricsURL + "/metrics"); err == nil {
			resp.Body.Close()
			// Only a scrape that actually succeeds counts — a drain whose
			// metrics answer with an error status must not pass the test.
			if resp.StatusCode == http.StatusOK {
				sawMetrics = true
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !sawReadyz {
		t.Error("/readyz never reported shutting down during the shutdown delay")
	}
	if !sawMetrics {
		t.Error("the metrics endpoint stopped serving during the drain")
	}

	// A deterministic version of the same promise: midway through the delay
	// the server must still be fully healthy for new visitors — a build that
	// ignored the delay would already be shut down by now.
	midResp, midErr := client.Get(srv.baseURL + "/healthz")
	if midErr != nil {
		t.Fatalf("server stopped answering /healthz %v into the shutdown delay: %v", time.Since(cancelledAt), midErr)
	}
	midBody, _ := io.ReadAll(midResp.Body)
	midResp.Body.Close()
	if midResp.StatusCode != http.StatusOK || string(midBody) != "ok" {
		t.Errorf("GET /healthz mid-delay = %d %q, want 200 \"ok\"", midResp.StatusCode, midBody)
	}
}

// TestRunFailsWhenMetricsAddressIsBusy leaves another listener bound to the
// -metrics-addr address and checks that run refuses to start at all, naming
// the failure — rather than serving a quiz server without monitoring. A build
// that swallowed the metrics listen error here would return nil (or hang) and
// leave the quiz listener open behind a broken start.
func TestRunFailsWhenMetricsAddressIsBusy(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupying a port: %v", err)
	}
	defer busy.Close()

	args := []string{"-addr", reservePort(t), "-metrics-addr", busy.Addr().String()}
	cfg, err := parseConfig(args, envFrom(nil), io.Discard)
	if err != nil {
		t.Fatalf("parseConfig(%v): %v", args, err)
	}

	limiter, err := web.NewCreateRateLimiter(cfg.createRateLimit, strings.Split(cfg.trustedProxies, ","))
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err = run(ctx, cfg, limiter)
	if err == nil {
		t.Fatal("run started a server even though the metrics address was busy")
	}
	if !strings.Contains(err.Error(), "metrics listen") {
		t.Errorf("run error = %q, want it to name the metrics listen", err)
	}

	if _, dialErr := net.DialTimeout("tcp", cfg.addr, 250*time.Millisecond); dialErr == nil {
		t.Error("the quiz listener stayed open after run failed")
	}
}
