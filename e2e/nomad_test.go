package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	nomadapi "github.com/hashicorp/nomad/api"
	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
)

const (
	nomadPort   = 4646
	nomadConfig = "/etc/nomad.d/e2e.json"
	// appJobID is the managed job every datacenter has: a switch refuses a target
	// without one to start.
	appJobID = "e2e-app"
	// nomadWait bounds the start of a Nomad agent until it takes a job.
	nomadWait = time.Minute
)

// nomadEntrypoint moves the processes of the container out of the root cgroup, enables
// its controllers for the children and runs the agent.
const nomadEntrypoint = `set -e
mkdir -p /sys/fs/cgroup/init
for p in $(cat /sys/fs/cgroup/cgroup.procs); do echo "$p" > /sys/fs/cgroup/init/cgroup.procs 2>/dev/null || true; done
sed -e 's/ / +/g' -e 's/^/+/' /sys/fs/cgroup/cgroup.controllers > /sys/fs/cgroup/cgroup.subtree_control
exec nomad agent -config ` + nomadConfig

// startNomad runs a Nomad agent that is the server and the only client of dc, with the
// raw_exec driver for the managed jobs. dcctl finds it through the nomad service it
// registers in Consul. The HTTP API takes only clients with a certificate of the CA, as
// dcctl presents: it has no Nomad token to send, so ACLs would lock it out.
func (tp *topology) startNomad(t *testing.T, ctx context.Context, dc *datacenter) error {
	t.Helper()

	in := tlsIn("/etc/nomad.d/tls")
	ip := dc.nomad.ip.String()

	cfg, err := json.Marshal(map[string]any{
		"data_dir":  "/tmp/nomad",
		"bind_addr": "0.0.0.0",
		"advertise": map[string]string{"http": ip, "rpc": ip, "serf": ip},
		"server":    map[string]any{"enabled": true, "bootstrap_expect": 1},
		"client":    map[string]any{"enabled": true, "network_interface": "eth0"},
		"plugin":    map[string]any{"raw_exec": map[string]any{"config": map[string]any{"enabled": true}}},
		"tls": map[string]any{
			"http": true, "verify_https_client": true,
			"ca_file": in.CA, "cert_file": in.Cert, "key_file": in.Key,
		},
		// Without checks_use_advertise the checks dial the bind address, 0.0.0.0.
		"consul":               map[string]any{"address": dc.consul.addr(consulPort), "checks_use_advertise": true},
		"disable_update_check": true,
	})
	if err != nil {
		return err
	}

	return tp.run(t, ctx, dc.nomad, testcontainers.ContainerRequest{
		Image:        nomadImage,
		ExposedPorts: []string{tcp(nomadPort)},
		Env:          map[string]string{"NOMAD_SKIP_DOCKER_IMAGE_WARN": "1"},
		Files:        append(tlsFiles(dc.nomad, in), textFile(cfg, nomadConfig)),
		// The client creates cgroups: it needs a writable cgroup tree, and with cgroup v2
		// the root may delegate controllers only once no process is left in it.
		Entrypoint: []string{"sh", "-c", nomadEntrypoint},
		HostConfigModifier: func(hc *container.HostConfig) {
			hc.Privileged = true
			hc.CgroupnsMode = container.CgroupnsModePrivate
		},
	})
}

// nomadClient returns a client of the Nomad of dc through its published port, with the
// certificate of that Nomad as the client one. The caller closes it.
func nomadClient(ctx context.Context, dc *datacenter) (*nomadapi.Client, error) {
	a, err := dc.nomad.hostPort(ctx, nomadPort)
	if err != nil {
		return nil, err
	}

	return nomadapi.NewClient(&nomadapi.Config{
		Address: "https://" + a,
		TLSConfig: &nomadapi.TLSConfig{
			CACert:        dc.nomad.tls.CA,
			ClientCert:    dc.nomad.tls.Cert,
			ClientKey:     dc.nomad.tls.Key,
			TLSServerName: dc.nomad.ip.String(),
		},
	})
}

