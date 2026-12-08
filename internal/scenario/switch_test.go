package scenario_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/apps"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/operation"
	"github.com/webitel/webitel-dcctl/internal/pgctl"
	"github.com/webitel/webitel-dcctl/internal/preflight"
	"github.com/webitel/webitel-dcctl/internal/scenario"
	"github.com/webitel/webitel-dcctl/internal/source/patroni"
	"github.com/webitel/webitel-dcctl/internal/status"
)

const (
	succeeded = dcctlv1.Operation_Step_SUCCEEDED
	failed    = dcctlv1.Operation_Step_FAILED
	pending   = dcctlv1.Operation_Step_PENDING
)

// forward are the calls of a switch from dc_a to dc_b that succeeds.
var forward = []string{
	"stop dc_a from 3", "stop dc_a from 2", "stop dc_a from 0",
	"demote dc_a", "catchup dc_b", noPrimary, "no_primary dc_a", "promote dc_b",
	"start dc_b to 1", "start dc_b to 2", "start dc_b to all",
	"repoint dc_c", "follow dc_a",
}

// restoreA are the calls of the rollback once dc_a was demoted.
var restoreA = []string{"no_primary dc_b,dc_c", "promote dc_a", "start dc_a to 1", "start dc_a to 2", "start dc_a to all"}

// noPrimary is the call of the step that checks that no cluster is primary.
const noPrimary = "no_primary dc_a,dc_b"

// upTo returns forward up to and including call.
func upTo(t *testing.T, call string) []string {
	t.Helper()

	i := slices.Index(forward, call)
	require.GreaterOrEqual(t, i, 0, call)

	return slices.Clone(forward[:i+1])
}

// run runs the switch to dc_b on a running engine and returns it as it ended.
func (w *world) run() *dcctlv1.Operation {
	w.t.Helper()

	e := w.engine()
	stop := start(w.t, e)

	defer stop()

	synctest.Wait()

	first, err := e.Start(w.t.Context(), w.plan())
	require.NoError(w.t, err)
	assert.Equal(w.t, dcctlv1.Operation_RUNNING, first.GetState())

	synctest.Wait()

	return w.op()
}

func (w *world) setVoters(s kv.State) {
	for _, v := range w.voters {
		v.setState(w.t, s)
	}
}

func (w *world) voterStates() []kv.State {
	out := make([]kv.State, 0, len(w.voters))
	for _, v := range w.voters {
		out = append(out, v.state(w.t))
	}

	return out
}

// assertActive checks that every voter names dc active at generation.
func (w *world) assertActive(generation int64, dc string) {
	w.t.Helper()

	for _, s := range w.voterStates() {
		assert.Equal(w.t, generation, s.Generation)
		assert.Equal(w.t, dc, s.ActiveDatacenter)
	}
}

func TestSwitch_succeeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)

		op := w.run()

		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())

		for _, st := range op.GetSteps() {
			assert.Equal(t, succeeded, st.GetState(), "%s: %s", st.GetType(), st.GetDetail())
			assert.Empty(t, st.GetWarnings(), st.GetType())
		}

		assert.Equal(t, forward, w.infra.allCalls())

		a, b, c := w.infra.dc(dcA), w.infra.dc(dcB), w.infra.dc(dcC)
		assert.True(t, noneRunning(a))
		assert.True(t, allRunning(b))
		assert.Equal(t, patroni.RolePrimary, b.role)
		assert.Equal(t, int64(6), b.timeline)
		assert.Equal(t, patroni.RoleStandbyLeader, a.role)
		assert.Equal(t, dcB, a.upstream)
		assert.Equal(t, dcB, c.upstream)
		assert.Equal(t, int64(6), c.timeline)

		id := operationID(op)
		for _, s := range w.voterStates() {
			assert.Equal(t, kv.State{Generation: 6, Revision: 1, ActiveDatacenter: dcB, OpID: id, PatroniTimeline: 6},
				withoutTime(s))
		}

		for _, v := range w.voters[:2] {
			l := v.lease(t)
			require.NotNil(t, l, v.name)
			assert.Equal(t, dcB, l.Holder)
			assert.Equal(t, int64(6), l.Generation)
			assert.True(t, l.Fencing, "fencing of the lease")
		}

		assert.Equal(t, 1, w.verifier.calls)
		assert.True(t, w.lockFree())
	})
}

