package patroni_test

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/webitel/webitel-dcctl/internal/source"
	"github.com/webitel/webitel-dcctl/internal/source/patroni"
)

// memberServer serves GET /patroni with the fixture; GET /cluster is served by cluster.
func memberServer(t *testing.T, p *pki, state string, cluster func() []byte) string {
	t.Helper()

	body := fixture(t, state)

	return p.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/patroni":
			serveJSON(w, body)
		case "/cluster":
			serveJSON(w, cluster())
		default:
			http.NotFound(w, r)
		}
	}))
}

func clusterJSON(members ...patroni.Member) []byte {
	out := `{"scope":"webitel-postgres","members":[`

	for i, m := range members {
		if i > 0 {
			out += ","
		}

		out += fmt.Sprintf(`{"name":%q,"role":%q,"state":%q,"api_url":"https://%s/patroni","host":"127.0.0.1","port":5432,"timeline":4,"lag":0}`,
			m.Name, m.Role, m.State, m.Endpoint)
	}

	return []byte(out + "]}")
}

type fleet struct {
	p                *pki
	leader, rep, old string
	cluster          []byte
}

// newFleet starts a 4.1 primary, a 4.1 replica and a 4.0 replica that all report the same cluster.
func newFleet(t *testing.T) *fleet {
	t.Helper()

	f := &fleet{p: newPKI(t)}
	cluster := func() []byte { return f.cluster }
	f.leader = memberServer(t, f.p, "patroni_primary.json", cluster)
	f.rep = memberServer(t, f.p, "patroni_replica.json", cluster)
	f.old = memberServer(t, f.p, "patroni_replica_4_0.json", cluster)
	f.cluster = clusterJSON(
		patroni.Member{Name: "pg-1", Role: "leader", State: "running", Endpoint: f.leader},
		patroni.Member{Name: "pg-2", Role: "replica", State: "streaming", Endpoint: f.rep},
		patroni.Member{Name: "pg-3", Role: "replica", State: "streaming", Endpoint: f.old},
	)

	return f
}

func TestClient_Discover_staticEndpoints(t *testing.T) {
	f := newFleet(t)
	c := newClient(t, f.p, patroni.Options{Endpoints: []string{f.rep}})

	got, _, err := c.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 3)

	byName := map[string]patroni.Member{}
	for _, m := range got {
		byName[m.Name] = m
	}

	pg1 := byName["pg-1"]
	assert.True(t, pg1.Usable)
	assert.Empty(t, pg1.UnusableReason)
	assert.Equal(t, "4.1.3", pg1.Probe.Version)
	assert.Equal(t, f.leader, pg1.Endpoint)
	assert.NoError(t, pg1.Err)

	pg2 := byName["pg-2"]
	assert.True(t, pg2.Usable)

	pg3 := byName["pg-3"]
	assert.False(t, pg3.Usable, "4.0.x must not be used for operations")
	assert.Equal(t, patroni.UnusableVersion, pg3.UnusableReason)
	assert.Equal(t, "4.0.6", pg3.Probe.Version)
}

func TestClient_Discover_consulDiscovery(t *testing.T) {
	f := newFleet(t)
	host, port, err := net.SplitHostPort(f.leader)
	require.NoError(t, err)

	// Consul holds the PostgreSQL port; the REST port comes from APIPort.
	r := &fakeResolver{addrs: []string{net.JoinHostPort(host, "5432")}}
	c := newClient(t, f.p, patroni.Options{Scope: "webitel-postgres", Datacenter: "dc_a", APIPort: port, Resolver: r})

	got, _, err := c.Discover(t.Context())
	require.NoError(t, err)
	assert.Len(t, got, 3)
	assert.Equal(t, "dc_a", r.gotDC)
	assert.Equal(t, "webitel-postgres", r.gotName)
	assert.Empty(t, r.gotTag)
}

func TestClient_Discover_staticEndpointsWinOverConsul(t *testing.T) {
	f := newFleet(t)
	r := &fakeResolver{err: errors.New("consul must not be asked")}
	c := newClient(t, f.p, patroni.Options{Endpoints: []string{f.leader}, Resolver: r})

	_, _, err := c.Discover(t.Context())
	require.NoError(t, err)
	assert.Empty(t, r.gotName)
}

