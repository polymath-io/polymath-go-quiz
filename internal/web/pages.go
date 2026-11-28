package web

import (
	_ "embed"
	"log/slog"
	"net/http"
)

//go:embed static/app.html
var appHTML []byte

//go:embed static/quiz.js
var quizJS []byte

// pagesBaseURL is the prefix the static quiz page is served under.
const pagesBaseURL = "/app"

// appCSP lets the page load only its own script and call only its own API.
// Inline scripts and styles are blocked, so the page's content cannot run
// injected code.
const appCSP = "default-src 'none'; script-src 'self'; connect-src 'self'; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// newPagesHandler serves the quiz page: one HTML shell at the start URL and at
// each quiz URL, plus the script that fills it from the JSON API. The shell is
// the same for every quiz and holds no quiz data, so an unknown quiz ID is
// reported by the API, not here.
func newPagesHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+pagesBaseURL+"/{$}", serveStatic("text/html; charset=utf-8", appHTML))
	mux.HandleFunc("GET "+pagesBaseURL+"/quizzes/{id}", serveStatic("text/html; charset=utf-8", appHTML))
	mux.HandleFunc("GET "+pagesBaseURL+"/quiz.js", serveStatic("text/javascript; charset=utf-8", quizJS))

	return mux
}

func serveStatic(contentType string, body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Security-Policy", appCSP)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")

		if _, err := w.Write(body); err != nil {
			slog.Warn("could not write page", "path", r.Pattern, "err", err)
		}
	}
}
