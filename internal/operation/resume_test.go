package operation_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/operation"
)

type resumerFunc func(ctx context.Context, op *dcctlv1.Operation) ([]operation.Step, error)

func (f resumerFunc) Resume(ctx context.Context, op *dcctlv1.Operation) ([]operation.Step, error) {
	return f(ctx, op)
}

// switchSteps are the steps of [interruptedOp] recorded by tr.
func switchSteps(tr *trace, resumed map[string]bool) []operation.Step {
	steps := []operation.Step{
		tr.step(dcctlv1.Operation_Step_APPS_STOP, "stop", nil),
		tr.step(dcctlv1.Operation_Step_PATRONI_DEMOTE, "demote", nil),
		tr.step(dcctlv1.Operation_Step_PATRONI_PROMOTE, "promote", nil),
	}
	steps[0].Stage = 1
	steps[2].PointOfNoReturn = true

	for i, name := range []string{"stop", "demote", "promote"} {
		run := steps[i].Run
		steps[i].Run = func(ctx context.Context, x *operation.Exec) error {
			resumed[name] = x.Resumed()

			return run(ctx, x)
		}
	}

	return steps
}

func TestRestartInterruptsAndResumeContinues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)

		// The instance crashed while it ran the second step; dc_b missed the
		// last change.
		crashed := interruptedOp("op1", 4)
		crashed.State = dcctlv1.Operation_RUNNING
		crashed.Leader = selfLeader()
		crashed.Steps[1].State = dcctlv1.Operation_Step_RUNNING
		w.consuls["dc_a"].setOp(t, crashed)

		behind := interruptedOp("op1", 3)
		behind.State = dcctlv1.Operation_RUNNING
		behind.Leader = selfLeader()
		behind.Steps[1].State = pending
		w.consuls["dc_b"].setOp(t, behind)

		var tr trace

		resumed := map[string]bool{}
		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			return switchSteps(&tr, resumed), nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		for _, dc := range []string{"dc_a", "dc_b"} {
			op := w.op(dc)
			assert.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState(), dc)
			assert.Equal(t, int64(5), op.GetRevision(), dc)
			assert.Equal(t, failed, op.GetSteps()[1].GetState(), dc)
			assert.Contains(t, op.GetSteps()[1].GetDetail(), "its effect may have happened", dc)
		}

		first, err := e.Resume(t.Context(), operation.ResumeRequest{Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"}})
		require.NoError(t, err)
		assert.Equal(t, dcctlv1.Operation_RUNNING, first.GetState())
		assert.Equal(t, int64(6), first.GetRevision())

		synctest.Wait()

		assert.Equal(t, []string{"run demote", "run promote"}, tr.all())
		assert.Equal(t, map[string]bool{"demote": true, "promote": false}, resumed)

		op := w.op("dc_b")
		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState())
		assert.Equal(t, []dcctlv1.Operation_Step_State{succeeded, succeeded, succeeded}, stepStates(op))
		assert.Equal(t, int64(6+2*2+1), op.GetRevision())
		assert.Equal(t, op.GetRevision(), w.op("dc_a").GetRevision())
		assert.True(t, w.lockFree())
		assert.Equal(t, []string{"interrupt", "resume", "end"}, w.journal.events(dcctlv1.JournalEntry_OPERATION))
	})
}

func TestResumeContinuesFromHighestRevision(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.consuls["dc_a"].setOp(t, interruptedOp("op1", 3))
		w.consuls["dc_b"].setOp(t, interruptedOp("op1", 9))

		var tr trace

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			return switchSteps(&tr, map[string]bool{}), nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		first, err := e.Resume(t.Context(), operation.ResumeRequest{Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"}})
		require.NoError(t, err)
		assert.Equal(t, int64(10), first.GetRevision())
		assert.Equal(t, "node-b", first.GetLeader().GetNode())

		synctest.Wait()

		assert.Equal(t, w.op("dc_a").GetRevision(), w.op("dc_b").GetRevision())
	})
}

func TestResumeRefused(t *testing.T) {
	unknownType := interruptedOp("op1", 3)
	unknownType.Steps[2].Type = 99

	unspecified := interruptedOp("op1", 3)
	unspecified.Steps[2].Type = dcctlv1.Operation_Step_TYPE_UNSPECIFIED

	succeededOp := interruptedOp("op1", 3)
	succeededOp.State = dcctlv1.Operation_SUCCEEDED

	// The rollback of the first step failed after the third step failed.
	rolledBack := interruptedOp("op1", 3)
	rolledBack.Steps[0].Rollback = dcctlv1.Operation_Step_ROLLBACK_FAILED
	rolledBack.Steps[2].State = failed

	demote := interruptedOp("op1", 3)
	demote.Type = dcctlv1.Operation_DEMOTE

	tests := []struct {
		name string
		// stored is nil for an operation no copy holds.
		stored *dcctlv1.Operation
		want   error
		code   codes.Code
		reason string
	}{
		{name: "unknown_step_type", stored: unknownType, want: operation.ErrUnknownStepType, code: codes.FailedPrecondition, reason: "PREFLIGHT_FAILED"},
		{name: "unspecified_step_type", stored: unspecified, want: operation.ErrUnknownStepType, code: codes.FailedPrecondition, reason: "PREFLIGHT_FAILED"},
		{name: "rolled_back", stored: rolledBack, want: operation.ErrRolledBack, code: codes.FailedPrecondition, reason: "PREFLIGHT_FAILED"},
		{name: "no_resumer", stored: demote, want: operation.ErrNoResumer, code: codes.Unimplemented},
		{name: "succeeded", stored: succeededOp, code: codes.FailedPrecondition, reason: "OPERATION_NOT_INTERRUPTED"},
		{name: "not_found", code: codes.NotFound, reason: "OPERATION_NOT_FOUND"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				if tt.stored != nil {
					w.setOp(tt.stored)
				}

				var tr trace

				w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
					return switchSteps(&tr, map[string]bool{}), nil
				})

				e := w.engine(self)
				stop := start(t, e)

				defer stop()

				synctest.Wait()

				// An operation no copy holds has no etag to send.
				etag := "Yt3mQ0bX9kLw2fRa"
				if tt.stored != nil {
					etag = w.etag("op1")
				}

				_, err := e.Resume(t.Context(), operation.ResumeRequest{Operation: "op1", Etag: etag, Initiator: &dcctlv1.Initiator{User: "admin"}})
				require.Error(t, err)

				if tt.want != nil {
					require.ErrorIs(t, err, tt.want)
				}

				assert.Equal(t, tt.code, statusOf(err).Code())
				assert.Equal(t, tt.reason, reasonOf(err))

				synctest.Wait()

				assert.Empty(t, tr.all())
				assert.True(t, w.lockFree())

				if tt.stored != nil {
					assert.Equal(t, tt.stored.GetRevision(), w.op("dc_a").GetRevision())
				}
			})
		})
	}
}

func TestAbandonRevertsUncommittedGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.setOp(interruptedOp("op1", 4))

		// Only the arbiter took generation 6: uncommitted.
		w.voters[2] = newVoter(t, coord.ArbiterName, coord.KindArbiter,
			kv.State{Generation: 6, ActiveDatacenter: "dc_b", OpID: "op1"})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		op, err := e.Abandon(t.Context(), operation.AbandonRequest{Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"}})
		require.NoError(t, err)

		assert.Equal(t, dcctlv1.Operation_ABANDONED, op.GetState())
		assert.Equal(t, int64(5), op.GetRevision())
		assert.Equal(t, dcctlv1.Operation_ABANDONED, w.op("dc_a").GetState())
		assert.Equal(t, kv.State{Generation: 5, ActiveDatacenter: "dc_a", OpID: "old"}.Generation, w.voters[2].state(t).Generation)
		assert.Equal(t, "dc_a", w.voters[2].state(t).ActiveDatacenter)
		assert.True(t, w.lockFree())
		assert.Equal(t, []dcctlv1.Operation_State{dcctlv1.Operation_ABANDONED}, w.recorder.operations())
		assert.Equal(t, []string{"revert", "abandon"}, w.journal.events(dcctlv1.JournalEntry_OPERATION))

		revert := w.journal.event("revert")
		require.Len(t, revert, 1)
		assert.Equal(t, "generation 6 reverted to 5 on arbiter", revert[0].GetDetail())
		assert.Equal(t, dcctlv1.JournalEntry_OK, revert[0].GetResult())
	})
}

func TestAbandonUndeterminedNeedsConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.setOp(interruptedOp("op1", 4))

		// dc_b does not answer and may hold generation 6 too.
		w.voters[1].setUnreachable()
		w.voters[2] = newVoter(t, coord.ArbiterName, coord.KindArbiter,
			kv.State{Generation: 6, ActiveDatacenter: "dc_b", OpID: "op1"})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		_, err := e.Abandon(t.Context(), operation.AbandonRequest{Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"}})
		require.ErrorIs(t, err, coord.ErrConfirmationRequired)
		assert.Equal(t, codes.FailedPrecondition, statusOf(err).Code())
		assert.Equal(t, "CONFIRMATION_REQUIRED", reasonOf(err))

		revert := w.journal.event("revert")
		require.Len(t, revert, 1)
		assert.Contains(t, revert[0].GetDetail(), "generation 6 is not reverted")
		assert.Equal(t, dcctlv1.JournalEntry_WARNING, revert[0].GetResult())
		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, w.op("dc_a").GetState())
		assert.True(t, w.lockFree())

		op, err := e.Abandon(t.Context(), operation.AbandonRequest{
			Operation: "op1", Etag: w.etag("op1"), Confirmations: check.Confirmations{Isolation: true}, Initiator: &dcctlv1.Initiator{User: "admin"},
		})
		require.NoError(t, err)
		assert.Equal(t, dcctlv1.Operation_ABANDONED, op.GetState())
		assert.Equal(t, int64(5), w.voters[2].state(t).Generation)
	})
}

// A copy of the operation that was not updated shows its GENERATION step as pending
// while a voter holds the generation: the abandon still asks for the isolation.
func TestAbandonPendingGenerationStepWithHolderNeedsConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)

		op := interruptedOp("op1", 4)
		op.Steps = append(op.Steps, &dcctlv1.Operation_Step{Index: 3, Type: dcctlv1.Operation_Step_GENERATION, State: pending})
		w.setOp(op)

		w.voters[1].setUnreachable()
		w.voters[2] = newVoter(t, coord.ArbiterName, coord.KindArbiter,
			kv.State{Generation: 6, ActiveDatacenter: "dc_b", OpID: "op1"})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		_, err := e.Abandon(t.Context(), operation.AbandonRequest{Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"}})
		require.ErrorIs(t, err, coord.ErrConfirmationRequired)
		assert.Equal(t, "CONFIRMATION_REQUIRED", reasonOf(err))
		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, w.op("dc_a").GetState())
	})
}

// A step whose start reached no copy keeps the state it had: the interruption that
// follows records a failed step as failed, not as one that never started.
func TestResumeStepStartNotRecordedKeepsItsState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.consuls["dc_a"].setOp(t, interruptedOp("op1", 7))
		w.consuls["dc_b"].setOp(t, interruptedOp("op1", 7))
		w.readCopies()

		var tr trace

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			// the second write of the resume is the start of the failed step
			for _, c := range w.consuls {
				calls := 0

				c.set(func(f *fakeConsul) {
					f.casErr = func(key string) error {
						calls++

						if key == kv.OpKey && calls == 2 {
							return unreachable()
						}

						return nil
					}
				})
			}

			return switchSteps(&tr, map[string]bool{}), nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		_, err := e.Resume(t.Context(), operation.ResumeRequest{
			Operation: "op1", Etag: operation.Etag(interruptedOp("op1", 7)), Initiator: &dcctlv1.Initiator{User: "admin"},
		})
		require.NoError(t, err)

		synctest.Wait()

		assert.Empty(t, tr.all(), "the step does not run")
		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, w.op("dc_a").GetState())
		assert.Equal(t, []dcctlv1.Operation_Step_State{succeeded, failed, pending}, stepStates(w.op("dc_a")))
	})
}

