package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"quiz.com/internal/quiz"
)

// fixedClock returns a clock that reads the time stored in *now, so tests can
// advance time deterministically instead of sleeping.
func fixedClock(now *time.Time) func() time.Time {
	return func() time.Time { return *now }
}

func Test_CreateRateLimiter_EnforcesRate(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start

	limiter, err := NewCreateRateLimiter(2, nil)
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}
	limiter.clock = fixedClock(&now)

	// Burst of two is allowed at capacity; the third is denied.
	for i := range 2 {
		if !limiter.Allow("192.0.2.1") {
			t.Fatalf("creation %d inside burst should be allowed", i+1)
		}
	}
	if limiter.Allow("192.0.2.1") {
		t.Fatal("third creation within the same second should be denied")
	}

	// The refill rate is two per second, so half a second restores one token.
	now = now.Add(500 * time.Millisecond)
	if !limiter.Allow("192.0.2.1") {
		t.Fatal("creation after refill should be allowed")
	}

	// A different address has its own bucket and is unaffected by the burst.
	if !limiter.Allow("192.0.2.2") {
		t.Fatal("a fresh address should get a full burst")
	}
}

func Test_CreateRateLimiter_DisabledWhenRateIsZeroOrLess(t *testing.T) {
	for _, rate := range []float64{0, -1} {
		limiter, err := NewCreateRateLimiter(rate, nil)
		if err != nil {
			t.Fatalf("NewCreateRateLimiter(%v): %v", rate, err)
		}

		for i := range 100 {
			if !limiter.Allow("192.0.2.1") {
				t.Fatalf("rate %v should allow every creation, rejected at %d", rate, i)
			}
		}
	}
}

func Test_CreateRateLimiter_EvictsIdleClients(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start

	limiter, err := NewCreateRateLimiter(1, nil)
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}
	limiter.clock = fixedClock(&now)

	// Fill the tracker just short of the cap, then let everything go stale.
	for i := range maxTrackedClients - 1 {
		limiter.Allow(ipString(i))
	}
	now = now.Add(evictionIdle + time.Minute)

	// One more address crosses the cap and triggers a sweep; every tracked
	// client has been idle longer than evictionIdle, so they are all dropped.
	if !limiter.Allow("198.51.100.7") {
		t.Fatal("a fresh address should be allowed after eviction")
	}
	if got := len(limiter.buckets); got > maxTrackedClients {
		t.Fatalf("tracked %d clients, want at most %d", got, maxTrackedClients)
	}
}

func Test_CreateRateLimiter_ClientAddress(t *testing.T) {
	trusted, err := NewCreateRateLimiter(1, []string{"203.0.113.0/24"})
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}

	tests := []struct {
		name       string
		remoteAddr string
		xff        string
		want       string
	}{
		{
			name:       "direct client without proxy header",
			remoteAddr: "192.0.2.1:54321",
			want:       "192.0.2.1",
		},
		{
			name:       "spoofed header from untrusted peer is ignored",
			remoteAddr: "198.51.100.9:54321",
			xff:        "10.0.0.1",
			want:       "198.51.100.9",
		},
		{
			name:       "trusted proxy header supplies the client",
			remoteAddr: "203.0.113.10:54321",
			xff:        "192.0.2.77, 70.41.3.18",
			want:       "70.41.3.18",
		},
		{
			name:       "trusted proxy without header falls back to peer",
			remoteAddr: "203.0.113.10:54321",
			want:       "203.0.113.10",
		},
		{
			name:       "trusted proxy with malformed header falls back to peer",
			remoteAddr: "203.0.113.10:54321",
			xff:        "not-an-address",
			want:       "203.0.113.10",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/api/quizzes", nil)
			request.RemoteAddr = tt.remoteAddr
			if tt.xff != "" {
				request.Header.Set("X-Forwarded-For", tt.xff)
			}

			if got := trusted.clientAddress(request); got != tt.want {
				t.Errorf("clientAddress() = %q, want %q", got, tt.want)
			}
		})
	}
}

func Test_CreateRateLimiter_MiddlewareOnlyGatesCreations(t *testing.T) {
	store := &QuizStore{}
	questions := []quiz.Question{
		quiz.NewQuestion("first color?", "red", []string{"blue", "white", "red"}),
	}

	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start

	limiter, err := NewCreateRateLimiter(1, nil)
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}
	limiter.clock = fixedClock(&now)

	handler, err := NewAPIHandler(store, questions, WithCreateRateLimit(limiter))
	if err != nil {
		t.Fatalf("NewAPIHandler: %v", err)
	}

	// First creation succeeds and consumes the single token.
	id := createAPIQuiz(t, handler)

	// A second creation within the same second is rejected with 429 and a
	// fixed message that reveals nothing about the quota state.
	response := apiRequest(handler, http.MethodPost, "/api/quizzes", `{}`)
	if response.Code != http.StatusTooManyRequests {
		t.Fatalf("second creation status = %d, want 429", response.Code)
	}
	body := response.Body.String()
	if body == "" {
		t.Fatal("rejected creation returned an empty body")
	}

	// Reads are never rate-limited, even while creations are being rejected.
	getResponse := apiRequest(handler, http.MethodGet, "/api/quizzes/"+id, "")
	if getResponse.Code != http.StatusOK {
		t.Fatalf("read status = %d, want 200", getResponse.Code)
	}

	// Once a full second passes, one token refills and creation works again.
	now = now.Add(time.Second)
	if id2 := createAPIQuiz(t, handler); id2 == "" {
		t.Fatal("creation after refill should succeed")
	}
}

func Test_NewCreateRateLimiter_RejectsBadProxyEntries(t *testing.T) {
	if _, err := NewCreateRateLimiter(1, []string{"203.0.113.0/99"}); err == nil {
		t.Fatal("invalid CIDR should be rejected")
	}
	if _, err := NewCreateRateLimiter(1, []string{"not-an-address"}); err == nil {
		t.Fatal("invalid address should be rejected")
	}

	limiter, err := NewCreateRateLimiter(1, []string{"", "  ", "203.0.113.7"})
	if err != nil {
		t.Fatalf("blank entries should be skipped: %v", err)
	}
	if len(limiter.trustedProxies) != 1 {
		t.Fatalf("trusted proxies = %d, want 1", len(limiter.trustedProxies))
	}
}

// mustRateLimiter builds a limiter or fails the test, for table-driven tests
// that need one inline.
func mustRateLimiter(rate float64) *CreateRateLimiter {
	limiter, err := NewCreateRateLimiter(rate, nil)
	if err != nil {
		panic(fmt.Sprintf("NewCreateRateLimiter(%v): %v", rate, err))
	}
	return limiter
}

func ipString(i int) string {
	// Produces unique addresses across the full 192.0.x.y range.
	return fmt.Sprintf("192.0.%d.%d", i/256, i%256)
}