// appJob is the spec of the managed job of this stage: one task that sleeps.
func appJob() *nomadapi.Job {
	return &nomadapi.Job{
		ID:          new(appJobID),
		Type:        new(nomadapi.JobTypeService),
		Datacenters: []string{"*"},
		Meta:        map[string]string{"dcctl_stage": "1"},
		TaskGroups: []*nomadapi.TaskGroup{{
			Name:  new("app"),
			Count: new(1),
			Tasks: []*nomadapi.Task{{
				Name:      "sleep",
				Driver:    "raw_exec",
				Config:    map[string]any{"command": "/bin/sleep", "args": []string{"3600"}},
				Resources: &nomadapi.Resources{CPU: new(20), MemoryMB: new(16)},
			}},
		}},
	}
}

// registerJob registers job in dc and waits until it runs or, with stopped, keeps it
// registered with Stop=true, as a standby datacenter holds its jobs.
func (tp *topology) registerJob(t *testing.T, ctx context.Context, dc *datacenter, job *nomadapi.Job, stopped bool) error {
	t.Helper()

	nc, err := nomadClient(ctx, dc)
	if err != nil {
		return err
	}

	defer nc.Close()

	id := *job.ID
	q := (&nomadapi.WriteOptions{}).WithContext(ctx)

	if err := poll(ctx, within(t, nomadWait), func() error {
		_, _, err := nc.Jobs().Register(job, q)

		return err
	}); err != nil {
		return fmt.Errorf("register %s in %s: %w", id, dc.name, err)
	}

	if stopped {
		_, _, err := nc.Jobs().Deregister(id, false, q)

		return err
	}

	return poll(ctx, within(t, nomadWait), func() error {
		st, err := jobStateOf(ctx, nc, id)
		if err != nil {
			return err
		}

		if st.running == 0 {
			return fmt.Errorf("%s has no running allocation in %s", id, dc.name)
		}

		return nil
	})
}

// jobState is what the scenarios check of a job.
type jobState struct {
	stop    bool
	running int
}

func jobStateOf(ctx context.Context, nc *nomadapi.Client, id string) (jobState, error) {
	q := (&nomadapi.QueryOptions{}).WithContext(ctx)

	job, _, err := nc.Jobs().Info(id, q)
	if err != nil {
		return jobState{}, err
	}

	allocs, _, err := nc.Jobs().Allocations(id, false, q)
	if err != nil {
		return jobState{}, err
	}

	st := jobState{stop: job.Stop != nil && *job.Stop}

	for _, a := range allocs {
		if a.ClientStatus == nomadapi.AllocClientStatusRunning {
			st.running++
		}
	}

	return st, nil
}

// jobOf reads the state of job id in dc.
func jobOf(ctx context.Context, dc *datacenter, id string) (jobState, error) {
	nc, err := nomadClient(ctx, dc)
	if err != nil {
		return jobState{}, err
	}

	defer nc.Close()

	return jobStateOf(ctx, nc, id)
}

// stopJob stops job id in dc, as a standby datacenter holds its jobs, and waits until
// no allocation of it runs.
func stopJob(t *testing.T, dc *datacenter, id string) {
	t.Helper()

	nc, err := nomadClient(t.Context(), dc)
	require.NoError(t, err)

	defer nc.Close()

	_, _, err = nc.Jobs().Deregister(id, false, (&nomadapi.WriteOptions{}).WithContext(t.Context()))
	require.NoError(t, err, "stop %s in %s", id, dc.name)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		st, err := jobStateOf(t.Context(), nc, id)
		if assert.NoError(c, err) {
			assert.Zero(c, st.running, "running allocations of %s in %s", id, dc.name)
		}
	}, within(t, nomadWait), time.Second)
}
