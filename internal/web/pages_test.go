package web

import (
	"net/http"
	"strings"
	"testing"
)

func Test_PagesAreServedWithSecurityHeaders(t *testing.T) {
	handler := newTestHandler(t, &QuizStore{})
	id := createAPIQuiz(t, handler)

	tests := []struct {
		name        string
		target      string
		contentType string
		body        []byte
	}{
		{name: "start page", target: "/app/", contentType: "text/html; charset=utf-8", body: appHTML},
		{name: "quiz page", target: "/app/quizzes/" + id, contentType: "text/html; charset=utf-8", body: appHTML},
		{name: "quiz page for an unknown quiz", target: "/app/quizzes/unknown",
			contentType: "text/html; charset=utf-8", body: appHTML},
		{name: "script", target: "/app/quiz.js", contentType: "text/javascript; charset=utf-8", body: quizJS},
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
	handler := newTestHandler(t, &QuizStore{})

	tests := []struct {
		name       string
		method     string
		target     string
		wantStatus int
	}{
		{name: "POST to the start page", method: http.MethodPost, target: "/app/", wantStatus: http.StatusMethodNotAllowed},
		{name: "POST to the script", method: http.MethodPost, target: "/app/quiz.js", wantStatus: http.StatusMethodNotAllowed},
		{name: "unknown file", method: http.MethodGet, target: "/app/other.js", wantStatus: http.StatusNotFound},
		{name: "deeper path", method: http.MethodGet, target: "/app/quizzes/a/b", wantStatus: http.StatusNotFound},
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
