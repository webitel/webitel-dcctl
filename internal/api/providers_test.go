package api

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/webitel/webitel-dcctl/internal/collect"
	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/status"
)

func TestFromCollector(t *testing.T) {
	cfg := status.Config{Interval: 5 * time.Second}

	_, ok := FromCollector(fakeSnapshots{}, cfg).Status(observeTime)
	assert.False(t, ok, "no status before the first snapshot")

	snap := &collect.Snapshot{
		ObserveTime: observeTime,
		Observer:    collect.Instance{Datacenter: "dc_a", Node: "dcctl-a1"},
		Profile:     config.ProfileWarmStandby,
		Datacenters: []collect.Datacenter{{Name: "dc_a"}},
	}

	got, ok := FromCollector(fakeSnapshots{snap: snap}, cfg).Status(observeTime)
	require.True(t, ok)
	assert.Equal(t, snap.Observer, got.Observer)
	assert.Equal(t, 5*time.Second, got.Interval)
	require.Len(t, got.Datacenters, 1)
	assert.Equal(t, status.StateUnreachable, got.Datacenters[0].State)
}
