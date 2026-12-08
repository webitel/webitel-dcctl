package e2e

import (
	"context"
	"testing"
	"time"

	dockernetwork "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

// nodes returns the containers of dc.
func (dc *datacenter) nodes() []*node {
	return []*node{dc.consul, dc.patroni, dc.nomad, dc.dcctl}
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

// disconnect takes n off the network of the topology.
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
