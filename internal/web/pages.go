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

// appCSP lets the page load only its own script and call only its own API.
// Inline scripts and styles are blocked, so the page's content cannot run
// injected code.
const appCSP = "default-src 'none'; script-src 'self'; connect-src 'self'; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// newPagesHandler serves the quiz page: one HTML shell at / and at each
// /quizzes/{id}, plus the script that fills it from the JSON API. The shell is
// the same for every quiz and holds no quiz data, so an unknown quiz ID is
// reported by the API, not here.
func newPagesHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", serveStatic("text/html; charset=utf-8", appHTML))
	mux.HandleFunc("GET /quizzes/{id}", serveStatic("text/html; charset=utf-8", appHTML))
	mux.HandleFunc("GET /quiz.js", serveStatic("text/javascript; charset=utf-8", quizJS))

	return mux
}

func serveStatic(contentType string, body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Security-Policy", appCSP)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")

		if _, err := w.Write(body); err != nil {
			// A visitor who hangs up mid-reply fails the write with a
			// connection error naming their address; redact it like everywhere else.
			slog.Warn("could not write page", "path", r.Pattern, "err", redactAddresses(err.Error()))
		}
	}
}