func TestSwitch_failureBeforePointOfNoReturnRollsBack(t *testing.T) {
	stops := []string{"stop dc_a from 3", "stop dc_a from 2", "stop dc_a from 0"}

	tests := []struct {
		name  string
		setup func(w *world)
		step  dcctlv1.Operation_Step_Type
		stage int32
		calls []string
	}{
		{
			name:  "stop_first_stage",
			setup: func(w *world) { w.infra.fail("stop dc_a from 3", apps.ErrTimeout) },
			step:  dcctlv1.Operation_Step_APPS_STOP, stage: 3,
			calls: []string{"stop dc_a from 3", "start dc_a to all"},
		},
		{
			name:  "stop_second_stage",
			setup: func(w *world) { w.infra.fail("stop dc_a from 2", apps.ErrTimeout) },
			step:  dcctlv1.Operation_Step_APPS_STOP, stage: 2,
			calls: []string{"stop dc_a from 3", "stop dc_a from 2", "start dc_a to 2", "start dc_a to all"},
		},
		{
			name:  "stop_last_stage",
			setup: func(w *world) { w.infra.fail("stop dc_a from 0", apps.ErrTimeout) },
			step:  dcctlv1.Operation_Step_APPS_STOP, stage: 1,
			calls: slices.Concat(stops, []string{"start dc_a to 1", "start dc_a to 2", "start dc_a to all"}),
		},
		{
			name:  "demote_still_primary",
			setup: func(w *world) { w.infra.fail("demote dc_a", pgctl.ErrTimeout) },
			step:  dcctlv1.Operation_Step_PATRONI_DEMOTE,
			calls: slices.Concat(stops, []string{"demote dc_a"}, restoreA),
		},
		{
			name: "demote_still_primary_outcome_unknown",
			setup: func(w *world) {
				w.infra.fail("demote dc_a", fmt.Errorf("%w: %w", pgctl.ErrOutcomeUnknown, pgctl.ErrTimeout))
			},
			step:  dcctlv1.Operation_Step_PATRONI_DEMOTE,
			calls: slices.Concat(stops, []string{"demote dc_a"}, restoreA),
		},
		{
			name:  "catchup",
			setup: func(w *world) { w.infra.fail("catchup dc_b", pgctl.ErrTimeout) },
			step:  dcctlv1.Operation_Step_PATRONI_CATCHUP,
			calls: slices.Concat(upTo(t, "catchup dc_b"), restoreA),
		},
		{
			name:  "no_primary_not_read",
			setup: func(w *world) { w.infra.fail(noPrimary, fmt.Errorf("dc_b not read: %w", pgctl.ErrTimeout)) },
			step:  dcctlv1.Operation_Step_PATRONI_NO_PRIMARY,
			calls: slices.Concat(upTo(t, noPrimary), restoreA),
		},
		{
			// dc_a came back as primary: nothing else is, so it stays primary.
			name: "no_primary_finds_a",
			setup: func(w *world) {
				w.infra.hook(noPrimary, func(context.Context) error {
					w.infra.do(func(dcs map[string]*dcState) { dcs[dcA].role = patroni.RolePrimary })

					return nil
				})
			},
			step:  dcctlv1.Operation_Step_PATRONI_NO_PRIMARY,
			calls: slices.Concat(upTo(t, noPrimary), restoreA),
		},
		{
			// Two payloads of revision 1 without a majority: the base is unsettled and
			// nothing is written.
			name: "generation_base_unsettled",
			setup: func(w *world) {
				w.infra.hook(noPrimary, func(context.Context) error {
					w.voters[0].setState(w.t, kv.State{Generation: 5, Revision: 1, ActiveDatacenter: dcA, OpID: "old", PatroniTimeline: 7})
					w.voters[2].setState(w.t, kv.State{Generation: 5, Revision: 1, ActiveDatacenter: dcA, OpID: "old", PatroniTimeline: 8})

					return nil
				})
			},
			step:  dcctlv1.Operation_Step_GENERATION,
			calls: slices.Concat(upTo(t, noPrimary), restoreA),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				tt.setup(w)

				op := w.run()

				assert.Equal(t, dcctlv1.Operation_FAILED, op.GetState())
				assert.Equal(t, tt.calls, w.infra.allCalls())
				assert.Equal(t, failed, stepOf(t, op, tt.step, tt.stage).GetState())
				assert.Equal(t, dcctlv1.Operation_Step_ROLLBACK_DONE, stepOf(t, op, dcctlv1.Operation_Step_APPS_STOP, 3).GetRollback(), "the apps of dc_a start again")

				a, b := w.infra.dc(dcA), w.infra.dc(dcB)
				assert.True(t, allRunning(a))
				assert.Equal(t, patroni.RolePrimary, a.role)
				assert.True(t, noneRunning(b))
				assert.Equal(t, dcA, b.upstream)
				w.assertActive(5, dcA)
				assert.True(t, w.lockFree())
			})
		})
	}
}

