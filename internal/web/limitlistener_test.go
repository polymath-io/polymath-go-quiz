package web

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func TestLimitConnectionsPassesThroughWhenDisabled(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	if got := LimitConnections(ln, 0); got != ln {
		t.Errorf("LimitConnections with max=0 = %v, want the original listener", got)
	}
}

func TestLimitConnectionsBlocksWhileCapIsReached(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	limited := LimitConnections(ln, 1)

	first, err := dialAndAccept(t, limited, ln.Addr().String())
	if err != nil {
		t.Fatalf("first connection: %v", err)
	}

	// With the cap reached, Accept must not return even though another client
	// has connected (its handshake sits in the kernel backlog).
	accepted := make(chan error, 1)
	go func() {
		conn, err := limited.Accept()
		if err == nil {
			conn.Close()
		}
		accepted <- err
	}()

	second, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial second: %v", err)
	}
	defer second.Close()

	select {
	case err := <-accepted:
		t.Fatalf("Accept returned while at the cap (err=%v)", err)
	case <-time.After(250 * time.Millisecond):
	}

	// Closing the held connection frees a slot for the waiting client.
	first.Close()

	select {
	case err := <-accepted:
		if err != nil {
			t.Fatalf("Accept after release: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Accept did not return after the held connection closed")
	}
}

func TestLimitConnectionsCloseUnblocksWaitingAccept(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	limited := LimitConnections(ln, 1)

	first, err := dialAndAccept(t, limited, ln.Addr().String())
	if err != nil {
		t.Fatalf("first connection: %v", err)
	}
	defer first.Close()

	accepted := make(chan error, 1)
	go func() {
		_, err := limited.Accept()
		accepted <- err
	}()

	if err := limited.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	select {
	case err := <-accepted:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("Accept after close = %v, want net.ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Accept did not return after the listener closed")
	}
}

// prepareConn completes a TCP handshake with addr and leaves the connection
// open; used when only the server side of the accepted pair matters.
func prepareConn(t *testing.T, addr string) net.Conn {
	t.Helper()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { conn.Close() })

	return conn
}

// dialAndAccept connects to addr and waits for limited.Accept to hand back
// that connection.
func dialAndAccept(t *testing.T, limited net.Listener, addr string) (net.Conn, error) {
	t.Helper()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}

	accepted := make(chan net.Conn, 1)
	acceptErr := make(chan error, 1)
	go func() {
		conn, err := limited.Accept()
		if err != nil {
			acceptErr <- err
			return
		}
		accepted <- conn
	}()

	select {
	case conn := <-accepted:
		return conn, nil
	case err := <-acceptErr:
		conn.Close()
		return nil, err
	case <-time.After(2 * time.Second):
		conn.Close()
		t.Fatal("Accept did not return in time")
		return nil, errors.New("timeout")
	}
}

// acceptLoop hands every connection the listener accepts to a channel, until
// Accept fails. Tests that need to watch what happens to connections past a
// cap use this instead of dialAndAccept, which only ever serves one pending
// Accept call.
func acceptLoop(t *testing.T, limited net.Listener) <-chan net.Conn {
	t.Helper()

	accepted := make(chan net.Conn)
	go func() {
		for {
			conn, err := limited.Accept()
			if err != nil {
				close(accepted)
				return
			}
			select {
			case accepted <- conn:
			case <-time.After(5 * time.Second):
				conn.Close()
				return
			}
		}
	}()

	return accepted
}

func TestLimitConnectionsPerAddressCapsOneAddress(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	// The global cap is high so only the per-address half can bite here.
	limited, err := LimitConnectionsPerAddress(ln, 100, 2, nil)
	if err != nil {
		t.Fatalf("LimitConnectionsPerAddress: %v", err)
	}
	accepted := acceptLoop(t, limited)

	// Two connections open and held: they fill this address's allowance of two.
	prepareConn(t, ln.Addr().String()) // handshake only; the server side is what matters
	firstServed := <-accepted
	prepareConn(t, ln.Addr().String())
	secondServed := <-accepted

	// A third connection from that address is past its allowance. The client
	// still completes the TCP handshake (the listener had no way to know the
	// source before accepting), but the connection is closed without service.
	third, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial third: %v", err)
	}
	defer third.Close()

	_ = third.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(third, make([]byte, 1)); err == nil {
		t.Error("third connection from a capped address was served instead of closed")
	}

	// Closing the accepted connections gives their allowance back.

	// Nothing more should have been handed to the loop past the cap.
	select {
	case con := <-accepted:
		if con != nil {
			t.Error("an over-cap connection was accepted and served")
			con.Close()
		}
	case <-time.After(250 * time.Millisecond):
	}

	firstServed.Close()
	secondServed.Close()

	fourth, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial fourth: %v", err)
	}
	defer fourth.Close()

	con := <-accepted
	if con == nil {
		t.Fatal("connection after release was not accepted")
	}
	con.Close()
}

