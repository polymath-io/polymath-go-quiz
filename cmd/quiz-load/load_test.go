package main

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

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

	var store web.QuizStore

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
