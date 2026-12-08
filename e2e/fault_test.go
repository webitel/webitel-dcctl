package e2e

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	dockernetwork "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
)

// nodes returns the containers of dc.
func (dc *datacenter) nodes() []*node {
	return []*node{dc.consul, dc.patroni, dc.nomad, dc.dcctl}
}

// nodes returns every container of the topology.
func (tp *topology) nodes() []*node {
	out := []*node{tp.arbiter}
	for _, dc := range tp.dcs {
		out = append(out, dc.nodes()...)
	}

	return out
}

// filtering lets a container filter its packets, see [topology.cut]: dcctl and
// Patroni, the only ones that talk to another site, run with it.
func filtering(hc *container.HostConfig) {
	hc.CapAdd = append(hc.CapAdd, "NET_ADMIN")
}

// cut cuts dc off from the other datacenters and the arbiter, as a lost link between
// sites: everything inside dc keeps running and reaching each other, its Patroni keeps
// its DCS and its dcctl instance its local Consul. [topology.restore] undoes it.
//
// Only the dcctl instances and the Patroni members talk to another site, so each of
// them drops what comes from across the cut, and what it sends there gets no answer.
// Separate Docker networks would be no border: Docker may route between them, and a
// member must reach another datacenter from the address it is known by.
func (tp *topology) cut(t *testing.T, dc *datacenter) {
	t.Helper()

	inside := make(map[*node]bool)
	for _, n := range dc.nodes() {
		inside[n] = true
	}

	for _, d := range tp.dcs {
		for _, n := range []*node{d.dcctl, d.patroni} {
			var rules []string

			for _, peer := range tp.nodes() {
				if inside[peer] != inside[n] {
					rules = append(rules, "iptables -A INPUT -s "+peer.ip.String()+" -j DROP")
				}
			}

			rootExec(t, n, strings.Join(rules, " && "))
		}
	}
}

// restore restores the links [topology.cut] cut.
func (tp *topology) restore(t *testing.T) {
	t.Helper()

	for _, d := range tp.dcs {
		for _, n := range []*node{d.dcctl, d.patroni} {
			rootExec(t, n, "iptables -F INPUT")
		}
	}
}

// rootExec runs script as root in n and requires it to succeed.
func rootExec(t *testing.T, n *node, script string) {
	t.Helper()

	code, r, err := n.c.Exec(t.Context(), []string{"sh", "-c", script}, tcexec.WithUser("root"), tcexec.Multiplexed())
	require.NoError(t, err, "exec in %s", n.name)

	out, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Zero(t, code, "%s in %s: %s", script, n.name, out)
}

// pause freezes the containers of nodes: they stop answering, and their connections
// stay open, as with a datacenter cut off. Whatever is still paused is unpaused when
// the test ends, so that it can be removed.
func (tp *topology) pause(t *testing.T, nodes ...*node) {
	t.Helper()

	for _, n := range nodes {
		_, err := tp.provider.Client().ContainerPause(t.Context(), n.c.GetContainerID(), client.ContainerPauseOptions{})
		require.NoError(t, err, "pause %s", n.name)

		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			// Unpaused already, unless the test failed on the way.
			_, _ = tp.provider.Client().ContainerUnpause(ctx, n.c.GetContainerID(), client.ContainerUnpauseOptions{})
		})
	}
}

// unpause thaws the containers of nodes.
func (tp *topology) unpause(t *testing.T, nodes ...*node) {
	t.Helper()

	for _, n := range nodes {
		_, err := tp.provider.Client().ContainerUnpause(t.Context(), n.c.GetContainerID(), client.ContainerUnpauseOptions{})
		require.NoError(t, err, "unpause %s", n.name)
	}
}

// kill kills the container of n with SIGKILL, as a host that crashes: nothing it holds
// is released.
func (tp *topology) kill(t *testing.T, n *node) {
	t.Helper()

	_, err := tp.provider.Client().ContainerKill(t.Context(), n.c.GetContainerID(), client.ContainerKillOptions{Signal: "KILL"})
	require.NoError(t, err, "kill %s", n.name)
}

// restart starts the stopped container of n again; its published ports may change.
func (tp *topology) restart(t *testing.T, n *node) {
	t.Helper()

	require.NoError(t, n.c.Start(t.Context()), "start %s", n.name)
}

// disconnect takes n off the network of the topology: nothing reaches it, nor it
// anything else.
func (tp *topology) disconnect(t *testing.T, n *node) {
	t.Helper()

	_, err := tp.provider.Client().NetworkDisconnect(t.Context(), tp.network, client.NetworkDisconnectOptions{Container: n.c.GetContainerID()})
	require.NoError(t, err, "disconnect %s", n.name)
}

// connect puts n back on the network of the topology at its address.
func (tp *topology) connect(t *testing.T, n *node) {
	t.Helper()

	_, err := tp.provider.Client().NetworkConnect(t.Context(), tp.network, client.NetworkConnectOptions{
		Container:      n.c.GetContainerID(),
		EndpointConfig: &dockernetwork.EndpointSettings{IPAMConfig: &dockernetwork.EndpointIPAMConfig{IPv4Address: n.ip}},
	})
	require.NoError(t, err, "connect %s", n.name)
}
