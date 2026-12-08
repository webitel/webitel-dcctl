package e2e

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
)

const (
	patroniScope    = "webitel-postgres"
	patroniUser     = "patroni"
	patroniPassword = "patroni-e2e"
	patroniAPIPort  = 8008
	postgresPort    = 5432

	patroniPrimary       = "primary"
	patroniStandbyLeader = "standby_leader"

	// patroniWait bounds a bootstrap or a role change of a cluster.
	patroniWait = 2 * time.Minute
	// patroniTTL is the ttl of the leader key, in seconds.
	patroniTTL = 180
	// walReceiverTimeout is how long a standby streams from a primary it lost.
	walReceiverTimeout = 10 * time.Second
)

// startPatroni runs the single member of the Patroni cluster of dc, with the Consul of
// dc as its DCS and the REST API on TLS. With upstream it bootstraps as a standby
// cluster following that member, as the patroni role renders it for a datacenter other
// than the primary one.
func (tp *topology) startPatroni(t *testing.T, ctx context.Context, dc *datacenter, upstream *node, image string) error {
	t.Helper()

	n := dc.patroni
	in := tlsIn("/etc/patroni/tls")

	dcs := map[string]any{
		// The leader key outlives a datacenter frozen for a failover: its primary is
		// still primary on the timeline it had when it comes back, as when only the
		// link between the datacenters was lost.
		"ttl":                     patroniTTL,
		"loop_wait":               2,
		"retry_timeout":           5,
		"maximum_lag_on_failover": 1 << 20,
		"postgresql": map[string]any{
			"use_pg_rewind": true,
			"use_slots":     false,
			"parameters": map[string]any{
				"wal_keep_size": "256MB", "wal_log_hints": "on",
				// A failover waits for its target to stop streaming from the lost
				// primary, which a standby notices only after this timeout.
				"wal_receiver_timeout": walReceiverTimeout.String(),
			},
		},
	}

	if upstream != nil {
		dcs["standby_cluster"] = map[string]any{
			"host":                   upstream.ip.String(),
			"port":                   postgresPort,
			"create_replica_methods": []string{"basebackup"},
		}
	}

	cred := func(user string) map[string]string {
		return map[string]string{"username": user, "password": user + "-e2e"}
	}

	// As the patroni role renders it: replication from the members of every datacenter,
	// the rest from the members of its own, and replication over loopback, where Patroni
	// reads the timeline of a standby. pg_rewind from the members of every datacenter,
	// which the demotion of an old primary needs, is ahead of the role.
	hba := make([]string, 0, 4+2*len(tp.dcs))
	hba = append(hba,
		"local all all peer",
		"host all all 127.0.0.1/32 scram-sha-256",
		"host all all "+n.ip.String()+"/32 scram-sha-256",
		"host replication replicator 127.0.0.1/32 scram-sha-256",
	)

	for _, d := range tp.dcs {
		ip := d.patroni.ip.String()
		hba = append(hba,
			"host replication replicator "+ip+"/32 scram-sha-256",
			"host postgres rewind "+ip+"/32 scram-sha-256",
		)
	}

	// JSON is YAML, which Patroni reads.
	cfg, err := json.Marshal(map[string]any{
		"scope": patroniScope,
		"name":  n.name,
		"restapi": map[string]any{
			"listen":          fmt.Sprintf("0.0.0.0:%d", patroniAPIPort),
			"connect_address": n.addr(patroniAPIPort),
			"certfile":        in.Cert,
			"keyfile":         in.Key,
			"authentication":  map[string]string{"username": patroniUser, "password": patroniPassword},
		},
		"consul": map[string]any{
			"host":                   dc.consul.addr(consulPort),
			"register_service":       true,
			"service_check_interval": "1s",
		},
		"bootstrap": map[string]any{
			"dcs":    dcs,
			"initdb": []any{map[string]string{"encoding": "UTF8"}, "data-checksums"},
		},
		"postgresql": map[string]any{ // #nosec G101 -- throwaway credentials of a test cluster.
			"listen":          fmt.Sprintf("127.0.0.1,%s:%d", n.ip, postgresPort),
			"connect_address": n.addr(postgresPort),
			"data_dir":        "/var/lib/postgresql/data/patroni",
			"bin_dir":         "/usr/lib/postgresql/17/bin",
			"pgpass":          "/tmp/pgpass",
			"authentication": map[string]any{
				"superuser":   cred("postgres"),
				"replication": cred("replicator"),
				"rewind":      cred("rewind"),
			},
			"pg_hba": hba,
		},
	})
	if err != nil {
		return err
	}

	return tp.run(t, ctx, n, testcontainers.ContainerRequest{
		Image:              image,
		ExposedPorts:       []string{tcp(patroniAPIPort)},
		Files:              append(tlsFiles(n, in), textFile(cfg, "/etc/patroni/patroni.yml")),
		HostConfigModifier: filtering,
	})
}

