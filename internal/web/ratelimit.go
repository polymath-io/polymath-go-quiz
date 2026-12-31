package web

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// clientAddressKey holds the resolved caller address in a request context,
// set by withClientAddress so handlers below the middleware can tell which
// client address is asking without parsing headers themselves.
type clientAddressKey struct{}

// withClientAddress wraps next so every request carries the resolved address of
// its caller under clientAddressKey. trustedProxies are the proxies whose
// X-Forwarded-For may be believed; pass nil to resolve from the connection
// alone. The key is an implementation detail of this package: handlers read it
// with clientAddressFromContext.
func withClientAddress(next http.Handler, trustedProxies []netip.Prefix) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), clientAddressKey{}, resolveClientAddress(r, trustedProxies)))
		next.ServeHTTP(w, r)
	})
}

// clientAddressFromContext returns the address withClientAddress resolved for
// the request behind ctx, or "" when it ran without one (unattributed).
func clientAddressFromContext(ctx context.Context) string {
	address, _ := ctx.Value(clientAddressKey{}).(string)

	return address
}

// maxTrackedClients caps how many client addresses the limiter remembers at
// once. Once full, every new address evicts somebody else — first whoever has
// been idle longest past evictionIdle, and failing that the least recently
// used — so an attacker rotating source addresses cannot grow the limiter
// without bound either by going quiet or by crowding out everybody else.
const maxTrackedClients = 1024

// evictionIdle is how long a tracked address may sit untouched before a full
// sweep removes it.
const evictionIdle = 5 * time.Minute

// CreateRateLimiter caps how quickly one client address may create quizzes,
// so a single visitor cannot flood the store (see the Phase 3 hardening task).
// Each address gets a token bucket: capacity is the configured rate so that
// many creations per second are allowed in bursts of that size, and tokens
// refill at the same sustained rate.
type CreateRateLimiter struct {
	// rate is allowed creations per second per client; zero or less disables
	// limiting entirely. Set once before first use: it is read without locking.
	rate float64

	// trustedProxies are the reverse proxies whose X-Forwarded-For header may
	// be believed. Empty means no proxy header is ever trusted, and only the
	// connection address identifies clients. Listed entries in that header are
	// skipped while it is scanned, so a proxy appending its own address does not
	// stand in for its visitors.
	trustedProxies []netip.Prefix

	// clock returns the current time; tests replace it to advance time
	// deterministically. Never nil in production use.
	clock func() time.Time

	mu      sync.Mutex
	buckets map[string]*tokenBucket
}

// NewCreateRateLimiter returns a limiter allowing rate creations per second
// per client address. A rate of zero or less disables limiting: every request
// is allowed. Each trustedProxyEntry must be an IP in CIDR form (10.0.0.0/8)
// or a bare address (203.0.113.7); entries are checked against the address the
// server actually sees, so a client cannot forge its way into a trusted proxy.
func NewCreateRateLimiter(rate float64, trustedProxyEntries []string) (*CreateRateLimiter, error) {
	trusted, err := parseTrustedProxyEntries(trustedProxyEntries)
	if err != nil {
		return nil, err
	}

	return &CreateRateLimiter{rate: rate, trustedProxies: trusted, clock: time.Now}, nil
}

// parseTrustedProxyEntries parses a list of trusted proxy entries, skipping
// blanks. It returns an error for an entry that is neither a CIDR nor a bare
// address, so bad configuration fails loudly instead of silently trusting
// nothing.
func parseTrustedProxyEntries(entries []string) ([]netip.Prefix, error) {
	var trusted []netip.Prefix

	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}

		prefix, err := parseTrustedProxy(entry)
		if err != nil {
			return nil, err
		}

		trusted = append(trusted, prefix)
	}

	return trusted, nil
}

func parseTrustedProxy(entry string) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(entry)
	if err == nil {
		if prefix.Addr().Is4In6() {
			// An IPv4-mapped CIDR is a plain IPv4 network written in mapped
			// form; peers arrive unmapped (see parsePeerHost), so the v6
			// prefix would match nothing. Convert it to the IPv4 prefix it
			// means, e.g. ::ffff:203.0.113.0/120 becomes 203.0.113.0/24.
			bits := prefix.Bits()
			if bits <= 96 {
				return netip.Prefix{}, fmt.Errorf("trusted proxy %q is an IPv4-mapped CIDR of /%d; use its IPv4 form instead", entry, bits)
			}
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), bits-96)
		}
		return prefix.Masked(), nil
	}

	addr, addrErr := netip.ParseAddr(entry)
	if addrErr != nil {
		return netip.Prefix{}, err
	}

	// A configured IPv4-mapped address counts as the plain IPv4 client it
	// carries, matching how parsePeerHost normalizes peers.
	if addr.Is4In6() {
		addr = addr.Unmap()
	}

	bits := 32
	if addr.Is6() {
		bits = 128
	}

	return netip.PrefixFrom(addr, bits), nil
}

