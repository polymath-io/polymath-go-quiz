package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"quiz.com/internal/api"
	"quiz.com/internal/quiz"
	"quiz.com/internal/web"
)

// Test_SmokeRun is a short end-to-end run of the tool against a real server
// built in-process. The full thousand-user test takes minutes, so CI uses this
// instead: a handful of users for a couple of seconds, checked for clean
// completion rather than throughput.
func Test_SmokeRun(t *testing.T) {
	questions := []quiz.Question{
		quiz.NewQuestion("first color?", "red", []string{"blue", "white", "red"}),
		quiz.NewQuestion("second color?", "blue", []string{"blue", "white", "red"}),
	}

	var store web.MemoryStore

	handler, err := web.NewHandler(&store, questions)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	report, err := runLoad(ctx, loadConfig{BaseURL: server.URL, Users: 8, Duration: 2 * time.Second})
	if err != nil {
		t.Fatalf("runLoad: %v", err)
	}

	if report.Failed {
		t.Fatalf("run failed: %d errors, samples: %v", report.ErrorCount, report.ErrorSamples)
	}
	if report.Requests < 8*2 {
		t.Fatalf("only %d requests recorded, want at least one create and answer per user", report.Requests)
	}
	if report.Cycles == 0 {
		t.Fatal("no quiz cycles completed in two seconds")
	}

	for key, count := range report.StatusCounts {
		switch key {
		case "create:201", "answer:200", "restart:200":
			if count == 0 {
				t.Errorf("expected some %s responses", key)
			}
		default:
			t.Errorf("unexpected status %s with %d hits", key, count)
		}
	}

	if report.LatencyP99 <= 0 || report.MaxLatency < report.LatencyP50 {
		t.Errorf("latency stats look wrong: p50=%s p99=%s max=%s", report.LatencyP50, report.LatencyP99, report.MaxLatency)
	}
}

// Test_RunLoad_RejectsBadConfig checks the harness refuses nonsense settings.
func Test_RunLoad_RejectsBadConfig(t *testing.T) {
	if _, err := runLoad(context.Background(), loadConfig{BaseURL: "http://127.0.0.1:1", Users: 0, Duration: time.Second}); err == nil {
		t.Error("expected an error for zero users")
	}
	if _, err := runLoad(context.Background(), loadConfig{BaseURL: "http://127.0.0.1:1", Users: 1, Duration: 0}); err == nil {
		t.Error("expected an error for zero duration")
	}
}

// Test_Percentile pins the nearest-rank rounding used by the report.
func Test_Percentile(t *testing.T) {
	samples := []time.Duration{
		1 * time.Millisecond, 2 * time.Millisecond, 3 * time.Millisecond,
		4 * time.Millisecond, 5 * time.Millisecond,
	}

	tests := []struct {
		p    float64
		want time.Duration
	}{
		{0.50, 3 * time.Millisecond},
		{0.95, 5 * time.Millisecond},
		{0.99, 5 * time.Millisecond},
	}

	for _, tt := range tests {
		if got := percentile(samples, tt.p); got != tt.want {
			t.Errorf("percentile(%v, %.2f) = %s, want %s", samples, tt.p, got, tt.want)
		}
	}

	if got := percentile(nil, 0.99); got != 0 {
		t.Errorf("percentile of empty slice = %s, want 0", got)
	}
}

// countingListener records how many TCP connections were accepted, so a test
// can tell connection reuse from one-shot handshakes.
type countingListener struct {
	inner net.Listener
	count *atomic.Int64
}

func (l *countingListener) Accept() (net.Conn, error) {
	conn, err := l.inner.Accept()
	if err == nil {
		l.count.Add(1)
	}
	return conn, err
}

func (l *countingListener) Close() error   { return l.inner.Close() }
func (l *countingListener) Addr() net.Addr { return l.inner.Addr() }

// Test_RunLoadFailsWhenNothingCompleted pins that a run measuring nothing is a
// failure, not a pass: if the server never answers — wrong address, hung
// process, everything cancelled before a response lands — the report has zero
// requests and zero recorded errors, and exiting 0 would hide it.
func Test_RunLoadFailsWhenNothingCompleted(t *testing.T) {
	// Every request hangs until released, far past the test's short duration,
	// so no call can complete; the workers give up when the context is
	// cancelled and cleanup releases the handlers before shutting down.
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	report, err := runLoad(ctx, loadConfig{BaseURL: server.URL, Users: 2, Duration: 300 * time.Millisecond})
	if err != nil {
		t.Fatalf("runLoad: %v", err)
	}
	if report.Requests != 0 || report.ErrorCount != 0 {
		t.Fatalf("expected a run with nothing completed to record no requests and no errors, got %d requests / %d errors", report.Requests, report.ErrorCount)
	}
	if !report.Failed {
		t.Fatal("a run with zero completed requests should fail")
	}
}

