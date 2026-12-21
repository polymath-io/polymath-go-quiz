package web

import (
	"errors"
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