// Middleware returns a handler wrapper that enforces the limit on quiz
// creation requests only; every other request passes through untouched. A
// rejected client gets 429 with a fixed JSON message and nothing sensitive:
// not the client address, the quota state, or an internal error string.
func (l *CreateRateLimiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !l.limitsQuizCreation(r) {
			next.ServeHTTP(w, r)
			return
		}

		if !l.Allow(l.clientAddress(r)) {
			// The limiter only ever rejects the create route, so name it for the
			// metrics layer before answering 429.
			noteRoute(r, http.MethodPost+" "+apiBaseURL+"/quizzes")
			writeAPIError(w, http.StatusTooManyRequests, "too many quiz creations; try again later")
			return
		}

		next.ServeHTTP(w, r)
	})
}

// limitsQuizCreation reports whether r is a create-quiz request: POST to the
// collection route, before any per-quiz path parameters.
func (l *CreateRateLimiter) limitsQuizCreation(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == apiBaseURL+"/quizzes"
}

// Allow reports whether one more quiz may be created for key right now,
// consuming a token when it does.
func (l *CreateRateLimiter) Allow(key string) bool {
	if l.rate <= 0 {
		return true
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.clock()
	bucket, ok := l.buckets[key]
	if !ok {
		l.evictToMakeRoomLocked(now)
		bucket = &tokenBucket{tokens: l.capacity(), last: now}
		if l.buckets == nil {
			l.buckets = make(map[string]*tokenBucket)
		}
		l.buckets[key] = bucket
	}

	refill(bucket, l.rate, l.capacity(), now)
	if bucket.tokens < 1 {
		return false
	}

	bucket.tokens--
	return true
}

// capacity is how many tokens a fresh or fully refilled bucket holds: the
// configured rate, but never less than one so that even slow rates eventually
// allow a single request.
func (l *CreateRateLimiter) capacity() float64 {
	return math.Max(l.rate, 1)
}

func (l *CreateRateLimiter) clientAddress(r *http.Request) string {
	return resolveClientAddress(r, l.trustedProxies)
}

// resolveClientAddress returns the identifier a per-client limit keys on: the
// address of the caller as seen by the server. Behind a trusted proxy the joined
// X-Forwarded-For list is walked from its right end and the first entry that is
// not itself a configured trusted proxy identifies the caller; without a header
// worth trusting it is the connection peer address.
func resolveClientAddress(r *http.Request, trustedProxies []netip.Prefix) string {
	peer, peerOK := parsePeerHost(r.RemoteAddr)

	if peerOK && fromTrustedProxy(trustedProxies, peer) {
		// Only a trusted proxy appends entries an outside client cannot forge,
		// so scan the joined list from its right end — the hop closest to this
		// server — and believe the first entry that is not a known proxy. That
		// skips a load balancer appending its own address while still refusing
		// anything an untrusted client could have injected further left. With
		// nothing usable left, the connection peer decides.
		if addr, ok := firstUntrustedXForwardedFor(r.Header.Values("X-Forwarded-For"), trustedProxies); ok {
			return clientAddressGroup(addr)
		}
	}

	if peerOK {
		return clientAddressGroup(peer)
	}

	// RemoteAddr did not parse; keep the raw value so the key stays unique.
	return r.RemoteAddr
}

// clientAddressGroup collapses an address to the identity every per-client
// limit keys on, so the rate limiter, the per-address quiz allowance and the
// connection cap agree on who a visitor is. IPv4 clients stay individual because one host
// behind NAT may legitimately serve many unrelated visitors from the same
// address. For IPv6 a /64 is the smallest subnet providers hand to a single
// customer, so every address inside it counts as the same client instead of
// letting one allocation be spread across hundreds of sources.
// An IPv4-mapped address counts as the plain IPv4 client it carries, since the
// mapping is only a representation and not a different network.
func clientAddressGroup(addr netip.Addr) string {
	if addr.Is4In6() {
		addr = addr.Unmap()
	}

	switch {
	case addr.Is4():
		return addr.String()
	case addr.Is6():
		return netip.PrefixFrom(addr, 64).Masked().String()
	default:
		// Unreachable for a valid address; keep the raw form rather than panic.
		return addr.String()
	}
}

// ipv6_48Of returns an address's /48 as a masked prefix string, or "" for anything
// else; addresses arrive exactly as clientAddressGroup keys them (IPv6 as a /64).
func ipv6_48Of(address string) string {
	prefix, err := netip.ParsePrefix(address)
	if err != nil || !prefix.Addr().Is6() {
		return ""
	}

	return netip.PrefixFrom(prefix.Addr(), 48).Masked().String()
}

func fromTrustedProxy(trustedProxies []netip.Prefix, peer netip.Addr) bool {
	for _, prefix := range trustedProxies {
		if prefix.Contains(peer) {
			return true
		}
	}

	return false
}

// firstUntrustedXForwardedFor walks an X-Forwarded-For list — joined across one
// or more header lines, in order — from its right end and returns the address of
// the first entry that is not one of trustedProxies. Entries may be bare
// addresses or addresses with ports, such as "203.0.113.7:443", from which the
// port is dropped; stray empty entries are skipped.
//
// The walk stops at the first entry that does not parse: everything further left
// was appended before this request reached the trusted proxy and may have come
// straight from a client that forged them, so the caller falls back to the
// connection peer instead of trusting it. A list whose entries are all known
// proxies — or an empty one — reports false for the same reason: there is no
// verifiable client left to attribute.
func firstUntrustedXForwardedFor(lines []string, trustedProxies []netip.Prefix) (netip.Addr, bool) {
	var joined []string

	for _, line := range lines {
		if line = strings.TrimSpace(line); line != "" {
			joined = append(joined, line)
		}
	}

	entries := strings.Split(strings.Join(joined, ","), ",")
	for i := len(entries) - 1; i >= 0; i-- {
		entry := strings.TrimSpace(entries[i])
		if entry == "" {
			continue // a stray comma in the list, not a candidate to believe or reject
		}

		addr, ok := parseAddressEntry(entry)
		if !ok {
			return netip.Addr{}, false // stop here; nothing further left is trustworthy
		}
		if fromTrustedProxy(trustedProxies, addr) {
			continue // a configured proxy hop stands in for whoever it forwarded
		}

		return addr, true
	}

	return netip.Addr{}, false
}

// parseAddressEntry accepts a bare address or an address with a port and reports
// whether either form parsed. As parsePeerHost does for the connection peer, an
// IPv4-mapped entry is returned as the plain IPv4 address it carries, so that a
// hop a dual-stack proxy wrote in mapped form still matches a configured IPv4
// trusted prefix — otherwise it slips past the match and is believed as the
// visitor instead of being skipped as a proxy.
func parseAddressEntry(entry string) (netip.Addr, bool) {
	var addr netip.Addr
	var ok bool

	if addrPort, err := netip.ParseAddrPort(entry); err == nil {
		addr = addrPort.Addr()
		ok = true
	} else if plainAddr, err := netip.ParseAddr(entry); err == nil {
		addr = plainAddr
		ok = true
	}

	if !ok {
		return netip.Addr{}, false
	}

	// Normalize the representation so trusted-proxy matching and per-client keys
	// see one address per visitor instead of a mapped twin.
	if addr.Is4In6() {
		addr = addr.Unmap()
	}

	return addr, true
}

// parsePeerHost splits RemoteAddr into an address, coping with the host:port
// form net/http always sets, with IPv6 brackets, and with the two normalizations
// every per-client check needs: a zone ID is dropped, because netip.Prefix.
// Contains never matches a zoned address and trusted-proxy matching would fail,
// and an IPv4-mapped address becomes the plain IPv4 client it carries.
func parsePeerHost(remoteAddr string) (netip.Addr, bool) {
	if remoteAddr == "" {
		return netip.Addr{}, false
	}

	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}

	// A link-local address may carry a zone ID ([fe80::1%eth0]). ParseAddr
	// accepts it, but netip.Prefix.Contains never matches an address with a
	// zone (fe80::/64 does not contain fe80::1%eth0), so a trusted-proxy or
	// per-client check would silently miss it. The interface names hardware,
	// not the visitor, so drop the zone before matching.
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}

	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}

	// Normalize the representation so trusted-proxy matching and per-client
	// keys see one address per visitor instead of a mapped twin.
	if addr.Is4In6() {
		addr = addr.Unmap()
	}

	return addr, true
}

