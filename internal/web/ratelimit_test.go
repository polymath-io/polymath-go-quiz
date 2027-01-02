package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"quiz.com/internal/quiz"
)

// fixedClock returns a clock that reads the time stored in *now, so tests can
// advance time deterministically instead of sleeping.
func fixedClock(now *time.Time) func() time.Time {
	return func() time.Time { return *now }
}

func Test_CreateRateLimiter_EnforcesRate(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start

	limiter, err := NewCreateRateLimiter(2, nil)
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}
	limiter.clock = fixedClock(&now)

	// Burst of two is allowed at capacity; the third is denied.
	for i := range 2 {
		if !limiter.Allow("192.0.2.1") {
			t.Fatalf("creation %d inside burst should be allowed", i+1)
		}
	}
	if limiter.Allow("192.0.2.1") {
		t.Fatal("third creation within the same second should be denied")
	}

	// The refill rate is two per second, so half a second restores one token.
	now = now.Add(500 * time.Millisecond)
	if !limiter.Allow("192.0.2.1") {
		t.Fatal("creation after refill should be allowed")
	}

	// A different address has its own bucket and is unaffected by the burst.
	if !limiter.Allow("192.0.2.2") {
		t.Fatal("a fresh address should get a full burst")
	}
}

func Test_CreateRateLimiter_DisabledWhenRateIsZeroOrLess(t *testing.T) {
	for _, rate := range []float64{0, -1} {
		limiter, err := NewCreateRateLimiter(rate, nil)
		if err != nil {
			t.Fatalf("NewCreateRateLimiter(%v): %v", rate, err)
		}

		for i := range 100 {
			if !limiter.Allow("192.0.2.1") {
				t.Fatalf("rate %v should allow every creation, rejected at %d", rate, i)
			}
		}
	}
}

func Test_CreateRateLimiter_EvictsIdleClients(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start

	limiter, err := NewCreateRateLimiter(1, nil)
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}
	limiter.clock = fixedClock(&now)

	// Fill the tracker to the cap, then let everything go stale.
	for i := range maxTrackedClients {
		limiter.Allow(ipString(i))
	}
	now = now.Add(evictionIdle + time.Minute)

	// One more address crosses the cap and triggers a sweep; every tracked
	// client has been idle longer than evictionIdle, so they are all dropped
	// and only the newcomer remains.
	if !limiter.Allow("198.51.100.7") {
		t.Fatal("a fresh address should be allowed after eviction")
	}
	if got := len(limiter.buckets); got != 1 {
		t.Fatalf("tracked %d clients after the sweep, want exactly 1", got)
	}
	if limiter.buckets[ipString(0)] != nil {
		t.Fatal("an idle client survived a full-cap sweep")
	}
}

// Test_CreateRateLimiter_CapsTrackedClientsWhenAllActive pins the other half of
// the cap: even when every tracked address has been touched recently, so no
// idle-client sweep can free anything, inserting one more address must still
// fit — by dropping the least recently used. Without it an attacker rotating
// source addresses faster than the eviction window grows the limiter forever.
func Test_CreateRateLimiter_CapsTrackedClientsWhenAllActive(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start

	limiter, err := NewCreateRateLimiter(1, nil)
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}
	limiter.clock = fixedClock(&now)

	// Fill to the cap with a stagger of one millisecond per touch, so every
	// bucket has a distinct last-use time and the oldest is unambiguous. The
	// whole fill stays inside the eviction window, keeping all clients active.
	for i := range maxTrackedClients {
		limiter.Allow(ipString(i))
		now = now.Add(time.Millisecond)
	}

	// One address too many: the sweep finds nobody idle and must fall back to
	// evicting the least recently used client instead of growing past the cap.
	if !limiter.Allow("198.51.100.9") {
		t.Fatal("a fresh address should be allowed after LRU eviction")
	}

	if got := len(limiter.buckets); got > maxTrackedClients {
		t.Fatalf("tracked %d clients, want at most %d", got, maxTrackedClients)
	}
	if limiter.buckets[ipString(0)] != nil {
		t.Fatal("the least recently used client survived the cap enforcement")
	}
	if limiter.buckets["198.51.100.9"] == nil {
		t.Fatal("the newcomer should still be tracked")
	}
}

