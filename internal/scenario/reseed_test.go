package scenario_test

import (
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/operation"
	"github.com/webitel/webitel-dcctl/internal/preflight"
	"github.com/webitel/webitel-dcctl/internal/preflight/answer"
	"github.com/webitel/webitel-dcctl/internal/scenario"
)

// held is the record of newLostKeyWorld that the KV of dc_a holds.
var held = kv.State{Generation: 5, ActiveDatacenter: dcA, OpID: "old", PatroniTimeline: 5}

// newLostKeyWorld is newWorld with 2 datacenters and no arbiter, where the Consul KV of
// dc_b lost dcctl/state: the record of dc_a is on one voter of two and not in effect.
func newLostKeyWorld(t *testing.T) *world {
	t.Helper()

	w := newWorld(t)
	w.voters = w.voters[:2]
	w.voters[1].set(func(v *fakeVoter) { delete(v.entries, coord.KeyState) })
	w.useVoters(w.voters[0], w.voters[1])

	return w
}

func reseedRequest(confirmed *kv.State) *dcctlv1.ReseedVoterRequest {
	req := &dcctlv1.ReseedVoterRequest{Name: "datacenters/" + dcB, RequestId: "2a3b4c5d-6e7f-4a8b-9c0d-1e2f3a4b5c6d"}
	if confirmed != nil {
		req.Confirmation = &dcctlv1.Confirmation{ReseedRecord: answer.StateRecord(*confirmed)}
	}

	return req
}

func (w *world) reseedPlan(confirmed *kv.State) operation.Plan {
	w.t.Helper()

	p, err := w.reseed.Plan(reseedRequest(confirmed), initiator, preflight.Result{Status: w.status()})
	require.NoError(w.t, err)

	return p
}

func TestReseedVoter_succeeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLostKeyWorld(t)

		view, err := w.coord.Read(t.Context())
		require.NoError(t, err)
		require.Nil(t, view.Effective)

		p := w.reseedPlan(&held)
		assert.Equal(t, dcB, p.Target)
		assert.Equal(t, int64(5), p.PreviousGeneration)

		op, err := w.startPlan(p)
		require.NoError(t, err)

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, dcctlv1.Operation_RESEED_VOTER, op.GetType())
		assert.Equal(t, held, answer.StateOf(op.GetConfirmation().GetReseedRecord()))
		assert.Empty(t, w.infra.allCalls(), "a reseed changes neither apps nor Patroni")
		assert.Equal(t, []kv.State{held, held}, withoutTimes(w.voterStates()))

		view, err = w.coord.Read(t.Context())
		require.NoError(t, err)
		require.NotNil(t, view.Effective)
		assert.Equal(t, coord.KeyOf(held), coord.KeyOf(view.Effective.State))
	})
}

// Without the record confirmed as the voters hold it, the reseed is refused before it
// starts; so it is for a KV that holds a record. Nothing is written.
func TestReseedVoter_refused(t *testing.T) {
	other := held
	other.Revision = 1

	tests := []struct {
		name      string
		world     func(t *testing.T) *world
		confirmed *kv.State
		reason    errinfo.Reason
	}{
		{name: "not_confirmed", world: newLostKeyWorld, reason: errinfo.ReasonConfirmationRequired},
		{name: "another_record", world: newLostKeyWorld, confirmed: &other, reason: errinfo.ReasonConfirmationRequired},
		{name: "holds_a_record", world: func(t *testing.T) *world {
			t.Helper()

			w := newLostKeyWorld(t)
			w.voters[1].setState(t, held)

			return w
		}, confirmed: &held, reason: errinfo.ReasonPreflightFailed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := tt.world(t)
				p := newLostKeyWorld(t).reseedPlan(tt.confirmed)

				_, err := w.startPlan(p)
				require.Equal(t, tt.reason, errinfo.ReasonOf(err), "%v", err)
			})
		})
	}
}

