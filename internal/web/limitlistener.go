package web

import (
	"net"
	"sync"
)

// LimitConnections wraps ln so that at most max connections are open at once:
// Accept blocks while the cap is reached and returns a connection as soon as
// one closes, so a connection flood cannot drive the process out of file
// descriptors. A max of zero or less returns ln unchanged. Closing the
// returned listener unblocks any waiting Accept with net.ErrClosed.
func LimitConnections(ln net.Listener, max int) net.Listener {
	if max <= 0 {
		return ln
	}

	slots := make(chan struct{}, max)
	for i := 0; i < max; i++ {
		slots <- struct{}{}
	}

	return &limitedListener{inner: ln, slots: slots, done: make(chan struct{})}
}

type limitedListener struct {
	inner net.Listener

	// slots holds one token per allowed open connection. Accept takes a token
	// before accepting and the accepted connection returns it on Close.
	slots chan struct{}

	// done is closed once, when the listener is closed, to wake up Accepts
	// waiting for a slot or an inner accept.
	done chan struct{}

	closeOnce sync.Once
}

func (l *limitedListener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		return nil, net.ErrClosed
	default:
	}

	select {
	case <-l.slots:
	case <-l.done:
		return nil, net.ErrClosed
	}

	conn, err := l.inner.Accept()
	if err != nil {
		// No connection came of it; give the slot back for the next attempt.
		l.slots <- struct{}{}
		return nil, err
	}

	return &limitedConn{Conn: conn, slots: l.slots}, nil
}

func (l *limitedListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return l.inner.Close()
}

func (l *limitedListener) Addr() net.Addr { return l.inner.Addr() }

type limitedConn struct {
	net.Conn
	slots chan struct{}

	closeOnce sync.Once
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.closeOnce.Do(func() { c.slots <- struct{}{} })
	return err
}