func Test_CreateRateLimiter_ClientAddress(t *testing.T) {
	trusted, err := NewCreateRateLimiter(1, []string{"203.0.113.0/24"})
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}

	tests := []struct {
		name       string
		remoteAddr string
		xff        string   // set on a single header line
		xffLines   []string // or added across several lines, in order
		want       string
	}{
		{
			name:       "direct client without proxy header",
			remoteAddr: "192.0.2.1:54321",
			want:       "192.0.2.1",
		},
		{
			name:       "spoofed header from untrusted peer is ignored",
			remoteAddr: "198.51.100.9:54321",
			xff:        "10.0.0.1",
			want:       "198.51.100.9",
		},
		{
			name:       "trusted proxy header supplies the client",
			remoteAddr: "203.0.113.10:54321",
			xff:        "192.0.2.77, 70.41.3.18",
			want:       "70.41.3.18",
		},
		{
			name:       "trusted proxy without header falls back to peer",
			remoteAddr: "203.0.113.10:54321",
			want:       "203.0.113.10",
		},
		{
			name:       "trusted proxy with malformed header falls back to peer",
			remoteAddr: "203.0.113.10:54321",
			xff:        "not-an-address",
			want:       "203.0.113.10",
		},
		{
			// A broken entry ends the walk at the peer: everything further left
			// predates this request's arrival at the trusted proxy and may have
			// been chosen by a client that forged it.
			name:       "unparseable last entry never falls back to older entries",
			remoteAddr: "203.0.113.10:54321",
			xff:        "192.0.2.77, 70.41.3.18, unknown",
			want:       "203.0.113.10",
		},
		{
			// Some proxies append a port along with the address; take the
			// address and drop the port.
			name:       "trusted proxy entries may carry ports",
			remoteAddr: "203.0.113.10:54321",
			xff:        "192.0.2.77:443, 70.41.3.18:8080",
			want:       "70.41.3.18",
		},
		{
			// IPv6 clients are identified by their /64, so the key is the
			// allocation the address sits in rather than the single address.
			name:       "trusted proxy with bare IPv6 entry",
			remoteAddr: "203.0.113.10:54321",
			xff:        "192.0.2.77, 2001:db8::7",
			want:       "2001:db8::/64",
		},
		{
			name:       "trusted proxy with bracketed IPv6 entry and port",
			remoteAddr: "203.0.113.10:54321",
			xff:        "192.0.2.77, [2001:db8::9]:443",
			want:       "2001:db8::/64",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/api/quizzes", nil)
			request.RemoteAddr = tt.remoteAddr
			if tt.xff != "" {
				request.Header.Set("X-Forwarded-For", tt.xff)
			}
			for _, line := range tt.xffLines {
				request.Header.Add("X-Forwarded-For", line)
			}

			if got := trusted.clientAddress(request); got != tt.want {
				t.Errorf("clientAddress() = %q, want %q", got, tt.want)
			}
		})
	}
}

// Test_CreateRateLimiter_ClientAddressJoinsHeaderLines checks that an XFF list
// split across several header lines is treated as one list: a proxy that sends
// newer entries on a later line must not have them ignored, and what decides
// the caller is the same single entry the unsplit list would pick.
func Test_CreateRateLimiter_ClientAddressJoinsHeaderLines(t *testing.T) {
	trusted, err := NewCreateRateLimiter(1, []string{"203.0.113.0/24"})
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}

	tests := []struct {
		name     string
		xffLines []string
		want     string
	}{
		{
			// Only the first line is read on its own, so an old behaviour that
			// stops at "192.0.2.77" would miss the real caller.
			name:     "entries split over two lines",
			xffLines: []string{"192.0.2.77", "198.51.100.5:54321"},
			want:     "198.51.100.5",
		},
		{
			name:     "three lines, last entry wins",
			xffLines: []string{"192.0.2.77, 192.0.2.78", "192.0.2.79", "198.51.100.6"},
			want:     "198.51.100.6",
		},
		{
			// An empty line contributes nothing; the last real entry still wins.
			name:     "empty lines are skipped",
			xffLines: []string{"", "198.51.100.6", ""},
			want:     "198.51.100.6",
		},
		{
			// Nothing parseable anywhere means the peer decides, not an older
			// entry left of the garbage.
			name:     "all lines unparseable falls back to peer",
			xffLines: []string{"unknown", "also unknown"},
			want:     "203.0.113.10",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/api/quizzes", nil)
			request.RemoteAddr = "203.0.113.10:54321"
			for _, line := range tt.xffLines {
				request.Header.Add("X-Forwarded-For", line)
			}

			if got := trusted.clientAddress(request); got != tt.want {
				t.Errorf("clientAddress() = %q, want %q", got, tt.want)
			}
		})
	}
}

