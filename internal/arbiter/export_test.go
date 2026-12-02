package arbiter

import "net"

// RunWithHealth is Run with health timings short enough for tests.
var RunWithHealth = serve

// NewRecordingConn wraps conn as the client of addr does after a handshake.
func NewRecordingConn(addr string, conn net.Conn, heard bool) (net.Conn, *Client) {
	c := &Client{addr: addr}
	r := newRecordingConn(conn, c)
	r.heard.Store(heard)

	return r, c
}

// LastConnErr is why the last connection of c broke.
func (c *Client) LastConnErr() error {
	if p := c.lastConnErr.Load(); p != nil {
		return *p
	}

	return nil
}
