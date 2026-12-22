package web

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// brokenResponseWriter fails on Write with a chosen error, so the failure path
// of writeAPIError can be exercised without a real socket.
type brokenResponseWriter struct {
	header http.Header
	err    error
}

func (w *brokenResponseWriter) Header() http.Header       { return w.header }
func (w *brokenResponseWriter) WriteHeader(int)           {}
func (w *brokenResponseWriter) Write([]byte) (int, error) { return 0, w.err }

// Test_APIErrorLogsRedactClientAddresses pins that the API's own error logging
// never keeps a client's IP:port. Connection-level errors carry both ends of
// the connection ("write tcp 198.51.100.7:443->203.0.113.9:52344: connection
// reset by peer"), and those pairs must come out as "[redacted]" while the
// reason stays, because it explains what went wrong without identifying a
// visitor. The same rule applies to every helper that logs an error on a
// request's behalf.
func Test_APIErrorLogsRedactClientAddress(t *testing.T) {
	var logs lockedBuffer

	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	err := errors.New("write tcp 198.51.100.7:443->203.0.113.9:52344: connection reset by peer")

	request := httptest.NewRequest(http.MethodPost, "/api/quizzes/abc/answers", nil)
	request.Pattern = "/api/quizzes/{quizId}/answers"

	recorder := httptest.NewRecorder()
	apiRequestError(recorder, request, err)

	recorder = httptest.NewRecorder()
	apiInternalError(recorder, request, err)

	writeAPIError(&brokenResponseWriter{header: http.Header{}, err: err}, http.StatusBadRequest, "invalid request")

	logged := logs.String()
	for _, forbidden := range []string{"198.51.100.7", "203.0.113.9", ":443", ":52344"} {
		if strings.Contains(logged, forbidden) {
			t.Errorf("log kept %q from the error: %s", forbidden, logged)
		}
	}
	if !strings.Contains(logged, "connection reset by peer") {
		t.Errorf("log lost the error reason: %s", logged)
	}
	if got := strings.Count(logged, "[redacted]"); got < 3 {
		t.Errorf("log has %d redactions across three log lines, want at least one per line: %s", got, logged)
	}
}
