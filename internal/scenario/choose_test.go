package scenario_test

import (
	"context"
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

// The payloads of revision 1 of generation 5 that two writers that raced left: x, with
// dc_c recovered, on the KV of dc_a, and y, with a new timeline, on the arbiter.
var (
	payloadX = recoveredState(1)
	payloadY = kv.State{Generation: 5, Revision: 1, ActiveDatacenter: dcA, OpID: "old", PatroniTimeline: 6, NeedsRecovery: []string{dcC}}
)

// newSplitWorld is newRecoveringWorld after the race: the KV of dc_b, which answers, is
// still at revision 0.
func newSplitWorld(t *testing.T) *world {
	t.Helper()

	w := newRecoveringWorld(t)
	w.voters[0].setState(t, payloadX)
	w.voters[2].setState(t, payloadY)

	return w
}

func chooseRequest(chosen kv.State, discarded ...kv.State) *dcctlv1.ChooseStateRecordRequest {
	req := &dcctlv1.ChooseStateRecordRequest{Record: answer.StateRecord(chosen), RequestId: "8c1d2e3f-4a5b-4c6d-8e7f-9a0b1c2d3e4f"}

	if len(discarded) > 0 {
		req.Confirmation = &dcctlv1.Confirmation{}

		for _, s := range discarded {
			req.Confirmation.DiscardedRecords = append(req.Confirmation.DiscardedRecords, answer.StateRecord(s))
		}
	}

	return req
}

func (w *world) choosePlan(chosen kv.State, discarded ...kv.State) operation.Plan {
	w.t.Helper()

	p, err := w.choose.Plan(chooseRequest(chosen, discarded...), initiator, preflight.Result{Status: w.status()})
	require.NoError(w.t, err)

	return p
}

func TestChooseStateRecord_succeeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSplitWorld(t)
		p := w.choosePlan(payloadX, payloadY)

		assert.Equal(t, dcA, p.Target)
		assert.Equal(t, int64(5), p.PreviousGeneration)
		assert.Zero(t, p.NewGeneration, "the generation stays")

		op, err := w.startPlan(p)
		require.NoError(t, err)

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, dcctlv1.Operation_CHOOSE_STATE_RECORD, op.GetType())
		assert.Equal(t, dcctlv1.Operation_QUORUM, op.GetMode())
		assert.Equal(t, []kv.State{payloadY}, statesOf(op.GetConfirmation().GetDiscardedRecords()))
		assert.Empty(t, w.infra.allCalls(), "a choice changes neither apps nor Patroni")

		for _, s := range w.voterStates() {
			assert.Equal(t, recoveredState(2), withoutTime(s), "the kept payload one revision above, also on dc_b")
		}

		assert.True(t, w.lockFree())
	})
}

func statesOf(rs []*dcctlv1.StateRecord) []kv.State {
	out := make([]kv.State, 0, len(rs))
	for _, r := range rs {
		out = append(out, answer.StateOf(r))
	}

	return out
}

// Without the discarded payloads confirmed exactly, the choice is refused before it
// starts, and nothing is written.
func TestChooseStateRecord_needsConfirmation(t *testing.T) {
	other := payloadY
	other.PatroniTimeline = 9

	for name, discarded := range map[string][]kv.State{
		"none":            nil,
		"another_payload": {other},
		"with_the_kept":   {payloadX, payloadY},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newSplitWorld(t)
				before := w.voterStates()

				_, err := w.startPlan(w.choosePlan(payloadX, discarded...))
				require.Equal(t, errinfo.ReasonConfirmationRequired, errinfo.ReasonOf(err), "%v", err)
				assert.Equal(t, before, w.voterStates())
			})
		})
	}
}

// A split that changed between the preflight and the lock is not chosen from: the
// engine refuses it under the lock.
func TestChooseStateRecord_refusedOnChangedSplit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSplitWorld(t)
		p := w.choosePlan(payloadX, payloadY)

		third := payloadY
		third.PatroniTimeline = 7
		value, err := kv.EncodeState(third, nil)
		require.NoError(t, err)

		// The preflight reads the voters before the lock is taken, the engine under it.
		w.voters[1].set(func(v *fakeVoter) {
			v.onGet = func(v *fakeVoter) {
				if w.consuls[dcA].lockHolder() != "" {
					v.store(coord.KeyState, value)
					v.onGet = nil
				}
			}
		})

		_, err = w.startPlan(p)
		require.ErrorIs(t, err, operation.ErrStateChanged)
		assert.Equal(t, errinfo.ReasonConfirmationRequired, errinfo.ReasonOf(err), "%v", err)
	})
}