func TestClient_Discover_skipsUnreachableSeed(t *testing.T) {
	f := newFleet(t)
	c := newClient(t, f.p, patroni.Options{Endpoints: []string{deadAddr(t), f.leader}})

	got, endpoint, err := c.Discover(t.Context())
	require.NoError(t, err)
	assert.Len(t, got, 3)
	assert.Equal(t, "https://"+f.leader, endpoint, "the seed that answered")
}

func TestClient_Discover_allSeedsFail(t *testing.T) {
	f := newFleet(t)
	c := newClient(t, f.p, patroni.Options{Endpoints: []string{deadAddr(t), "127.0.0.1:1"}})

	_, endpoint, err := c.Discover(t.Context())
	require.Error(t, err)
	assert.Empty(t, endpoint)

	_, ok := source.ReasonOf(err)
	assert.True(t, ok, "the failure of the seeds is classified: %v", err)
}

func TestClient_Discover_noEndpoints(t *testing.T) {
	p := newPKI(t)

	_, _, err := newClient(t, p, patroni.Options{}).Discover(t.Context())
	require.ErrorIs(t, err, patroni.ErrNoEndpoints)
	require.ErrorIs(t, err, source.ErrNoEndpoints)

	r := &fakeResolver{}
	_, _, err = newClient(t, p, patroni.Options{Scope: "s", Datacenter: "dc_a", Resolver: r}).Discover(t.Context())
	require.ErrorIs(t, err, patroni.ErrNoEndpoints)

	r = &fakeResolver{err: errors.New("consul is down")}
	_, _, err = newClient(t, p, patroni.Options{Scope: "s", Datacenter: "dc_a", Resolver: r}).Discover(t.Context())
	require.ErrorContains(t, err, "consul is down")
}

func TestClient_Discover_unreachableAndTLS(t *testing.T) {
	f := newFleet(t)
	untrusted := memberServer(t, newPKI(t), "patroni_replica.json", func() []byte { return nil })
	dead := deadAddr(t)

	f.cluster = clusterJSON(
		patroni.Member{Name: "pg-1", Role: "leader", State: "running", Endpoint: f.leader},
		patroni.Member{Name: "pg-2", Role: "replica", State: "streaming", Endpoint: dead},
		patroni.Member{Name: "pg-3", Role: "replica", State: "streaming", Endpoint: untrusted},
	)
	c := newClient(t, f.p, patroni.Options{Endpoints: []string{f.leader}})

	got, _, err := c.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 3)

	assert.True(t, got[0].Usable)

	assert.False(t, got[1].Usable)
	assert.Equal(t, patroni.UnusableUnreachable, got[1].UnusableReason)
	assertReason(t, got[1].Err, source.ReasonRefused)

	assert.False(t, got[2].Usable)
	assert.Equal(t, patroni.UnusableTLS, got[2].UnusableReason)
	assertReason(t, got[2].Err, source.ReasonTLS)
}

func TestClient_Discover_stoppedMemberHasUnknownPositions(t *testing.T) {
	f := newFleet(t)
	stopped := memberServer(t, f.p, "patroni_stopped.json", func() []byte { return f.cluster })
	f.cluster = clusterJSON(patroni.Member{Name: "pg-6", Role: "replica", State: "stopped", Endpoint: stopped})
	c := newClient(t, f.p, patroni.Options{Endpoints: []string{stopped}})

	got, _, err := c.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.NotNil(t, got[0].Probe)
	assert.Nil(t, got[0].Probe.Xlog.ReceivedLocation)
	assert.Nil(t, got[0].Probe.Timeline)
}

func TestClient_Discover_memberWithoutEndpoint(t *testing.T) {
	f := newFleet(t)
	f.cluster = []byte(`{"members":[{"name":"pg-1","role":"leader","api_url":"http://10.0.0.11:8008/patroni","host":"10.0.0.11"}]}`)
	c := newClient(t, f.p, patroni.Options{Endpoints: []string{f.leader}})

	got, _, err := c.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.False(t, got[0].Usable)
	assert.Equal(t, patroni.UnusableTLS, got[0].UnusableReason)
	assert.Empty(t, got[0].Endpoint)
	assertReason(t, got[0].Err, source.ReasonInvalid)
}