func TestAbandonRefusesNotInterrupted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		running := interruptedOp("op1", 4)
		running.State = dcctlv1.Operation_RUNNING
		w.setOp(running)
		w.consuls["dc_a"].holdLock(t, kv.Lock{Instance: "node-x", Operation: "op1"})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		w.consuls["dc_a"].expireAll()

		_, err := e.Abandon(t.Context(), operation.AbandonRequest{Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"}})

		var notInterrupted *operation.NotInterruptedError
		require.ErrorAs(t, err, &notInterrupted)
		assert.Equal(t, dcctlv1.Operation_RUNNING, notInterrupted.State)
	})
}

func TestResumeRefusedWithAnotherUnfinishedOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.consuls["dc_a"].setOp(t, interruptedOp("op1", 3))
		// A forced failover without dc_a left another operation in dc_b.
		w.consuls["dc_b"].setOp(t, interruptedOp("op2", 2))

		var tr trace

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			return switchSteps(&tr, map[string]bool{}), nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		_, err := e.Resume(t.Context(), operation.ResumeRequest{Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"}})

		var running *coord.OperationRunningError
		require.ErrorAs(t, err, &running)
		assert.Equal(t, "OPERATION_RUNNING", reasonOf(err))

		synctest.Wait()

		assert.Empty(t, tr.all())
		assert.Equal(t, int64(3), w.op("dc_a").GetRevision())
		assert.Equal(t, "operations/op2", w.op("dc_b").GetName())
		assert.True(t, w.lockFree())
	})
}

func TestResumeStopsOnAnotherOperationFoundOnWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.consuls["dc_a"].setOp(t, interruptedOp("op1", 3))
		w.consuls["dc_b"].setOp(t, interruptedOp("op2", 2))

		var tr trace

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			return switchSteps(&tr, map[string]bool{}), nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		etag := w.etag("op1")

		// dc_b does not answer the read under the lock, then answers the write.
		var reads atomic.Int32

		w.consuls["dc_b"].set(func(f *fakeConsul) {
			f.onGet = func(key string) error {
				if key == kv.OpKey && reads.Add(1) == 1 {
					return unreachable()
				}

				return nil
			}
		})

		// The read under the lock alone misses dc_b: the confirmation covers it there.
		_, err := e.Resume(t.Context(), operation.ResumeRequest{
			Operation: "op1", Etag: etag, Initiator: &dcctlv1.Initiator{User: "admin"},
			Confirmations: check.Confirmations{UnreadCopies: []string{"dc_b"}},
		})

		var running *coord.OperationRunningError
		require.ErrorAs(t, err, &running)
		assert.Equal(t, "operations/op2", running.Operation.GetName())

		synctest.Wait()

		assert.Empty(t, tr.all())

		op := w.op("dc_a")
		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
		assert.Equal(t, revisionJump+5, op.GetRevision(), "resumed past the unread copy at 4 and interrupted again at 5")
		assert.Equal(t, "operations/op2", w.op("dc_b").GetName())
		assert.True(t, w.lockFree())
	})
}

func TestResumeRefusedAfterFailedRollback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)

		var tr trace

		build := func(catchupErr error) []operation.Step {
			stopApps := tr.step(dcctlv1.Operation_Step_APPS_STOP, "stop", nil)
			stopApps.Rollback = func(context.Context, *operation.Exec) error {
				tr.add("undo stop")

				return errors.New("start refused")
			}

			return []operation.Step{
				stopApps,
				tr.step(dcctlv1.Operation_Step_PATRONI_DEMOTE, "demote", nil),
				tr.step(dcctlv1.Operation_Step_PATRONI_CATCHUP, "catchup", catchupErr),
			}
		}

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			return build(nil), nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		first, err := e.Start(t.Context(), switchPlan(build(errors.New("lag does not shrink"))...))
		require.NoError(t, err)

		synctest.Wait()

		op := w.op("dc_a")
		require.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
		assert.Equal(t, "rollback failed: start refused", op.GetSteps()[0].GetDetail())
		assert.Equal(t, []dcctlv1.Operation_Step_Rollback{
			dcctlv1.Operation_Step_ROLLBACK_FAILED, dcctlv1.Operation_Step_ROLLBACK_DONE, dcctlv1.Operation_Step_ROLLBACK_DONE,
		}, stepRollbacks(op))
		assert.Equal(t, "lag does not shrink", op.GetSteps()[2].GetDetail())

		ran := len(tr.all())

		_, err = e.Resume(t.Context(), operation.ResumeRequest{
			Operation: strings.TrimPrefix(first.GetName(), "operations/"), Etag: w.etag(strings.TrimPrefix(first.GetName(), "operations/")), Initiator: &dcctlv1.Initiator{User: "admin"},
		})
		require.ErrorIs(t, err, operation.ErrRolledBack)
		assert.Equal(t, "PREFLIGHT_FAILED", reasonOf(err))

		synctest.Wait()

		assert.Len(t, tr.all(), ran, "no step runs again")
		assert.Equal(t, op.GetRevision(), w.op("dc_a").GetRevision())
		assert.True(t, w.lockFree())
	})
}

func TestAbandonJournalsRevertThatDidNotFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.setOp(interruptedOp("op1", 4))

		arb := newVoter(t, coord.ArbiterName, coord.KindArbiter, kv.State{Generation: 6, ActiveDatacenter: "dc_b", OpID: "op1"})
		arb.casErr = unreachable()
		w.voters[2] = arb

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		_, err := e.Abandon(t.Context(), operation.AbandonRequest{Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"}})
		require.ErrorIs(t, err, coord.ErrRevertIncomplete)

		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, w.op("dc_a").GetState())
		assert.Equal(t, []string{"revert"}, w.journal.events(dcctlv1.JournalEntry_OPERATION))
		assert.Equal(t, []dcctlv1.JournalEntry_Result{dcctlv1.JournalEntry_ERROR}, w.journal.results(dcctlv1.JournalEntry_OPERATION))
		assert.True(t, w.lockFree())
	})
}

