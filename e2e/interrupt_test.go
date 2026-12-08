package e2e

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
)

// interruptWait bounds how long an operation whose leader died stays RUNNING: Consul
// invalidates the session of the leader up to twice its TTL after the last renewal,
// the lock delay holds the lock after that, and another instance sweeps once a TTL.
const interruptWait = 3*sessionTTL + lockDelay + statusWait/2

// revisionJump is the least revision of an operation resumed or abandoned without
// some of its copies read.
const revisionJump = 1 << 32

// TestInterruptedSwitchResume kills the instance that leads a switch while the switch
// demotes the active cluster, and resumes the operation once the other instance has
// interrupted it.
func TestInterruptedSwitchResume(t *testing.T) {
	t.Parallel()

	tp := newTopology(t, "dc_a", "dc_b")
	tp.up(t)

	a, b := tp.dcs[0], tp.dcs[1]
	apiA := tp.api(t, a)

	gen := tp.initialize(t, []*dcctlAPI{apiA, tp.api(t, b)}, a)
	before := tp.waitRole(t, a, roleOf(patroniPrimary))
	marker := writeMarker(t, a)

	op := tp.interruptSwitch(t, apiA, a, b, dcctlv1.Operation_Step_PATRONI_DEMOTE, dcctlv1.Operation_Step_PATRONI_CATCHUP)

	// The instance of the target leads the resume, and it is down.
	_, err := apiA.operations.ResumeOperation(t.Context(), &dcctlv1.ResumeOperationRequest{Name: op.GetName(), Etag: op.GetEtag()})
	r := refusalOf(err)
	assert.Equal(t, codes.Unavailable.String(), r.code.String(), "%v", err)
	assert.Equal(t, "LEADER_UNAVAILABLE", r.reason, "%v", err)

	tp.restart(t, b.dcctl)
	apis := []*dcctlAPI{apiA, tp.api(t, b)}

	var resumed *dcctlv1.Operation

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		got, err := apiA.operations.ResumeOperation(ctx, &dcctlv1.ResumeOperationRequest{Name: op.GetName(), Etag: op.GetEtag()})
		if assert.NoError(c, err, "%s", violations(err)) {
			resumed = got
		}
	}, within(t, statusWait), time.Second)

	done := waitOperation(t, apiA, resumed)
	tp.checkSwitch(t, apis, a, b, gen, before, marker, done)

	// A late repeat of the resume names the operation as it was then.
	_, err = apiA.operations.ResumeOperation(t.Context(), &dcctlv1.ResumeOperationRequest{Name: op.GetName(), Etag: op.GetEtag()})
	r = refusalOf(err)
	assert.Equal(t, codes.Aborted.String(), r.code.String(), "%v", err)
	assert.Equal(t, "ETAG_MISMATCH", r.reason, "%v", err)

	if assert.NotNil(t, r.operation, "the current operation is in the details") {
		assert.Equal(t, dcctlv1.Operation_SUCCEEDED.String(), r.operation.GetState().String())
		assert.Equal(t, done.GetEtag(), r.operation.GetEtag())
	}
}

// TestInterruptedSwitchAbandon kills the instance that leads a switch while the switch
// stops the apps of the active datacenter, cuts off the Consul of the target once the
// other instance has interrupted the operation, and abandons it there: the copy of
// the operation the cut off Consul holds needs confirming as not read. The record
// stays as it was before the switch, and a new switch goes through.
func TestInterruptedSwitchAbandon(t *testing.T) {
	t.Parallel()

	tp := newTopology(t, "dc_a", "dc_b")
	tp.up(t)

	a, b := tp.dcs[0], tp.dcs[1]
	apiA := tp.api(t, a)

	gen := tp.initialize(t, []*dcctlAPI{apiA, tp.api(t, b)}, a)

	op := tp.interruptSwitch(t, apiA, a, b, dcctlv1.Operation_Step_APPS_STOP)

	tp.disconnect(t, b.consul)

	var refused refusal

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		_, err := apiA.operations.AbandonOperation(ctx, &dcctlv1.AbandonOperationRequest{Name: op.GetName(), Etag: op.GetEtag()})
		refused = refusalOf(err)
		assert.Equal(c, "CONFIRMATION_REQUIRED", refused.reason, "%v", err)
	}, within(t, statusWait), time.Second)

	copies := refused.checkOf("op.copies_read")
	if assert.NotNil(t, copies, "op.copies_read in %v", refused.preflight) {
		assert.Equal(t, dcctlv1.Check_FAIL.String(), copies.GetResult().String())
		assert.Equal(t, dcctlv1.Check_CONFIRM.String(), copies.GetEffect().String())
		assert.Equal(t, "unread_operation_copies", copies.GetConfirmation())
		assert.Equal(t, []string{dcName(b)}, copies.GetUnreadOperationCopies())
	}

	conf := &dcctlv1.Confirmation{}
	t.Logf("abandon asks for %v", confirm(conf, refused.preflight.GetChecks()))

	var abandoned *dcctlv1.Operation

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		got, err := apiA.operations.AbandonOperation(ctx, &dcctlv1.AbandonOperationRequest{
			Name: op.GetName(), Etag: op.GetEtag(), Confirmation: conf,
		})
		if r := refusalOf(err); r.reason == "CONFIRMATION_REQUIRED" {
			t.Logf("abandon asks for %v", confirm(conf, r.preflight.GetChecks()))
		}

		if assert.NoError(c, err, "%s", violations(err)) {
			abandoned = got
		}
	}, within(t, statusWait), time.Second)

	assert.Equal(t, dcctlv1.Operation_ABANDONED.String(), abandoned.GetState().String())
	assert.GreaterOrEqual(t, abandoned.GetRevision(), int64(revisionJump), "the revision jumps over any the unread copy may hold")

	// The switch had not written its generation: the record is the one before it.
	waitStatus(t, apiA, statusWait, func(c *assert.CollectT, st *dcctlv1.Status) {
		assert.Equal(c, dcName(a), st.GetActiveDatacenter(), "active datacenter")
		assert.Equal(c, gen, st.GetGeneration(), "generation")
		assert.Nil(c, st.GetOperation(), "current operation")
	})

	tp.connect(t, b.consul)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ca, err := opCopy(t.Context(), a)
		if !assert.NoError(c, err) {
			return
		}

		cb, err := opCopy(t.Context(), b)
		if !assert.NoError(c, err) {
			return
		}

		assert.True(c, proto.Equal(ca, cb), "copies:\n%s\n%s", protojson.Format(ca), protojson.Format(cb))
		assert.Equal(c, abandoned.GetRevision(), cb.GetRevision(), "revision of the copy in %s", b.name)
	}, within(t, statusWait), time.Second)

	tp.restart(t, b.dcctl)
	apis := []*dcctlAPI{apiA, tp.api(t, b)}

	assert.Equal(t, gen, tp.waitRoles(t, apis, a, b).GetGeneration())
	tp.waitRole(t, a, roleOf(patroniPrimary))
	tp.waitRole(t, b, standbyOf(a))

	tp.switchTo(t, apis, a, b, gen)
}

