package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Test_APIResponsesCarrySecurityHeaders checks that every API response,
// success or failure, forbids caching and MIME sniffing. Quiz state is keyed
// by the URL, so intermediaries must not store it, and JSON must never be
// reinterpreted as another content type.
func Test_APIResponsesCarrySecurityHeaders(t *testing.T) {
	cases := []struct {
		name   string
		sender func() *httptest.ResponseRecorder
	}{
		{"create", func() *httptest.ResponseRecorder {
			handler := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions)
			return apiRequest(handler, http.MethodPost, "/api/quizzes", "")
		}},
		{"store full", func() *httptest.ResponseRecorder {
			handler := newTestAPIHandler(t, &MemoryStore{MaxSessions: 1}, apiTestQuestions)
			createAPIQuiz(t, handler) // fill the single slot
			return apiRequest(handler, http.MethodPost, "/api/quizzes", "")
		}},
		{"unknown quiz", func() *httptest.ResponseRecorder {
			other := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions)
			id := createAPIQuiz(t, other) // exists in another store only

			handler := newTestAPIHandler(t, &MemoryStore{}, apiTestQuestions)
			return apiRequest(handler, http.MethodGet, "/api/quizzes/"+id, "")
		}},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			response := testCase.sender()
			if got := response.Result().Header.Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			if got := response.Result().Header.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
		})
	}
}