// A payload is chosen within one side of a conflict, which stays for the resolve.
func TestChooseStateRecord_conflictSide(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		x := kv.State{Generation: 6, Revision: 1, ActiveDatacenter: dcA, OpID: "fa", Forced: true, PatroniTimeline: 6}
		y := x
		y.NeedsRecovery = []string{dcC}
		other := kv.State{Generation: 6, ActiveDatacenter: dcB, OpID: "fb", Forced: true, PatroniTimeline: 7}

		w.voters[0].setState(t, x)
		w.voters[1].setState(t, other)
		w.voters[2].setState(t, y)

		op, err := w.startPlan(w.choosePlan(y, x))
		require.NoError(t, err)
		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())

		kept := y
		kept.Revision = 2
		assert.Equal(t, []kv.State{kept, other, kept}, withoutTimes(w.voterStates()))
	})
}

func withoutTimes(ss []kv.State) []kv.State {
	out := make([]kv.State, len(ss))
	for i, s := range ss {
		out[i] = withoutTime(s)
	}

	return out
}

// interruptChoice starts the choice p on e with the writes of the voters unknown lost,
// and returns its ID once it is interrupted.
func (w *world) interruptChoice(e *operation.Engine, p operation.Plan, unknown ...int) string {
	w.t.Helper()

	for _, i := range unknown {
		w.voters[i].set(func(v *fakeVoter) { v.casErr = coord.ErrOutcomeUnknown })
	}

	first, err := e.Start(w.t.Context(), p)
	require.NoError(w.t, err)

	synctest.Wait()
	require.Equal(w.t, dcctlv1.Operation_INTERRUPTED, w.op().GetState(), w.op().GetError().GetDetail())

	for _, v := range w.voters {
		v.set(func(v *fakeVoter) { v.casErr = nil })
	}

	return operationID(first)
}

// A choice that reached a voter is never abandoned: the abandon tells to resume it, and
// the resume finishes the record the first run wrote. One that reached no voter is
// abandoned and leaves the split.
func TestChooseStateRecord_abandonAndResume(t *testing.T) {
	t.Run("written_in_part", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newSplitWorld(t)
			e := w.engine()
			stop := start(t, e)

			defer stop()

			synctest.Wait()

			id := w.interruptChoice(e, w.choosePlan(payloadX, payloadY), 1, 2)
			require.Equal(t, recoveredState(2), withoutTime(w.voters[0].state(t)))

			held := w.voterStates()

			_, err := e.Abandon(t.Context(), operation.AbandonRequest{Operation: id, Etag: w.etag(id), Initiator: initiator})
			require.Equal(t, errinfo.ReasonPreflightFailed, errinfo.ReasonOf(err), "%v", err)

			view, err := w.coord.Read(t.Context())
			require.NoError(t, err)
			assert.Contains(t, preflight.GenerationDetermined(w.op(), view).Detail, "resume the operation")
			assert.Equal(t, dcctlv1.Operation_INTERRUPTED, w.op().GetState())
			assert.Equal(t, held, w.voterStates(), "nothing is reverted")

			op := w.resume(e, id, operation.ResumeRequest{})
			require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())

			for _, s := range w.voterStates() {
				assert.Equal(t, recoveredState(2), withoutTime(s))
			}
		})
	})

	t.Run("not_written", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newSplitWorld(t)
			before := w.voterStates()
			e := w.engine()
			stop := start(t, e)

			defer stop()

			synctest.Wait()

			id := w.interruptChoice(e, w.choosePlan(payloadX, payloadY), 0, 1, 2)

			op, err := e.Abandon(t.Context(), operation.AbandonRequest{Operation: id, Etag: w.etag(id), Initiator: initiator})
			require.NoError(t, err)
			assert.Equal(t, dcctlv1.Operation_ABANDONED, op.GetState())
			assert.Equal(t, before, w.voterStates())
		})
	})
}

