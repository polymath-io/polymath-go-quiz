package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"quiz.com/internal/quiz"
)

// newMetricsTestServer wires the real handler chain — pages and API behind
// WithHealth, then the metrics middleware — exactly as main.go composes it.
func newMetricsTestServer(t *testing.T, createRateLimit float64) (*httptest.Server, *prometheus.Registry) {

	store := &QuizStore{}
	questions, err := quiz.DefaultQuestions()
	if err != nil {
		t.Fatal(err)
	}
	limiter, err := NewCreateRateLimiter(createRateLimit, nil)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(store, questions, WithCreateRateLimit(limiter))
	if err != nil {
		t.Fatal(err)
	}

	reg := prometheus.NewRegistry()
	metrics, err := NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(metrics.Middleware(WithHealth(context.Background(), handler)))
	t.Cleanup(srv.Close)
	return srv, reg
}

// requestSeries returns quiz_http_requests_total samples as "label=value" keys.
func requestSeries(t *testing.T, reg *prometheus.Registry) map[string]float64 {

	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}

	out := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "quiz_http_requests_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := make([]string, 0, len(metric.GetLabel()))
			for _, pair := range metric.GetLabel() {
				labels = append(labels, pair.GetName()+"="+pair.GetValue())
			}
			out[strings.Join(labels, " ")] = metric.GetCounter().GetValue()
		}
	}
	return out
}

func do(t *testing.T, srv *httptest.Server, method, path string, body []byte) int {
	t.Helper()

	req, err := http.NewRequest(method, srv.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// TestMetricsCountOperationsIncludingRejections proves a validator 400 is
// counted under its own operation, labelled with the spec's placeholder path and
// never the malformed ID from the URL.
func TestMetricsCountOperationsIncludingRejections(t *testing.T) {
	srv, reg := newMetricsTestServer(t, 1000)

	if got := do(t, srv, "POST", "/api/quizzes", []byte(`{}`)); got != 201 {
		t.Fatalf("create got %d, want 201", got)
	}

	badID := "abc123not-a-quiz-id"
	if got := do(t, srv, "GET", "/api/quizzes/"+badID, nil); got != 400 {
		t.Fatalf("bad ID got %d, want 400", got)
	}

	series := requestSeries(t, reg)
	if series["route=POST /api/quizzes status=201"] != 1 {
		t.Errorf("create not counted: %v", series)
	}
	if series["route=GET /api/quizzes/{quizId} status=400"] != 1 {
		t.Errorf("bad-ID 400 not counted under its operation: %v", series)
	}
	for key := range series {
		if strings.Contains(key, badID) {
			t.Errorf("series leaks the quiz ID: %s", key)
		}
	}

	// Buckets must resolve sub-millisecond latency so a normal p99 is readable.
	if durationBuckets[3] > 0.001 || len(durationBuckets) < 8 {
		t.Error("duration buckets must reach below one millisecond")
	}
}

// TestMetricsCountsRateLimitedCreations proves a 429 is counted even though no
// handler ever ran.
func TestMetricsCountsRateLimitedCreations(t *testing.T) {
	srv, reg := newMetricsTestServer(t, 1)

	var limited int
	for range 5 {
		if do(t, srv, "POST", "/api/quizzes", []byte(`{}`)) == 429 {
			limited++
		}
	}
	if limited == 0 {
		t.Fatal("never saw a 429")
	}

	series := requestSeries(t, reg)
	if series["route=POST /api/quizzes status=429"] != float64(limited) {
		t.Errorf("429s not counted under the create route: %v", series)
	}
}

// TestMetricsRandomInputDoesNotGrowSeries hammers the server with 100 random
// paths and methods; distinct series must stay at a handful, leak no token.
// The cap is 7 because the fixed labels this exercise can produce are known:
// from the junk loop, {quizId} validation rejects plus the /api/ prefix's 404
// and 405 answers and the root catch-all's 404; the three page requests below
// add exactly one labelled route each. Anything beyond that means a label grew.
func TestMetricsRandomInputDoesNotGrowSeries(t *testing.T) {
	srv, reg := newMetricsTestServer(t, 1000)

	methods := []string{"GET", "POST", "PUT", "DELETE", "FOO"}
	for i := range 100 {
		token := fmt.Sprintf("junk%d", i)
		path := []string{"/api/quizzes/" + token, "/" + token, "/api/" + token}[i%3]
		do(t, srv, methods[i%len(methods)], path, nil)
	}

	// Page, script and health requests must carry their own pattern now that the
	// middleware reads it from the request the muxes matched on.
	pages := map[string]string{"/": "GET /{$}", "/quiz.js": "GET /quiz.js", "/healthz": "GET /healthz"}
	for path := range pages {
		if do(t, srv, "GET", path, nil) != 200 {
			t.Fatalf("page request %s did not succeed", path)
		}
	}

	series := requestSeries(t, reg)
	for path, want := range pages {
		key := "route=" + want + " status=200"
		if series[key] != 1 {
			t.Errorf("page request %s not labelled %q: %v", path, key, series)
		}
	}
	if len(series) > 7 {
		t.Errorf("random input created %d series: %v", len(series), series)
	}
	for key := range series {
		if strings.Contains(key, "junk") {
			t.Errorf("series leaks visitor input: %s", key)
		}
	}
}

// TestMetricsServerServeAndShutdown checks the endpoint serves scrapes, drops a
// silent client instead of letting it pin a slot, and shuts down on cancellation.
func TestMetricsServerServeAndShutdown(t *testing.T) {
	original := metricsReadHeaderTimeout
	metricsReadHeaderTimeout = 100 * time.Millisecond
	t.Cleanup(func() { metricsReadHeaderTimeout = original })

	reg := prometheus.NewRegistry()
	metrics, err := NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewMetricsServer("127.0.0.1:0", metrics.Handler())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()

	resp, err := http.Get("http://" + server.ln.Addr().String() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("scrape got %d", resp.StatusCode)
	}

	conn, err := net.DialTimeout("tcp", server.ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("silent client: want EOF after header timeout, got %v", err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Errorf("Serve after cancel returned %v, want nil", err)
	}
}
