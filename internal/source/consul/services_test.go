package consul

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/source"
	"github.com/webitel/webitel-dcctl/internal/source/nomad"
	"github.com/webitel/webitel-dcctl/internal/source/patroni"
)

// What the clients of Nomad and Patroni ask of the Consul client.
type healthyAddrser interface {
	HealthyAddrs(ctx context.Context, dc, service, tag string) ([]string, error)
}

var (
	_ healthyAddrser   = (*Clients)(nil)
	_ nomad.Resolver   = (*Clients)(nil)
	_ patroni.Resolver = (*Clients)(nil)
)

func TestHealthyAddrs(t *testing.T) {
	ctx := t.Context()

	serve := func(t *testing.T) (*fake, *http.Request) {
		t.Helper()

		var got http.Request

		f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
			got = *r.Clone(context.Background())
			_, _ = w.Write([]byte(healthBody))
		})

		return f, &got
	}

	t.Run("warm_standby_has_no_node_meta_filter", func(t *testing.T) {
		f, req := serve(t)
		c := newTestClients(t, config.ProfileWarmStandby, f.addr())

		addrs, err := c.HealthyAddrs(ctx, "dc_a", "web", "")
		require.NoError(t, err)
		assert.Equal(t, []string{"10.0.1.1:8080"}, addrs)
		assert.Equal(t, "/v1/health/service/web", req.URL.Path)
		assert.Empty(t, req.URL.Query()["node-meta"])
		assert.NotEmpty(t, req.URL.Query()["passing"])
	})

	t.Run("stretch_filters_by_node_meta_of_the_datacenter", func(t *testing.T) {
		f, req := serve(t)
		c := newTestClients(t, config.ProfileStretch, f.addr())

		_, err := c.HealthyAddrs(ctx, "dc_a", "web", "")
		require.NoError(t, err)
		assert.Equal(t, []string{"webitel_datacenter:dc_a"}, req.URL.Query()["node-meta"])
	})

	t.Run("cluster_query_has_no_node_meta_filter", func(t *testing.T) {
		f, req := serve(t)
		c := newTestClients(t, config.ProfileStretch, f.addr())

		addrs, err := c.ClusterHealthyAddrs(ctx, "dc_a", "web", "primary")
		require.NoError(t, err)
		assert.Equal(t, []string{"10.0.1.1:8080"}, addrs)
		assert.Empty(t, req.URL.Query()["node-meta"])
		assert.NotEmpty(t, req.URL.Query()["passing"])
	})

	t.Run("unknown_datacenter", func(t *testing.T) {
		f, _ := serve(t)
		c := newTestClients(t, config.ProfileStretch, f.addr())

		_, err := c.HealthyAddrs(ctx, "dc_x", "web", "")
		require.ErrorIs(t, err, ErrUnknownDatacenter)
	})

	t.Run("failure_is_classified", func(t *testing.T) {
		f := newFake(t, respond(http.StatusForbidden, "denied"))
		c := newTestClients(t, config.ProfileStretch, f.addr())

		_, err := c.HealthyAddrs(ctx, "dc_a", "web", "")

		reason, ok := source.ReasonOf(err)
		require.True(t, ok)
		assert.Equal(t, source.ReasonAuth, reason)
	})
}

