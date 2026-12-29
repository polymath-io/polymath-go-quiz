package web

import (
	"strings"
	"testing"
)

func TestRedactAddresses(t *testing.T) {
	tests := map[string]struct {
		input    string
		contains []string
		notWant  []string
	}{
		"ipv4 connection error": {
			input:    "read tcp 127.0.0.1:8083->127.0.0.1:54728: i/o timeout",
			contains: []string{"[redacted]", "i/o timeout"},
			notWant:  []string{"127.0.0.1", "54728", "8083"},
		},
		"accept error with port": {
			input:    "http: Accept error: accept tcp [::]:8083: use of closed network connection",
			contains: []string{"[redacted]", "Accept error"},
			notWant:  []string{"8083"},
		},
		"ipv6 with port": {
			input:    "write tcp [2001:db8::1]:443->[2001:db8::2]:5234: broken pipe",
			contains: []string{"[redacted]", "broken pipe"},
			notWant:  []string{"2001:db8", "443", "5234"},
		},
		// A link-local peer formats with a zone ID, which net error strings
		// carry inside the brackets; it must redact like any other address.
		"zoned ipv6 with port": {
			input:    "read tcp [fe80::1%eth0]:54321->[fe80::2%eth0]:8083: i/o timeout",
			contains: []string{"[redacted]", "i/o timeout"},
			notWant:  []string{"fe80::1", "fe80::2", "54321", "8083", "%eth0"},
		},
		"no addresses left alone": {
			input:    "plain error with no network detail",
			contains: []string{"plain error"},
			notWant:  []string{"[redacted]"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := redactAddresses(tc.input)
			for _, want := range tc.contains {
				if !strings.Contains(got, want) {
					t.Errorf("redactAddresses(%q) = %q, want it to contain %q", tc.input, got, want)
				}
			}
			for _, dont := range tc.notWant {
				if strings.Contains(got, dont) {
					t.Errorf("redactAddresses(%q) = %q, want it not to contain %q", tc.input, got, dont)
				}
			}
		})
	}
}

func TestRedactingErrorLogRoutesThroughSlog(t *testing.T) {
	captured := captureLog(t)

	logger := newRedactingErrorLog()
	logger.Printf("read tcp %s->%s: i/o timeout", "127.0.0.1:8083", "192.0.2.7:54321")

	out := captured.String()
	if strings.Contains(out, "127.0.0.1") || strings.Contains(out, "192.0.2.7") {
		t.Errorf("log output leaked an address: %s", out)
	}
	if !strings.Contains(out, "[redacted]") || !strings.Contains(out, "i/o timeout") {
		t.Errorf("log output = %q, want redaction plus the error reason", out)
	}
}
