package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	nomadapi "github.com/hashicorp/nomad/api"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
)

const (
	nomadPort   = 4646
	nomadConfig = "/etc/nomad.d/e2e.json"
	// appJob is the managed job every datacenter has: a switch refuses a target without
	// one to start.
	appJob = "e2e-app"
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
// registers in Consul and talks to it over TLS.
func (tp *topology) startNomad(ctx context.Context, dc *datacenter) error {
	in := tlsIn("/etc/nomad.d/tls")
	ip := dc.nomad.ip.String()

	cfg, err := json.Marshal(map[string]any{
		"data_dir":  "/tmp/nomad",
		"bind_addr": "0.0.0.0",
		"advertise": map[string]string{"http": ip, "rpc": ip, "serf": ip},
		"server":    map[string]any{"enabled": true, "bootstrap_expect": 1},
		"client":    map[string]any{"enabled": true, "network_interface": "eth0"},
		"plugin":    map[string]any{"raw_exec": map[string]any{"config": map[string]any{"enabled": true}}},
		"tls":       map[string]any{"http": true, "ca_file": in.CA, "cert_file": in.Cert, "key_file": in.Key},
		// Without checks_use_advertise the checks dial the bind address, 0.0.0.0.
		"consul":               map[string]any{"address": dc.consul.addr(consulPort), "checks_use_advertise": true},
		"disable_update_check": true,
	})
	if err != nil {
		return err
	}

	return tp.run(ctx, dc.nomad, testcontainers.ContainerRequest{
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

// nomadClient returns a client of the Nomad of dc through its published port. The
// caller closes it.
func nomadClient(ctx context.Context, dc *datacenter) (*nomadapi.Client, error) {
	a, err := dc.nomad.hostPort(ctx, nomadPort)
	if err != nil {
		return nil, err
	}

	return nomadapi.NewClient(&nomadapi.Config{
		Address:   "https://" + a,
		TLSConfig: &nomadapi.TLSConfig{CACert: dc.nomad.tls.CA, TLSServerName: dc.nomad.ip.String()},
	})
}

// registerApp registers appJob in dc and waits until it runs or, with stopped, keeps it
// registered with Stop=true, as a standby datacenter holds its jobs.
func (tp *topology) registerApp(ctx context.Context, dc *datacenter, stopped bool) error {
	nc, err := nomadClient(ctx, dc)
	if err != nil {
		return err
	}

	defer nc.Close()

	job := &nomadapi.Job{
		ID:          new(appJob),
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

	q := (&nomadapi.WriteOptions{}).WithContext(ctx)

	if err := poll(ctx, nomadWait, func() error {
		_, _, err := nc.Jobs().Register(job, q)

		return err
	}); err != nil {
		return fmt.Errorf("register %s in %s: %w", appJob, dc.name, err)
	}

	if stopped {
		_, _, err := nc.Jobs().Deregister(appJob, false, q)

		return err
	}

	return poll(ctx, nomadWait, func() error {
		allocs, _, err := nc.Jobs().Allocations(appJob, false, (&nomadapi.QueryOptions{}).WithContext(ctx))
		if err != nil {
			return err
		}

		for _, a := range allocs {
			if a.ClientStatus == nomadapi.AllocClientStatusRunning {
				return nil
			}
		}

		return fmt.Errorf("%s has no running allocation in %s", appJob, dc.name)
	})
}

// poll calls fn every second until it succeeds or timeout passes, and then returns its
// last error.
func poll(ctx context.Context, timeout time.Duration, fn func() error) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	for {
		err := fn()
		if err == nil {
			return nil
		}

		select {
		case <-ctx.Done():
			return err
		case <-tick.C:
		}
	}
}