// parseAddressEntry must return an IPv4-mapped entry as the plain IPv4 address
// it carries, in both the bare and the port form, so trusted-proxy prefixes
// written in IPv4 form (10.0.0.0/8) match a hop that arrived mapped rather than
// missing it and believing it as the visitor.
func Test_ParseAddressEntry_UnmapsIPv4MappedEntries(t *testing.T) {
	tests := map[string]struct {
		entry string
		want  string
	}{
		"bare mapped address":      {entry: "::ffff:10.0.0.5", want: "10.0.0.5"},
		"mapped address with port": {entry: "[::ffff:10.0.0.5]:443", want: "10.0.0.5"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			addr, ok := parseAddressEntry(tc.entry)
			if !ok {
				t.Fatalf("parseAddressEntry(%q) should parse", tc.entry)
			}
			if got := addr.String(); got != tc.want {
				t.Errorf("parseAddressEntry(%q) = %v, want %v", tc.entry, got, tc.want)
			}
		})
	}
}

func Test_ParsePeerHost(t *testing.T) {
	tests := map[string]struct {
		remoteAddr string
		want       string // empty means "not ok"
	}{
		"ipv4 with port":   {remoteAddr: "192.0.2.10:54321", want: "192.0.2.10"},
		"ipv6 with port":   {remoteAddr: "[2001:db8::1]:443", want: "2001:db8::1"},
		"zoned link-local": {remoteAddr: "[fe80::1%eth0]:54321", want: "fe80::1"},
		"ipv4-mapped":      {remoteAddr: "[::ffff:192.0.2.10]:54321", want: "192.0.2.10"},
		"empty":            {remoteAddr: "", want: ""},
		"no address in it": {remoteAddr: "not an address", want: ""},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			addr, ok := parsePeerHost(tc.remoteAddr)
			if tc.want == "" {
				if ok {
					t.Errorf("parsePeerHost(%q) = (%v, true), want ok false", tc.remoteAddr, addr)
				}
				return
			}
			if !ok {
				t.Fatalf("parsePeerHost(%q) should parse", tc.remoteAddr)
			}
			if got := addr.String(); got != tc.want {
				t.Errorf("parsePeerHost(%q) = %v, want %v", tc.remoteAddr, got, tc.want)
			}
		})
	}
}

// A trusted proxy whose peer arrives in an IPv4-mapped form must still match a
// plain IPv4 configured entry and get its X-Forwarded-For honored, exactly as
// it does when the peer is plain IPv4.
func Test_ResolveClientAddress_TrustedProxyNormalizesMappedPeer(t *testing.T) {
	limiter, err := NewCreateRateLimiter(1, []string{"203.0.113.0/24"})
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}

	request := httptest.NewRequest(http.MethodPost, "/api/quizzes", nil)
	request.RemoteAddr = "[::ffff:203.0.113.10]:54321"

	// Trusted with no X-Forwarded-For: the key is the unmapped peer, not the
	// mapped representation and not a fallback to the raw RemoteAddr.
	if got := limiter.clientAddress(request); got != "203.0.113.10" {
		t.Errorf("clientAddress() = %q, want \"203.0.113.10\"", got)
	}

	// Trusted with an X-Forwarded-For: the proxy's view of the caller wins.
	request.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got := limiter.clientAddress(request); got != "198.51.100.7" {
		t.Errorf("clientAddress() = %q, want \"198.51.100.7\"", got)
	}
}

// A link-local IPv6 peer carries a zone ID. ParseAddr accepts it, but
// netip.Prefix.Contains never matches a zoned address, so the peer must still
// be grouped by its /64 instead of falling back to raw strings (which would
// give every source port its own bucket).
func Test_ResolveClientAddress_ZonedLinkLocalPeerIsGrouped(t *testing.T) {
	limiter, err := NewCreateRateLimiter(1, nil)
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}

	request := httptest.NewRequest(http.MethodPost, "/api/quizzes", nil)
	request.RemoteAddr = "[fe80::1%eth0]:54321"

	got := limiter.clientAddress(request)
	if got == request.RemoteAddr {
		t.Errorf("clientAddress() returned the raw RemoteAddr %q; zoned peers must be grouped", got)
	}

	want := clientAddressGroup(netip.MustParseAddr("fe80::1"))
	if got != want {
		t.Errorf("clientAddress() = %q, want %q", got, want)
	}
}

