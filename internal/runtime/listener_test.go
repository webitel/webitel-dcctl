package runtime

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/log"

	"github.com/webitel/webitel-go-kit/pkg/logging"
	"github.com/webitel/webitel-go-kit/pkg/logging/logtest"
)

func newTestLimitListener(t *testing.T, n int) *limitListener {
	t.Helper()

	l, _ := newRecordedLimitListener(t, n)

	return l
}

// newRecordedLimitListener returns a limitListener on loopback and the
// recorder of its logs.
func newRecordedLimitListener(t *testing.T, n int) (*limitListener, *logtest.Recorder) {
	t.Helper()

	rec := logtest.NewRecorder()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	tcp, ok := ln.(*net.TCPListener)
	require.True(t, ok, "listener is %T", ln)

	l := newLimitListener(tcp, n, logging.New(logging.WithProvider(rec)))

	t.Cleanup(func() { _ = l.Close() })

	return l, rec
}

// countLogs returns how many records of rec have severity and body.
func countLogs(rec *logtest.Recorder, severity log.Severity, body string) int {
	n := 0

	for _, r := range rec.Records() {
		if r.Severity() == severity && r.Body().AsString() == body {
			n++
		}
	}

	return n
}

const (
	limitReachedLog = "connection limit reached, new connections wait"
	limitFreedLog   = "connections below the limit again"
)

func TestLimitListenerWarnsOncePerSaturation(t *testing.T) {
	l, rec := newRecordedLimitListener(t, 1)

	dialTest(t, l.Addr())

	first, err := l.Accept()
	require.NoError(t, err)

	t.Cleanup(func() { _ = first.Close() })

	// No place frees before Close, so every Accept finds the listener full.
	waiting := []<-chan acceptResult{acceptAsync(l), acceptAsync(l), acceptAsync(l)}

	require.Eventually(t, func() bool {
		return countLogs(rec, log.SeverityWarn, limitReachedLog) > 0
	}, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, l.Close())

	for _, res := range waiting {
		require.ErrorIs(t, (<-res).err, net.ErrClosed)
	}

	assert.Equal(t, 1, countLogs(rec, log.SeverityWarn, limitReachedLog))
	assert.Zero(t, countLogs(rec, log.SeverityInfo, limitFreedLog))
}

func TestLimitListenerWarnsAgainAfterFree(t *testing.T) {
	l, rec := newRecordedLimitListener(t, 1)

	dialTest(t, l.Addr())
	dialTest(t, l.Addr())
	dialTest(t, l.Addr())

	first, err := l.Accept()
	require.NoError(t, err)

	reached := func(n int) func() bool {
		return func() bool { return countLogs(rec, log.SeverityWarn, limitReachedLog) == n }
	}

	// The warning comes before the wait, so once it is logged the Accept
	// takes the place first frees.
	res := acceptAsync(l)

	require.Eventually(t, reached(1), 5*time.Second, 5*time.Millisecond)
	require.NoError(t, first.Close())

	second := <-res
	require.NoError(t, second.err)
	require.NoError(t, second.conn.Close())

	third, err := l.Accept()
	require.NoError(t, err)

	t.Cleanup(func() { _ = third.Close() })

	assert.Equal(t, 1, countLogs(rec, log.SeverityInfo, limitFreedLog))

	res = acceptAsync(l)

	require.Eventually(t, reached(2), 5*time.Second, 5*time.Millisecond)
	require.NoError(t, l.Close())
	require.ErrorIs(t, (<-res).err, net.ErrClosed)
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