// evictToMakeRoomLocked makes room for one more tracked address without ever
// letting the map reach maxTrackedClients entries (the caller inserts right
// after this runs). Addresses idle longer than evictionIdle go first; if that
// still leaves the map full — everybody was touched recently — the least
// recently used addresses are dropped until there is room. Losing an active
// address only costs it its accumulated refill on the next request, which a
// fresh bucket restores immediately.
func (l *CreateRateLimiter) evictToMakeRoomLocked(now time.Time) {
	removed := 0

	for key, bucket := range l.buckets {
		if now.Sub(bucket.last) > evictionIdle {
			delete(l.buckets, key)
			removed++
		}
	}

	// Still full with nobody idle: drop the client touched longest ago until
	// one slot is free. Scanning for the minimum is fine at this scale and only
	// runs while a new address keeps arriving at a full tracker.
	for len(l.buckets) >= maxTrackedClients {
		oldest := ""
		oldestUse := time.Time{}
		found := false

		for key, bucket := range l.buckets {
			if !found || bucket.last.Before(oldestUse) {
				oldest, oldestUse, found = key, bucket.last, true
			}
		}
		if !found {
			break // unreachable: the loop only runs with at least one entry
		}

		delete(l.buckets, oldest)
		removed++
	}

	if removed > 0 {
		slog.Debug("quiz rate limiter evicted clients", "evicted", removed, "tracked", len(l.buckets))
	}
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

// refill adds tokens for the elapsed time and caps them at capacity, so an
// idle bucket cannot accumulate an unbounded burst.
func refill(bucket *tokenBucket, rate float64, capacity float64, now time.Time) {
	if !bucket.last.IsZero() {
		elapsed := now.Sub(bucket.last).Seconds()
		bucket.tokens = math.Min(bucket.tokens+elapsed*rate, capacity)
	}
	bucket.last = now
}