func TestSwitch_interrupts(t *testing.T) {
	foreign := kv.State{Generation: 6, ActiveDatacenter: dcC, OpID: "other"}

	tests := []struct {
		name  string
		setup func(w *world)
		step  dcctlv1.Operation_Step_Type
		stage int32
		calls []string
		// detail is in the error of the operation.
		detail string
		// generation and active are what the voters hold after.
		generation int64
		active     string
	}{
		{
			name: "promote_fails", detail: pgctl.ErrTimeout.Error(),
			setup:      func(w *world) { w.infra.fail("promote dc_b", pgctl.ErrTimeout) },
			step:       dcctlv1.Operation_Step_PATRONI_PROMOTE,
			calls:      upTo(t, "promote dc_b"),
			generation: 6, active: dcB,
		},
		{
			name: "apps_start_fails", detail: apps.ErrTimeout.Error(),
			setup: func(w *world) { w.infra.fail("start dc_b to 2", apps.ErrTimeout) },
			step:  dcctlv1.Operation_Step_APPS_START, stage: 2,
			calls:      upTo(t, "start dc_b to 2"),
			generation: 6, active: dcB,
		},
		{
			name: "demote_outcome_unknown", detail: "the operator decides",
			setup: func(w *world) {
				w.infra.hook("demote dc_a", func(context.Context) error {
					w.infra.do(func(dcs map[string]*dcState) { dcs[dcA].role = "" })

					return fmt.Errorf("%w: %w", pgctl.ErrOutcomeUnknown, pgctl.ErrTimeout)
				})
			},
			step:       dcctlv1.Operation_Step_PATRONI_DEMOTE,
			calls:      upTo(t, "demote dc_a"),
			generation: 5, active: dcA,
		},
		{
			name: "demote_leaves_leader_down", detail: `leader of dc_a is "uninitialized"`,
			setup: func(w *world) {
				w.infra.hook("demote dc_a", func(context.Context) error {
					w.infra.do(func(dcs map[string]*dcState) { dcs[dcA].role = patroni.RoleUninitialized })

					return pgctl.ErrTimeout
				})
			},
			step:       dcctlv1.Operation_Step_PATRONI_DEMOTE,
			calls:      upTo(t, "demote dc_a"),
			generation: 5, active: dcA,
		},
		{
			// The guard of the next stage sees another active datacenter.
			name: "generation_changed_under_stop", detail: "the step acts under generation 5 of dc_a",
			setup: func(w *world) {
				w.infra.hook("stop dc_a from 3", func(context.Context) error {
					w.setVoters(foreign)

					return nil
				})
			},
			step: dcctlv1.Operation_Step_APPS_STOP, stage: 2,
			calls:      []string{"stop dc_a from 3"},
			generation: 6, active: dcC,
		},
		{
			// dc_b took over by itself: promoting dc_a again would make two primaries.
			name: "catchup_finds_target_primary", detail: "leader dc_b1 of dc_b is primary",
			setup: func(w *world) {
				w.infra.hook("catchup dc_b", func(context.Context) error {
					w.infra.do(func(dcs map[string]*dcState) { dcs[dcB].role = patroni.RolePrimary })

					return nil
				})
			},
			step:       dcctlv1.Operation_Step_PATRONI_CATCHUP,
			calls:      upTo(t, "catchup dc_b"),
			generation: 5, active: dcA,
		},
		{
			name: "no_primary_finds_standby_primary", detail: "leader dc_c1 of dc_c is primary",
			setup: func(w *world) {
				w.infra.hook(noPrimary, func(context.Context) error {
					w.infra.do(func(dcs map[string]*dcState) { dcs[dcC].role = patroni.RolePrimary })

					return nil
				})
			},
			step:       dcctlv1.Operation_Step_PATRONI_NO_PRIMARY,
			calls:      upTo(t, noPrimary),
			generation: 5, active: dcA,
		},
		{
			name: "promote_finds_source_primary", detail: "leader dc_a1 of dc_a is primary",
			setup: func(w *world) {
				w.infra.hook("no_primary dc_a", func(context.Context) error {
					w.infra.do(func(dcs map[string]*dcState) { dcs[dcA].role = patroni.RolePrimary })

					return nil
				})
			},
			step:       dcctlv1.Operation_Step_PATRONI_PROMOTE,
			calls:      upTo(t, "no_primary dc_a"),
			generation: 6, active: dcB,
		},
		{
			// The guard of the promotion sees another active datacenter.
			name: "promote_guard_refuses", detail: "the step acts under generation 6 of dc_b",
			setup: func(w *world) {
				w.infra.hook("no_primary dc_a", func(context.Context) error {
					w.setVoters(foreign)

					return nil
				})
			},
			step:       dcctlv1.Operation_Step_PATRONI_PROMOTE,
			calls:      upTo(t, "no_primary dc_a"),
			generation: 6, active: dcC,
		},
		{
			// Another writer advanced the generation before this one: dc_a must not start.
			name: "generation_superseded", detail: "the voters hold generation 6 of dc_c",
			setup: func(w *world) {
				w.infra.hook(noPrimary, func(context.Context) error {
					w.setVoters(foreign)

					return nil
				})
			},
			step:       dcctlv1.Operation_Step_GENERATION,
			calls:      upTo(t, noPrimary),
			generation: 6, active: dcC,
		},
		{
			// Another writer gets to the KVs between the read and the CAS: the record of
			// this switch stays on the arbiter only.
			name: "generation_cas_race", detail: coord.ErrUncommitted.Error(),
			setup: func(w *world) {
				b, err := kv.EncodeState(foreign, nil)
				require.NoError(w.t, err)

				for _, v := range w.voters[:2] {
					v.set(func(v *fakeVoter) {
						v.beforeCAS = func(v *fakeVoter, value []byte) {
							var s kv.State
							if json.Unmarshal(value, &s) == nil && s.Generation == 6 && s.ActiveDatacenter == dcB {
								v.store(coord.KeyState, b)
								v.beforeCAS = nil
							}
						}
					})
				}
			},
			step:       dcctlv1.Operation_Step_GENERATION,
			calls:      upTo(t, noPrimary),
			generation: 6,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				tt.setup(w)

				op := w.run()

				assert.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
				assert.Contains(t, op.GetError().GetDetail(), tt.detail)
				assert.Equal(t, tt.calls, w.infra.allCalls(), "nothing is rolled back")
				assert.Equal(t, failed, stepOf(t, op, tt.step, tt.stage).GetState())
				assert.Equal(t, dcctlv1.Operation_Step_ROLLBACK_UNSPECIFIED, stepOf(t, op, tt.step, tt.stage).GetRollback())

				for _, s := range w.voterStates()[:2] {
					assert.Equal(t, tt.generation, s.Generation)

					if tt.active != "" {
						assert.Equal(t, tt.active, s.ActiveDatacenter)
					}
				}

				assert.True(t, w.lockFree())
			})
		})
	}
}

// The catchup fails and dc_c is primary meanwhile: the rollback does not promote dc_a.
func TestSwitch_rollbackDoesNotPromoteNextToPrimary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.infra.hook("catchup dc_b", func(context.Context) error {
			w.infra.do(func(dcs map[string]*dcState) { dcs[dcC].role = patroni.RolePrimary })

			return pgctl.ErrTimeout
		})

		op := w.run()

		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
		assert.Contains(t, op.GetError().GetDetail(), "leader dc_c1 of dc_c is primary")
		assert.Equal(t, slices.Concat(upTo(t, "catchup dc_b"), []string{"no_primary dc_b,dc_c"}), w.infra.allCalls())
		assert.Equal(t, patroni.RoleStandbyLeader, w.infra.dc(dcA).role)
		assert.True(t, noneRunning(w.infra.dc(dcA)))
		assert.True(t, w.lockFree())
	})
}

