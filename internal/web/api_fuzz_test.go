package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// FuzzAPIQuizPath feeds arbitrary quiz ID text into every path-parameterised
// endpoint. The ID is escaped so the URL itself stays well-formed, but the
// router, the spec validator, and the store still receive the decoded value;
// none of them may panic, and with an empty store no request can succeed, so a
// 2xx or 5xx means untrusted input got past a check.
func FuzzAPIQuizPath(f *testing.F) {
	f.Add("00000000-0000-4000-8000-000000000000") // well-formed but unknown
	f.Add("../../secret")
	f.Add("")

	endpoints := []struct {
		method string
		suffix string
		body   string
	}{
		{method: http.MethodGet},
		{method: http.MethodPost, suffix: "/answers", body: `{"answer":"red"}`},
		{method: http.MethodPost, suffix: "/restart"},
	}

	f.Fuzz(func(t *testing.T, id string) {
		handler := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions)

		for _, ep := range endpoints {
			target := "/api/quizzes/" + url.PathEscape(id) + ep.suffix
			response := apiRequest(handler, ep.method, target, ep.body)

			if response.Code/100 >= 5 {
				t.Fatalf("%s %q: status %d for quiz ID %q; body: %s",
					ep.method, target, response.Code, id, response.Body)
			}
			if response.Code/100 == 2 {
				t.Fatalf("%s %q: status %d with an empty store and quiz ID %q; body: %s",
					ep.method, target, response.Code, id, response.Body)
			}
		}
	})
}

// FuzzSubmitAnswerBody feeds arbitrary request bodies to the answers endpoint
// of a real quiz. Whatever the bytes decode into, the server must answer with
// a 4xx rather than panic or fail internally.
func FuzzSubmitAnswerBody(f *testing.F) {
	f.Add([]byte(`{"answer":"red"}`))
	f.Add([]byte(`{"answer":"blue","extra":true}`))
	f.Add([]byte(`not json`))

	f.Fuzz(func(t *testing.T, body []byte) {
		handler := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions)
		id := createAPIQuiz(t, handler)

		request := httptest.NewRequest(http.MethodPost, "/api/quizzes/"+id+"/answers", strings.NewReader(string(body)))
		if len(body) > 0 {
			request.Header.Set("Content-Type", "application/json")
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)

		if response.Code/100 >= 5 {
			truncated := string(body)
			if len(truncated) > 200 {
				truncated = truncated[:200]
			}
			t.Fatalf("status %d with body %q: %s", response.Code, truncated, response.Body)
		}
	})
}