// A trusted proxy reached over a link-local address (with a zone ID in the
// peer) must still match its configured prefix and get its X-Forwarded-For
// honored, exactly as it does when the address is unzoned.
func Test_ResolveClientAddress_TrustedProxyZonedPeer(t *testing.T) {
	limiter, err := NewCreateRateLimiter(1, []string{"fe80::/64"})
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}

	request := httptest.NewRequest(http.MethodPost, "/api/quizzes", nil)
	request.RemoteAddr = "[fe80::1%eth0]:54321"
	request.Header.Set("X-Forwarded-For", "198.51.100.7")

	// If the zoned peer had not matched fe80::/64, the header would be ignored
	// and the key would be the peer's /64 instead.
	if got := limiter.clientAddress(request); got != "198.51.100.7" {
		t.Errorf("clientAddress() = %q, want \"198.51.100.7\"", got)
	}
}

// A configured IPv4-mapped CIDR must match the unmapped peer it means rather
// than matching nothing at all.
func Test_NewCreateRateLimiter_ConvertsMappedCIDREntries(t *testing.T) {
	limiter, err := NewCreateRateLimiter(1, []string{"::ffff:203.0.113.0/120"})
	if err != nil {
		t.Fatalf("NewCreateRateLimiter(::ffff:203.0.113.0/120): %v", err)
	}

	request := httptest.NewRequest(http.MethodPost, "/api/quizzes", nil)
	request.RemoteAddr = "[::ffff:203.0.113.7]:54321"
	if got := limiter.clientAddress(request); got != "203.0.113.7" {
		t.Errorf("clientAddress() = %q, want \"203.0.113.7\"", got)
	}

	// A prefix too short to express in IPv4 is rejected instead of silently
	// matching nothing.
	if _, err := NewCreateRateLimiter(1, []string{"::ffff:0.0.0.0/96"}); err == nil {
		t.Fatal("an IPv4-mapped CIDR of /96 or shorter should be rejected")
	}
}

func Test_CreateRateLimiter_MiddlewareOnlyGatesCreations(t *testing.T) {
	store := &MemoryStore{}
	questions := []quiz.Question{
		quiz.NewQuestion("first color?", "red", []string{"blue", "white", "red"}),
	}

	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start

	limiter, err := NewCreateRateLimiter(1, nil)
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}
	limiter.clock = fixedClock(&now)

	handler, err := NewAPIHandler(store, questions, WithCreateRateLimit(limiter))
	if err != nil {
		t.Fatalf("NewAPIHandler: %v", err)
	}

	// First creation succeeds and consumes the single token.
	id := createAPIQuiz(t, handler)

	// A second creation within the same second is rejected with 429 and a
	// fixed message that reveals nothing about the quota state.
	response := apiRequest(handler, http.MethodPost, "/api/quizzes", `{}`)
	if response.Code != http.StatusTooManyRequests {
		t.Fatalf("second creation status = %d, want 429", response.Code)
	}
	body := response.Body.String()
	if body == "" {
		t.Fatal("rejected creation returned an empty body")
	}

	// Reads are never rate-limited, even while creations are being rejected.
	getResponse := apiRequest(handler, http.MethodGet, "/api/quizzes/"+id, "")
	if getResponse.Code != http.StatusOK {
		t.Fatalf("read status = %d, want 200", getResponse.Code)
	}

	// Once a full second passes, one token refills and creation works again.
	now = now.Add(time.Second)
	if id2 := createAPIQuiz(t, handler); id2 == "" {
		t.Fatal("creation after refill should succeed")
	}
}

func Test_NewCreateRateLimiter_RejectsBadProxyEntries(t *testing.T) {
	if _, err := NewCreateRateLimiter(1, []string{"203.0.113.0/99"}); err == nil {
		t.Fatal("invalid CIDR should be rejected")
	}
	if _, err := NewCreateRateLimiter(1, []string{"not-an-address"}); err == nil {
		t.Fatal("invalid address should be rejected")
	}

	limiter, err := NewCreateRateLimiter(1, []string{"", "  ", "203.0.113.7"})
	if err != nil {
		t.Fatalf("blank entries should be skipped: %v", err)
	}
	if len(limiter.trustedProxies) != 1 {
		t.Fatalf("trusted proxies = %d, want 1", len(limiter.trustedProxies))
	}
}

