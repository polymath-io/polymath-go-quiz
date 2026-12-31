package web

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// disconnectingWriter fails every Write the way net/http does when a visitor
// hangs up while the server is still sending the reply: a connection-level
// error whose text carries the peer's address ("write tcp local->remote:port:
// broken pipe"). That text must never reach the logs unredacted.
type disconnectingWriter struct {
	header http.Header
}

func (w *disconnectingWriter) Header() http.Header { return w.header }

func (w *disconnectingWriter) Write([]byte) (int, error) {
	return 0, &net.OpError{
		Op:   "write",
		Net:  "tcp",
		Addr: &net.TCPAddr{IP: net.ParseIP("198.51.100.7"), Port: 52344},
		Err:  io.ErrClosedPipe,
	}
}

func (w *disconnectingWriter) WriteHeader(int) {}

// Both tests below stand in for a visitor who hangs up while the server is
// still sending the reply. The log line must name what failed but not who it
// failed for: the reason and "[redacted]" are in, the address is out.

func TestServeStaticLogsWithoutAddressOnDisconnect(t *testing.T) {
	logged := captureLog(t)

	handler := serveStatic("text/html; charset=utf-8", []byte("<html><body>hi</body></html>"))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	handler(&disconnectingWriter{header: http.Header{}}, req)

	out := logged.String()
	if !strings.Contains(out, "could not write page") {
		t.Fatalf("log output = %q, want a 'could not write page' line", out)
	}
	if strings.Contains(out, "198.51.100.7") || strings.Contains(out, "52344") {
		t.Errorf("log output leaked the visitor's address: %s", out)
	}
	if !strings.Contains(out, "[redacted]") || !strings.Contains(out, "closed pipe") {
		t.Errorf("log output = %q, want the redaction plus the error reason", out)
	}
}

func TestWriteHealthLogsWithoutAddressOnDisconnect(t *testing.T) {
	logged := captureLog(t)

	writeHealth(&disconnectingWriter{header: http.Header{}}, http.StatusOK, "ok")

	out := logged.String()
	if !strings.Contains(out, "could not write health response") {
		t.Fatalf("log output = %q, want a 'could not write health response' line", out)
	}
	if strings.Contains(out, "198.51.100.7") || strings.Contains(out, "52344") {
		t.Errorf("log output leaked the visitor's address: %s", out)
	}
	if !strings.Contains(out, "[redacted]") || !strings.Contains(out, "closed pipe") {
		t.Errorf("log output = %q, want the redaction plus the error reason", out)
	}
}
