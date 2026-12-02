package runtime

import (
	"context"
	"net"
	"sync"
	"sync/atomic"

	"github.com/webitel/webitel-go-kit/pkg/logging"
)

// limitListener keeps at most cap(sem) accepted connections open; Accept
// waits for one of them to close. Unlike netutil.LimitListener it hands out
// connections that embed *net.TCPConn, so the HTTP server can still
// half-close a connection it refuses and the client reads the error answer
// before the reset.
type limitListener struct {
	ln  *net.TCPListener
	log *logging.Logger

	sem       chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	// full is set when Accept found no free place and cleared when one finds
	// a free place again, so the limit is logged once per saturation.
	full atomic.Bool
}

func newLimitListener(ln *net.TCPListener, n int, log *logging.Logger) *limitListener {
	return &limitListener{
		ln:   ln,
		log:  log,
		sem:  make(chan struct{}, n),
		done: make(chan struct{}),
	}
}

// Accept waits for a free place, then accepts the next connection.
func (l *limitListener) Accept() (net.Conn, error) {
	if err := l.acquire(); err != nil {
		return nil, err
	}

	c, err := l.ln.AcceptTCP()
	if err != nil {
		<-l.sem

		return nil, err
	}

	return &limitConn{TCPConn: c, release: sync.OnceFunc(func() { <-l.sem })}, nil
}

func (l *limitListener) acquire() error {
	select {
	case l.sem <- struct{}{}:
		if l.full.CompareAndSwap(true, false) {
			l.log.InfoCtx(context.Background(), "connections below the limit again", l.fields()...)
		}

		return nil
	default:
	}

	// The kernel still completes the handshake of a waiting client, so
	// nothing but this line tells why it gets no answer.
	if l.full.CompareAndSwap(false, true) {
		l.log.WarnCtx(context.Background(), "connection limit reached, new connections wait", l.fields()...)
	}

	select {
	case l.sem <- struct{}{}:
		return nil
	case <-l.done:
		return net.ErrClosed
	}
}

func (l *limitListener) fields() []logging.Field {
	return []logging.Field{logging.Str("listen.http", l.ln.Addr().String()), logging.Int("limit", cap(l.sem))}
}

// Addr returns the address of the listener.
func (l *limitListener) Addr() net.Addr {
	return l.ln.Addr()
}

// Close stops the listener and wakes an Accept waiting for a place.
func (l *limitListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })

	return l.ln.Close()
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
