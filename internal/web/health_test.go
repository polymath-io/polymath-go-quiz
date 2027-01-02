package web

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// getStatus GETs url and returns its status code, reading the body to the end
// first: connections left half-read would drag the shutdown out.
func getStatus(t *testing.T, url string) int {
	t.Helper()

	response, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()

	return response.StatusCode
}

func waitForStatus(t *testing.T, url string, want int) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if getStatus(t, url) == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("GET %s never returned %d", url, want)
}

func Test_ServeKeepsServingDuringShutdownDelay(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	store := &MemoryStore{MaxSessions: 1}
	base, err := NewHandler(store, apiTestQuestions)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	handler := WithHealth(ctx, base)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	baseURL := "http://" + ln.Addr().String()

	served := make(chan error, 1)
	go func() { served <- Serve(ctx, ln, handler, 500*time.Millisecond) }()

	// A full store must not affect readiness: one live quiz fills the single
	// slot and the next creation is refused, yet readyz stays ok.
	if got := apiRequest(handler, http.MethodPost, "/api/quizzes", "").Code; got != http.StatusCreated {
		t.Fatalf("first POST /api/quizzes = %d, want 201", got)
	}
	if got := apiRequest(handler, http.MethodPost, "/api/quizzes", "").Code; got != http.StatusServiceUnavailable {
		t.Errorf("second POST /api/quizzes with a full store = %d, want 503", got)
	}

	waitForStatus(t, baseURL+"/healthz", http.StatusOK)
	if got := getStatus(t, baseURL+"/readyz"); got != http.StatusOK {
		t.Errorf("GET /readyz before cancel = %d, want 200", got)
	}
	if got := getStatus(t, baseURL+"/"); got != http.StatusOK {
		t.Errorf("GET / before cancel = %d, want 200", got)
	}

	start := time.Now()
	cancel()

	// During the delay readiness reports shutting down; health and the page
	// keep answering 200.
	if got := getStatus(t, baseURL+"/readyz"); got != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz after cancel = %d, want 503", got)
	}
	if got := getStatus(t, baseURL+"/healthz"); got != http.StatusOK {
		t.Errorf("GET /healthz after cancel = %d, want 200", got)
	}
	if got := getStatus(t, baseURL+"/"); got != http.StatusOK {
		t.Errorf("GET / after cancel = %d, want 200", got)
	}

	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("Serve = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the shutdown delay")
	}

	if elapsed := time.Since(start); elapsed < 450*time.Millisecond {
		t.Errorf("shutdown finished after %v, want at least the 500ms delay", elapsed)
	}
}