func TestAbandonNotRecorded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)

		op := interruptedOp("op1", 4)
		op.NewGeneration = 0
		w.setOp(op)

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		for _, c := range w.consuls {
			c.set(func(f *fakeConsul) { f.casErr = func(string) error { return unreachable() } })
		}

		_, err := e.Abandon(t.Context(), operation.AbandonRequest{Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"}})
		require.Error(t, err)

		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, w.op("dc_a").GetState())
		assert.Equal(t, []string{"abandon"}, w.journal.events(dcctlv1.JournalEntry_OPERATION))
		assert.Equal(t, []dcctlv1.JournalEntry_Result{dcctlv1.JournalEntry_ERROR}, w.journal.results(dcctlv1.JournalEntry_OPERATION))
	})
}

func TestAbandonKeepsCommittedGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.setOp(interruptedOp("op1", 4))

		// A majority took generation 6: it is committed.
		taken := kv.State{Generation: 6, ActiveDatacenter: "dc_b", OpID: "op1"}
		w.voters[1] = newVoter(t, "dc_b", coord.KindKV, taken)
		w.voters[2] = newVoter(t, coord.ArbiterName, coord.KindArbiter, taken)

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		op, err := e.Abandon(t.Context(), operation.AbandonRequest{Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"}})
		require.NoError(t, err)
		assert.Equal(t, dcctlv1.Operation_ABANDONED, op.GetState())
		assert.Equal(t, int64(6), w.voters[2].state(t).Generation)

		revert := w.journal.event("revert")
		require.Len(t, revert, 1)
		assert.Equal(t, "generation 6 is committed and stays", revert[0].GetDetail())
		assert.Equal(t, dcctlv1.JournalEntry_WARNING, revert[0].GetResult())
	})
}

// A step reads the confirmations its run was accepted with: none at the start, the
// isolation the resume confirmed after it.
func TestExecConfirmedOfTheRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)

		var (
			seen []check.Confirmations
			runs atomic.Int32
		)

		steps := func() []operation.Step {
			return []operation.Step{{Type: dcctlv1.Operation_Step_PATRONI_PROMOTE, Run: func(_ context.Context, x *operation.Exec) error {
				seen = append(seen, x.Confirmed())

				if runs.Add(1) == 1 {
					return operation.Interrupt(errors.New("dc_a is not read"))
				}

				return nil
			}}}
		}

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			return steps(), nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		first, err := e.Start(t.Context(), switchPlan(steps()...))
		require.NoError(t, err)

		synctest.Wait()
		require.Equal(t, dcctlv1.Operation_INTERRUPTED, w.op("dc_b").GetState())

		w.preflight.mu.Lock()
		w.preflight.verdict = check.Verdict{Outcome: check.Allowed, Confirmed: check.Confirmations{Isolation: true}}
		w.preflight.mu.Unlock()

		_, err = e.Resume(t.Context(), operation.ResumeRequest{
			Operation: strings.TrimPrefix(first.GetName(), "operations/"), Etag: w.etag(strings.TrimPrefix(first.GetName(), "operations/")), ToForced: true,
			Confirmations: check.Confirmations{Isolation: true}, Initiator: &dcctlv1.Initiator{User: "admin"},
		})
		require.NoError(t, err)

		synctest.Wait()

		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, w.op("dc_b").GetState())
		assert.Equal(t, []check.Confirmations{{}, {Isolation: true}}, seen)
	})
}

// A resume that confirms the isolation sets the mode FORCED only while the generation
// is still to be written; one written already keeps the mode it was written in.
func TestResumeToForcedKeepsWrittenMode(t *testing.T) {
	tests := []struct {
		name string
		// written marks the generation step succeeded before the interruption.
		written bool
		want    dcctlv1.Operation_Mode
	}{
		{name: "generation_written", written: true, want: dcctlv1.Operation_QUORUM},
		{name: "generation_not_written", want: dcctlv1.Operation_FORCED},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)

				var runs atomic.Int32

				promote := func(context.Context, *operation.Exec) error {
					if runs.Add(1) == 1 {
						return operation.Interrupt(errors.New("dc_a is not read"))
					}

					return nil
				}

				steps := func() []operation.Step {
					gen := operation.Step{Type: dcctlv1.Operation_Step_GENERATION, Run: func(context.Context, *operation.Exec) error { return nil }}
					if !tt.written {
						gen.Run = promote
					}

					return []operation.Step{gen, {Type: dcctlv1.Operation_Step_PATRONI_PROMOTE, Run: promote}}
				}

				w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
					return steps(), nil
				})

				e := w.engine(self)
				stop := start(t, e)

				defer stop()

				synctest.Wait()

				first, err := e.Start(t.Context(), switchPlan(steps()...))
				require.NoError(t, err)

				synctest.Wait()
				require.Equal(t, dcctlv1.Operation_INTERRUPTED, w.op("dc_b").GetState())

				w.preflight.mu.Lock()
				w.preflight.verdict = check.Verdict{Outcome: check.Allowed, Confirmed: check.Confirmations{Isolation: true}}
				w.preflight.mu.Unlock()

				_, err = e.Resume(t.Context(), operation.ResumeRequest{
					Operation: strings.TrimPrefix(first.GetName(), "operations/"), Etag: w.etag(strings.TrimPrefix(first.GetName(), "operations/")), ToForced: true,
					Confirmations: check.Confirmations{Isolation: true}, Initiator: &dcctlv1.Initiator{User: "admin"},
				})
				require.NoError(t, err)

				synctest.Wait()

				op := w.op("dc_b")
				assert.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState())
				assert.Equal(t, tt.want, op.GetMode())
			})
		})
	}
}

// A resumed step that had run before, at the point of no return, is refused by its
// recheck: its effect may have happened, so the operation is interrupted, not rolled
// back and failed.
func TestResumedRecheckRefusalInterruptsPastPointOfNoReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)

		op := interruptedOp("op1", 4)
		op.Steps[1].State, op.Steps[2].State = succeeded, failed

		for _, dc := range []string{"dc_a", "dc_b"} {
			w.consuls[dc].setOp(t, op)
		}

		var tr trace

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			steps := switchSteps(&tr, map[string]bool{})
			steps[2].Recheck = func(context.Context) ([]check.Check, error) {
				return []check.Check{{ID: "patroni.divergence", Result: check.Fail, Effect: check.Confirm, Confirmation: check.ConfirmMaxDiscardBytes}}, nil
			}

			return steps, nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		_, err := e.Resume(t.Context(), operation.ResumeRequest{Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"}})
		require.NoError(t, err)

		synctest.Wait()

		got := w.op("dc_b")
		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, got.GetState())
		assert.Equal(t, failed, got.GetSteps()[2].GetState())
		assert.Empty(t, tr.all(), "nothing runs and nothing is rolled back")
		assert.True(t, w.lockFree())
	})
}