// A voter that holds the choice and stops answering keeps the abandon refused, also
// while the voters that answer look settled on a discarded payload: it would bring the
// choice back over them. Once it answers, the resume finishes the choice.
func TestChooseStateRecord_abandonWaitsForHolder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSplitWorld(t)
		w.voters[1].set(func(v *fakeVoter) { v.getErr = unreachable() })

		e := w.engine()
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		id := w.interruptChoice(e, w.choosePlan(payloadX, payloadY), 2)
		require.Equal(t, recoveredState(2), withoutTime(w.voters[0].state(t)), "dc_a took the choice")
		require.Equal(t, payloadY, withoutTime(w.voters[2].state(t)), "the write to the arbiter did not land")

		w.voters[0].set(func(v *fakeVoter) { v.getErr = unreachable() })
		w.voters[1].set(func(v *fakeVoter) { v.getErr = nil })

		view, err := w.coord.Read(t.Context())
		require.NoError(t, err)
		require.True(t, view.Effective.Settled, "dc_b and the arbiter look settled on payloadY")

		_, err = e.Abandon(t.Context(), operation.AbandonRequest{Operation: id, Etag: w.etag(id), Initiator: initiator})
		require.Equal(t, errinfo.ReasonConfirmationRequired, errinfo.ReasonOf(err), "%v", err)
		assert.Contains(t, preflight.GenerationDetermined(w.op(), view).Detail, "abandon once every voter answers")
		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, w.op().GetState())

		w.voters[0].set(func(v *fakeVoter) { v.getErr = nil })

		op := w.resume(e, id, operation.ResumeRequest{})
		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())

		for _, s := range w.voterStates() {
			assert.Equal(t, recoveredState(2), withoutTime(s))
		}
	})
}

// The records a resume names do not replace those the choice was confirmed with at its
// start: the resume finishes the choice the operation recorded.
func TestChooseStateRecord_resumeKeepsConfirmedRecords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSplitWorld(t)
		e := w.engine()
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		id := w.interruptChoice(e, w.choosePlan(payloadX, payloadY), 1, 2)

		other := payloadY
		other.PatroniTimeline = 9

		op := w.resume(e, id, operation.ResumeRequest{Confirmations: check.Confirmations{DiscardedRecords: []kv.State{other}}})
		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, []kv.State{payloadY}, statesOf(op.GetConfirmation().GetDiscardedRecords()))

		for _, s := range w.voterStates() {
			assert.Equal(t, recoveredState(2), withoutTime(s))
		}
	})
}

// A voter that may hold the choice and never answers again is no dead end: the abandon
// passes with exactly that voter confirmed lost, and leaves what each voter holds.
func TestChooseStateRecord_abandonWithLostVoters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSplitWorld(t)
		e := w.engine()
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		id := w.interruptWrite(e, w.choosePlan(payloadX, payloadY), 0)
		require.Equal(t, recoveredState(2), withoutTime(w.voters[0].state(t)), "dc_a took the choice")

		w.voters[0].set(func(v *fakeVoter) { v.getErr = unreachable() })
		w.letWritesThrough()

		w.abandonRefused(e, id, errinfo.ReasonConfirmationRequired, "with exactly them in lost_voters")
		w.abandonRefusedWith(e, id, check.Confirmations{Isolation: true})

		held := w.voterStates()

		op, err := e.Abandon(t.Context(), operation.AbandonRequest{
			Operation: id, Etag: w.etag(id), Initiator: initiator, Confirmations: check.Confirmations{LostVoters: []check.Voter{{Datacenter: dcA}}},
		})
		require.NoError(t, err)
		assert.Equal(t, dcctlv1.Operation_ABANDONED, op.GetState())
		assert.Equal(t, held, w.voterStates(), "nothing is reverted")
	})
}

// interruptedRecovery runs mark-recovered of dc_c into a race: while it writes, another
// writer puts payloadY on the arbiter first, and the KV of dc_b fails the write. The
// write reaches dc_a only, the operation is interrupted, and the voters are left split
// between payloadX and payloadY. It returns the ID of the operation.
func (w *world) interruptedRecovery(e *operation.Engine) string {
	w.t.Helper()

	y, err := kv.EncodeState(payloadY, nil)
	require.NoError(w.t, err)

	w.voters[2].set(func(v *fakeVoter) {
		v.beforeCAS = func(v *fakeVoter, _ []byte) {
			v.store(coord.KeyState, y)
			v.beforeCAS = nil
		}
	})
	w.voters[1].set(func(v *fakeVoter) { v.casErr = unreachable() })

	first, err := e.Start(w.t.Context(), w.markPlan())
	require.NoError(w.t, err)

	synctest.Wait()
	require.Equal(w.t, dcctlv1.Operation_INTERRUPTED, w.op().GetState(), w.op().GetError().GetDetail())

	w.voters[1].set(func(v *fakeVoter) { v.casErr = nil })

	return operationID(first)
}

