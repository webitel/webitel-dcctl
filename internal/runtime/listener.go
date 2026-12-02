package runtime

import (
	"net"
	"sync"
)

// limitListener keeps at most cap(sem) accepted connections open; Accept
// waits for one of them to close. Unlike netutil.LimitListener it hands out
// connections that embed *net.TCPConn, so the HTTP server can still
// half-close a connection it refuses and the client reads the error answer
// before the reset.
type limitListener struct {
	*net.TCPListener

	sem       chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

func newLimitListener(ln *net.TCPListener, n int) *limitListener {
	return &limitListener{
		TCPListener: ln,
		sem:         make(chan struct{}, n),
		done:        make(chan struct{}),
	}
}

// Accept waits for a free place, then accepts the next connection.
func (l *limitListener) Accept() (net.Conn, error) {
	select {
	case l.sem <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}

	c, err := l.AcceptTCP()
	if err != nil {
		<-l.sem

		return nil, err
	}

	return &limitConn{TCPConn: c, release: sync.OnceFunc(func() { <-l.sem })}, nil
}

// Close stops the listener and wakes an Accept waiting for a place.
func (l *limitListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })

	return l.TCPListener.Close()
}

// limitConn frees its place in the limitListener on the first Close.
type limitConn struct {
	*net.TCPConn

	release func()
}

func (c *limitConn) Close() error {
	defer c.release()

	return c.TCPConn.Close()
}