func TestRegisteredAddrs(t *testing.T) {
	ctx := t.Context()

	serve := func(t *testing.T) (*fake, *http.Request) {
		t.Helper()

		var got http.Request

		f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
			got = *r.Clone(context.Background())
			_, _ = w.Write([]byte(healthBody))
		})

		return f, &got
	}

	t.Run("not_only_passing", func(t *testing.T) {
		f, req := serve(t)
		c := newTestClients(t, config.ProfileWarmStandby, f.addr())

		addrs, err := c.RegisteredAddrs(ctx, "dc_a", "web")
		require.NoError(t, err)
		assert.Equal(t, []string{"10.0.1.1:8080"}, addrs)
		assert.Equal(t, "/v1/health/service/web", req.URL.Path)
		assert.Empty(t, req.URL.Query()["passing"])
		assert.Empty(t, req.URL.Query()["tag"])
		assert.Empty(t, req.URL.Query()["node-meta"])
	})

	t.Run("stretch_filters_by_node_meta_of_the_datacenter", func(t *testing.T) {
		f, req := serve(t)
		c := newTestClients(t, config.ProfileStretch, f.addr())

		_, err := c.RegisteredAddrs(ctx, "dc_a", "web")
		require.NoError(t, err)
		assert.Equal(t, []string{"webitel_datacenter:dc_a"}, req.URL.Query()["node-meta"])
	})

	t.Run("unknown_datacenter", func(t *testing.T) {
		f, _ := serve(t)
		c := newTestClients(t, config.ProfileStretch, f.addr())

		_, err := c.RegisteredAddrs(ctx, "dc_x", "web")
		require.ErrorIs(t, err, ErrUnknownDatacenter)
	})
}

func TestClusterInstances(t *testing.T) {
	var got http.Request

	f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		got = *r.Clone(context.Background())
		_, _ = w.Write([]byte(healthBody))
	})
	c := newTestClients(t, config.ProfileStretch, f.addr())

	cl, err := c.Client("dc_a")
	require.NoError(t, err)

	nodes, _, err := cl.ClusterInstances(t.Context(), "pg", "primary", false)
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Equal(t, "/v1/health/service/pg", got.URL.Path)
	assert.Empty(t, got.URL.Query()["node-meta"], "a cluster-wide query is not filtered by datacenter")
	assert.Equal(t, []string{"primary"}, got.URL.Query()["tag"])
	assert.Empty(t, got.URL.Query()["passing"])
}

func TestExecuteQuery(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/query/webitel-api/execute", r.URL.Path)

		_, _ = w.Write([]byte(`{"Service":"webitel-api","Nodes":` + healthBody + `}`))
	})
	c := newTestClients(t, config.ProfileStretch, f.addr()).mustClient(t, "dc_a")

	nodes, _, err := c.ExecuteQuery(t.Context(), "webitel-api")
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Equal(t, "dc_a", nodes[0].NodeMeta["webitel_datacenter"])
}

func TestStretchSharesOneCluster(t *testing.T) {
	ctx := t.Context()

	t.Run("dc_a_answers_through_the_dc_b_server", func(t *testing.T) {
		ok := newFake(t, respond(http.StatusOK, healthBody))
		c := twoDatacenters(t, config.ProfileStretch, refusedAddr(t), ok.addr())

		addrs, err := c.HealthyAddrs(ctx, "dc_a", "web", "")
		require.NoError(t, err)
		assert.Equal(t, []string{"10.0.1.1:8080"}, addrs)
	})

	t.Run("warm_standby_keeps_a_cluster_per_datacenter", func(t *testing.T) {
		ok := newFake(t, respond(http.StatusOK, healthBody))
		c := twoDatacenters(t, config.ProfileWarmStandby, refusedAddr(t), ok.addr())

		_, err := c.HealthyAddrs(ctx, "dc_a", "web", "")

		reason, found := source.ReasonOf(err)
		require.True(t, found)
		assert.Equal(t, source.ReasonRefused, reason)
	})

	t.Run("tag_is_passed", func(t *testing.T) {
		var tag string

		f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
			tag = r.URL.Query().Get("tag")
			_, _ = w.Write([]byte(healthBody))
		})
		c := twoDatacenters(t, config.ProfileWarmStandby, f.addr(), f.addr())

		_, err := c.HealthyAddrs(ctx, "dc_a", "nomad", "http")
		require.NoError(t, err)
		assert.Equal(t, "http", tag)
	})
}

func TestStatusErrorKeepsTheChain(t *testing.T) {
	f := newFake(t, respond(http.StatusInternalServerError, "No cluster leader"))
	c := newTestClient(t, f.addr())

	_, _, err := c.Instances(t.Context(), "web", "", true)

	var se *source.StatusError

	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusInternalServerError, se.Code)
	assert.ErrorContains(t, err, "No cluster leader")
}