// dc_b is not read when the switch fails before the generation: the rollback promotes
// dc_a with a warning, as the switch did not promote dc_b.
func TestSwitch_rollbackWithTargetNotRead(t *testing.T) {
	tests := []struct {
		name  string
		setup func(w *world)
		step  dcctlv1.Operation_Step_Type
		call  string
	}{
		{
			name: "catchup_target_lost",
			setup: func(w *world) {
				w.infra.hook("catchup dc_b", func(context.Context) error {
					w.infra.do(func(dcs map[string]*dcState) { dcs[dcB].unread = true })

					return pgctl.ErrTimeout
				})
			},
			step: dcctlv1.Operation_Step_PATRONI_CATCHUP,
			call: "catchup dc_b",
		},
		{
			name: "no_primary_target_lost",
			setup: func(w *world) {
				w.infra.hook(noPrimary, func(context.Context) error {
					w.infra.do(func(dcs map[string]*dcState) { dcs[dcB].unread = true })

					return nil
				})
			},
			step: dcctlv1.Operation_Step_PATRONI_NO_PRIMARY,
			call: noPrimary,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				tt.setup(w)

				op := w.run()

				assert.Equal(t, dcctlv1.Operation_FAILED, op.GetState(), op.GetError().GetDetail())
				assert.Equal(t, slices.Concat(upTo(t, tt.call), restoreA), w.infra.allCalls())
				assert.Equal(t, failed, stepOf(t, op, tt.step, 0).GetState())
				assert.Contains(t, stepOf(t, op, dcctlv1.Operation_Step_PATRONI_DEMOTE, 0).GetWarnings(),
					"dc_b is not read, it is not known whether it is primary")

				a := w.infra.dc(dcA)
				assert.Equal(t, patroni.RolePrimary, a.role)
				assert.True(t, allRunning(a))
				w.assertActive(5, dcA)
				assert.True(t, w.lockFree())
			})
		})
	}
}

// A standby that is not read neither blocks the switch nor is taken as no primary.
func TestSwitch_unreadStandbyIsAWarning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.infra.do(func(dcs map[string]*dcState) { dcs[dcC].unread = true })

		op := w.run()

		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, forward, w.infra.allCalls())

		want := []string{"dc_c is not read, it is not known whether it is primary"}
		assert.Equal(t, want, stepOf(t, op, dcctlv1.Operation_Step_PATRONI_NO_PRIMARY, 0).GetWarnings())
		assert.Equal(t, want, stepOf(t, op, dcctlv1.Operation_Step_PATRONI_PROMOTE, 0).GetWarnings())
		w.assertActive(6, dcB)
	})
}

func TestSwitch_lockLostInterrupts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.infra.hook("catchup dc_b", func(ctx context.Context) error {
			<-ctx.Done()

			return context.Cause(ctx)
		})

		e := w.engine()
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		_, err := e.Start(t.Context(), w.plan())
		require.NoError(t, err)

		synctest.Wait()

		for _, c := range w.consuls {
			c.expireAll()
		}

		time.Sleep(10 * time.Second)
		synctest.Wait()

		op := w.op()
		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
		assert.Contains(t, op.GetError().GetDetail(), coord.ErrLockLost.Error())
		assert.Equal(t, upTo(t, "catchup dc_b"), w.infra.allCalls(), "nothing is rolled back")
		assert.Equal(t, failed, stepOf(t, op, dcctlv1.Operation_Step_PATRONI_CATCHUP, 0).GetState())
		w.assertActive(5, dcA)
	})
}

// crashAndResume runs the switch until the primitive of key, then crashes the instance
// there: the operation stays RUNNING in dcctl/op. After the restart the operation is
// interrupted and resumed.
func (w *world) crashAndResume(key string) *dcctlv1.Operation {
	w.t.Helper()

	crashed := w.crashAt(key)

	e := w.engine()
	stop := start(w.t, e)

	synctest.Wait()

	first, err := e.Start(w.t.Context(), w.plan())
	require.NoError(w.t, err)

	synctest.Wait()

	stop()

	saved := crashed()
	require.NotNil(w.t, saved, "the switch reached %s", key)
	w.setRawOps(saved)
	require.Equal(w.t, dcctlv1.Operation_RUNNING, w.op().GetState())

	e = w.engine()
	stop = start(w.t, e)

	defer stop()

	synctest.Wait()

	op := w.op()
	require.Equal(w.t, dcctlv1.Operation_INTERRUPTED, op.GetState())
	assert.Contains(w.t, op.GetError().GetDetail(), "restarted")

	_, err = e.Resume(w.t.Context(), operation.ResumeRequest{Operation: operationID(first), Etag: w.etag(operationID(first)), Initiator: initiator})
	require.NoError(w.t, err)

	synctest.Wait()

	return w.op()
}

func TestSwitch_crashBetweenDemoteAndPromoteResumes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)

		op := w.crashAndResume(noPrimary)

		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, slices.Concat(upTo(t, noPrimary), forward[slices.Index(forward, noPrimary):]), w.infra.allCalls(),
			"the resume runs again the step that was running and goes on")

		assert.Equal(t, patroni.RolePrimary, w.infra.dc(dcB).role)
		assert.True(t, allRunning(w.infra.dc(dcB)))
		w.assertActive(6, dcB)
		assert.True(t, w.lockFree())
	})
}

func TestSwitch_resumeAfterGenerationWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)

		op := w.crashAndResume("promote dc_b")

		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, slices.Concat(upTo(t, "promote dc_b"), forward[slices.Index(forward, "no_primary dc_a"):]), w.infra.allCalls())

		id := operationID(op)
		for _, s := range w.voterStates() {
			assert.Equal(t, kv.State{Generation: 6, Revision: 1, ActiveDatacenter: dcB, OpID: id, PatroniTimeline: 6},
				withoutTime(s), "the generation is written once and its timeline once")
		}
	})
}

