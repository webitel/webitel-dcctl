package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
)

// TestFailoverWarmStandby fails over from the active datacenter, frozen as if cut off,
// to the standby one through the API of the standby, then brings the old active
// datacenter back: dcctl raises the alarm of its primary, and the operator demotes it
// and marks it recovered.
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

	tp.pause(t, a.nodes()...)

	preview, op, asked := startConfirmed(t, func(ctx context.Context, c *dcctlv1.Confirmation, validateOnly bool, id string) (*dcctlv1.Operation, error) {
		return apiB.datacenters.FailoverDatacenter(ctx, &dcctlv1.FailoverDatacenterRequest{
			Name: dcName(b), Confirmation: c, ValidateOnly: validateOnly, RequestId: id,
		})
	})
	assert.Contains(t, asked, "isolation", "a failover needs the isolation of %s confirmed", a.name)
	assert.Equal(t, dcctlv1.Operation_QUORUM.String(), preview.GetMode().String(), "the KV of %s and the arbiter are a majority", b.name)

	op = waitOperation(t, apiB, op)
	assert.Equal(t, dcctlv1.Operation_FAILOVER.String(), op.GetType().String())
	assert.Equal(t, dcctlv1.Operation_QUORUM.String(), op.GetMode().String())
	assert.Equal(t, gen, op.GetPreviousGeneration())
	assert.Equal(t, gen+1, op.GetNewGeneration())
	assert.True(t, op.GetConfirmation().GetIsolation(), "the operation keeps the isolation it was confirmed with")

	after := tp.waitRole(t, b, roleOf(patroniPrimary))
	assert.Equal(t, before.Timeline+1, after.Timeline, "the promotion starts a new timeline")
	assert.True(t, hasMarker(t, b, marker), "the row %s replayed before it was lost", b.name)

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

	tp.unpause(t, a.nodes()...)

	// The old primary is still primary, and its apps still run: dcctl raises the alarms
	// and touches neither.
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

	// serve does not run the fencing rules yet, which would stop these apps: the
	// operator does.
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
	assert.Contains(t, asked, "max_discard_bytes", "%s wrote WAL past the history of %s", a.name, b.name)
	waitOperation(t, apiB, demote)

	tp.waitRole(t, a, standbyOf(b))

	for _, api := range apis {
		waitStatus(t, api, statusWait, func(c *assert.CollectT, st *dcctlv1.Status) {
			assert.False(c, alarmed(st, dcctlv1.Status_Alarm_DB_SPLIT, a), "DB_SPLIT of %s in %v", a.name, st.GetAlarms())
			assert.Equal(c, dcctlv1.Datacenter_NEEDS_RECOVERY.String(), dcState(st, a).String(), "state of %s", a.name)
		})
	}

	_, recovered, _ := startConfirmed(t, func(ctx context.Context, c *dcctlv1.Confirmation, validateOnly bool, id string) (*dcctlv1.Operation, error) {
		return apiB.datacenters.MarkDatacenterRecovered(ctx, &dcctlv1.MarkDatacenterRecoveredRequest{
			Name: dcName(a), Confirmation: c, ValidateOnly: validateOnly, RequestId: id,
		})
	})
	waitOperation(t, apiB, recovered)

	st := tp.waitRoles(t, apis, b, a)
	assert.Equal(t, gen+1, st.GetGeneration(), "the recovery keeps the generation")
	assert.Empty(t, st.GetNeedsRecoveryDatacenters(), "needs recovery")

	checkJournal(t, apiB, op, dcctlv1.JournalEntry_WARNING)
}
