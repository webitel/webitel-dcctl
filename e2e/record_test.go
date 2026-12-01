package e2e

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/source/consul"
)

// recordVoters runs a Consul of warm_standby for each datacenter of dcs and returns the
// coordinator of their KVs, with the client of each.
func recordVoters(t *testing.T, dcs ...string) (*coord.Coordinator, map[string]*consul.Client) {
	t.Helper()

	servers := make([]config.ConsulServer, 0, len(dcs))
	for _, dc := range dcs {
		servers = append(servers, config.ConsulServer{Address: startConsul(t), Datacenter: dc})
	}

	_, clients := integrationKVs(t, config.ProfileWarmStandby, servers...)

	voters := make([]coord.Voter, 0, len(dcs))
	byName := make(map[string]*consul.Client, len(dcs))

	for _, dc := range dcs {
		c := mustClient(t, clients, dc)
		voters = append(voters, coord.NewKVVoter(dc, c))
		byName[dc] = c
	}

	co, err := coord.New(voters, 5*time.Second, quietLog())
	require.NoError(t, err)

	return co, byName
}

func putState(t *testing.T, c *consul.Client, s kv.State) {
	t.Helper()

	value, err := kv.EncodeState(s, nil)
	require.NoError(t, err)

	ok, err := c.KVCAS(t.Context(), kv.StateKey, value, 0)
	require.NoError(t, err)
	require.True(t, ok)
}

func stateOf(t *testing.T, c *consul.Client) kv.State {
	t.Helper()

	e, _, err := c.KVGet(t.Context(), kv.StateKey)
	require.NoError(t, err)
	require.NotNil(t, e, "%s is set", kv.StateKey)

	var s kv.State
	require.NoError(t, json.Unmarshal(e.Value, &s))

	s.UpdatedAt = time.Time{}

	return s
}

// The Consul KV of dc_b lost dcctl/state, 2 datacenters without an arbiter: the reseed
// creates it as a copy of the record of dc_a, which is then in effect, and only once.
func TestIntegrationReseed(t *testing.T) {
	co, clients := recordVoters(t, "dc_a", "dc_b")
	held := kv.State{Generation: 5, ActiveDatacenter: "dc_a", OpID: "op5", PatroniTimeline: 4}
	putState(t, clients["dc_a"], held)

	view, err := co.Read(t.Context())
	require.NoError(t, err)
	require.Nil(t, view.Effective)

	a, err := co.Reseed(t.Context(), "dc_b", held)
	require.NoError(t, err)
	assert.Equal(t, coord.AlignWritten, a.Outcome)
	assert.Equal(t, held, stateOf(t, clients["dc_b"]))

	view, err = co.Read(t.Context())
	require.NoError(t, err)
	require.NotNil(t, view.Effective)
	assert.Equal(t, coord.KeyOf(held), coord.KeyOf(view.Effective.State))

	_, err = co.Reseed(t.Context(), "dc_b", held)
	require.ErrorIs(t, err, coord.ErrReseedRefused)
}

// dc_a and dc_b hold different payloads of revision 1 and the Consul KV of dc_c lost
// the key: the choice writes the kept payload at revision 2 on both and creates it on
// dc_c, stale against the effective record.
func TestIntegrationChoosePayload(t *testing.T) {
	co, clients := recordVoters(t, "dc_a", "dc_b", "dc_c")
	x := kv.State{Generation: 5, Revision: 1, ActiveDatacenter: "dc_a", OpID: "op5", PatroniTimeline: 4}
	y := x
	y.NeedsRecovery = []string{"dc_b"}

	putState(t, clients["dc_a"], x)
	putState(t, clients["dc_b"], y)

	view, err := co.Read(t.Context())
	require.NoError(t, err)
	require.NotNil(t, view.Effective)
	require.False(t, view.Effective.Settled)

	res, err := co.ChoosePayload(t.Context(), y, []kv.State{x})
	require.NoError(t, err)
	assert.Equal(t, coord.Committed, res.Commitment)

	want := y
	want.Revision = 2

	for _, dc := range []string{"dc_a", "dc_b", "dc_c"} {
		assert.Equal(t, want, stateOf(t, clients[dc]), dc)
	}
}
