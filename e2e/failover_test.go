package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
)

// TestFailoverWarmStandby cuts the active datacenter off, fails over to the standby one
// through the API of the standby, then restores the links: dcctl raises the alarms of
// the old primary and its apps, and the operator demotes it and marks it recovered,
// after which every verify check passes.
func TestFailoverWarmStandby(t *testing.T) {
	t.Parallel()

	tp := newTopology(t, "dc_a", "dc_b")
	tp.up(t)

	a, b := tp.dcs[0], tp.dcs[1]
	apiA, apiB := tp.api(t, a), tp.api(t, b)
	apis := []*dcctlAPI{apiA, apiB}

	gen := tp.initialize(t, apis, a)
	before := tp.waitRole(t, a, roleOf(patroniPrimary))

	marker := writeMarker(t, a)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.True(c, hasMarker(t, b, marker), "%s replays the row written on %s", b.name, a.name)
	}, within(t, statusWait), time.Second)

	tp.cut(t, a)

	failover := func(ctx context.Context, c *dcctlv1.Confirmation, validateOnly bool, id string) (*dcctlv1.Operation, error) {
		return apiB.datacenters.FailoverDatacenter(ctx, &dcctlv1.FailoverDatacenterRequest{
			Name: dcName(b), Confirmation: c, ValidateOnly: validateOnly, RequestId: id,
		})
	}

	// The standby notices the lost primary only after the receiver timeout: until then
	// the primary may be alive, and a failover would make two.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		_, err := failover(ctx, &dcctlv1.Confirmation{Isolation: true}, true, "")
		r := refusalOf(err)

		if assert.Equal(c, "PREFLIGHT_FAILED", r.reason, "%v", err) {
			ch := r.checkOf("patroni.target_not_streaming")
			assert.Equal(c, dcctlv1.Check_FAIL.String(), ch.GetResult().String(), "%s", protojson.Format(ch))
		}
	}, within(t, walReceiverTimeout), 500*time.Millisecond)

	preview, op, asked := startConfirmed(t, failover)
	assert.ElementsMatch(t, []string{"isolation"}, asked)
	assert.Equal(t, dcctlv1.Operation_QUORUM.String(), preview.GetMode().String(), "the KV of %s and the arbiter are a majority", b.name)

	op = waitOperation(t, apiB, op)
	assert.Equal(t, dcctlv1.Operation_FAILOVER.String(), op.GetType().String())
	assert.Equal(t, dcctlv1.Operation_QUORUM.String(), op.GetMode().String())
	assert.Equal(t, gen, op.GetPreviousGeneration())
	assert.Equal(t, gen+1, op.GetNewGeneration())
	assert.True(t, op.GetConfirmation().GetIsolation(), "the operation keeps the isolation it was confirmed with")
	assertWarnings(t, warningsOf(op),
		"APPS_STOP: the Nomad of the old active datacenter does not answer, its apps are not stopped",
		"PATRONI_DEMOTE: dc_a is not read, it is not demoted: ",
		"PATRONI_PROMOTE: dc_a is not read, it is not known whether it is primary",
		"VERIFY: the stop of the apps of the old active datacenter is not confirmed",
		"VERIFY: verify.patroni: Patroni of dc_a does not answer",
		"VERIFY: verify.jobs: Nomad of dc_a does not answer",
	)

	after := tp.waitRole(t, b, roleOf(patroniPrimary))
	assert.Equal(t, before.Timeline+1, after.Timeline, "the promotion starts a new timeline")
	assert.True(t, hasMarker(t, b, marker), "the row %s replayed before it was cut off", b.name)

	running, err := jobOf(t.Context(), b, appJobID)
	require.NoError(t, err)
	assert.False(t, running.stop, "%s is started in %s", appJobID, b.name)
	assert.Positive(t, running.running, "running allocations of %s in %s", appJobID, b.name)

	waitStatus(t, apiB, statusWait, func(c *assert.CollectT, st *dcctlv1.Status) {
		assert.Equal(c, dcName(b), st.GetActiveDatacenter(), "active datacenter")
		assert.Equal(c, gen+1, st.GetGeneration(), "generation")
		assert.Equal(c, []string{dcName(a)}, st.GetNeedsRecoveryDatacenters(), "needs recovery")
		assert.True(c, st.GetQuorum().GetAvailable(), "quorum")
		assert.Equal(c, dcctlv1.Datacenter_UNREACHABLE.String(), dcState(st, a).String(), "state of %s", a.name)
	})

	// The cut off side keeps running on its own: its instance sees no quorum, and its
	// primary takes writes the failover does not have.
	waitStatus(t, apiA, statusWait, func(c *assert.CollectT, st *dcctlv1.Status) {
		assert.False(c, st.GetQuorum().GetAvailable(), "quorum")
		assert.Equal(c, dcctlv1.Datacenter_UNREACHABLE.String(), dcState(st, b).String(), "state of %s", b.name)
	})
	tp.waitRole(t, a, roleOf(patroniPrimary))

	lost := writeMarker(t, a)

	tp.restore(t)

	for _, api := range apis {
		waitStatus(t, api, statusWait, func(c *assert.CollectT, st *dcctlv1.Status) {
			assert.Equal(c, dcName(b), st.GetActiveDatacenter(), "active datacenter")
			assert.Equal(c, gen+1, st.GetGeneration(), "generation")
			assert.True(c, alarmed(st, dcctlv1.Status_Alarm_DB_SPLIT, a), "DB_SPLIT of %s in %v", a.name, st.GetAlarms())
			assert.True(c, alarmed(st, dcctlv1.Status_Alarm_SPLIT_BRAIN, a), "SPLIT_BRAIN of %s in %v", a.name, st.GetAlarms())
			assert.Equal(c, dcctlv1.Datacenter_SPLIT_BRAIN.String(), dcState(st, a).String(), "state of %s", a.name)
			assert.Equal(c, []string{dcName(a)}, st.GetNeedsRecoveryDatacenters(), "needs recovery")
		})
	}

	tp.waitRole(t, a, roleOf(patroniPrimary))

	// serve does not fence yet; once it does, wait for these apps to be stopped
	// instead of stopping them here.
	old, err := jobOf(t.Context(), a, appJobID)
	require.NoError(t, err)
	assert.False(t, old.stop, "%s is started in %s", appJobID, a.name)
	assert.Positive(t, old.running, "running allocations of %s in %s", appJobID, a.name)
	stopJob(t, a, appJobID)

	for _, api := range apis {
		waitStatus(t, api, statusWait, func(c *assert.CollectT, st *dcctlv1.Status) {
			assert.False(c, alarmed(st, dcctlv1.Status_Alarm_SPLIT_BRAIN, a), "SPLIT_BRAIN of %s in %v", a.name, st.GetAlarms())
			assert.True(c, alarmed(st, dcctlv1.Status_Alarm_DB_SPLIT, a), "DB_SPLIT of %s in %v", a.name, st.GetAlarms())
			assert.Equal(c, dcctlv1.Datacenter_DB_SPLIT.String(), dcState(st, a).String(), "state of %s", a.name)
		})
	}

	_, demote, asked := startConfirmed(t, func(ctx context.Context, c *dcctlv1.Confirmation, validateOnly bool, id string) (*dcctlv1.Operation, error) {
		return apiB.datacenters.DemoteDatacenter(ctx, &dcctlv1.DemoteDatacenterRequest{
			Name: dcName(a), Confirmation: c, ValidateOnly: validateOnly, RequestId: id,
		})
	})
	assert.ElementsMatch(t, []string{"max_discard_bytes"}, asked, "%s took writes past the history of %s", a.name, b.name)
	waitOperation(t, apiB, demote)

	tp.waitRole(t, a, standbyOf(b))
	assert.False(t, hasMarker(t, a, lost), "the demotion discards the row written on %s while it was cut off", a.name)
	assert.False(t, hasMarker(t, b, lost), "%s never had the row written on %s while it was cut off", b.name, a.name)

	for _, api := range apis {
		waitStatus(t, api, statusWait, func(c *assert.CollectT, st *dcctlv1.Status) {
			assert.False(c, alarmed(st, dcctlv1.Status_Alarm_DB_SPLIT, a), "DB_SPLIT of %s in %v", a.name, st.GetAlarms())
			assert.Equal(c, dcctlv1.Datacenter_NEEDS_RECOVERY.String(), dcState(st, a).String(), "state of %s", a.name)
		})
	}

	_, recovered, asked := startConfirmed(t, func(ctx context.Context, c *dcctlv1.Confirmation, validateOnly bool, id string) (*dcctlv1.Operation, error) {
		return apiB.datacenters.MarkDatacenterRecovered(ctx, &dcctlv1.MarkDatacenterRecoveredRequest{
			Name: dcName(a), Confirmation: c, ValidateOnly: validateOnly, RequestId: id,
		})
	})
	assert.Empty(t, asked, "mark-recovered needs no confirmation")
	waitOperation(t, apiB, recovered)

	st := tp.waitRoles(t, apis, b, a)
	assert.Equal(t, gen+1, st.GetGeneration(), "the recovery keeps the generation")
	assert.Empty(t, st.GetNeedsRecoveryDatacenters(), "needs recovery")

	checkVerify(t, apis)
	checkJournal(t, apiB, op, dcctlv1.JournalEntry_WARNING)
}