// The record of the switch reaches one KV, another KV leaves the outcome unknown and the
// arbiter does not answer: the operation is interrupted, and the resume finishes the
// record the voters hold.
func TestSwitch_resumeFinishesUndeterminedGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.infra.hook(noPrimary, func(context.Context) error {
			w.voters[1].set(func(v *fakeVoter) { v.casErr = coord.ErrOutcomeUnknown })
			w.voters[2].set(func(v *fakeVoter) { v.getErr = unreachable() })

			return nil
		})

		e := w.engine()
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		first, err := e.Start(t.Context(), w.plan())
		require.NoError(t, err)

		synctest.Wait()

		op := w.op()
		require.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
		assert.Equal(t, failed, stepOf(t, op, dcctlv1.Operation_Step_GENERATION, 0).GetState())
		assert.Equal(t, pending, stepOf(t, op, dcctlv1.Operation_Step_PATRONI_PROMOTE, 0).GetState())
		assert.Equal(t, upTo(t, noPrimary), w.infra.allCalls())
		assert.Equal(t, dcB, w.voters[0].state(t).ActiveDatacenter)

		w.voters[1].set(func(v *fakeVoter) { v.casErr = nil })
		w.voters[2].set(func(v *fakeVoter) { v.getErr = nil })

		_, err = e.Resume(t.Context(), operation.ResumeRequest{Operation: operationID(first), Etag: w.etag(operationID(first)), Initiator: initiator})
		require.NoError(t, err)

		synctest.Wait()

		op = w.op()
		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, forward, w.infra.allCalls())
		w.assertActive(6, dcB)
	})
}

func TestSwitch_warnings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.infra.fail("repoint dc_c", pgctl.ErrTimeout)
		w.infra.hook("follow dc_a", func(context.Context) error { return pgctl.ErrTimeout })
		w.verifier.checks = []check.Check{
			{ID: check.VerifyJobs, Result: check.Fail, Datacenter: dcC, Detail: "1 managed jobs of dc_c are not stopped"},
			{ID: check.VerifyState, Result: check.Pass},
		}

		op := w.run()

		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState())
		assert.Equal(t, forward, w.infra.allCalls())

		repoint := stepOf(t, op, dcctlv1.Operation_Step_PATRONI_REPOINT, 0)
		assert.Equal(t, succeeded, repoint.GetState())
		require.Len(t, repoint.GetWarnings(), 1)
		assert.Contains(t, repoint.GetWarnings()[0], "dc_c is not repointed to dc_b")

		follow := stepOf(t, op, dcctlv1.Operation_Step_PATRONI_FOLLOW, 0)
		require.Len(t, follow.GetWarnings(), 1)
		assert.Contains(t, follow.GetWarnings()[0], "dc_a needs attention")

		verify := stepOf(t, op, dcctlv1.Operation_Step_VERIFY, 0)
		assert.Equal(t, []string{"verify.jobs: 1 managed jobs of dc_c are not stopped"}, verify.GetWarnings())
	})
}

func operationID(op *dcctlv1.Operation) string {
	return op.GetName()[len("operations/"):]
}

func withoutTime(s kv.State) kv.State {
	s.UpdatedAt = time.Time{}

	return s
}

// interruptAtGeneration runs the switch on e until its generation write is left
// undetermined: dc_a takes it, dc_b leaves the outcome unknown and, with lost, the
// arbiter does not answer. It returns the ID of the operation.
func (w *world) interruptAtGeneration(e *operation.Engine, lost bool) string {
	w.t.Helper()

	w.infra.hook(noPrimary, func(context.Context) error {
		w.voters[1].set(func(v *fakeVoter) { v.casErr = coord.ErrOutcomeUnknown })

		if lost {
			w.voters[2].set(func(v *fakeVoter) { v.getErr = unreachable() })
		}

		return nil
	})

	synctest.Wait()

	first, err := e.Start(w.t.Context(), w.plan())
	require.NoError(w.t, err)

	synctest.Wait()

	op := w.op()
	require.Equal(w.t, dcctlv1.Operation_INTERRUPTED, op.GetState(), op.GetError().GetDetail())
	require.Equal(w.t, failed, stepOf(w.t, op, dcctlv1.Operation_Step_GENERATION, 0).GetState())
	require.Equal(w.t, dcB, w.voters[0].state(w.t).ActiveDatacenter)

	return operationID(first)
}

func (w *world) resume(e *operation.Engine, id string, req operation.ResumeRequest) *dcctlv1.Operation {
	w.t.Helper()

	req.Operation, req.Etag, req.Initiator = id, w.etag(id), initiator

	_, err := e.Resume(w.t.Context(), req)
	require.NoError(w.t, err)

	synctest.Wait()

	return w.op()
}

// The resume runs while the arbiter is still lost: the KVs of dc_a and dc_b are a
// majority, the base record is undetermined on dc_b, and the record dc_a holds is
// finished from it.
func TestSwitch_resumeUndeterminedWithVoterStillLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		e := w.engine()
		stop := start(t, e)

		defer stop()

		id := w.interruptAtGeneration(e, true)

		w.voters[1].set(func(v *fakeVoter) { v.casErr = nil })

		op := w.resume(e, id, operation.ResumeRequest{})

		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, forward, w.infra.allCalls())

		for _, v := range w.voters[:2] {
			s := v.state(t)
			assert.Equal(t, int64(6), s.Generation, v.name)
			assert.Equal(t, dcB, s.ActiveDatacenter, v.name)
		}
	})
}

