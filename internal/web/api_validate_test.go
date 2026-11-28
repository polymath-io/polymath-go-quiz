package web

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func Test_APIValidatesRequests(t *testing.T) {
	// padded is a valid answer padded with an extra property to exactly n
	// bytes. The spec allows extra properties.
	padded := func(n int) string {
		const head, tail = `{"answer":"red","pad":"`, `"}`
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
			contentType: "application/json; charset=utf-8", body: `{"answer":"red"}`, wantStatus: http.StatusOK},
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
			var logged bytes.Buffer
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })

			handler := newTestAPIHandler(t, &QuizStore{}, apiTestQuestions)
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
			handler := newTestAPIHandler(t, &QuizStore{}, apiTestQuestions)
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
