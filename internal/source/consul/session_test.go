package consul

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/webitel/webitel-dcctl/internal/source"
)

func TestSessions(t *testing.T) {
	ctx := t.Context()

	t.Run("create_uses_the_configured_ttl_lock_delay_release_and_no_node_checks", func(t *testing.T) {
		var body map[string]any

		f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			_, _ = w.Write([]byte(`{"ID":"sid"}`))
		})
		c := newTestClient(t, f.addr())
		c.sessionTTL, c.lockDelay = 15*time.Second, 15*time.Second

		id, err := c.CreateSession(ctx, "dcctl/op")
		require.NoError(t, err)
		assert.Equal(t, "sid", id)
		assert.Equal(t, "15s", body["TTL"])
		assert.Equal(t, "15000ms", body["LockDelay"])
		assert.Equal(t, "release", body["Behavior"])
		assert.Equal(t, []any{}, body["NodeChecks"])
	})

	t.Run("renew_of_an_expired_session", func(t *testing.T) {
		f := newFake(t, respond(http.StatusNotFound, ""))
		c := newTestClient(t, f.addr())

		require.ErrorIs(t, c.RenewSession(ctx, "sid"), ErrSessionNotFound)
	})

	t.Run("acquire_fails_over_and_is_classified_when_no_server_answers", func(t *testing.T) {
		c := newTestClient(t, refusedAddr(t), refusedAddr(t))

		_, err := c.Acquire(ctx, "dcctl/lock", []byte("me"), "sid")

		reason, ok := source.ReasonOf(err)
		require.True(t, ok)
		assert.Equal(t, source.ReasonRefused, reason)
	})
}

func TestSessionGoneOnAcquire(t *testing.T) {
	first := newFake(t, respond(http.StatusInternalServerError, `rpc error: raft apply failed: invalid session "sid"`))
	second := newFake(t, respond(http.StatusOK, "true"))
	c := newTestClient(t, first.addr(), second.addr())

	_, err := c.Acquire(t.Context(), "dcctl/lock", nil, "sid")
	require.ErrorIs(t, err, ErrSessionNotFound)

	_, classified := source.ReasonOf(err)
	assert.False(t, classified)
	assert.Zero(t, second.hits.Load())
}
