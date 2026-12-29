package web

import (
	"log"
	"log/slog"
	"regexp"
)

// ipv4Port matches an IPv4 address with a port, as it appears in Go's net
// error strings like "read tcp 127.0.0.1:8083->127.0.0.1:54728: i/o timeout".
var ipv4Port = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}:\d+\b`)

// ipv6Port matches a bracketed IPv6 address with an optional zone ID (as on
// link-local addresses) and an optional port.
var ipv6Port = regexp.MustCompile(`\[[0-9a-fA-F:.]+(?:%[^\]\s]+)?\](?::\d+)?`)

// redactAddresses replaces every IP address and port pair in s with
// "[redacted]", so connection-level error text can be logged without the
// client's address (personal data under GDPR-style rules). Anything else in
// the string — the error reason, for instance — is left untouched.
func redactAddresses(s string) string {
	return ipv6Port.ReplaceAllString(ipv4Port.ReplaceAllString(s, "[redacted]"), "[redacted]")
}

// redactingLogger adapts an io.Writer-style sink to log.Logger so it can be
// assigned to http.Server.ErrorLog. Each line net/http would print is logged
// through slog with its addresses removed; the error reason is kept because it
// explains rejections without identifying clients.
type redactingLogger struct{}

func (redactingLogger) Write(p []byte) (int, error) {
	slog.Warn("http server connection issue", "msg", redactAddresses(string(p)))
	return len(p), nil
}

// newRedactingErrorLog returns a *log.Logger safe to assign to
// http.Server.ErrorLog: output is routed through slog with IP addresses and
// ports redacted.
func newRedactingErrorLog() *log.Logger {
	return log.New(redactingLogger{}, "", 0)
}