// The first resume finds the record of the switch on dc_a only and cannot write it on a
// majority: it is interrupted, never rolled back, so the second one, with every voter
// back, finishes the switch.
func TestSwitch_resumeUndeterminedTwice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		e := w.engine()
		stop := start(t, e)

		defer stop()

		id := w.interruptAtGeneration(e, true)

		op := w.resume(e, id, operation.ResumeRequest{})

		require.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
		assert.Equal(t, failed, stepOf(t, op, dcctlv1.Operation_Step_GENERATION, 0).GetState())

		for _, st := range op.GetSteps() {
			assert.Equal(t, dcctlv1.Operation_Step_ROLLBACK_UNSPECIFIED, st.GetRollback(), "%s stage %d: %s", st.GetType(), st.GetStage(), st.GetDetail())
		}

		assert.Equal(t, upTo(t, noPrimary), w.infra.allCalls())

		w.voters[1].set(func(v *fakeVoter) { v.casErr = nil })
		w.voters[2].set(func(v *fakeVoter) { v.getErr = nil })

		op = w.resume(e, id, operation.ResumeRequest{})

		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		w.assertActive(6, dcB)
	})
}

// newTwoVoterWorld is newWorld with the KVs of dc_a and dc_b as the only voters: two
// datacenters without an arbiter.
func newTwoVoterWorld(t *testing.T) *world {
	t.Helper()

	w := newWorld(t)
	base := kv.State{Generation: 5, ActiveDatacenter: dcA, OpID: "old", PatroniTimeline: 5}
	w.voters = []*fakeVoter{newVoter(t, dcA, coord.KindKV, base), newVoter(t, dcB, coord.KindKV, base)}
	w.useVoters(w.voters[0], w.voters[1])

	return w
}

// Two datacenters without an arbiter: the record of the switch reached dc_a only and the
// KV of dc_b is lost. The resume with the isolation confirmed writes it forced.
func TestSwitch_resumeToForcedWithHeldRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newTwoVoterWorld(t)
		e := w.engine()
		stop := start(t, e)

		defer stop()

		id := w.interruptAtGeneration(e, false)

		w.voters[1].set(func(v *fakeVoter) { v.casErr, v.getErr = nil, unreachable() })

		op := w.resume(e, id, operation.ResumeRequest{ToForced: true, Confirmations: check.Confirmations{Isolation: true}})

		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, dcctlv1.Operation_FORCED, op.GetMode())

		s := w.voters[0].state(t)
		assert.Equal(t, int64(6), s.Generation)
		assert.Equal(t, dcB, s.ActiveDatacenter)
		assert.True(t, s.Forced)
	})
}

// The instance stops after dc_b was promoted and its timeline written, while the
// promotion step still ran. The resume finds dc_b primary and the timeline written.
func TestSwitch_resumePromoteBAlreadyPrimary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)

		var saved map[string][]byte

		w.infra.hook("promote dc_b", func(ctx context.Context) error {
			w.infra.do(func(dcs map[string]*dcState) {
				dcs[dcB].role, dcs[dcB].timeline, dcs[dcB].upstream = patroni.RolePrimary, 6, ""
			})

			view, err := w.coord.Read(ctx)
			require.NoError(t, err)

			_, err = w.coord.SetTimeline(ctx, coord.KeyOf(view.Effective.State), 6)
			require.NoError(t, err)

			saved = w.rawOps()

			<-ctx.Done()

			return context.Cause(ctx)
		})

		e := w.engine()
		stop := start(t, e)

		synctest.Wait()

		first, err := e.Start(t.Context(), w.plan())
		require.NoError(t, err)

		synctest.Wait()
		stop()

		w.setRawOps(saved)

		e = w.engine()
		stop = start(t, e)

		defer stop()

		synctest.Wait()

		op := w.resume(e, operationID(first), operation.ResumeRequest{})

		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, int64(6), w.infra.dc(dcB).timeline, "dc_b is not promoted twice")

		id := operationID(op)
		for _, s := range w.voterStates() {
			assert.Equal(t, kv.State{Generation: 6, Revision: 1, ActiveDatacenter: dcB, OpID: id, PatroniTimeline: 6},
				withoutTime(s), "the timeline is written once")
		}
	})
}

// While the switch is interrupted at the generation, the operator promotes dc_a by hand.
// The resume writes the generation, but does not promote dc_b next to a primary.
func TestSwitch_resumeRefusesPromoteNextToPrimary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		e := w.engine()
		stop := start(t, e)

		defer stop()

		id := w.interruptAtGeneration(e, true)

		w.infra.do(func(dcs map[string]*dcState) { dcs[dcA].role = patroni.RolePrimary })
		w.voters[1].set(func(v *fakeVoter) { v.casErr = nil })
		w.voters[2].set(func(v *fakeVoter) { v.getErr = nil })

		op := w.resume(e, id, operation.ResumeRequest{})

		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
		assert.Contains(t, op.GetError().GetDetail(), "leader dc_a1 of dc_a is primary")
		assert.Equal(t, failed, stepOf(t, op, dcctlv1.Operation_Step_PATRONI_PROMOTE, 0).GetState())
		assert.Equal(t, upTo(t, "no_primary dc_a"), w.infra.allCalls())
		assert.Equal(t, patroni.RoleStandbyLeader, w.infra.dc(dcB).role)
	})
}

