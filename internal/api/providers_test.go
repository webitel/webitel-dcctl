package api

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/collect"
	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/preflight"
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

func TestPreflightVerifier(t *testing.T) {
	p := &fakePreflight{}
	p.refuse(preflight.Verify,
		check.Check{
			ID: check.VerifyPatroni, Result: check.Pass, Datacenter: "dc_a", Detail: "the leader of dc_a is the primary",
			Facts: map[string]any{"leader": map[string]any{"name": "pg-a1"}},
		},
		check.Check{ID: check.VerifyJobs, Result: check.Warn, Datacenter: "dc_b", Detail: "Nomad of dc_b does not answer: timeout"},
		check.Check{ID: check.VerifyState, Result: check.Fail, Detail: "the voters give no effective state"},
	)

	got, err := PreflightVerifier(p).Verify(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []preflight.Request{{Action: preflight.Verify}}, p.requests())

	require.Len(t, got, 3)
	assert.Equal(t, "verify.patroni", got[0].GetId())
	assert.Equal(t, dcctlv1.Check_PASS, got[0].GetResult())
	assert.Equal(t, "datacenters/dc_a", got[0].GetDatacenter())
	assert.Equal(t, "pg-a1", got[0].GetFacts().GetFields()["leader"].GetStructValue().GetFields()["name"].GetStringValue())
	assert.Equal(t, dcctlv1.Check_WARN, got[1].GetResult())
	assert.Equal(t, "Nomad of dc_b does not answer: timeout", got[1].GetDetail())
	assert.Equal(t, dcctlv1.Check_FAIL, got[2].GetResult())
	assert.Equal(t, dcctlv1.Check_EFFECT_UNSPECIFIED, got[2].GetEffect())
}

func TestPreflightVerifierError(t *testing.T) {
	_, err := PreflightVerifier(&fakePreflight{err: context.DeadlineExceeded}).Verify(t.Context())
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	p := &fakePreflight{}
	p.refuse(preflight.Verify, check.Check{ID: check.VerifyState, Result: check.Pass, Facts: map[string]any{"bad": struct{}{}}})

	_, err = PreflightVerifier(p).Verify(t.Context())
	assert.ErrorContains(t, err, "facts of verify.state")
}