// interruptSwitch starts a switch from a to b through api, kills the instance of b,
// which leads it, as soon as a step of one of types runs, and returns the operation
// once another instance has interrupted it.
func (tp *topology) interruptSwitch(t *testing.T, api *dcctlAPI, a, b *datacenter, types ...dcctlv1.Operation_Step_Type) *dcctlv1.Operation {
	t.Helper()

	req := &dcctlv1.SwitchDatacenterRequest{Name: dcName(b), RequestId: uuid.NewString()}
	op := startOperation(t, func(ctx context.Context) (*dcctlv1.Operation, error) {
		return api.datacenters.SwitchDatacenter(ctx, req)
	})
	require.Equal(t, dcName(b), op.GetLeader().GetDatacenter(), "the instance of the target leads the switch from %s", a.name)

	killed := tp.killWhen(t, api, op.GetName(), b.dcctl, types...)
	t.Logf("%s killed while %s runs", b.dcctl.name, killed)

	got := waitOperationEnd(t, api, op.GetName(), interruptWait)
	require.Equal(t, dcctlv1.Operation_INTERRUPTED.String(), got.GetState().String(), "operation %s", protojson.Format(got))

	i := slices.IndexFunc(got.GetSteps(), func(st *dcctlv1.Operation_Step) bool { return st.GetType() == killed })
	assert.Equal(t, dcctlv1.Operation_Step_FAILED.String(), got.GetSteps()[i].GetState().String(),
		"the step that ran is failed: its effect may have happened")

	waitStatus(t, api, statusWait, func(c *assert.CollectT, st *dcctlv1.Status) {
		assert.Equal(c, op.GetName(), st.GetOperation().GetName(), "current operation")
		assert.True(c, slices.ContainsFunc(st.GetAlarms(), func(a *dcctlv1.Status_Alarm) bool {
			return a.GetType() == dcctlv1.Status_Alarm_OPERATION_INTERRUPTED
		}), "OPERATION_INTERRUPTED in %v", st.GetAlarms())
	})

	return got
}

// killWhen reads the operation name through api and kills n as soon as a step of one
// of types runs, and returns the type of that step.
func (tp *topology) killWhen(t *testing.T, api *dcctlAPI, name string, n *node, types ...dcctlv1.Operation_Step_Type) dcctlv1.Operation_Step_Type {
	t.Helper()

	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()

	deadline := time.After(within(t, operationWait))

	for {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		op, err := api.operations.GetOperation(ctx, &dcctlv1.GetOperationRequest{Name: name})

		cancel()

		if err == nil {
			require.Equal(t, dcctlv1.Operation_RUNNING.String(), op.GetState().String(),
				"the operation ended before a step of %v ran: %s", types, protojson.Format(op))

			for _, st := range op.GetSteps() {
				if st.GetState() == dcctlv1.Operation_Step_RUNNING && slices.Contains(types, st.GetType()) {
					tp.kill(t, n)

					return st.GetType()
				}
			}
		}

		select {
		case <-tick.C:
		case <-deadline:
			require.FailNow(t, "no step of the operation ran", "%v: %v", types, err)
		}
	}
}
