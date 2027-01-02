package web

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/legacy"

	"quiz.com/internal/api"
)

// Test_APIResponsesMatchSpec sends a request for every response the spec documents and checks the real response
// against the spec: the status must be documented, and the headers and JSON body must fit its schema.
// It also fails when a documented response is never produced, so the spec cannot promise a status the server never sends.
func Test_APIResponsesMatchSpec(t *testing.T) {
	spec, err := api.GetSpec()
	if err != nil {
		t.Fatalf("load spec: %v", err)
	}

	router, err := legacy.NewRouter(spec)
	if err != nil {
		t.Fatalf("build router: %v", err)
	}

	const unknown = "00000000-0000-4000-8000-000000000000"
	json := "application/json"

	tests := []struct {
		name        string
		store       *MemoryStore
		noQuestions bool // build the handler over no questions, which the store rejects
		opts        []APIOption
		prepare     func(t *testing.T, handler http.Handler, store *MemoryStore, id string)
		method      string
		target      string // {id} is replaced by the quiz's ID
		body        string
		contentType string
		wantStatus  int
	}{
		{name: "create", method: http.MethodPost, target: "/api/quizzes", wantStatus: http.StatusCreated},
		{name: "create when rate limited", opts: []APIOption{WithCreateRateLimit(mustRateLimiter(1))},
			prepare: func(t *testing.T, h http.Handler, _ *MemoryStore, _ string) { createAPIQuiz(t, h) },
			method:  http.MethodPost, target: "/api/quizzes", wantStatus: http.StatusTooManyRequests},
		{name: "create when the store is full", store: &MemoryStore{MaxSessions: 1},
			prepare: func(t *testing.T, h http.Handler, _ *MemoryStore, _ string) { createAPIQuiz(t, h) },
			method:  http.MethodPost, target: "/api/quizzes", wantStatus: http.StatusServiceUnavailable},

		{name: "create over no questions", noQuestions: true,
			method: http.MethodPost, target: "/api/quizzes", wantStatus: http.StatusInternalServerError},

		{name: "get", method: http.MethodGet, target: "/api/quizzes/{id}", wantStatus: http.StatusOK},
		{name: "get with a malformed ID", method: http.MethodGet, target: "/api/quizzes/not-an-id",
			wantStatus: http.StatusBadRequest},
		{name: "get an unknown quiz", method: http.MethodGet, target: "/api/quizzes/" + unknown,
			wantStatus: http.StatusNotFound},
		{name: "get a corrupt quiz", prepare: corruptQuiz,
			method: http.MethodGet, target: "/api/quizzes/{id}", wantStatus: http.StatusInternalServerError},

		{name: "answer", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			body: `{"answer":"red","questionNumber":1}`, contentType: json, wantStatus: http.StatusOK},
		{name: "answer without an answer", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			body: `{"questionNumber":1}`, contentType: json, wantStatus: http.StatusBadRequest},
		{name: "answer an unknown quiz", method: http.MethodPost, target: "/api/quizzes/" + unknown + "/answers",
			body: `{"answer":"red","questionNumber":1}`, contentType: json, wantStatus: http.StatusNotFound},
		{name: "answer with a stale question number", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			body: `{"answer":"red","questionNumber":2}`, contentType: json, wantStatus: http.StatusConflict},
		// The stale check comes first, so an answer that is for a question the
		// quiz has moved past and is not even an option gets 409, not 400.
		{name: "answer with a stale question number and an invalid option", method: http.MethodPost,
			target: "/api/quizzes/{id}/answers",
			body:   `{"answer":"green","questionNumber":2}`, contentType: json, wantStatus: http.StatusConflict},
		{name: "answer a finished quiz",
			prepare: func(t *testing.T, h http.Handler, _ *MemoryStore, id string) {
				submitAPIAnswers(t, h, id, []string{"red", "blue"})
			},
			method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			body: `{"answer":"red","questionNumber":2}`, contentType: json, wantStatus: http.StatusConflict},
		{name: "answer with a body that is too large", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			body: `{"answer":"` + strings.Repeat("x", maxAPIBodyBytes) + `"}`, contentType: json,
			wantStatus: http.StatusRequestEntityTooLarge},
		{name: "answer with a body that is not JSON", method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			body: `red`, contentType: "text/plain", wantStatus: http.StatusUnsupportedMediaType},
		{name: "answer on a corrupt quiz", prepare: corruptQuiz,
			method: http.MethodPost, target: "/api/quizzes/{id}/answers",
			body: `{"answer":"red","questionNumber":1}`, contentType: json, wantStatus: http.StatusInternalServerError},

		{name: "restart", method: http.MethodPost, target: "/api/quizzes/{id}/restart", wantStatus: http.StatusOK},
		{name: "restart with a malformed ID", method: http.MethodPost, target: "/api/quizzes/not-an-id/restart",
			wantStatus: http.StatusBadRequest},
		{name: "restart an unknown quiz", method: http.MethodPost, target: "/api/quizzes/" + unknown + "/restart",
			wantStatus: http.StatusNotFound},
		{name: "restart a quiz with no questions", prepare: emptyQuiz,
			method: http.MethodPost, target: "/api/quizzes/{id}/restart", wantStatus: http.StatusInternalServerError},
	}

	seen := map[string]bool{}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := tt.store
			if store == nil {
				store = &MemoryStore{}
			}

			handler := newTestAPIHandler(t, store, apiTestQuestions, tt.opts...)
			if tt.noQuestions {
				handler = newTestAPIHandler(t, store, nil, tt.opts...)
			}

			id := ""
			if strings.Contains(tt.target, "{id}") {
				id = createAPIQuiz(t, handler)
			}

			if tt.prepare != nil {
				tt.prepare(t, handler, store, id)
			}

			request := httptest.NewRequest(tt.method, strings.ReplaceAll(tt.target, "{id}", id), strings.NewReader(tt.body))
			if tt.contentType != "" {
				request.Header.Set("Content-Type", tt.contentType)
			}

			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", response.Code, tt.wantStatus, response.Body)
			}

			route, pathParams, err := findRoute(router, request)
			if err != nil {
				t.Fatalf("request does not match a route in the spec: %v", err)
			}

			input := &openapi3filter.ResponseValidationInput{
				RequestValidationInput: &openapi3filter.RequestValidationInput{
					Request:    request,
					PathParams: pathParams,
					Route:      route,
				},
				Status:  response.Code,
				Header:  response.Header(),
				Body:    io.NopCloser(bytes.NewReader(response.Body.Bytes())),
				Options: &openapi3filter.Options{IncludeResponseStatus: true},
			}

			if err := openapi3filter.ValidateResponse(context.Background(), input); err != nil {
				t.Errorf("response does not match the spec: %v\nbody: %s", err, response.Body)
			}

			seen[responseKey(route.Path, tt.method, strconv.Itoa(response.Code))] = true
		})
	}

	missing := slices.DeleteFunc(documentedResponses(spec), func(key string) bool { return seen[key] })
	if len(missing) > 0 {
		t.Errorf("documented responses never produced:\n%s", strings.Join(missing, "\n"))
	}
}