// interruptAtPromote runs the switch on e until the check before the promotion, where
// dc_a stops being read, after the generation is written. It returns the ID of the
// operation.
func (w *world) interruptAtPromote(e *operation.Engine) string {
	w.t.Helper()

	w.infra.hook("no_primary dc_a", func(context.Context) error {
		w.infra.do(func(dcs map[string]*dcState) { dcs[dcA].unread = true })

		return nil
	})

	synctest.Wait()

	first, err := e.Start(w.t.Context(), w.plan())
	require.NoError(w.t, err)

	synctest.Wait()

	op := w.op()
	require.Equal(w.t, dcctlv1.Operation_INTERRUPTED, op.GetState(), op.GetError().GetDetail())
	require.Equal(w.t, failed, stepOf(w.t, op, dcctlv1.Operation_Step_PATRONI_PROMOTE, 0).GetState())
	w.assertActive(6, dcB)

	return operationID(first)
}

// isolated is a resume with the isolation of the old active datacenter confirmed, as
// the API asks it.
var isolated = operation.ResumeRequest{ToForced: true, Confirmations: check.Confirmations{Isolation: true}}

// dc_a is lost after the generation: without the isolation confirmed every resume is
// interrupted before the promotion.
func TestSwitch_resumePromoteSourceNotRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		e := w.engine()
		stop := start(t, e)

		defer stop()

		id := w.interruptAtPromote(e)

		op := w.resume(e, id, operation.ResumeRequest{})

		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
		assert.Contains(t, op.GetError().GetDetail(), "dc_a not read")
		assert.Equal(t, patroni.RoleStandbyLeader, w.infra.dc(dcB).role, "dc_b is not promoted")
		assert.NotContains(t, w.infra.allCalls(), "promote dc_b")
	})
}

// With the isolation of dc_a confirmed the resume promotes dc_b, with a warning.
func TestSwitch_resumePromoteSourceNotReadIsolated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		e := w.engine()
		stop := start(t, e)

		defer stop()

		id := w.interruptAtPromote(e)

		op := w.resume(e, id, isolated)

		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, []string{"dc_a is not read, it is not known whether it is primary"},
			stepOf(t, op, dcctlv1.Operation_Step_PATRONI_PROMOTE, 0).GetWarnings())
		assert.Equal(t, patroni.RolePrimary, w.infra.dc(dcB).role)

		id2 := operationID(op)
		for _, s := range w.voterStates() {
			assert.Equal(t, kv.State{Generation: 6, Revision: 1, ActiveDatacenter: dcB, OpID: id2, PatroniTimeline: 6},
				withoutTime(s), "the generation written before the resume stays as it is")
		}
	})
}

// The isolation confirmed does not cover a dc_a read as primary.
func TestSwitch_resumePromoteIsolatedSourcePrimary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		e := w.engine()
		stop := start(t, e)

		defer stop()

		id := w.interruptAtPromote(e)

		w.infra.do(func(dcs map[string]*dcState) { dcs[dcA].unread, dcs[dcA].role = false, patroni.RolePrimary })

		op := w.resume(e, id, isolated)

		assert.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
		assert.Contains(t, op.GetError().GetDetail(), "leader dc_a1 of dc_a is primary")
		assert.Equal(t, patroni.RoleStandbyLeader, w.infra.dc(dcB).role, "dc_b is not promoted")
	})
}

// Two datacenters without an arbiter: the KV of dc_a is lost before the generation of a
// switch, which would then be written forced. Without the isolation confirmed nothing is
// written.
func TestSwitch_generationNeedsIsolationToForce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newTwoVoterWorld(t)
		w.infra.hook(noPrimary, func(context.Context) error {
			w.voters[0].set(func(v *fakeVoter) { v.getErr = unreachable() })

			return nil
		})

		op := w.run()

		assert.NotEqual(t, dcctlv1.Operation_SUCCEEDED, op.GetState())
		assert.Contains(t, stepOf(t, op, dcctlv1.Operation_Step_GENERATION, 0).GetDetail(), "written forced only with the isolation of dc_a confirmed")
		assert.Equal(t, int64(5), w.voters[1].state(t).Generation)
		assert.NotContains(t, w.infra.allCalls(), "promote dc_b")
	})
}

// planStep is what a plan tells of a step.
type planStep struct {
	Type       dcctlv1.Operation_Step_Type
	Stage      int32
	Datacenter string
	PNR        bool
	Rollback   bool
}

func planSteps(steps []operation.Step) []planStep {
	out := make([]planStep, 0, len(steps))
	for _, s := range steps {
		out = append(out, planStep{
			Type: s.Type, Stage: s.Stage, Datacenter: s.Datacenter, PNR: s.PointOfNoReturn, Rollback: s.Rollback != nil,
		})
	}

	return out
}

func TestSwitchPlan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)

		p := w.plan()

		assert.Equal(t, dcctlv1.Operation_SWITCH, p.Type)
		assert.Equal(t, dcB, p.Target)
		assert.Equal(t, "6f1c3a52-7d1e-4b8a-9a43-0d3f5b2c1e77", p.RequestID)
		assert.Equal(t, initiator, p.Initiator)
		assert.Equal(t, dcctlv1.Operation_QUORUM, p.Mode)
		assert.Equal(t, int64(5), p.PreviousGeneration)
		assert.Equal(t, int64(6), p.NewGeneration)
		assert.Equal(t, dcA, p.PreviousActive)
		assert.Equal(t, preflight.Request{Action: preflight.Switch, Params: preflight.Params{Datacenter: dcB}}, p.Preflight)

		const (
			stop    = dcctlv1.Operation_Step_APPS_STOP
			start   = dcctlv1.Operation_Step_APPS_START
			demote  = dcctlv1.Operation_Step_PATRONI_DEMOTE
			catchup = dcctlv1.Operation_Step_PATRONI_CATCHUP
			none    = dcctlv1.Operation_Step_PATRONI_NO_PRIMARY
			gen     = dcctlv1.Operation_Step_GENERATION
			promote = dcctlv1.Operation_Step_PATRONI_PROMOTE
			repoint = dcctlv1.Operation_Step_PATRONI_REPOINT
			follow  = dcctlv1.Operation_Step_PATRONI_FOLLOW
			verify  = dcctlv1.Operation_Step_VERIFY
		)

		assert.Equal(t, []planStep{
			{Type: stop, Stage: 3, Datacenter: dcA, Rollback: true},
			{Type: stop, Stage: 2, Datacenter: dcA, Rollback: true},
			{Type: stop, Stage: 1, Datacenter: dcA, Rollback: true},
			{Type: demote, Datacenter: dcA, Rollback: true},
			{Type: catchup, Datacenter: dcB},
			{Type: none},
			{Type: gen, Datacenter: dcB, Rollback: true},
			{Type: promote, Datacenter: dcB, PNR: true},
			{Type: start, Stage: 1, Datacenter: dcB},
			{Type: start, Stage: 2, Datacenter: dcB},
			{Type: start, Stage: 3, Datacenter: dcB},
			{Type: repoint, Datacenter: dcC},
			{Type: follow, Datacenter: dcA},
			{Type: verify},
		}, planSteps(p.Steps))

		for _, s := range p.Steps {
			assert.Nil(t, s.Recheck, "a switch takes no confirmation: %s", s.Type)
		}
	})
}

