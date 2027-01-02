package web

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func Test_ServeShutsDownWhenContextIsCancelled(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	handler := newTestHandler(t, &MemoryStore{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	served := make(chan error, 1)
	go func() { served <- Serve(ctx, ln, handler, 0) }()

	response, err := http.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}

	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want %d", response.StatusCode, http.StatusOK)
	}

	cancel()

	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("Serve = %v, want nil", err)
		}

	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the context was cancelled")
	}

	if _, err := http.Get("http://" + ln.Addr().String() + "/"); err == nil {
		t.Error("server still accepts requests after shutdown")
	}
}

func Test_HandlerServesAPIAndHTML(t *testing.T) {
	handler := newTestHandler(t, &MemoryStore{})

	created := apiRequest(handler, http.MethodPost, "/api/quizzes", "")
	if created.Code != http.StatusCreated {
		t.Fatalf("POST /api/quizzes status = %d, want %d; body %s", created.Code, http.StatusCreated, created.Body)
	}

	assertJSONContentType(t, created)
	if id := decodeState(t, created).Id; id == "" {
		t.Error("created quiz has no ID")
	}

	page := getPage(handler, "/")
	if page.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want %d", page.Code, http.StatusOK)
	}

	if got := page.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Errorf("GET / Content-Type = %q, want text/html", got)
	}

	// unknown path under /api gets the API's JSON 404, not the HTML one.
	assertAPIError(t, apiRequest(handler, http.MethodGet, "/api/nope", ""), http.StatusNotFound)
}

func Test_HandlerKeepsQuizIDOutOfLog(t *testing.T) {
	logged := captureLog(t)
	handler := newTestHandler(t, &MemoryStore{})
	id := createAPIQuiz(t, handler)

	requests := []struct {
		method, target, body string
		wantStatus           int
	}{
		{http.MethodPost, "/api/quizzes/" + id + "/answers", `{"answer":`, http.StatusBadRequest},
		{http.MethodGet, "/api/quizzes/" + strings.ToUpper(id), "", http.StatusBadRequest},
		{http.MethodPost, "/api/quizzes/" + id + "/answers", `{"answer":1}`, http.StatusBadRequest},
	}
	for _, r := range requests {
		assertAPIError(t, apiRequest(handler, r.method, r.target, r.body), r.wantStatus)
	}

	if logged.Len() == 0 {
		t.Fatal("nothing was logged for the rejected requests")
	}

	if strings.Contains(strings.ToLower(logged.String()), id) {
		t.Errorf("log %q contains the quiz ID", logged.String())
	}
}

func newTestHandler(t *testing.T, store *MemoryStore) http.Handler {
	t.Helper()
	handler, err := NewHandler(store, apiTestQuestions)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	return handler
}

func Test_ServeClosesConnectionsWhenShutdownTimesOut(t *testing.T) {
	previous := shutdownTimeout
	shutdownTimeout = 100 * time.Millisecond
	t.Cleanup(func() { shutdownTimeout = previous })

	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	hang := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	served := make(chan error, 1)
	go func() { served <- Serve(ctx, ln, hang, 0) }()

	requestErr := make(chan error, 1)
	go func() {
		response, err := http.Get("http://" + ln.Addr().String() + "/")
		if err == nil {
			response.Body.Close()
		}
		requestErr <- err
	}()

	<-started
	cancel()

	select {
	case err := <-served:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Serve = %v, want a wrapped context.DeadlineExceeded", err)
		}

	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the shutdown timeout")
	}

	// The stuck request's connection is closed rather than left open.
	select {
	case err := <-requestErr:
		if err == nil {
			t.Error("request completed, want its connection closed")
		}

	case <-time.After(5 * time.Second):
		t.Error("the stuck request's connection is still open")
	}
}