// An interrupted write that left a payload split is no dead end: the choice is refused
// while the write is not finished, the write is abandoned, and the choice then ends the
// split.
func TestChooseStateRecord_afterAbandonOfInterruptedWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newRecoveringWorld(t)
		e := w.engine()
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		id := w.interruptedRecovery(e)
		assert.Equal(t, []kv.State{payloadX, needingRecovery, payloadY}, withoutTimes(w.voterStates()))

		view, err := w.coord.Read(t.Context())
		require.NoError(t, err)
		require.NotNil(t, view.Effective)
		require.False(t, view.Effective.Settled, "the voters hold a payload split")
		assert.Equal(t, []kv.State{payloadX, payloadY}, splitStates(view))

		p := w.choosePlan(payloadX, payloadY)

		_, err = e.Start(t.Context(), p)
		require.Equal(t, errinfo.ReasonOperationRunning, errinfo.ReasonOf(err), "%v", err)

		op, err := e.Abandon(t.Context(), operation.AbandonRequest{Operation: id, Etag: w.etag(id), Initiator: initiator})
		require.NoError(t, err)
		assert.Equal(t, dcctlv1.Operation_ABANDONED, op.GetState())
		assert.Equal(t, []kv.State{payloadX, needingRecovery, payloadY}, withoutTimes(w.voterStates()), "the abandon writes nothing")

		_, err = e.Start(t.Context(), p)
		require.NoError(t, err)

		synctest.Wait()
		require.Equal(t, dcctlv1.Operation_SUCCEEDED, w.op().GetState(), w.op().GetError().GetDetail())

		for _, s := range w.voterStates() {
			assert.Equal(t, recoveredState(2), withoutTime(s))
		}

		view, err = w.coord.Read(t.Context())
		require.NoError(t, err)
		assert.True(t, view.Effective.Settled)
	})
}

// A switch whose new generation is committed but whose timeline update races another
// writer is no dead end either: the abandon keeps the committed generation, and the
// choice then ends the split of its revision.
func TestChooseStateRecord_afterAbandonOfSplitSwitch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		e := w.engine()
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		// Once generation 6 names dc_b, the timeline write reaches dc_a only: another
		// writer puts its own revision 1 on the arbiter first, and dc_b fails the write.
		w.infra.hook("promote dc_b", func(context.Context) error {
			other := w.voters[2].state(t)
			other.Revision, other.NeedsRecovery = 1, []string{dcC}

			value, err := kv.EncodeState(other, nil)
			if err != nil {
				return err
			}

			w.voters[2].set(func(v *fakeVoter) {
				v.beforeCAS = func(v *fakeVoter, _ []byte) {
					v.store(coord.KeyState, value)
					v.beforeCAS = nil
				}
			})
			w.voters[1].set(func(v *fakeVoter) { v.casErr = unreachable() })

			return nil
		})

		first, err := e.Start(t.Context(), w.plan())
		require.NoError(t, err)

		synctest.Wait()
		require.Equal(t, dcctlv1.Operation_INTERRUPTED, w.op().GetState(), w.op().GetError().GetDetail())
		w.voters[1].set(func(v *fakeVoter) { v.casErr = nil })

		x, y := withoutTime(w.voters[0].state(t)), withoutTime(w.voters[2].state(t))
		require.Equal(t, coord.RecordKey{Generation: 6, ActiveDatacenter: dcB}, coord.KeyOf(x))

		view, err := w.coord.Read(t.Context())
		require.NoError(t, err)
		require.NotNil(t, view.Effective)
		require.Equal(t, coord.KeyOf(x), coord.KeyOf(view.Effective.State), "generation 6 is committed")
		require.Equal(t, []kv.State{x, y}, splitStates(view))

		op, err := e.Abandon(t.Context(), operation.AbandonRequest{Operation: operationID(first), Etag: w.etag(operationID(first)), Initiator: initiator})
		require.NoError(t, err)
		assert.Equal(t, dcctlv1.Operation_ABANDONED, op.GetState())
		assert.True(t, w.journal.revertedCommitted(op.GetName()), "the revert finds generation 6 committed and keeps it")
		w.assertActive(6, dcB)

		_, err = e.Start(t.Context(), w.choosePlan(x, y))
		require.NoError(t, err)

		synctest.Wait()
		require.Equal(t, dcctlv1.Operation_SUCCEEDED, w.op().GetState(), w.op().GetError().GetDetail())

		kept := x
		kept.Revision = 2

		for _, s := range w.voterStates() {
			assert.Equal(t, kept, withoutTime(s))
		}
	})
}