// Test_RunLoadReusesConnections checks that many users talking to one host do
// not open a connection per request. The load tool's transport must keep an
// idle pool at least as large as the user count, so each worker's connection
// survives between its requests instead of being discarded and re-handshaked.
func Test_RunLoadReusesConnections(t *testing.T) {
	questions := []quiz.Question{
		quiz.NewQuestion("first color?", "red", []string{"blue", "white", "red"}),
		quiz.NewQuestion("second color?", "blue", []string{"blue", "white", "red"}),
	}

	var store web.MemoryStore
	store.MaxPerAddress = -1 // unlimited open quizzes per address; this test measures connection reuse, not the app caps
	handler, err := web.NewHandler(&store, questions)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var accepted atomic.Int64
	server := &http.Server{Handler: handler}
	go server.Serve(&countingListener{inner: ln, count: &accepted})
	t.Cleanup(func() {
		server.Close()
		ln.Close()
	})

	const users = 64
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	report, err := runLoad(ctx, loadConfig{BaseURL: "http://" + ln.Addr().String(), Users: users, Duration: 1500 * time.Millisecond})
	if err != nil {
		t.Fatalf("runLoad: %v", err)
	}
	if report.Failed {
		t.Fatalf("run failed: %d errors, samples: %v", report.ErrorCount, report.ErrorSamples)
	}
	if report.Requests < users {
		t.Fatalf("only %d requests recorded across %d users", report.Requests, users)
	}

	got := int(accepted.Load())
	if got > 2*users+32 {
		t.Fatalf("%d TCP connections accepted for %d requests — connections are not being reused (want at most ~%d)", got, report.Requests, 2*users+32)
	}
}

// Test_CallTreatsDeadlineCutMidBodyAsNotAFailure reproduces the gap polyAI-1
// flagged: a deadline that hits after response headers arrive but before the
// body finishes reading surfaces from io.ReadAll, not from client.Do. The call
// must return the context error and record no failure, so a normal shutdown of
// a run does not report RESULT: FAIL for in-flight requests.
func Test_CallTreatsDeadlineCutMidBodyAsNotAFailure(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A complete body, flushed and then left un-terminated: the client's
		// ReadAll waits for EOF that never comes until release.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"x","phase":"InProgress"}`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-release
	}))

	client := newAPIClient(server.URL, 1, &stats{})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := client.call(ctx, "cut", http.MethodGet, "/quiz/x", nil, func(api.QuizState) error { return nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("call() error = %v, want context.DeadlineExceeded", err)
	}

	// Let the handler finish before Close waits for outstanding requests.
	close(release)
	server.Close()

	if report := client.stats.report(); report.ErrorCount != 0 {
		t.Fatalf("deadline-cut body read recorded %d errors (%v), want none", report.ErrorCount, report.ErrorSamples)
	}
}

// Test_NewAPIClientSizesIdlePoolForUsers pins the transport configuration
// behind connection reuse: a pool big enough that every user's connection can
// stay idle between their requests. Without it, runs above the default limit
// churn sockets on nearly every request.
func Test_NewAPIClientSizesIdlePoolForUsers(t *testing.T) {
	const users = 512

	client := newAPIClient("http://example.test/", users, &stats{})

	transport, ok := client.client.Transport.(*http.Transport)
	if !ok {
		t.Fatal("client transport is not an explicit *http.Transport")
	}
	if transport.MaxIdleConnsPerHost < users {
		t.Errorf("MaxIdleConnsPerHost = %d, want at least %d", transport.MaxIdleConnsPerHost, users)
	}
	if transport.MaxIdleConns < users {
		t.Errorf("MaxIdleConns = %d, want at least %d", transport.MaxIdleConns, users)
	}
	if client.baseURL != "http://example.test" {
		t.Errorf("baseURL = %q, want the trailing slash stripped", client.baseURL)
	}
}