// mustRateLimiter builds a limiter or fails the test, for table-driven tests
// that need one inline.
func mustRateLimiter(rate float64) *CreateRateLimiter {
	limiter, err := NewCreateRateLimiter(rate, nil)
	if err != nil {
		panic(fmt.Sprintf("NewCreateRateLimiter(%v): %v", rate, err))
	}
	return limiter
}

func ipString(i int) string {
	// Produces unique addresses across the full 192.0.x.y range.
	return fmt.Sprintf("192.0.%d.%d", i/256, i%256)
}

// Test_CreateRateLimiter_GroupsIPv6WithinSamePrefix pins that IPv6 clients are
// identified by their /64, not by each individual address: providers hand a
// whole /64 to one customer, so counting every address separately would let a
// single visitor rotate through hundreds of source addresses inside their
// allocation and dodge the limit. IPv4 stays per-address, and an IPv4-mapped
// IPv6 address counts as the IPv4 client it carries.
func Test_CreateRateLimiter_GroupsIPv6WithinSamePrefix(t *testing.T) {
	now := time.Now()
	limiter := mustRateLimiter(1) // capacity one: a burst of a single request per client
	limiter.clock = fixedClock(&now)

	serveCreate := func(remoteAddr string) int {
		t.Helper()

		request := httptest.NewRequest(http.MethodPost, "/api/quizzes", nil)
		request.RemoteAddr = remoteAddr
		recorder := httptest.NewRecorder()
		limiter.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})).ServeHTTP(recorder, request)

		return recorder.Code
	}

	if got := serveCreate("[2001:db8::1]:54321"); got != http.StatusNoContent {
		t.Fatalf("first creation from 2001:db8::1: status = %d, want 204", got)
	}

	// Same /64 through a different address: same bucket, no tokens left.
	if got := serveCreate("[2001:db8::77]:54322"); got != http.StatusTooManyRequests {
		t.Fatalf("creation from another address in the same /64: status = %d, want 429", got)
	}

	// A different /64 is a different client with its own fresh bucket.
	if got := serveCreate("[2001:db8:1::1]:54323"); got != http.StatusNoContent {
		t.Fatalf("creation from another /64: status = %d, want 204", got)
	}

	// An IPv4-mapped IPv6 address is the IPv4 client it carries.
	if got := serveCreate("[::ffff:192.0.2.9]:54324"); got != http.StatusNoContent {
		t.Fatalf("creation from ::ffff:192.0.2.9: status = %d, want 204", got)
	}
	if got := serveCreate("192.0.2.9:54325"); got != http.StatusTooManyRequests {
		t.Fatalf("creation from the plain IPv4 form of ::ffff:192.0.2.9: status = %d, want 429", got)
	}

	wantKeys := map[string]bool{
		"2001:db8::/64":   true,
		"2001:db8:1::/64": true,
		"192.0.2.9":       true,
	}
	if len(limiter.buckets) != len(wantKeys) {
		keys := make([]string, 0, len(limiter.buckets))
		for key := range limiter.buckets {
			keys = append(keys, key)
		}
		t.Fatalf("limiter tracks %d buckets (%v), want %d", len(limiter.buckets), keys, len(wantKeys))
	}
	for key := range wantKeys {
		if limiter.buckets[key] == nil {
			t.Errorf("limiter has no bucket for %q", key)
		}
	}
}

