package web

import (
	"fmt"
	"net"
	"net/netip"
	"sync"
)

// DefaultMaxConnectionsPerAddress is how many open connections one client
// address may hold at once, unless the server flag says otherwise. Raise it for
// deployments where many visitors share one source address: a carrier-grade NAT
// or an office egress puts every user behind a single IP, and a limit set below
// their combined concurrency would lock them out. A negative value disables the
// per-address half of the cap entirely; the global cap keeps applying either way.
const DefaultMaxConnectionsPerAddress = 128

// LimitConnections wraps ln so that at most max connections are open at once:
// Accept blocks while the cap is reached and returns a connection as soon as one
// closes, so a connection flood cannot drive the process out of file
// descriptors. A max of zero or less returns ln unchanged. Closing the returned
// listener unblocks any waiting Accept with net.ErrClosed.
func LimitConnections(ln net.Listener, max int) net.Listener {
	if max <= 0 {
		return ln
	}

	// No per-address accounting: the old wrapper never had one.
	return newLimitedListener(ln, max, 0, nil)
}

// LimitConnectionsPerAddress wraps ln so that at most max connections are open
// in total and at most maxPerAddress of them come from any one client address.
// As with LimitConnections, Accept blocks while a cap is reached and a closed
// connection frees its slot; closing the listener unblocks waiting Accepts with
// net.ErrClosed. A non-positive max disables the global half, and a
// non-positive maxPerAddress disables the per-address half.
//
// Connections are keyed by address, not by socket: one client using many source
// ports still counts as one address, which is what makes the cap meaningful.
// The peer of an accepted connection that matches trustedProxies represents
// unknown numbers of real clients — a reverse proxy fans every visitor out onto
// its own upstream pool — so those connections skip per-address accounting
// rather than fighting each other for slots; the global cap still bounds them.
//
// An address over its allowance does not keep Accept blocked: once the peer is
// known only after accepting, the extra connection is closed immediately instead
// of being held in the backlog. trustedProxyEntries use the same form as the
// server's -trusted-proxy flag; a malformed entry fails here, loudly.
func LimitConnectionsPerAddress(ln net.Listener, max int, maxPerAddress int, trustedProxyEntries []string) (net.Listener, error) {
	trusted, err := parseTrustedProxyEntries(trustedProxyEntries)
	if err != nil {
		return nil, fmt.Errorf("parse trusted proxies: %w", err)
	}

	return newLimitedListener(ln, max, maxPerAddress, trusted), nil
}

func newLimitedListener(ln net.Listener, max int, maxPerAddress int, trusted []netip.Prefix) *limitedListener {
	l := &limitedListener{inner: ln, trustedProxies: trusted, done: make(chan struct{})}

	if max > 0 {
		l.slots = make(chan struct{}, max)
		for i := 0; i < max; i++ {
			l.slots <- struct{}{}
		}
	}

	if maxPerAddress > 0 {
		l.perAddress = newAddressSlots(maxPerAddress)
	}

	return l
}

type limitedListener struct {
	inner net.Listener

	// slots holds one token per allowed open connection when a global cap is
	// set; nil disables the half. Accept takes a token before accepting and the
	// accepted connection returns it on Close.
	slots chan struct{}

	// perAddress accounts for connections held by each client address, or nil
	// when that cap is disabled.
	perAddress *addressSlots

	// trustedProxies are the proxies whose connections skip per-address
	// accounting; see LimitConnectionsPerAddress.
	trustedProxies []netip.Prefix

	// done is closed once, when the listener is closed, to wake up Accepts
	// waiting for a slot or an inner accept.
	done chan struct{}

	closeOnce sync.Once
}

func (l *limitedListener) Accept() (net.Conn, error) {
	for {
		select {
		case <-l.done:
			return nil, net.ErrClosed
		default:
		}

		if l.slots != nil {
			select {
			case <-l.slots:
			case <-l.done:
				return nil, net.ErrClosed
			}
		}

		conn, err := l.inner.Accept()
		if err != nil {
			// No connection came of it; give the slot back for the next attempt.
			l.releaseGlobal()
			return nil, err
		}

		release := func() { l.releaseGlobal() }

		if l.perAddress != nil {
			remote := conn.RemoteAddr().String()
			key := addressKey(remote)

			if peer, ok := parsePeerHost(remote); ok && fromTrustedProxy(l.trustedProxies, peer) {
				// A trusted proxy stands in for many clients; its connections
				// are bounded by the global cap alone.
				return &limitedConn{Conn: conn, release: release}, nil
			}

			if !l.perAddress.acquire(key) {
				// Past this address's allowance: drop it and keep serving. The
				// global token goes back for the next connection accepted.
				_ = conn.Close() // past the allowance; dropping it is the point
				release()
				continue
			}

			return &limitedConn{Conn: conn, release: func() {
				l.perAddress.release(key)
				release()
			}}, nil
		}

		return &limitedConn{Conn: conn, release: release}, nil
	}
}

// releaseGlobal hands one global slot back; it is a no-op without a cap.
func (l *limitedListener) releaseGlobal() {
	if l.slots != nil {
		l.slots <- struct{}{}
	}
}

func (l *limitedListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return l.inner.Close()
}

func (l *limitedListener) Addr() net.Addr { return l.inner.Addr() }

// addressKey identifies a connection's source for per-address accounting: the
// client identity from clientAddressGroup, so one visitor using many ports — or
// many addresses inside one IPv6 /64 — is still counted once. An unparseable
// RemoteAddr falls back to the raw value, which keeps every key distinct rather
// than merging unknown sources into one slot.
func addressKey(remoteAddr string) string {
	if addr, ok := parsePeerHost(remoteAddr); ok {
		return clientAddressGroup(addr)
	}

	return remoteAddr
}

// addressSlots counts the open connections each client address holds and hands
// them out against a per-address maximum.
type addressSlots struct {
	max  int
	mu   sync.Mutex
	open map[string]int // address -> connections it holds open
}

func newAddressSlots(max int) *addressSlots {
	return &addressSlots{max: max, open: make(map[string]int)}
}

// acquire claims one of an address's connection slots, reporting false when the
// address already holds its maximum.
func (a *addressSlots) acquire(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.open[key] >= a.max {
		return false
	}

	a.open[key]++
	return true
}

// release gives one of an address's connections back. It must be called for
// every connection that was acquired, or the address would slowly lose its
// allowance until it was locked out permanently.
func (a *addressSlots) release(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	open := a.open[key] - 1
	if open > 0 {
		a.open[key] = open
	} else {
		delete(a.open, key)
	}
}

type limitedConn struct {
	net.Conn

	// release returns every slot this connection held: the global one and,
	// when there was one, its address's. It runs at most once per connection.
	release func()

	closeOnce sync.Once
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.closeOnce.Do(c.release)
	return err
}