func TestLimitConnectionsPerAddressExemptsTrustedProxies(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	// The test client connects from loopback and is listed as a trusted
	// proxy, exactly as a proxied deployment sees its real clients' traffic
	// arriving from one address. Per-address accounting must not touch it, or
	// every visitor behind that proxy would fight over a handful of slots.
	limited, err := LimitConnectionsPerAddress(ln, 100, 1, []string{"127.0.0.1"})
	if err != nil {
		t.Fatalf("LimitConnectionsPerAddress: %v", err)
	}
	accepted := acceptLoop(t, limited)

	for i := range 3 {
		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("dial connection %d: %v", i+1, err)
		}
		defer conn.Close()

		served := <-accepted
		if served == nil {
			t.Fatalf("connection %d from a trusted proxy's address was not accepted", i+1)
		}
		served.Close()
	}
}

func TestLimitConnectionsPerAddressRejectsBadProxyEntries(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	if _, err := LimitConnectionsPerAddress(ln, 10, 5, []string{"not-a-proxy"}); err == nil {
		t.Error("LimitConnectionsPerAddress accepted a malformed trusted proxy entry")
	}
}

func TestLimitConnectionsPerAddressStillEnforcesGlobalCap(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	// One global slot, no per-address limit: the first connection is taken,
	// and a second from any address waits rather than being served.
	limited, err := LimitConnectionsPerAddress(ln, 1, -1, nil)
	if err != nil {
		t.Fatalf("LimitConnectionsPerAddress: %v", err)
	}

	first, err := dialAndAccept(t, limited, ln.Addr().String())
	if err != nil {
		t.Fatalf("first connection: %v", err)
	}
	defer first.Close()

	accepted := make(chan error, 1)
	go func() {
		conn, err := limited.Accept()
		if err == nil {
			conn.Close()
		}
		accepted <- err
	}()

	second, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial second: %v", err)
	}
	defer second.Close()

	select {
	case err := <-accepted:
		t.Fatalf("Accept returned while at the global cap (err=%v)", err)
	case <-time.After(250 * time.Millisecond):
	}

	first.Close()

	select {
	case err := <-accepted:
		if err != nil {
			t.Fatalf("Accept after release: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Accept did not return after the held connection closed")
	}
}

func TestLimitConnectionsPerAddressCloseUnblocksWaitingAccept(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	limited, err := LimitConnectionsPerAddress(ln, 1, -1, nil)
	if err != nil {
		t.Fatalf("LimitConnectionsPerAddress: %v", err)
	}

	first, err := dialAndAccept(t, limited, ln.Addr().String())
	if err != nil {
		t.Fatalf("first connection: %v", err)
	}
	defer first.Close()

	accepted := make(chan error, 1)
	go func() {
		_, err := limited.Accept()
		accepted <- err
	}()

	if err := limited.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	select {
	case err := <-accepted:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("Accept after close = %v, want net.ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Accept did not return after the listener closed")
	}
}

// fakeConn is a no-op connection with a test-chosen peer address, so per-address
// accounting can be driven without needing real IPv6 interfaces on the machine.
type fakeConn struct {
	remote  string // what RemoteAddr().String() returns
	closedP *bool  // set true when the limiter closes this connection
}

