package web

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"quiz.com/internal/api"
)

func Test_APIValidatesRequests(t *testing.T) {
	// padded is a valid answer padded with an extra property to exactly n
	// bytes. The spec allows extra properties.
	padded := func(n int) string {
		const head, tail = `{"answer":"red","questionNumber":1,"pad":"`, `"}`
		return head + strings.Repeat("x", n-len(head)-len(tail)) + tail
	}

	const json = "application/json"
	tests := []struct {
		name        string
		method      string
		target      string // "{id}" is the quiz ID, "{ID}" the same ID uppercased
		contentType string
		body        string
		chunked     bool // send the body without a Content-Length
		wantStatus  int
		wantMessage string // checked unless the request succeeds
		wantAllow   string
	}{
		// The spec's routes, checked before anything else.
		{name: "valid request passes", method: http.MethodGet, target: "/api/quizzes/{id}", wantStatus: http.StatusOK},
		{name: "unknown path", method: http.MethodGet, target: "/api/unknown", wantStatus: http.StatusNotFound, wantMessage: "not found"},
		{name: "path outside the API", method: http.MethodGet, target: "/quizzes", wantStatus: http.StatusNotFound, wantMessage: "not found"},
		{name: "wrong method on quizzes", method: http.MethodGet, target: "/api/quizzes",
			wantStatus: http.StatusMethodNotAllowed, wantMessage: "method not allowed", wantAllow: "POST"},
		{name: "wrong method on a quiz", method: http.MethodDelete, target: "/api/quizzes/{id}",
			wantStatus: http.StatusMethodNotAllowed, wantMessage: "method not allowed", wantAllow: "GET"},
		{name: "wrong method on answers", method: http.MethodGet, target: "/api/quizzes/{id}/answers",
			wantStatus: http.StatusMethodNotAllowed, wantMessage: "method not allowed", wantAllow: "POST"},

		// The quiz ID must be a lowercase UUID v4.
		{name: "uppercase quiz ID on get", method: http.MethodGet, target: "/api/quizzes/{ID}",
			wantStatus: http.StatusBadRequest, wantMessage: "invalid quiz ID"},
		{name: "uppercase quiz ID on answers", method: http.MethodPost, target: "/api/quizzes/{ID}/answers",
			contentType: json, body: `{"answer":"red"}`, wantStatus: http.StatusBadRequest, wantMessage: "invalid quiz ID"},
		{name: "uppercase quiz ID on restart", method: http.MethodPost, target: "/api/quizzes/{ID}/restart",
			wantStatus: http.StatusBadRequest, wantMessage: "invalid quiz ID"},
		{name: "quiz ID that is not version 4", method: http.MethodGet, target: "/api/quizzes/00000000-0000-1000-8000-000000000000",
			wantStatus: http.StatusBadRequest, wantMessage: "invalid quiz ID"},
		{name: "quiz ID that is not a UUID", method: http.MethodGet, target: "/api/quizzes/not-a-uuid",
			wantStatus: http.StatusBadRequest, wantMessage: "invalid quiz ID"},

		// The answer body.
		{name: "answer missing", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			contentType: json, body: `{}`, wantStatus: http.StatusBadRequest, wantMessage: "invalid request body"},
		{name: "answer not a string", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			contentType: json, body: `{"answer":1}`, wantStatus: http.StatusBadRequest, wantMessage: "invalid request body"},
		{name: "body not an object", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			contentType: json, body: `"red"`, wantStatus: http.StatusBadRequest, wantMessage: "invalid request body"},
		{name: "body empty", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			contentType: json, wantStatus: http.StatusBadRequest, wantMessage: "invalid request body"},
		{name: "data after the JSON value", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			contentType: json, body: `{"answer":"red"} {}`, wantStatus: http.StatusBadRequest, wantMessage: "invalid request body"},

		// The content type of a body.
		{name: "JSON with a charset", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			contentType: "application/json; charset=utf-8", body: `{"answer":"red","questionNumber":1}`, wantStatus: http.StatusOK},
		{name: "plain text body", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			contentType: "text/plain", body: `{"answer":"red"}`,
			wantStatus: http.StatusUnsupportedMediaType, wantMessage: "request body must be application/json"},
		{name: "form body", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			contentType: "application/x-www-form-urlencoded", body: `answer=red`,
			wantStatus: http.StatusUnsupportedMediaType, wantMessage: "request body must be application/json"},
		{name: "no content type", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			body: `{"answer":"red"}`, wantStatus: http.StatusUnsupportedMediaType, wantMessage: "request body must be application/json"},
		{name: "malformed content type", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			contentType: "application/", body: `{"answer":"red"}`,
			wantStatus: http.StatusUnsupportedMediaType, wantMessage: "request body must be application/json"},
		{name: "content type ignored without a body", method: http.MethodPost, target: "/api/quizzes/{id}/restart",
			contentType: "text/plain", body: "ignored", wantStatus: http.StatusOK},

		// The body size limit.
		{name: "body at the limit", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			contentType: json, body: padded(maxAPIBodyBytes), wantStatus: http.StatusOK},
		{name: "body over the limit", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			contentType: json, body: padded(maxAPIBodyBytes + 1),
			wantStatus: http.StatusRequestEntityTooLarge, wantMessage: "request body is too large"},
		{name: "chunked body over the limit", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			contentType: json, body: padded(maxAPIBodyBytes + 1), chunked: true,
			wantStatus: http.StatusRequestEntityTooLarge, wantMessage: "request body is too large"},
		{name: "limit applies without a declared body", method: http.MethodPost, target: "/api/quizzes",
			body:       strings.Repeat("x", maxAPIBodyBytes+1),
			wantStatus: http.StatusRequestEntityTooLarge, wantMessage: "request body is too large"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logged := captureLog(t)

			handler := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions)
			id := createAPIQuiz(t, handler)
			target := strings.NewReplacer("{id}", id, "{ID}", strings.ToUpper(id)).Replace(tt.target)

			var body io.Reader = strings.NewReader(tt.body)
			if tt.chunked {
				body = io.MultiReader(body) // hides the length from NewRequest
			}
			request := httptest.NewRequest(tt.method, target, body)
			if tt.contentType != "" {
				request.Header.Set("Content-Type", tt.contentType)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)

			if tt.wantMessage == "" {
				if response.Code != tt.wantStatus {
					t.Fatalf("status = %d, want %d; body %s", response.Code, tt.wantStatus, response.Body)
				}
			} else if got := assertAPIError(t, response, tt.wantStatus); got != tt.wantMessage {
				t.Errorf("message = %q, want %q", got, tt.wantMessage)
			}
			if got := response.Header().Get("Allow"); got != tt.wantAllow {
				t.Errorf("Allow = %q, want %q", got, tt.wantAllow)
			}
			if strings.Contains(strings.ToLower(logged.String()), id) {
				t.Errorf("log %q contains the quiz ID", logged.String())
			}
		})
	}
}