func TestSwitchPlan_stagesAndDatacenters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)

		st := w.status()
		st.Datacenters = []status.Datacenter{
			{Name: dcA, Nomad: status.Nomad{Stages: []status.Stage{{Stage: 0}, {Stage: 2}, {Stage: 5}}}},
			{Name: dcB},
		}

		p, err := w.sw.Plan(switchTo(dcB), initiator, preflight.Result{Status: st})
		require.NoError(t, err)

		var got []planStep

		for _, s := range planSteps(p.Steps) {
			if s.Type == dcctlv1.Operation_Step_APPS_STOP || s.Type == dcctlv1.Operation_Step_APPS_START ||
				s.Type == dcctlv1.Operation_Step_PATRONI_REPOINT {
				got = append(got, planStep{Type: s.Type, Stage: s.Stage, Datacenter: s.Datacenter})
			}
		}

		assert.Equal(t, []planStep{
			{Type: dcctlv1.Operation_Step_APPS_STOP, Stage: 5, Datacenter: dcA},
			{Type: dcctlv1.Operation_Step_APPS_STOP, Stage: 2, Datacenter: dcA},
			{Type: dcctlv1.Operation_Step_APPS_START, Stage: 1, Datacenter: dcB},
		}, got, "the invalid stage is left out and a datacenter without stages has one; two datacenters repoint none")
	})
}

func TestSwitchPlan_cannotPlan(t *testing.T) {
	tests := []struct {
		name   string
		target string
		change func(st *status.Status)
	}{
		{name: "stretch", target: dcB, change: func(st *status.Status) { st.Profile = config.ProfileStretch }},
		{name: "active_unknown", target: dcB, change: func(st *status.Status) { st.View = coord.View{} }},
		{name: "target_active", target: dcA, change: func(*status.Status) {}},
		{name: "target_unknown", target: "dc_x", change: func(*status.Status) {}},
		{name: "datacenter_without_deps", target: dcB, change: func(st *status.Status) {
			st.Datacenters = append(st.Datacenters, status.Datacenter{Name: "dc_d"})
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				st := w.status()
				tt.change(&st)

				_, err := w.sw.Plan(switchTo(tt.target), initiator, preflight.Result{Status: st})
				require.ErrorIs(t, err, scenario.ErrCannotPlan)
			})
		})
	}
}

// recorded returns op with the steps of p as the engine records them.
func recorded(p operation.Plan) *dcctlv1.Operation {
	op := &dcctlv1.Operation{Name: "operations/op1", Type: p.Type, Target: "datacenters/" + p.Target}

	for i, s := range p.Steps {
		dc := ""
		if s.Datacenter != "" {
			dc = "datacenters/" + s.Datacenter
		}

		op.Steps = append(op.Steps, &dcctlv1.Operation_Step{
			Index: int32(i), Type: s.Type, Stage: s.Stage, Datacenter: dc, PointOfNoReturn: s.PointOfNoReturn, //nolint:gosec // a plan has a handful of steps
		})
	}

	return op
}

func TestSwitchResume_rebuildsSteps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		p := w.plan()

		steps, err := w.sw.Resume(t.Context(), recorded(p))
		require.NoError(t, err)
		assert.Equal(t, planSteps(p.Steps), planSteps(steps))
	})
}

func TestSwitchResume_refuses(t *testing.T) {
	tests := []struct {
		name   string
		change func(op *dcctlv1.Operation)
	}{
		{name: "not_a_switch", change: func(op *dcctlv1.Operation) { op.Type = dcctlv1.Operation_FAILOVER }},
		{name: "foreign_step", change: func(op *dcctlv1.Operation) {
			op.Steps[4].Type = dcctlv1.Operation_Step_PATRONI_SWITCHOVER
		}},
		{name: "two_sources", change: func(op *dcctlv1.Operation) { op.Steps[3].Datacenter = "datacenters/" + dcC }},
		{name: "no_target", change: func(op *dcctlv1.Operation) { op.Target = "" }},
		{name: "unknown_datacenter", change: func(op *dcctlv1.Operation) { op.Steps[11].Datacenter = "datacenters/dc_x" }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				op := recorded(w.plan())
				tt.change(op)

				_, err := w.sw.Resume(t.Context(), op)
				require.Error(t, err)
			})
		})
	}
}

// A switch does not resume a failover.
func TestSwitchResume_refusesFailover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)

		_, err := w.sw.Resume(t.Context(), recorded(w.failoverPlan(isolation)))
		require.Error(t, err)
	})
}
