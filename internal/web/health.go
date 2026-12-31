package web

import (
	"context"
	"log/slog"
	"net/http"
)

// WithHealth wraps next with GET /healthz (200 "ok" while running) and GET
// /readyz (200 "ok", 503 "shutting down" once ctx is cancelled). Neither is
// part of the API, touches the store, or goes through the rate limiter: a full
// store cannot make them fail, because visitors with a quiz still need this
// server.
func WithHealth(ctx context.Context, next http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeHealth(w, http.StatusOK, "ok")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if ctx.Err() != nil {
			writeHealth(w, http.StatusServiceUnavailable, "shutting down")
			return
		}
		writeHealth(w, http.StatusOK, "ok")
	})
	mux.Handle("/", next)

	return mux
}

// writeHealth sends one plain-text health answer with the operational headers.
func writeHealth(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if _, err := w.Write([]byte(body)); err != nil {
		// Same as serveStatic: a disconnect during the write leaves an
		// address-bearing error; only its reason may reach the logs.
		slog.Warn("could not write health response", "err", redactAddresses(err.Error()))
	}
}