// patroniState is what the scenarios read from GET /patroni.
type patroniState struct {
	Role  string `json:"role"`
	State string `json:"state"`
	// Timeline is 0 when Patroni reports none: timelines start at 1.
	Timeline         int64  `json:"timeline"`
	ReplicationState string `json:"replication_state"`
}

// patroniConfig is what the scenarios read from GET /config.
type patroniConfig struct {
	StandbyCluster *struct {
		Host string `json:"host"`
	} `json:"standby_cluster"`
}

// patroniGet reads path of the REST API of n through its published port, verifying the
// certificate of n against the CA.
func (tp *topology) patroniGet(ctx context.Context, n *node, path string, out any) error {
	a, err := n.hostPort(ctx, patroniAPIPort)
	if err != nil {
		return err
	}

	tr := &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs:    tp.ca.Pool,
		ServerName: n.ip.String(),
		MinVersion: tls.VersionTLS12,
	}}
	defer tr.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+a+path, nil)
	if err != nil {
		return err
	}

	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return err
	}

	defer func() { _ = resp.Body.Close() }()

	// GET /patroni answers 503 with the same body when PostgreSQL is not running.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}

	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("GET %s of %s: %s: %w", path, n.name, resp.Status, err)
	}

	return nil
}

// patroniOf reads the state and the dynamic config of the member of dc.
func (tp *topology) patroniOf(ctx context.Context, dc *datacenter) (patroniState, patroniConfig, error) {
	var (
		st  patroniState
		cfg patroniConfig
	)

	if err := tp.patroniGet(ctx, dc.patroni, "/patroni", &st); err != nil {
		return st, cfg, err
	}

	err := tp.patroniGet(ctx, dc.patroni, "/config", &cfg)

	return st, cfg, err
}

// patroniCheck tells why a member is not in the wanted role yet.
type patroniCheck func(patroniState, patroniConfig) error

// roleOf wants a running member in role, which is not a standby cluster.
func roleOf(role string) patroniCheck {
	return func(st patroniState, cfg patroniConfig) error {
		switch {
		case st.Role != role || st.State != "running":
			return fmt.Errorf("role %q, state %q, want %q running", st.Role, st.State, role)
		case cfg.StandbyCluster != nil:
			return fmt.Errorf("standby_cluster follows %s", cfg.StandbyCluster.Host)
		}

		return nil
	}
}

// standbyOf wants a standby leader that streams from the member of upstream and
// reports its timeline, which dcctl compares with the primary one.
func standbyOf(upstream *datacenter) patroniCheck {
	return func(st patroniState, cfg patroniConfig) error {
		switch {
		case st.Role != patroniStandbyLeader || st.ReplicationState != "streaming":
			return fmt.Errorf("role %q, replication %q, want %q streaming", st.Role, st.ReplicationState, patroniStandbyLeader)
		case st.Timeline == 0:
			return errors.New("no timeline: Patroni reads it over a replication connection to 127.0.0.1")
		case cfg.StandbyCluster == nil:
			return errors.New("no standby_cluster in the config")
		case cfg.StandbyCluster.Host != upstream.patroni.ip.String():
			return fmt.Errorf("standby_cluster follows %s, want %s", cfg.StandbyCluster.Host, upstream.patroni.ip)
		}

		return nil
	}
}

// waitRole waits until the member of dc passes check and returns its state.
func (tp *topology) waitRole(t *testing.T, dc *datacenter, check patroniCheck) patroniState {
	t.Helper()

	var last patroniState

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		st, cfg, err := tp.patroniOf(t.Context(), dc)
		if !assert.NoError(c, err) {
			return
		}

		if assert.NoError(c, check(st, cfg), "patroni of %s", dc.name) {
			last = st
		}
	}, within(t, patroniWait), time.Second)

	return last
}

// psql runs sql as the superuser on the member of dc and returns its unaligned output.
func psql(t *testing.T, dc *datacenter, sql string) string {
	t.Helper()

	code, r, err := dc.patroni.c.Exec(t.Context(), []string{"psql", "-U", "postgres", "-d", "postgres", "-XAtqc", sql}, tcexec.Multiplexed())
	require.NoError(t, err)

	out, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Zero(t, code, "psql on %s: %s", dc.name, out)

	return strings.TrimSpace(string(out))
}
