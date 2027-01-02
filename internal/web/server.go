package web

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"quiz.com/internal/quiz"
)

// shutdownTimeout is how long Serve waits for requests in flight. It is a
// variable so tests can shorten it.
var shutdownTimeout = 10 * time.Second

// NewHandler returns the full application: the JSON API under /api and the
// HTML pages everywhere else. API options configure the JSON half only.
func NewHandler(store *MemoryStore, questions []quiz.Question, opts ...APIOption) (http.Handler, error) {
	apiHandler, err := NewAPIHandler(store, questions, opts...)
	if err != nil {
		return nil, fmt.Errorf("create API handler: %w", err)
	}

	// The API handler registers its own /api routes, so it is mounted without
	// stripping the prefix.
	mux := http.NewServeMux()
	mux.Handle(apiBaseURL+"/", apiHandler)
	mux.Handle("/", newPagesHandler())

	return mux, nil
}

// Serve serves handler on ln until ctx is cancelled. With a positive
// shutdownDelay it keeps serving for that long first — /readyz reports
// shutting down meanwhile — then shuts down gracefully, waiting up to
// shutdownTimeout for requests in flight. A server failure during the delay
// returns its error at once.
func Serve(ctx context.Context, ln net.Listener, handler http.Handler, shutdownDelay time.Duration) error {
	srv := &http.Server{
		Handler: handler,
		// Connection-level errors (timeouts, aborted reads) would otherwise be
		// printed with the client's IP and port. Route them through slog with
		// addresses redacted so rejections stay diagnosable without logging
		// personal data.
		ErrorLog:          newRedactingErrorLog(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	serveErr := make(chan error, 1)

	go func() {
		slog.Info("server listening", "addr", ln.Addr().String())
		serveErr <- srv.Serve(ln)
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	if shutdownDelay > 0 {
		slog.Info("waiting before shutdown", "delay", shutdownDelay.String())
		timer := time.NewTimer(shutdownDelay)
		defer timer.Stop()

		select {
		case err := <-serveErr:
			// Failed during the delay: report it at once.
			return err
		case <-timer.C:
		}
	}

	slog.Info("shutting down")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		// Requests are still running after the timeout: close their
		// connections instead of leaving them open.
		_ = srv.Close()

		return fmt.Errorf("shutdown: %w", err)
	}

	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return err
	}

	return nil
}