// requireEtagMismatch checks that err refuses an action on an operation that
// changed since it was read, and returns the operation as it is now.
func requireEtagMismatch(t *testing.T, err error) *dcctlv1.Operation {
	t.Helper()

	var mismatch *operation.EtagMismatchError
	require.ErrorAs(t, err, &mismatch)
	assert.Equal(t, codes.Aborted, statusOf(err).Code())
	assert.Equal(t, "ETAG_MISMATCH", reasonOf(err))

	return mismatch.Current
}

func TestResumeRefusesChangedOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.setOp(interruptedOp("op1", 3))

		var tr trace

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			return switchSteps(&tr, map[string]bool{}), nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		read := w.etag("op1")

		changed := interruptedOp("op1", 4)
		changed.Steps[1].Detail = "demote timed out"
		w.setOp(changed)

		_, err := e.Resume(t.Context(), operation.ResumeRequest{Operation: "op1", Etag: read, Initiator: &dcctlv1.Initiator{User: "admin"}})
		current := requireEtagMismatch(t, err)
		assert.Equal(t, int64(4), current.GetRevision())
		assert.Equal(t, w.etag("op1"), current.GetEtag())

		synctest.Wait()

		assert.Empty(t, tr.all())
		assert.Equal(t, int64(4), w.op("dc_a").GetRevision())
		assert.NotContains(t, w.journal.events(dcctlv1.JournalEntry_OPERATION), "resume")
		assert.True(t, w.lockFree())
	})
}

// A resume that arrives again after the operation was resumed and interrupted
// once more does not resume it a second time, also not with the confirmation
// it carries.
func TestResumeLateRepeatRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.setOp(interruptedOp("op1", 3))

		var (
			tr      trace
			resumes atomic.Int32
		)

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			steps := switchSteps(&tr, map[string]bool{})

			// The first resume leaves the outcome of the demotion unknown.
			if resumes.Add(1) == 1 {
				steps[1].Run = func(context.Context, *operation.Exec) error {
					tr.add("run demote")

					return operation.ErrOutcomeUnknown
				}
			}

			return steps, nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		first := operation.ResumeRequest{
			Operation: "op1", Etag: w.etag("op1"), ToForced: true,
			Confirmations: check.Confirmations{Isolation: true}, Initiator: &dcctlv1.Initiator{User: "admin"},
		}

		_, err := e.Resume(t.Context(), first)
		require.NoError(t, err)

		synctest.Wait()

		op := w.op("dc_a")
		require.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())

		ran := len(tr.all())

		_, err = e.Resume(t.Context(), first)
		current := requireEtagMismatch(t, err)
		assert.Equal(t, op.GetRevision(), current.GetRevision())
		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, current.GetState())

		synctest.Wait()

		assert.Len(t, tr.all(), ran, "no step runs again")
		assert.Equal(t, op.GetRevision(), w.op("dc_a").GetRevision())
		assert.True(t, w.lockFree())

		_, err = e.Resume(t.Context(), operation.ResumeRequest{
			Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"},
		})
		require.NoError(t, err, "a resume of the operation as it is now")

		synctest.Wait()

		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, w.op("dc_a").GetState())
	})
}

func TestAbandonRefusesChangedOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.setOp(interruptedOp("op1", 4))

		// Only the arbiter took generation 6: an abandon would revert it.
		uncommitted := kv.State{Generation: 6, ActiveDatacenter: "dc_b", OpID: "op1"}
		w.voters[2] = newVoter(t, coord.ArbiterName, coord.KindArbiter, uncommitted)

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		read := w.etag("op1")

		changed := interruptedOp("op1", 5)
		changed.Steps[1].Detail = "demote timed out"
		w.setOp(changed)

		_, err := e.Abandon(t.Context(), operation.AbandonRequest{Operation: "op1", Etag: read, Initiator: &dcctlv1.Initiator{User: "admin"}})
		current := requireEtagMismatch(t, err)
		assert.Equal(t, int64(5), current.GetRevision())

		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, w.op("dc_a").GetState())
		assert.Equal(t, uncommitted.Generation, w.voters[2].state(t).Generation, "nothing is reverted")
		assert.Empty(t, w.journal.events(dcctlv1.JournalEntry_OPERATION))
		assert.True(t, w.lockFree())
	})
}

// A repeat of an abandon that succeeded is refused for the etag, not by the
// preflight, which finds the operation finished.
func TestAbandonRepeatRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.setOp(interruptedOp("op1", 4))
		w.readCopies()

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		abandon := operation.AbandonRequest{Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"}}

		abandoned, err := e.Abandon(t.Context(), abandon)
		require.NoError(t, err)
		assert.Equal(t, w.etag("op1"), operation.Etag(abandoned), "the operation as written has the etag of its copies")

		_, err = e.Abandon(t.Context(), abandon)
		current := requireEtagMismatch(t, err)
		assert.Equal(t, dcctlv1.Operation_ABANDONED, current.GetState())

		_, err = e.Resume(t.Context(), operation.ResumeRequest{
			Operation: "op1", Etag: abandon.Etag, Initiator: &dcctlv1.Initiator{User: "admin"},
		})
		requireEtagMismatch(t, err)

		assert.Equal(t, []string{"abandon"}, w.journal.events(dcctlv1.JournalEntry_OPERATION))
		assert.Equal(t, abandoned.GetRevision(), w.op("dc_a").GetRevision())
		assert.True(t, w.lockFree())
	})
}