// A rejected request must not change the quiz.
func Test_APIRejectedAnswerLeavesQuizUnchanged(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		body        string
	}{
		{name: "invalid body", contentType: "application/json", body: `{"answer":1}`},
		{name: "wrong content type", contentType: "text/plain", body: `{"answer":"red"}`},
		{name: "too large", contentType: "application/json",
			body: `{"answer":"red","pad":"` + strings.Repeat("x", maxAPIBodyBytes) + `"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions)
			id := createAPIQuiz(t, handler)

			request := httptest.NewRequest(http.MethodPost, "/api/quizzes/"+id+"/answers", strings.NewReader(tt.body))
			request.Header.Set("Content-Type", tt.contentType)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code == http.StatusOK {
				t.Fatalf("status = %d, want an error", response.Code)
			}

			assertState(t, getAPIQuiz(t, handler, id), initialState)
		})
	}
}

// Test_APIBodyLimitOnRealServer sends raw requests through a real net/http
// server, which the recorder-based tests skip, so its parsing of
// Content-Length and Transfer-Encoding is covered too.
func Test_APIBodyLimitOnRealServer(t *testing.T) {
	answer := `{"answer":"red","questionNumber":1}`
	tooLarge := `{"answer":"red","questionNumber":1,"pad":"` + strings.Repeat("x", maxAPIBodyBytes) + `"}`

	tests := []struct {
		name        string
		suffix      string   // path after the quiz ID, "/answers" if empty
		headers     []string // after Host and Content-Type
		body        string   // sent as is, so chunked bodies must be encoded
		wantStatus  int
		wantMessage string // checked when the API, not net/http, answers
	}{
		{name: "known length", headers: []string{contentLength(answer)}, body: answer,
			wantStatus: http.StatusOK},
		{name: "chunked", headers: []string{"Transfer-Encoding: chunked"}, body: chunked(answer),
			wantStatus: http.StatusOK},
		{name: "known length over the limit", headers: []string{contentLength(tooLarge)}, body: tooLarge,
			wantStatus: http.StatusRequestEntityTooLarge, wantMessage: "request body is too large"},
		{name: "chunked over the limit", headers: []string{"Transfer-Encoding: chunked"}, body: chunked(tooLarge),
			wantStatus: http.StatusRequestEntityTooLarge, wantMessage: "request body is too large"},
		// Operations without a declared body are limited too.
		{name: "restart: known length over the limit", suffix: "/restart",
			headers: []string{contentLength(tooLarge)}, body: tooLarge,
			wantStatus: http.StatusRequestEntityTooLarge, wantMessage: "request body is too large"},
		{name: "restart: chunked over the limit", suffix: "/restart",
			headers: []string{"Transfer-Encoding: chunked"}, body: chunked(tooLarge),
			wantStatus: http.StatusRequestEntityTooLarge, wantMessage: "request body is too large"},
		{name: "restart: chunked within the limit", suffix: "/restart",
			headers: []string{"Transfer-Encoding: chunked"}, body: chunked(answer),
			wantStatus: http.StatusOK},
		// With both headers, net/http follows RFC 9112: chunked wins and
		// Content-Length is dropped, so a small Content-Length cannot sneak a
		// large body past the limit.
		{name: "both Content-Length and chunked",
			headers: []string{contentLength(answer), "Transfer-Encoding: chunked"}, body: chunked(answer),
			wantStatus: http.StatusOK},
		{name: "small Content-Length with chunked body over the limit",
			headers: []string{contentLength(answer), "Transfer-Encoding: chunked"}, body: chunked(tooLarge),
			wantStatus: http.StatusRequestEntityTooLarge, wantMessage: "request body is too large"},
		// net/http rejects these before the handler runs.
		{name: "malformed Content-Length", headers: []string{"Content-Length: 1x"}, body: answer,
			wantStatus: http.StatusBadRequest},
		{name: "negative Content-Length", headers: []string{"Content-Length: -1"}, body: answer,
			wantStatus: http.StatusBadRequest},
		{name: "conflicting Content-Length values",
			headers: []string{contentLength(answer), "Content-Length: 1"}, body: answer,
			wantStatus: http.StatusBadRequest},
		{name: "unsupported Transfer-Encoding", headers: []string{"Transfer-Encoding: gzip"}, body: answer,
			wantStatus: http.StatusNotImplemented},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions))
			t.Cleanup(server.Close)

			created, err := http.Post(server.URL+"/api/quizzes", "", nil)
			if err != nil {
				t.Fatalf("create quiz: %v", err)
			}
			var state api.QuizState
			err = json.NewDecoder(created.Body).Decode(&state)
			created.Body.Close()
			if err != nil {
				t.Fatalf("decode created quiz: %v", err)
			}

			suffix := cmp.Or(tt.suffix, "/answers")
			request := "POST /api/quizzes/" + state.Id + suffix + " HTTP/1.1\r\n" +
				"Host: quiz.test\r\nContent-Type: application/json\r\n" +
				strings.Join(append(tt.headers, ""), "\r\n") + "\r\n" + tt.body
			response := rawRoundTrip(t, server.Listener.Addr().String(), request)

			if response.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d", response.StatusCode, tt.wantStatus)
			}
			if tt.wantMessage == "" {
				return
			}
			var body api.ErrorBody
			if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
			if body.Message != tt.wantMessage {
				t.Errorf("message = %q, want %q", body.Message, tt.wantMessage)
			}
		})
	}
}

func contentLength(body string) string {
	return fmt.Sprintf("Content-Length: %d", len(body))
}

// chunked encodes body for Transfer-Encoding: chunked in 1 KiB chunks.
func chunked(body string) string {
	var encoded strings.Builder
	for len(body) > 0 {
		chunk := body[:min(len(body), 1<<10)]
		body = body[len(chunk):]
		fmt.Fprintf(&encoded, "%x\r\n%s\r\n", len(chunk), chunk)
	}
	encoded.WriteString("0\r\n\r\n")
	return encoded.String()
}

// rawRoundTrip writes request to addr as is and reads one response, with its
// body buffered so the connection can be closed.
func rawRoundTrip(t *testing.T, addr, request string) *http.Response {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}

	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write request: %v", err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	return response
}

// Test_APIValidationErrorLogRedactsClientAddressOnTimeout checks that a body
// read which times out is logged without the address of the client it timed
// out on. The underlying error carries both ends of the connection
// ("read tcp 127.0.0.1:port->127.0.0.1:port: i/o timeout"), so the log line
// must not keep them.
// lockedBuffer is a bytes.Buffer safe for concurrent writes: the server logs
// from its own goroutines while tests wait on it, which a plain buffer would
// race against under -race.
type lockedBuffer struct {
	mu     sync.Mutex
	Buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.Buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.Buffer.String()
}

func Test_APIValidationErrorLogRedactsClientAddressOnTimeout(t *testing.T) {
	var logs lockedBuffer

	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	store := &MemoryStore{}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	server := &http.Server{
		Handler:     newTestAPIHandler(t, store, apiTestQuestions),
		ReadTimeout: 150 * time.Millisecond,
		ErrorLog:    log.New(io.Discard, "", 0),
	}
	go server.Serve(listener)
	t.Cleanup(func() {
		server.Close()
		listener.Close()
	})

	// A real quiz to answer, created over ordinary HTTP first.
	response, err := (&http.Client{Timeout: 2 * time.Second}).Post(
		"http://"+listener.Addr().String()+"/api/quizzes", "", nil)
	if err != nil {
		t.Fatalf("create quiz: %v", err)
	}
	var state api.QuizState
	err = json.NewDecoder(response.Body).Decode(&state)
	response.Body.Close()
	if err != nil {
		t.Fatalf("decode created quiz: %v", err)
	}
	id := state.Id

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	fmt.Fprintf(conn, "POST /api/quizzes/%s/answers HTTP/1.1\r\nHost: test\r\n"+
		"Content-Type: application/json\r\nContent-Length: 50\r\n\r\npart", id)

	// Wait for the timeout to be processed and logged.
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(logs.String(), `reason="invalid request body"`) {
		if time.Now().After(deadline) {
			t.Fatalf("validation failure was never logged; log:\n%s", logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	logged := logs.String()
	if strings.Contains(logged, "127.0.0.1:") {
		t.Errorf("client address still in the log:\n%s", logged)
	}
	if !strings.Contains(logged, "[redacted]") {
		t.Errorf("timed out body error was not redacted:\n%s", logged)
	}
	// Redaction must not touch the useful fields: slog prints this value
	// unquoted, since it holds no characters that would need quoting.
	if !strings.Contains(logged, "route=/quizzes/{quizId}/answers") {
		t.Errorf("validation route missing from the log:\n%s", logged)
	}
}