// Test_CreateRateLimiter_ClientAddressWalksHeaderFromRight pins how the caller
// identity is picked when a chain of proxies appended itself to X-Forwarded-
// For: the list is walked from its right end — the hop closest to this server —
// and the first entry that is not one of the configured trusted proxies wins,
// so a load balancer that appends its own address does not collapse every
// visitor into one shared bucket. An entry that does not parse ends the walk at
// the peer rather than trusting anything further left, and if every entry is a
// known proxy there is no verifiable client left to attribute.
func Test_CreateRateLimiter_ClientAddressWalksHeaderFromRight(t *testing.T) {
	const lb = "198.51.100.10"

	tests := []struct {
		name       string
		trusted    []string
		remoteAddr string
		xff        string
		want       string
	}{
		{
			name:       "trusted load balancer hop is skipped so the client wins",
			trusted:    []string{lb},
			remoteAddr: lb + ":443",
			xff:        "203.0.113.7, " + lb,
			want:       "203.0.113.7",
		},
		{
			// A dual-stack proxy writing its own hop in IPv4-mapped form must
			// still match the plain IPv4 trusted prefix and be skipped, or the
			// mapped twin would be believed as the visitor instead.
			name:       "mapped proxy hop is skipped so the client wins (bare form)",
			trusted:    []string{"10.0.0.0/8"},
			remoteAddr: "10.0.0.9:443",
			xff:        "203.0.113.7, ::ffff:10.0.0.5",
			want:       "203.0.113.7",
		},
		{
			name:       "mapped proxy hop with a port is skipped so the client wins",
			trusted:    []string{"10.0.0.0/8"},
			remoteAddr: "10.0.0.9:443",
			xff:        "203.0.113.7, [::ffff:10.0.0.5]:443",
			want:       "203.0.113.7",
		},
		{
			name:       "forged entry left of the client is never reached",
			trusted:    []string{lb},
			remoteAddr: lb + ":443",
			xff:        "192.0.2.66, 203.0.113.7, " + lb,
			want:       "203.0.113.7",
		},
		{
			name:       "unparseable entry ends the walk at the peer address",
			trusted:    []string{lb},
			remoteAddr: lb + ":443",
			xff:        "192.0.2.66, not-an-address, " + lb,
			want:       lb, // the peer; the forged entry further left must never be used
		},
		{
			name:       "load balancer outside the trusted list is believed as today",
			trusted:    []string{"10.0.0.1"}, // an unrelated proxy; the LB is not listed
			remoteAddr: lb + ":443",
			xff:        "203.0.113.7, " + lb,
			want:       lb, // untrusted peer: the header is ignored entirely
		},
		{
			name:       "every entry trusted falls back to the peer",
			trusted:    []string{lb, "203.0.113.7"},
			remoteAddr: lb + ":443",
			xff:        "203.0.113.7, " + lb,
			want:       lb,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limiter, err := NewCreateRateLimiter(1, tt.trusted)
			if err != nil {
				t.Fatalf("NewCreateRateLimiter: %v", err)
			}

			request := httptest.NewRequest(http.MethodPost, "/api/quizzes", nil)
			request.RemoteAddr = tt.remoteAddr
			if tt.xff != "" {
				request.Header.Set("X-Forwarded-For", tt.xff)
			}

			if got := limiter.clientAddress(request); got != tt.want {
				t.Errorf("clientAddress() = %q, want %q", got, tt.want)
			}
		})
	}
}

// Test_CreateRateLimiter_EachVisitorBehindTrustedLoadBalancerCanCreate is the
// end-to-end shape of the bug the right-to-left walk fixes: every request
// arrives from one load balancer, whose address the server trusts and which
// appends its own entry to X-Forwarded-For. At a rate too low for forty visitors
// to share, each must still get their own bucket — before the fix all forty
// collapsed onto the load balancer's address and every creation past the first
// was rejected with 429.
func Test_CreateRateLimiter_EachVisitorBehindTrustedLoadBalancerCanCreate(t *testing.T) {
	const lb = "198.51.100.10"

	store := &MemoryStore{}
	questions := []quiz.Question{
		quiz.NewQuestion("first color?", "red", []string{"blue", "white", "red"}),
	}

	// One creation per second per address: capacity one, so a single shared
	// identity gets exactly one visitor through and rejects the other thirty-nine.
	limiter, err := NewCreateRateLimiter(1, []string{lb})
	if err != nil {
		t.Fatalf("NewCreateRateLimiter: %v", err)
	}

	// The handler resolves the caller address itself for the store's per-address
	// quiz allowance, so it gets the same trusted-proxy list as the limiter —
	// exactly what main.go does with the -trusted-proxy flag.
	handler, err := NewAPIHandler(store, questions,
		WithCreateRateLimit(limiter),
		WithTrustedProxies([]string{lb}))
	if err != nil {
		t.Fatalf("NewAPIHandler: %v", err)
	}

	const visitors = 40
	for i := range visitors {
		visitor := fmt.Sprintf("203.0.113.%d", i+1)

		request := httptest.NewRequest(http.MethodPost, "/api/quizzes", strings.NewReader(""))
		request.RemoteAddr = lb + ":443"
		request.Header.Set("X-Forwarded-For", visitor+", "+lb)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)

		if response.Code != http.StatusCreated {
			t.Fatalf("visitor %d: create status = %d, want 201; body %s", i+1, response.Code, response.Body)
		}
	}

	if got := len(limiter.buckets); got != visitors {
		t.Fatalf("limiter tracks %d addresses, want exactly the %d distinct visitors", got, visitors)
	}
}