// A repeat of a resume after the operation succeeded is refused for the etag,
// not by the preflight, which finds the operation finished.
func TestResumeRepeatAfterSuccessRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.setOp(interruptedOp("op1", 3))
		w.readCopies()

		var tr trace

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			return switchSteps(&tr, map[string]bool{}), nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		resume := operation.ResumeRequest{Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"}}

		_, err := e.Resume(t.Context(), resume)
		require.NoError(t, err)

		synctest.Wait()

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, w.op("dc_a").GetState())

		ran := len(tr.all())

		_, err = e.Resume(t.Context(), resume)
		current := requireEtagMismatch(t, err)
		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, current.GetState())

		synctest.Wait()

		assert.Len(t, tr.all(), ran, "no step runs again")
		assert.True(t, w.lockFree())
	})
}

// The KV of the leader's datacenter missed the last changes: the resume acts
// on the copy with the higher revision, the one every reader picks, so the
// etag a client read from any of them is the one the engine checks.
func TestResumeChecksTheCopyEveryReaderPicks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)

		behind := interruptedOp("op1", 6)
		behind.UpdateTime = timestamppb.New(behind.GetUpdateTime().AsTime().Add(time.Hour))
		w.consuls["dc_a"].setOp(t, behind)

		ahead := interruptedOp("op1", 8)
		w.consuls["dc_b"].setOp(t, ahead)

		var tr trace

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			return switchSteps(&tr, map[string]bool{}), nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		require.Equal(t, operation.Etag(ahead), w.etag("op1"))

		_, err := e.Resume(t.Context(), operation.ResumeRequest{
			Operation: "op1", Etag: operation.Etag(behind), Initiator: &dcctlv1.Initiator{User: "admin"},
		})
		current := requireEtagMismatch(t, err)
		assert.Equal(t, int64(8), current.GetRevision())

		first, err := e.Resume(t.Context(), operation.ResumeRequest{
			Operation: "op1", Etag: operation.Etag(ahead), Initiator: &dcctlv1.Initiator{User: "admin"},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(9), first.GetRevision())
	})
}

// revisionJump is how far a resume or an abandon past an unread copy of dcctl/op moves
// the revision.
const revisionJump int64 = 1 << 32

// unreadOp makes the copy of dcctl/op in c unreadable, its Consul serving the lock
// still.
func unreadOp(c *fakeConsul) {
	c.set(func(f *fakeConsul) {
		f.onGet = func(key string) error {
			if key == kv.OpKey {
				return unreachable()
			}

			return nil
		}
	})
}

// requireConfirmationRequired asserts that err refuses the action for the unread
// copies of dcctl/op.
func requireConfirmationRequired(t *testing.T, err error) {
	t.Helper()

	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, statusOf(err).Code(), err.Error())
	assert.Equal(t, "CONFIRMATION_REQUIRED", reasonOf(err))
	assert.Contains(t, err.Error(), "unread_operation_copies")
}

// The resume and its interruption reached only dc_a, which stopped answering, while
// dc_b holds the change before them. A late repeat of the resume carries the etag of
// that change and matches dc_b; without the unread copy confirmed, it is refused under
// the lock and nothing runs. Confirmed, the resume goes on the copy of dc_b, and the
// changes only dc_a holds are lost to it; its revision jumps over theirs.
func TestResumeLateRepeatWithUnreadCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.consuls["dc_a"].setOp(t, interruptedOp("op1", 9))
		w.consuls["dc_b"].setOp(t, interruptedOp("op1", 7))
		w.readCopies()

		var tr trace

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			return switchSteps(&tr, map[string]bool{}), nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		unreadOp(w.consuls["dc_a"])

		late := operation.ResumeRequest{
			Operation: "op1", Etag: operation.Etag(interruptedOp("op1", 7)), ToForced: true,
			Confirmations: check.Confirmations{Isolation: true}, Initiator: &dcctlv1.Initiator{User: "admin"},
		}

		_, err := e.Resume(t.Context(), late)
		requireConfirmationRequired(t, err)

		synctest.Wait()

		assert.Empty(t, tr.all())
		assert.Equal(t, int64(7), w.op("dc_b").GetRevision())
		assert.NotContains(t, w.journal.events(dcctlv1.JournalEntry_OPERATION), "resume")
		assert.True(t, w.lockFree())

		for _, unread := range [][]string{{"dc_b"}, {"dc_a", "dc_b"}} {
			late.Confirmations.UnreadCopies = unread
			_, err = e.Resume(t.Context(), late)
			requireConfirmationRequired(t, err)
		}

		late.Confirmations.UnreadCopies = []string{"dc_a"}

		first, err := e.Resume(t.Context(), late)
		require.NoError(t, err)
		assert.Equal(t, revisionJump+8, first.GetRevision(), "the revision jumps over the unread copy")
		assert.Nil(t, first.GetConfirmation().GetUnreadOperationCopies(), "the unread copies are not stored with the operation")

		synctest.Wait()

		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, w.op("dc_b").GetState())

		resumed := w.journal.event("resume")
		require.Len(t, resumed, 1)
		assert.Equal(t, []any{"dc_a"}, resumed[0].GetParams().AsMap()["unread_operation_copies"])
	})
}

// The confirmation is decided again on the copies the engine reads under the lock: one
// that matched the copies the preflight read is refused when another copy is unread
// there.
func TestResumeUnreadCopiesDecidedUnderLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.setOp(interruptedOp("op1", 3))
		w.readCopies()

		var tr trace

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			return switchSteps(&tr, map[string]bool{}), nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		etag := w.etag("op1")

		// The preflight reads first: dc_a misses it, dc_b misses the read under the lock.
		failRead(w.consuls["dc_a"], 1)
		failRead(w.consuls["dc_b"], 2)

		_, err := e.Resume(t.Context(), operation.ResumeRequest{
			Operation: "op1", Etag: etag, Initiator: &dcctlv1.Initiator{User: "admin"},
			Confirmations: check.Confirmations{UnreadCopies: []string{"dc_a"}},
		})
		requireConfirmationRequired(t, err)

		synctest.Wait()

		assert.Empty(t, tr.all())
		assert.Equal(t, int64(3), w.op("dc_a").GetRevision())
		assert.True(t, w.lockFree())
	})
}

