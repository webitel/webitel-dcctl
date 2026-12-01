package coord_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/source/consul"
)

func TestNewKVs(t *testing.T) {
	servers := []config.ConsulServer{
		{Address: "127.0.0.1:1", Datacenter: "dc_b"},
		{Address: "127.0.0.1:2", Datacenter: "dc_a"},
	}

	newClients := func(profile config.Profile, stale bool) *consul.Clients {
		c, err := consul.New(consul.Options{
			Profile: profile, NodeMetaKey: "dc", Servers: servers,
			SessionTTL: testTTL, Timeout: testTimeout, AllowStale: stale,
		})
		require.NoError(t, err)

		return c
	}

	names := func(kvs []coord.KV) []string {
		out := make([]string, 0, len(kvs))
		for _, s := range kvs {
			out = append(out, s.Name)
		}

		return out
	}

	kvs, err := coord.NewKVs(config.ProfileWarmStandby, newClients(config.ProfileWarmStandby, false))
	require.NoError(t, err)
	assert.Equal(t, []string{"dc_a", "dc_b"}, names(kvs))

	kvs, err = coord.NewKVs(config.ProfileStretch, newClients(config.ProfileStretch, false))
	require.NoError(t, err)
	assert.Equal(t, []string{coord.StretchName}, names(kvs), "one lock and one record in the global consul")

	_, err = coord.NewKVs(config.ProfileWarmStandby, newClients(config.ProfileWarmStandby, true))
	require.Error(t, err, "stale reads are refused")
}