// documentedResponses lists every response the spec documents, as sorted
// "METHOD /path status" keys.
func documentedResponses(spec *openapi3.T) []string {
	var keys []string
	for path, item := range spec.Paths.Map() {
		keys = append(keys, pathResponses(path, item)...)
	}

	slices.Sort(keys)

	return keys
}

// pathResponses lists the responses of every operation on one path.
func pathResponses(path string, item *openapi3.PathItem) []string {
	var keys []string
	for method, operation := range item.Operations() {
		keys = append(keys, operationResponses(path, method, operation)...)
	}

	return keys
}

// operationResponses lists the responses of one operation.
func operationResponses(path, method string, operation *openapi3.Operation) []string {
	var keys []string
	for status := range operation.Responses.Map() {
		keys = append(keys, responseKey(path, method, status))
	}

	return keys
}

func responseKey(path, method, status string) string {
	return method + " " + path + " " + status
}

// corruptQuiz moves the quiz past its last question, which the API reports as
// an internal error.
func corruptQuiz(t *testing.T, _ http.Handler, store *MemoryStore, id string) {
	t.Helper()
	session, ok := getSession(t, store, id)
	if !ok {
		t.Fatalf("quiz %s not in store", id)
	}

	session.Quiz.Status.CurrentQuestion = 99
}

// emptyQuiz removes the quiz's questions, which the API reports as an internal
// error even after a restart.
func emptyQuiz(t *testing.T, _ http.Handler, store *MemoryStore, id string) {
	t.Helper()
	session, ok := getSession(t, store, id)
	if !ok {
		t.Fatalf("quiz %s not in store", id)
	}

	session.Quiz.Spec.Questions = nil
}