// An abandon is refused while a copy of dcctl/op is not read, and goes on the copies
// that were read once that copy is confirmed; the journal records it.
func TestAbandonWithUnreadCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.consuls["dc_a"].setOp(t, interruptedOp("op1", 9))
		w.consuls["dc_b"].setOp(t, interruptedOp("op1", 7))
		w.readCopies()

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		unreadOp(w.consuls["dc_a"])

		abandon := operation.AbandonRequest{
			Operation: "op1", Etag: operation.Etag(interruptedOp("op1", 7)), Initiator: &dcctlv1.Initiator{User: "admin"},
		}

		_, err := e.Abandon(t.Context(), abandon)
		requireConfirmationRequired(t, err)

		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, w.op("dc_b").GetState())
		assert.Empty(t, w.journal.events(dcctlv1.JournalEntry_OPERATION))
		assert.True(t, w.lockFree())

		abandon.Confirmations.UnreadCopies = []string{"dc_a"}

		abandoned, err := e.Abandon(t.Context(), abandon)
		require.NoError(t, err)
		assert.Equal(t, revisionJump+8, abandoned.GetRevision())
		assert.Equal(t, dcctlv1.Operation_ABANDONED, w.op("dc_b").GetState())

		entries := w.journal.event("abandon")
		require.Len(t, entries, 1)
		assert.Equal(t, []any{"dc_a"}, entries[0].GetParams().AsMap()["unread_operation_copies"])
	})
}

// finishedOp is [interruptedOp] in the final state st.
func finishedOp(id string, revision int64, st dcctlv1.Operation_State) *dcctlv1.Operation {
	op := interruptedOp(id, revision)
	op.State = st

	return op
}

// After a confirmed resume past the unread copy of dc_a, which holds a higher revision,
// the run is interrupted. When dc_a answers again, every reader picks the record of the
// run, an etag of the old copy no longer matches, and the next save overwrites it.
func TestResumePastUnreadCopyWinsWhenItAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		old := interruptedOp("op1", 20)
		w.consuls["dc_a"].setOp(t, old)
		w.consuls["dc_b"].setOp(t, interruptedOp("op1", 7))
		w.readCopies()

		var (
			tr      trace
			resumes atomic.Int32
		)

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			steps := switchSteps(&tr, map[string]bool{})

			if resumes.Add(1) == 1 {
				steps[1].Run = func(context.Context, *operation.Exec) error {
					tr.add("run demote")

					return operation.ErrOutcomeUnknown
				}
			}

			return steps, nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		unreadOp(w.consuls["dc_a"])

		_, err := e.Resume(t.Context(), operation.ResumeRequest{
			Operation: "op1", Etag: operation.Etag(interruptedOp("op1", 7)), Initiator: &dcctlv1.Initiator{User: "admin"},
			Confirmations: check.Confirmations{UnreadCopies: []string{"dc_a"}},
		})
		require.NoError(t, err)

		synctest.Wait()

		run := w.op("dc_b")
		require.Equal(t, dcctlv1.Operation_INTERRUPTED, run.GetState())
		require.Greater(t, run.GetRevision(), old.GetRevision())

		w.consuls["dc_a"].set(func(f *fakeConsul) { f.onGet = nil })

		assert.Equal(t, run.GetRevision(), w.current("op1").GetRevision(), "every reader picks the record of the run")

		_, err = e.Resume(t.Context(), operation.ResumeRequest{
			Operation: "op1", Etag: operation.Etag(old), Initiator: &dcctlv1.Initiator{User: "admin"},
		})
		requireEtagMismatch(t, err)

		_, err = e.Resume(t.Context(), operation.ResumeRequest{
			Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"},
		})
		require.NoError(t, err)

		synctest.Wait()

		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, w.op("dc_a").GetState(), "the old copy is overwritten")
		assert.Equal(t, w.op("dc_b").GetRevision(), w.op("dc_a").GetRevision())
	})
}

// The unread copy of dc_a holds the operation finished. A resume past it stops once
// dc_a answers, as a finished operation never changes: no later step runs, and every
// reader picks the finished copy.
func TestResumePastUnreadCopyStopsOnFinishedCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.consuls["dc_a"].setOp(t, finishedOp("op1", 12, dcctlv1.Operation_SUCCEEDED))
		w.consuls["dc_b"].setOp(t, interruptedOp("op1", 7))
		w.readCopies()
		// From the start: otherwise the engine aligns dc_b to the finished copy.
		unreadOp(w.consuls["dc_a"])

		var tr trace

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			steps := switchSteps(&tr, map[string]bool{})
			run := steps[1].Run
			steps[1].Run = func(ctx context.Context, x *operation.Exec) error {
				w.consuls["dc_a"].set(func(f *fakeConsul) { f.onGet = nil })

				return run(ctx, x)
			}

			return steps, nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		_, err := e.Resume(t.Context(), operation.ResumeRequest{
			Operation: "op1", Etag: operation.Etag(interruptedOp("op1", 7)), Initiator: &dcctlv1.Initiator{User: "admin"},
			Confirmations: check.Confirmations{UnreadCopies: []string{"dc_a"}},
		})
		require.NoError(t, err)

		synctest.Wait()

		assert.Equal(t, []string{"run demote"}, tr.all(), "the promotion does not run")
		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, w.current("op1").GetState())
		assert.Equal(t, int64(12), w.op("dc_a").GetRevision())
		assert.NotEqual(t, dcctlv1.Operation_RUNNING, w.op("dc_b").GetState())
		assert.True(t, w.lockFree())

		ends := w.journal.event("end")
		require.Len(t, ends, 1)
		assert.Equal(t, "stopped: the operation is SUCCEEDED in dc_a", ends[0].GetDetail())
		assert.Equal(t, dcctlv1.JournalEntry_WARNING, ends[0].GetResult())
		assert.Equal(t, "dc_a", ends[0].GetParams().AsMap()["kv"])
	})
}

