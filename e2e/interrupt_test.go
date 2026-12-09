package e2e

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/consul/api"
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

	op, _ := tp.interruptSwitch(t, apiA, a, b, dcctlv1.Operation_Step_PATRONI_DEMOTE, dcctlv1.Operation_Step_PATRONI_CATCHUP)

	resume := func() (*dcctlv1.Operation, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		return apiA.operations.ResumeOperation(ctx, &dcctlv1.ResumeOperationRequest{Name: op.GetName(), Etag: op.GetEtag()})
	}

	// The instance of the target leads the resume, and it is down.
	_, err := resume()
	r := refusalOf(err)
	assert.Equal(t, codes.Unavailable.String(), r.code.String(), "%v", err)
	assert.Equal(t, "LEADER_UNAVAILABLE", r.reason, "%v", err)

	tp.restart(t, b.dcctl)
	apis := []*dcctlAPI{apiA, tp.api(t, b)}

	var resumed *dcctlv1.Operation

	retry(t, func(context.Context) error {
		got, err := resume()
		if err != nil {
			return refused(err)
		}

		resumed = got

		return nil
	})

	done := waitOperation(t, apiA, resumed)
	assert.Equal(t, dcName(b), done.GetLeader().GetDatacenter(), "the instance of the target leads the resumed switch")
	tp.checkSwitch(t, apis, a, b, gen, before, marker, done, dcctlv1.JournalEntry_OK)

	events := journalEvents(t, apiA, done, "interrupt", "resume")
	assert.Equal(t, dcctlv1.JournalEntry_ERROR.String(), events["interrupt"].GetResult().String(), "result of the interruption")
	assert.True(t, events["interrupt"].GetInitiator().GetSystem(), "the instance that swept interrupted it")
	assert.Equal(t, dcctlv1.JournalEntry_OK.String(), events["resume"].GetResult().String(), "result of the resume")

	// A late repeat of the resume names the operation as it was then.
	_, err = resume()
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

	op, _ := tp.interruptSwitch(t, apiA, a, b, dcctlv1.Operation_Step_APPS_STOP)

	// The apps of a are stopped, or being stopped, and nothing else is touched: the
	// switch has not demoted a yet.
	steps := op.GetSteps()
	demote := slices.IndexFunc(steps, func(st *dcctlv1.Operation_Step) bool {
		return st.GetType() == dcctlv1.Operation_Step_PATRONI_DEMOTE
	})
	require.Equal(t, dcctlv1.Operation_Step_PENDING.String(), steps[demote].GetState().String(),
		"the kill landed after the apps were stopped: %s", protojson.Format(op))

	appsStopped := !slices.ContainsFunc(steps[:demote], func(st *dcctlv1.Operation_Step) bool {
		return st.GetState() != dcctlv1.Operation_Step_SUCCEEDED
	})
	jobBefore, err := jobOf(t.Context(), a, appJobID)
	require.NoError(t, err)

	tp.disconnect(t, b.consul)

	abandon := func(ctx context.Context, c *dcctlv1.Confirmation) (*dcctlv1.Operation, error) {
		return apiA.operations.AbandonOperation(ctx, &dcctlv1.AbandonOperationRequest{Name: op.GetName(), Etag: op.GetEtag(), Confirmation: c})
	}

	var first refusal

	retry(t, func(ctx context.Context) error {
		_, err := abandon(ctx, nil)
		if first = refusalOf(err); first.reason != "CONFIRMATION_REQUIRED" {
			return errors.Join(errors.New("want CONFIRMATION_REQUIRED"), err)
		}

		return nil
	})

	copies := first.checkOf("op.copies_read")
	if assert.NotNil(t, copies, "op.copies_read in %v", first.preflight) {
		assert.Equal(t, dcctlv1.Check_FAIL.String(), copies.GetResult().String())
		assert.Equal(t, dcctlv1.Check_CONFIRM.String(), copies.GetEffect().String())
		assert.Equal(t, "unread_operation_copies", copies.GetConfirmation())
		assert.Equal(t, []string{dcName(b)}, copies.GetUnreadOperationCopies())
	}

	conf := &dcctlv1.Confirmation{}
	assert.ElementsMatch(t, []string{"unread_operation_copies"}, confirm(t, conf, first.preflight.GetChecks()),
		"the switch wrote no generation, so only the copy that is not read needs confirming")

	var abandoned *dcctlv1.Operation

	retry(t, func(ctx context.Context) error {
		got, err := abandon(ctx, conf)
		if err != nil {
			return refused(err)
		}

		abandoned = got

		return nil
	})

	assert.Equal(t, dcctlv1.Operation_ABANDONED.String(), abandoned.GetState().String())
	assert.GreaterOrEqual(t, abandoned.GetRevision(), int64(revisionJump), "the revision jumps over any the unread copy may hold")

	ev := journalEvents(t, apiA, abandoned, "abandon")["abandon"]
	assert.Equal(t, dcctlv1.JournalEntry_WARNING.String(), ev.GetResult().String(), "result of the abandon")
	assert.Equal(t, []any{b.name}, ev.GetParams().AsMap()["unread_operation_copies"], "copies the abandon did not read")

	// The switch had not written its generation: the record is the one before it.
	waitStatus(t, apiA, statusWait, func(c *assert.CollectT, st *dcctlv1.Status) {
		assert.Equal(c, dcName(a), st.GetActiveDatacenter(), "active datacenter")
		assert.Equal(c, gen, st.GetGeneration(), "generation")
		assert.Nil(c, st.GetOperation(), "current operation")
	})

	// An abandon leaves the apps as the switch left them.
	jobAfter, err := jobOf(t.Context(), a, appJobID)
	require.NoError(t, err)

	if appsStopped {
		assert.True(t, jobAfter.stop, "%s is stopped in %s", appJobID, a.name)
		assert.Zero(t, jobAfter.running, "running allocations of %s in %s", appJobID, a.name)
	} else {
		assert.Equal(t, jobBefore.stop, jobAfter.stop, "%s in %s is stopped as the switch left it", appJobID, a.name)
	}

	tp.connect(t, b.consul)

	ca, err := consulClient(t.Context(), a)
	require.NoError(t, err)

	cb, err := consulClient(t.Context(), b)
	require.NoError(t, err)

	requireSameCopies(t, ca, cb, abandoned.GetRevision())

	tp.restart(t, b.dcctl)
	apis := []*dcctlAPI{apiA, tp.api(t, b)}

	assert.Equal(t, gen, tp.waitRoles(t, apis, a, b).GetGeneration())
	tp.waitRole(t, a, roleOf(patroniPrimary))
	tp.waitRole(t, b, standbyOf(a))

	tp.switchTo(t, apis, a, b, gen)
}