func (c fakeConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (c fakeConn) Write([]byte) (int, error)        { return 0, io.ErrClosedPipe }
func (c fakeConn) LocalAddr() net.Addr              { return c.peer() }
func (c fakeConn) RemoteAddr() net.Addr             { return c.peer() }
func (c fakeConn) SetDeadline(time.Time) error      { return nil }
func (c fakeConn) SetReadDeadline(time.Time) error  { return nil }
func (c fakeConn) SetWriteDeadline(time.Time) error { return nil }

func (c fakeConn) peer() net.Addr { return fakePeerAddr{str: c.remote} }

func (c fakeConn) Close() error {
	if c.closedP != nil {
		*c.closedP = true
	}
	return nil
}

type fakePeerAddr struct{ str string }

func (a fakePeerAddr) Network() string { return "tcp" }
func (a fakePeerAddr) String() string  { return a.str }

// fakeAcceptListener hands Accept the connections a test queued, one per call.
type fakeAcceptListener struct {
	conns chan net.Conn
}

func (l *fakeAcceptListener) Accept() (net.Conn, error) {
	conn := <-l.conns
	return conn, nil
}
func (l *fakeAcceptListener) Close() error   { close(l.conns); return nil }
func (l *fakeAcceptListener) Addr() net.Addr { return fakePeerAddr{str: "fake"} }

// TestLimitConnectionsPerAddressGroupsIPv6WithinSamePrefix pins that the
// connection cap keys IPv6 clients on their /64, like the other per-address
// limits: one visitor cannot spread a whole allocation across source addresses
// to multiply its allowance. IPv4-mapped peers collapse onto the IPv4 client
// they carry.
func TestLimitConnectionsPerAddressGroupsIPv6WithinSamePrefix(t *testing.T) {
	queue := make(chan net.Conn, 8)
	limited := newLimitedListener(&fakeAcceptListener{conns: queue}, 100, 2, nil)

	push := func(remote string, closedFlag *bool) {
		queue <- fakeConn{remote: remote, closedP: closedFlag}
	}

	holdOpen := func(conn net.Conn) {
		t.Cleanup(func() { conn.Close() })
	}

	firstClosed := new(bool)
	push("[2001:db8::1]:5000", firstClosed)
	if got := nextAccepted(t, limited).RemoteAddr().String(); got != "[2001:db8::1]:5000" {
		t.Fatalf("first accept peer = %q, want the first queued peer", got)
	}

	// Same /64 through a different address and port: still within an allowance of two.
	secondClosed := new(bool)
	push("[2001:db8::77]:5001", secondClosed)
	if got := nextAccepted(t, limited).RemoteAddr().String(); got != "[2001:db8::77]:5001" {
		t.Fatalf("second accept peer = %q, want the same-/64 peer", got)
	}

	// A third connection from that /64 is over the allowance: the limiter closes
	// it and keeps accepting, so the next queued peer answers instead.
	thirdClosed := new(bool)
	push("[2001:db8::99]:5002", thirdClosed)
	fourthClosed := new(bool)
	push("2001:db8:1::1", fourthClosed)
	conn := nextAccepted(t, limited)
	holdOpen(conn)
	if got := conn.RemoteAddr().String(); got != "2001:db8:1::1" {
		t.Fatalf("third accept peer = %q, want the different-/64 peer (the over-cap one should be dropped)", got)
	}
	if !*thirdClosed {
		t.Error("the over-cap connection from the same /64 was not closed")
	}

	// IPv4-mapped collapses onto plain IPv4: with a cap of one per address, the
	// mapped form takes the slot; its IPv4 twin is over the allowance and must
	// be skipped. A peer from an unrelated address queued after it proves the
	// twin was dropped rather than delivered, because Accept keeps looping past
	// the drop and hands back the next eligible connection.
	mappedQueue := make(chan net.Conn, 4)
	mappedLimited := newLimitedListener(&fakeAcceptListener{conns: mappedQueue}, 100, 1, nil)
	twinClosed := new(bool)
	mappedQueue <- fakeConn{remote: "[::ffff:192.0.2.5]:6000"}
	mappedQueue <- fakeConn{remote: "192.0.2.5:6001", closedP: twinClosed}
	mappedQueue <- fakeConn{remote: "198.51.100.7:6002"}

	if got := nextAccepted(t, mappedLimited).RemoteAddr().String(); got != "[::ffff:192.0.2.5]:6000" {
		t.Fatalf("mapped accept peer = %q, want the mapped form", got)
	}
	if got := nextAccepted(t, mappedLimited).RemoteAddr().String(); got != "198.51.100.7:6002" {
		t.Fatalf("second mapped accept peer = %q, want the unrelated peer (the twin should be dropped)", got)
	}
	if !*twinClosed {
		t.Error("the IPv4 twin of ::ffff:192.0.2.5 was not closed")
	}
}

// nextAccepted accepts one connection from limited without closing it, so the
// per-address accounting still holds when the test inspects it afterwards; the
// caller closes connections through t.Cleanup.
func nextAccepted(t *testing.T, limited net.Listener) net.Conn {
	t.Helper()

	type result struct {
		conn net.Conn
		err  error
	}
	accepted := make(chan result, 1)
	go func() {
		conn, err := limited.Accept()
		accepted <- result{conn: conn, err: err}
	}()

	select {
	case res := <-accepted:
		if res.err != nil {
			t.Fatalf("Accept: %v", res.err)
		}
		return res.conn
	case <-time.After(2 * time.Second):
		t.Fatal("Accept did not return in time")
		return nil
	}
}