func TestClient_Discover_brokenPatroniAnswer(t *testing.T) {
	p := newPKI(t)

	var addr string

	addr = p.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cluster" {
			serveJSON(w, clusterJSON(patroni.Member{Name: "pg-1", Role: "leader", State: "running", Endpoint: addr}))

			return
		}

		serveJSON(w, []byte(`{"role":"primary","patroni":{"scope":"s"}}`))
	}))

	got, _, err := newClient(t, p, patroni.Options{Endpoints: []string{addr}}).Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.False(t, got[0].Usable, "a member that does not report its version is not used")
	assert.Equal(t, patroni.UnusableVersion, got[0].UnusableReason)
}

func TestClient_Cluster(t *testing.T) {
	p := newPKI(t)
	body := fixture(t, "cluster.json")
	addr := p.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/cluster", r.URL.Path)
		serveJSON(w, body)
	}))

	got, err := newClient(t, p, patroni.Options{}).Cluster(t.Context(), addr)
	require.NoError(t, err)

	assert.Equal(t, []patroni.Member{
		{
			Name: "pg-1", Host: "10.0.0.11", APIURL: "https://10.0.0.11:8008/patroni", Endpoint: "10.0.0.11:8008",
			Role: patroni.ClusterRoleLeader, State: "running", Timeline: ptr[int64](4), FailoverPriority: 3,
		},
		{
			Name: "pg-2", Host: "10.0.0.12", APIURL: "https://10.0.0.12:8008/patroni", Endpoint: "10.0.0.12:8008",
			Role: patroni.ClusterRoleReplica, State: "streaming", Timeline: ptr[int64](4), Lag: ptr[int64](0), FailoverPriority: 2,
		},
		{
			Name: "pg-3", Host: "10.0.0.13", APIURL: "https://10.0.0.13:8008/patroni", Endpoint: "10.0.0.13:8008",
			Role: patroni.ClusterRoleReplica, State: "streaming", Timeline: ptr[int64](4), FailoverPriority: 1, NoFailover: true,
		},
		{
			// No tags and no timeline: the Patroni defaults and unknown.
			Name: "pg-6", Host: "10.0.0.16", APIURL: "https://10.0.0.16:8008/patroni", Endpoint: "10.0.0.16:8008",
			Role: patroni.ClusterRoleReplica, State: "stopped", FailoverPriority: 1,
		},
	}, got)
}

func TestClient_Cluster_standby(t *testing.T) {
	p := newPKI(t)
	body := fixture(t, "cluster_standby.json")
	addr := p.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { serveJSON(w, body) }))

	got, err := newClient(t, p, patroni.Options{}).Cluster(t.Context(), addr)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, patroni.ClusterRoleStandbyLeader, got[0].Role)
	assert.Equal(t, 2, got[0].FailoverPriority)
	assert.Equal(t, ptr[int64](1024), got[1].Lag)
}

func TestClient_Cluster_lag(t *testing.T) {
	p := newPKI(t)

	tests := []struct {
		name    string
		lag     string
		want    *int64
		invalid bool
	}{
		{name: "number", lag: `7`, want: ptr[int64](7)},
		{name: "unknown", lag: `"unknown"`},
		{name: "null", lag: `null`},
		{name: "other_string", lag: `"lots"`, invalid: true},
		{name: "object", lag: `{}`, invalid: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr := p.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				serveJSON(w, []byte(`{"members":[{"name":"pg-1","lag":`+tt.lag+`}]}`))
			}))

			got, err := newClient(t, p, patroni.Options{}).Cluster(t.Context(), addr)
			if tt.invalid {
				assertReason(t, err, source.ReasonInvalid)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got[0].Lag)
		})
	}
}

func TestClient_Cluster_rejectsPlainHTTPMember(t *testing.T) {
	p := newPKI(t)
	addr := p.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		serveJSON(w, []byte(`{"members":[{"name":"pg-1","api_url":"http://10.0.0.11:8008/patroni","host":"10.0.0.11"}]}`))
	}))

	got, err := newClient(t, p, patroni.Options{}).Cluster(t.Context(), addr)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Empty(t, got[0].Endpoint, "a member without an https API URL must not get an endpoint")
}
