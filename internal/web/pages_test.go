package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func Test_PagesAreServedWithSecurityHeaders(t *testing.T) {
	handler := newTestHandler(t, &MemoryStore{})
	id := createAPIQuiz(t, handler)

	tests := []struct {
		name        string
		target      string
		contentType string
		body        []byte
	}{
		{name: "start page", target: "/", contentType: "text/html; charset=utf-8", body: appHTML},
		{name: "quiz page", target: "/quizzes/" + id, contentType: "text/html; charset=utf-8", body: appHTML},
		{name: "quiz page for an unknown quiz", target: "/quizzes/unknown",
			contentType: "text/html; charset=utf-8", body: appHTML},
		{name: "script", target: "/quiz.js", contentType: "text/javascript; charset=utf-8", body: quizJS},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := getPage(handler, tt.target)
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
			}

			if got := response.Body.String(); got != string(tt.body) {
				t.Errorf("body = %q, want the embedded file", got)
			}

			wantHeaders := map[string]string{
				"Content-Type":            tt.contentType,
				"Content-Security-Policy": appCSP,
				"X-Content-Type-Options":  "nosniff",
				"Referrer-Policy":         "no-referrer",
			}
			for name, want := range wantHeaders {
				if got := response.Header().Get(name); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
		})
	}
}

func Test_PagesRejectOtherRequests(t *testing.T) {
	handler := newTestHandler(t, &MemoryStore{})

	tests := []struct {
		name       string
		method     string
		target     string
		wantStatus int
	}{
		{name: "POST to the start page", method: http.MethodPost, target: "/", wantStatus: http.StatusMethodNotAllowed},
		{name: "POST to the script", method: http.MethodPost, target: "/quiz.js", wantStatus: http.StatusMethodNotAllowed},
		{name: "unknown file", method: http.MethodGet, target: "/other.js", wantStatus: http.StatusNotFound},
		{name: "deeper path", method: http.MethodGet, target: "/quizzes/a/b", wantStatus: http.StatusNotFound},

		// The server-rendered form routes and the old /app/ prefix are gone.
		{name: "old create form", method: http.MethodPost, target: "/quizzes", wantStatus: http.StatusNotFound},
		{name: "old answer form", method: http.MethodPost, target: "/quizzes/a/answers", wantStatus: http.StatusNotFound},
		{name: "old restart form", method: http.MethodPost, target: "/quizzes/a/restart", wantStatus: http.StatusNotFound},
		{name: "old /app/ page", method: http.MethodGet, target: "/app/", wantStatus: http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := apiRequest(handler, tt.method, tt.target, "")
			if response.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", response.Code, tt.wantStatus)
			}
		})
	}
}

// The policy blocks inline scripts and styles, so the shell must not rely on
// them; this fails if someone adds one and the page silently stops working.
func Test_PageShellHasNoInlineCode(t *testing.T) {
	shell := strings.ToLower(string(appHTML))

	for _, banned := range []string{"<style", " style=", " onclick=", " onsubmit=", " onload=", "javascript:"} {
		if strings.Contains(shell, banned) {
			t.Errorf("page shell contains %q, which the Content-Security-Policy blocks", banned)
		}
	}

	if strings.Count(shell, "<script") != strings.Count(shell, "<script src=") {
		t.Error("page shell has an inline <script>, which the Content-Security-Policy blocks")
	}
}

func getPage(handler http.Handler, target string) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))

	return response
}