// A reseed whose write may have reached the KV is never abandoned while the KV holds the
// record: the abandon tells to resume, and the resume finds it done. One that did not
// write is abandoned.
func TestReseedVoter_abandonAndResume(t *testing.T) {
	interrupt := func(w *world, e *operation.Engine) string {
		w.voters[1].set(func(v *fakeVoter) { v.casErr = coord.ErrOutcomeUnknown })

		first, err := e.Start(w.t.Context(), w.reseedPlan(&held))
		require.NoError(w.t, err)

		synctest.Wait()
		require.Equal(w.t, dcctlv1.Operation_INTERRUPTED, w.op().GetState(), w.op().GetError().GetDetail())

		w.voters[1].set(func(v *fakeVoter) { v.casErr = nil })

		return operationID(first)
	}

	t.Run("written", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newLostKeyWorld(t)
			e := w.engine()
			stop := start(t, e)

			defer stop()

			synctest.Wait()

			id := interrupt(w, e)
			w.voters[1].setState(t, held)

			_, err := e.Abandon(t.Context(), operation.AbandonRequest{Operation: id, Etag: w.etag(id), Initiator: initiator})
			require.Equal(t, errinfo.ReasonPreflightFailed, errinfo.ReasonOf(err), "%v", err)

			view, err := w.coord.Read(t.Context())
			require.NoError(t, err)
			assert.Contains(t, preflight.GenerationDetermined(w.op(), view).Detail, "resume the operation")

			op := w.resume(e, id, operation.ResumeRequest{})
			require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
			assert.Equal(t, []kv.State{held, held}, withoutTimes(w.voterStates()))
		})
	})

	t.Run("not_written", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newLostKeyWorld(t)
			e := w.engine()
			stop := start(t, e)

			defer stop()

			synctest.Wait()

			id := interrupt(w, e)

			op, err := e.Abandon(t.Context(), operation.AbandonRequest{Operation: id, Etag: w.etag(id), Initiator: initiator})
			require.NoError(t, err)
			assert.Equal(t, dcctlv1.Operation_ABANDONED, op.GetState())
		})
	})

	// The target took the copy, maybe, and stopped answering: the abandon waits for it,
	// or passes with it confirmed lost.
	t.Run("target_lost", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newLostKeyWorld(t)
			e := w.engine()
			stop := start(t, e)

			defer stop()

			synctest.Wait()

			id := interrupt(w, e)
			w.voters[1].set(func(v *fakeVoter) { v.getErr = unreachable() })

			w.abandonRefusedWith(e, id, check.Confirmations{})
			w.abandonRefusedWith(e, id, check.Confirmations{LostVoters: []check.Voter{{Datacenter: dcB}, {Arbiter: true}}})

			view, err := w.coord.Read(t.Context())
			require.NoError(t, err)
			assert.Equal(t, []any{dcB}, preflight.GenerationDetermined(w.op(), view).Facts["unknown"])

			op, err := e.Abandon(t.Context(), operation.AbandonRequest{
				Operation: id, Etag: w.etag(id), Initiator: initiator, Confirmations: check.Confirmations{LostVoters: []check.Voter{{Datacenter: dcB}}},
			})
			require.NoError(t, err)
			assert.Equal(t, dcctlv1.Operation_ABANDONED, op.GetState())
		})
	})
}

func TestReseedVoterPlan_cannotPlan(t *testing.T) {
	w := newLostKeyWorld(t)

	_, err := w.reseed.Plan(&dcctlv1.ReseedVoterRequest{Name: "datacenters/dc_x"}, initiator, preflight.Result{Status: w.status()})
	require.ErrorIs(t, err, scenario.ErrCannotPlan)

	w.stretch = true

	_, err = w.reseed.Plan(reseedRequest(&held), initiator, preflight.Result{Status: w.status()})
	require.ErrorIs(t, err, scenario.ErrCannotPlan)
}