func splitStates(view coord.View) []kv.State {
	splits := coord.Splits(view)
	out := make([]kv.State, 0, len(splits))

	for _, p := range splits {
		out = append(out, withoutTime(p.State))
	}

	return out
}

// newFiveVoterWorld is newWorld with the KVs of dc_c and dc_d as voters too, in that
// order after the arbiter, holding what each of states gives, in the order of the voters.
func newFiveVoterWorld(t *testing.T, states ...kv.State) *world {
	t.Helper()

	w := newWorld(t)
	w.voters = append(w.voters, newVoter(t, dcC, coord.KindKV, states[3]), newVoter(t, "dc_d", coord.KindKV, states[4]))

	voters := make([]coord.Voter, 0, len(w.voters))
	for i, v := range w.voters {
		v.setState(t, states[i])
		voters = append(voters, v)
	}

	w.useVoters(voters...)

	return w
}

// A choice within a side of a conflict that a minority of 5 voters holds ends once that
// side holds it, and the conflict stays for the resolve.
func TestChooseStateRecord_minoritySide(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := kv.State{Generation: 5, Revision: 1, ActiveDatacenter: dcA, OpID: "fa", Forced: true, PatroniTimeline: 6}
		y := x
		y.NeedsRecovery = []string{dcC}
		other := kv.State{Generation: 5, ActiveDatacenter: dcB, OpID: "fb", Forced: true}
		older := kv.State{Generation: 4, ActiveDatacenter: dcA, OpID: "old"}

		w := newFiveVoterWorld(t, x, other, older, y, other)

		op, err := w.startPlan(w.choosePlan(y, x))
		require.NoError(t, err)
		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())

		kept := y
		kept.Revision = 2
		assert.Equal(t, []kv.State{kept, other, older, kept, other}, withoutTimes(w.voterStates()))

		view, err := w.coord.Read(t.Context())
		require.NoError(t, err)
		assert.Len(t, view.Conflict, 2)
	})
}

// A choice within an undetermined record, interrupted half way, is finished by the
// resume also once the record turned out not committed: the voter that may have held it
// answered without it.
func TestChooseStateRecord_resumeOnceUncommitted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := kv.State{Generation: 6, Revision: 1, ActiveDatacenter: dcB, OpID: "op6", PatroniTimeline: 6}
		y := x
		y.PatroniTimeline = 7
		forced := kv.State{Generation: 5, ActiveDatacenter: dcA, OpID: "fa", Forced: true}

		w := newFiveVoterWorld(t, x, x, y, forced, forced)
		w.voters[1].set(func(v *fakeVoter) {
			delete(v.entries, coord.KeyState)
			v.getErr = unreachable()
		})
		w.voters[4].set(func(v *fakeVoter) { delete(v.entries, coord.KeyState) })

		view, err := w.coord.Read(t.Context())
		require.NoError(t, err)
		require.Len(t, view.Undetermined, 1, "dc_b may hold generation 6")

		e := w.engine()
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		id := w.interruptChoice(e, w.choosePlan(x, y), 2)

		w.voters[1].set(func(v *fakeVoter) { v.getErr = nil })

		view, err = w.coord.Read(t.Context())
		require.NoError(t, err)
		require.Len(t, view.Uncommitted, 1, "dc_b answers without the key")

		_, err = e.Abandon(t.Context(), operation.AbandonRequest{Operation: id, Etag: w.etag(id), Initiator: initiator})
		require.Equal(t, errinfo.ReasonPreflightFailed, errinfo.ReasonOf(err), "dc_a holds the choice: %v", err)

		op := w.resume(e, id, operation.ResumeRequest{})
		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())

		kept := x
		kept.Revision = 2
		assert.Equal(t, kept, withoutTime(w.voters[0].state(t)))
		assert.Equal(t, kept, withoutTime(w.voters[2].state(t)))
	})
}

func TestChooseStateRecordPlan_cannotPlan(t *testing.T) {
	w := newSplitWorld(t)
	x := payloadX
	x.ActiveDatacenter = "dc_x"

	_, err := w.choose.Plan(chooseRequest(x, payloadY), initiator, preflight.Result{Status: w.status()})
	require.ErrorIs(t, err, scenario.ErrCannotPlan)
}