// requireSameCopies waits until the copies of dcctl/op the clients ca and cb read are
// the same, at revision.
func requireSameCopies(t *testing.T, ca, cb *api.Client, revision int64) {
	t.Helper()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		x, err := opCopy(t.Context(), ca)
		if !assert.NoError(c, err) {
			return
		}

		y, err := opCopy(t.Context(), cb)
		if !assert.NoError(c, err) {
			return
		}

		assert.True(c, proto.Equal(x, y), "copies:\n%s\n%s", protojson.Format(x), protojson.Format(y))
		assert.Equal(c, revision, y.GetRevision(), "revision of the copy that was not read")
	}, within(t, statusWait), time.Second)
}

// interruptSwitch starts a switch from a to b through api, kills the instance of b,
// which leads it, as soon as a step of one of types runs, and returns the operation
// once another instance has interrupted it, with the index of its failed step, -1 when
// the kill fell between two steps.
func (tp *topology) interruptSwitch(t *testing.T, api *dcctlAPI, a, b *datacenter, types ...dcctlv1.Operation_Step_Type) (*dcctlv1.Operation, int) {
	t.Helper()

	req := &dcctlv1.SwitchDatacenterRequest{Name: dcName(b), RequestId: uuid.NewString()}
	op := startOperation(t, func(ctx context.Context) (*dcctlv1.Operation, error) {
		return api.datacenters.SwitchDatacenter(ctx, req)
	})
	require.Equal(t, dcName(b), op.GetLeader().GetDatacenter(), "the instance of the target leads the switch from %s", a.name)

	seen := tp.killWhen(t, api, op.GetName(), b.dcctl, types...)

	got := waitOperationEnd(t, api, op.GetName(), interruptWait)
	require.Equal(t, dcctlv1.Operation_INTERRUPTED.String(), got.GetState().String(), "operation %s", protojson.Format(got))

	failed := checkInterrupted(t, got, seen)
	if failed >= 0 {
		t.Logf("%s killed while step %d %s ran, seen running %d", b.dcctl.name, failed, got.GetSteps()[failed].GetType(), seen)
	} else {
		t.Logf("%s killed between two steps, step %d seen running", b.dcctl.name, seen)
	}

	waitStatus(t, api, statusWait, func(c *assert.CollectT, st *dcctlv1.Status) {
		assert.Equal(c, op.GetName(), st.GetOperation().GetName(), "current operation")
		assert.True(c, slices.ContainsFunc(st.GetAlarms(), func(a *dcctlv1.Status_Alarm) bool {
			return a.GetType() == dcctlv1.Status_Alarm_OPERATION_INTERRUPTED
		}), "OPERATION_INTERRUPTED in %v", st.GetAlarms())
	})

	return got, failed
}

// checkInterrupted checks the steps of the interrupted op whose step seen ran when its
// leader was killed: those before the first that did not succeed succeeded, the one
// that ran at the kill, at seen or later, failed, as its effect may have happened,
// and the rest are pending. It returns the index of the failed step, or -1.
func checkInterrupted(t *testing.T, op *dcctlv1.Operation, seen int) int {
	t.Helper()

	steps := op.GetSteps()
	first := slices.IndexFunc(steps, func(st *dcctlv1.Operation_Step) bool {
		return st.GetState() != dcctlv1.Operation_Step_SUCCEEDED
	})
	require.NotEqual(t, -1, first, "every step succeeded: %s", protojson.Format(op))
	require.GreaterOrEqual(t, first, seen, "steps from %d on did not succeed: %s", first, protojson.Format(op))

	failed := -1
	if steps[first].GetState() == dcctlv1.Operation_Step_FAILED {
		failed = first
		first++
	}

	for _, st := range steps[first:] {
		assert.Equal(t, dcctlv1.Operation_Step_PENDING.String(), st.GetState().String(), "step %d %s", st.GetIndex(), st.GetType())
	}

	return failed
}

// killWhen reads the operation name through api and kills n as soon as a step of one
// of types runs, and returns the index of that step.
func (tp *topology) killWhen(t *testing.T, api *dcctlAPI, name string, n *node, types ...dcctlv1.Operation_Step_Type) int {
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

			for i, st := range op.GetSteps() {
				if st.GetState() == dcctlv1.Operation_Step_RUNNING && slices.Contains(types, st.GetType()) {
					tp.kill(t, n)

					return i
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
