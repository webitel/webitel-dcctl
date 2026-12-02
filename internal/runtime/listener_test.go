package runtime

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestLimitListener(t *testing.T, n int) *limitListener {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	tcp, ok := ln.(*net.TCPListener)
	require.True(t, ok, "listener is %T", ln)

	l := newLimitListener(tcp, n)

	t.Cleanup(func() { _ = l.Close() })

	return l
}

func dialTest(t *testing.T, addr net.Addr) {
	t.Helper()

	var d net.Dialer

	conn, err := d.DialContext(t.Context(), addr.Network(), addr.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
}

type acceptResult struct {
	conn net.Conn
	err  error
}

// acceptAsync runs Accept in a goroutine and returns its result channel.
func acceptAsync(l net.Listener) <-chan acceptResult {
	res := make(chan acceptResult, 1)

	go func() {
		c, err := l.Accept()
		res <- acceptResult{c, err}
	}()

	return res
}

func TestLimitListenerWaitsForClose(t *testing.T) {
	l := newTestLimitListener(t, 1)

	dialTest(t, l.Addr())
	dialTest(t, l.Addr())

	first, err := l.Accept()
	require.NoError(t, err)

	res := acceptAsync(l)

	// A listener without the limit returns the second connection at once.
	select {
	case r := <-res:
		require.FailNow(t, "Accept past the limit returned", "err: %v", r.err)
	case <-time.After(100 * time.Millisecond):
	}

	require.NoError(t, first.Close())

	select {
	case r := <-res:
		require.NoError(t, r.err)
		require.NoError(t, r.conn.Close())
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Accept did not return after a connection closed")
	}
}

func TestLimitListenerCloseWakesAccept(t *testing.T) {
	l := newTestLimitListener(t, 1)

	dialTest(t, l.Addr())

	first, err := l.Accept()
	require.NoError(t, err)

	t.Cleanup(func() { _ = first.Close() })

	res := acceptAsync(l)

	require.NoError(t, l.Close())

	select {
	case r := <-res:
		require.ErrorIs(t, r.err, net.ErrClosed)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Accept did not return after Close")
	}
}

func TestLimitConnClosesOnce(t *testing.T) {
	l := newTestLimitListener(t, 2)

	dialTest(t, l.Addr())
	dialTest(t, l.Addr())

	first, err := l.Accept()
	require.NoError(t, err)

	second, err := l.Accept()
	require.NoError(t, err)

	t.Cleanup(func() { _ = second.Close() })

	require.NoError(t, first.Close())
	require.ErrorIs(t, first.Close(), net.ErrClosed)

	assert.Len(t, l.sem, 1, "a second Close freed the place of another connection")
}

func TestLimitConnHalfCloses(t *testing.T) {
	l := newTestLimitListener(t, 1)

	var d net.Dialer

	client, err := d.DialContext(t.Context(), "tcp", l.Addr().String())
	require.NoError(t, err)

	t.Cleanup(func() { _ = client.Close() })

	conn, err := l.Accept()
	require.NoError(t, err)

	t.Cleanup(func() { _ = conn.Close() })

	cw, ok := conn.(interface{ CloseWrite() error })
	require.True(t, ok, "accepted connection %T cannot half-close", conn)
	require.NoError(t, cw.CloseWrite())

	require.NoError(t, client.SetReadDeadline(time.Now().Add(5*time.Second)))

	_, err = client.Read(make([]byte, 1))
	assert.ErrorIs(t, err, io.EOF)
}
