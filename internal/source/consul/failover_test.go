package consul

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func poolAddrs(p *pool) []string {
	addrs := make([]string, len(p.endpoints))
	for i, ep := range p.endpoints {
		addrs[i] = ep.addr
	}

	return addrs
}

func TestInvalidSession(t *testing.T) {
	ctx := t.Context()
	body := `rpc error making call: raft apply failed: invalid session "sid"`

	calls := map[string]func(*Client) error{
		"acquire": func(c *Client) error {
			_, err := c.Acquire(ctx, "k", nil, "sid")

			return err
		},
		"release": func(c *Client) error {
			_, err := c.Release(ctx, "k", nil, "sid")

			return err
		},
	}

	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			first := newFake(t, respond(http.StatusInternalServerError, body))
			second := newFake(t, respond(http.StatusOK, "true"))
			c := newTestClient(t, first.addr(), second.addr())

			err := call(c)
			require.ErrorIs(t, err, ErrSessionNotFound)
			assert.NotErrorIs(t, err, ErrOutcomeUnknown)
			assert.Zero(t, second.hits.Load())
		})
	}
}
