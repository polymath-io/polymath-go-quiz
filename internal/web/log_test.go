package web

import (
	"bytes"
	"log/slog"
	"testing"
)

// captureLog sends the default slog output to the returned buffer.
// Tests that use it must not run in parallel.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()

	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	return &logged
}