// The unread copy of dc_a, which holds the operation finished, answers after the read
// under the lock and before the resume writes RUNNING: the resume fails as for an
// operation that is not interrupted, and no step runs.
func TestResumeFailsOnFinishedCopyAtFirstSave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.consuls["dc_a"].setOp(t, finishedOp("op1", 12, dcctlv1.Operation_SUCCEEDED))
		w.consuls["dc_b"].setOp(t, interruptedOp("op1", 7))
		w.readCopies()
		unreadOp(w.consuls["dc_a"])

		var tr trace

		// The steps are rebuilt after the read under the lock, before the first save.
		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			w.consuls["dc_a"].set(func(f *fakeConsul) { f.onGet = nil })

			return switchSteps(&tr, map[string]bool{}), nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		_, err := e.Resume(t.Context(), operation.ResumeRequest{
			Operation: "op1", Etag: operation.Etag(interruptedOp("op1", 7)), Initiator: &dcctlv1.Initiator{User: "admin"},
			Confirmations: check.Confirmations{UnreadCopies: []string{"dc_a"}},
		})

		var notInterrupted *operation.NotInterruptedError
		require.ErrorAs(t, err, &notInterrupted)
		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, notInterrupted.State)
		assert.Equal(t, "OPERATION_NOT_INTERRUPTED", reasonOf(err))

		synctest.Wait()

		assert.Empty(t, tr.all())
		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, w.current("op1").GetState())
		assert.NotEqual(t, dcctlv1.Operation_RUNNING, w.op("dc_b").GetState())
		assert.True(t, w.lockFree())
	})
}

// The unread copy of dc_a holds the operation finished at a higher revision. A
// confirmed abandon is the last action under the lock and wins over it once dc_a
// answers.
func TestAbandonPastUnreadFinishedCopyWins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.consuls["dc_a"].setOp(t, finishedOp("op1", 12, dcctlv1.Operation_SUCCEEDED))
		w.consuls["dc_b"].setOp(t, interruptedOp("op1", 7))
		w.readCopies()
		// From the start: otherwise the engine aligns dc_b to the finished copy.
		unreadOp(w.consuls["dc_a"])

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		_, err := e.Abandon(t.Context(), operation.AbandonRequest{
			Operation: "op1", Etag: operation.Etag(interruptedOp("op1", 7)), Initiator: &dcctlv1.Initiator{User: "admin"},
			Confirmations: check.Confirmations{UnreadCopies: []string{"dc_a"}},
		})
		require.NoError(t, err)

		w.consuls["dc_a"].set(func(f *fakeConsul) { f.onGet = nil })

		got := w.current("op1")
		assert.Equal(t, dcctlv1.Operation_ABANDONED, got.GetState())
		assert.Equal(t, revisionJump+8, got.GetRevision())
	})
}

// failRead makes the read number n of dcctl/op in c fail, counted from now.
func failRead(c *fakeConsul, n int32) {
	var reads atomic.Int32

	c.set(func(f *fakeConsul) {
		f.onGet = func(key string) error {
			if key == kv.OpKey && reads.Add(1) == n {
				return unreachable()
			}

			return nil
		}
	})
}

// As for a resume: the preflight read misses dc_a, the read under the lock misses dc_b,
// and the abandon confirmed for dc_a is refused there.
func TestAbandonUnreadCopiesDecidedUnderLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.setOp(interruptedOp("op1", 3))
		w.readCopies()

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		etag := w.etag("op1")

		failRead(w.consuls["dc_a"], 1)
		failRead(w.consuls["dc_b"], 2)

		_, err := e.Abandon(t.Context(), operation.AbandonRequest{
			Operation: "op1", Etag: etag, Initiator: &dcctlv1.Initiator{User: "admin"},
			Confirmations: check.Confirmations{UnreadCopies: []string{"dc_a"}},
		})
		requireConfirmationRequired(t, err)

		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, w.op("dc_a").GetState())
		assert.Empty(t, w.journal.events(dcctlv1.JournalEntry_OPERATION))
		assert.True(t, w.lockFree())
	})
}

// The preflight missed dc_a and its confirmation was given, but the read under the lock
// reads every copy: the resume needs none, its revision does not jump, and the journal
// names no unread copy.
func TestResumeEveryCopyReadUnderLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.setOp(interruptedOp("op1", 3))
		w.readCopies()
		w.preflight.verdict = check.Verdict{Outcome: check.Allowed, Confirmed: check.Confirmations{UnreadCopies: []string{"dc_a"}}}

		var tr trace

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			return switchSteps(&tr, map[string]bool{}), nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		etag := w.etag("op1")

		failRead(w.consuls["dc_a"], 1)

		first, err := e.Resume(t.Context(), operation.ResumeRequest{
			Operation: "op1", Etag: etag, Initiator: &dcctlv1.Initiator{User: "admin"},
			Confirmations: check.Confirmations{UnreadCopies: []string{"dc_a"}},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(4), first.GetRevision())

		synctest.Wait()

		resumed := w.journal.event("resume")
		require.Len(t, resumed, 1)
		assert.NotContains(t, resumed[0].GetParams().AsMap(), "unread_operation_copies")
	})
}

// A copy that cannot be decoded may hold another operation: the resume is refused with
// OPERATION_RUNNING, with or without that copy confirmed as not read.
func TestResumeRefusedWithInvalidCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.consuls["dc_b"].setOp(t, interruptedOp("op1", 3))
		w.consuls["dc_a"].set(func(f *fakeConsul) { f.put(kv.OpKey, []byte("{"), "") })

		var tr trace

		w.resumers[dcctlv1.Operation_SWITCH] = resumerFunc(func(context.Context, *dcctlv1.Operation) ([]operation.Step, error) {
			return switchSteps(&tr, map[string]bool{}), nil
		})

		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		for _, unread := range [][]string{nil, {"dc_a"}} {
			_, err := e.Resume(t.Context(), operation.ResumeRequest{
				Operation: "op1", Etag: w.etag("op1"), Initiator: &dcctlv1.Initiator{User: "admin"},
				Confirmations: check.Confirmations{UnreadCopies: unread},
			})

			var running *coord.OperationRunningError
			require.ErrorAs(t, err, &running)
			assert.Equal(t, "dc_a", running.Name)
			assert.Equal(t, "OPERATION_RUNNING", reasonOf(err))
		}

		synctest.Wait()

		assert.Empty(t, tr.all())
		assert.True(t, w.lockFree())
	})
}
