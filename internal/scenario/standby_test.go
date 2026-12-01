package scenario_test

import (
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/operation"
	"github.com/webitel/webitel-dcctl/internal/pgctl"
	"github.com/webitel/webitel-dcctl/internal/preflight"
	"github.com/webitel/webitel-dcctl/internal/source/patroni"
)

func TestRepoint_notDiverged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.detachedC(0)

		op := w.runStandby(preflight.Repoint, 0)

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, dcctlv1.Operation_REPOINT, op.GetType())
		assert.Zero(t, op.GetNewGeneration())

		repoint := stepOf(t, op, dcctlv1.Operation_Step_PATRONI_REPOINT, 0)
		assert.Equal(t, succeeded, repoint.GetState())
		assert.Equal(t, []string{unverified}, repoint.GetWarnings(), "dc_c follows no datacenter that is read")
		assert.Equal(t, []string{"repoint dc_c"}, w.infra.allCalls())
		assert.Equal(t, dcA, w.infra.dc(dcC).upstream)
		w.assertUntouched()
	})
}

func TestRepoint_divergence(t *testing.T) {
	tests := []struct {
		name       string
		maxDiscard int64
		unknown    bool
		// reason is the refusal of the start; empty when the repoint runs.
		reason errinfo.Reason
	}{
		{name: "confirmed", maxDiscard: 400},
		{name: "not_confirmed", reason: errinfo.ReasonConfirmationRequired},
		{name: "smaller_bound", maxDiscard: 100, reason: errinfo.ReasonConfirmationRequired},
		{name: "not_known", maxDiscard: 1 << 40, unknown: true, reason: errinfo.ReasonPreflightFailed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				w.detachedC(400)

				if tt.unknown {
					w.infra.do(func(dcs map[string]*dcState) { historyUnknown(dcs[dcC]) })
				}

				op, err := w.startPlan(w.standbyPlan(preflight.Repoint, tt.maxDiscard))

				if tt.reason != "" {
					require.Error(t, err)
					assert.Equal(t, tt.reason, errinfo.ReasonOf(err))
					assert.Empty(t, w.infra.allCalls())

					return
				}

				require.NoError(t, err)
				require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())

				repoint := stepOf(t, op, dcctlv1.Operation_Step_PATRONI_REPOINT, 0)
				require.Len(t, repoint.GetWarnings(), 2)
				assert.Equal(t, unverified, repoint.GetWarnings()[0])
				assert.Contains(t, repoint.GetWarnings()[1], "discards 400 bytes")
				assert.Equal(t, dcA, w.infra.dc(dcC).upstream)
			})
		})
	}
}

// What the step reads anew interrupts it before the repoint: a divergence past the bound
// or not known, or dc_c turned primary, which needs a demotion.
func TestRepoint_interrupts(t *testing.T) {
	tests := []struct {
		name   string
		change func(d *dcState)
		detail string
	}{
		{name: "divergence_grows", change: divergeBy(900), detail: "max_discard_bytes of 900"},
		{name: "divergence_not_known", change: historyUnknown, detail: "is not known"},
		{name: "turned_primary", change: func(d *dcState) { d.role = patroni.RolePrimary }, detail: "demoted, not repointed"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				w.detachedC(400)
				w.atSecondRead(dcC, tt.change)

				op := w.runStandby(preflight.Repoint, 400)

				require.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
				repoint := stepOf(t, op, dcctlv1.Operation_Step_PATRONI_REPOINT, 0)
				assert.Equal(t, failed, repoint.GetState())
				assert.Contains(t, repoint.GetDetail(), tt.detail)
				assert.Empty(t, w.infra.allCalls(), "nothing is repointed")
			})
		})
	}
}

// The same reads before the step fail the operation without running it.
func TestRepoint_recheckedBeforeTheStep(t *testing.T) {
	tests := []struct {
		name   string
		change func(d *dcState)
	}{
		{name: "divergence_grows", change: divergeBy(900)},
		{name: "divergence_not_known", change: historyUnknown},
		{name: "turned_primary", change: func(d *dcState) { d.role = patroni.RolePrimary }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				w.detachedC(400)
				w.atFirstRead(dcC, tt.change)

				op := w.runStandby(preflight.Repoint, 400)

				require.Equal(t, dcctlv1.Operation_FAILED, op.GetState())
				repoint := stepOf(t, op, dcctlv1.Operation_Step_PATRONI_REPOINT, 0)
				assert.Equal(t, failed, repoint.GetState())
				assert.Contains(t, repoint.GetDetail(), "not run")
				assert.Empty(t, w.infra.allCalls())
			})
		})
	}
}

// A repoint that does not complete in time, or whose outcome is not known, is a warning
// and the standby stays as it is; one the cluster refuses as a precondition leaves the
// decision to the operator.
func TestRepoint_failure(t *testing.T) {
	tests := []struct {
		name string
		err  error
		// warned is set when the repoint ends with a warning, interrupted otherwise.
		warned bool
	}{
		{name: "timeout", err: fmt.Errorf("repoint: %w", pgctl.ErrTimeout), warned: true},
		{name: "outcome_unknown", err: fmt.Errorf("repoint: %w: %w", pgctl.ErrOutcomeUnknown, pgctl.ErrTimeout), warned: true},
		{name: "precondition", err: fmt.Errorf("repoint: %w: leader is primary", pgctl.ErrPrecondition)},
		{name: "primary", err: &pgctl.PrimaryError{Datacenter: dcC, Where: "leader dc_c1"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				w.detachedC(0)
				w.infra.fail("repoint dc_c", tt.err)

				op := w.runStandby(preflight.Repoint, 0)
				repoint := stepOf(t, op, dcctlv1.Operation_Step_PATRONI_REPOINT, 0)

				if tt.warned {
					require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
					require.Len(t, repoint.GetWarnings(), 2)
					assert.Contains(t, repoint.GetWarnings()[1], "dc_c is not repointed to dc_a")
				} else {
					require.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
					assert.Equal(t, failed, repoint.GetState())
				}

				assert.Empty(t, w.infra.dc(dcC).upstream)
			})
		})
	}
}

// A standby the history of the active datacenter alone cannot tell, on the timeline it
// took on promotion or newer, or with that timeline not recorded, is refused: its
// divergence is not known, and it needs a rebuild by hand.
func TestRepoint_unverifiedOnTheLostTimeline(t *testing.T) {
	tests := []struct {
		name  string
		setup func(w *world)
	}{
		{name: "timeline_only_the_upstream_had", setup: func(w *world) { w.onLostTimeline(6) }},
		{
			name: "promoted_timeline_not_recorded",
			setup: func(w *world) {
				w.detachedC(0)
				w.setVoters(kv.State{Generation: 5, ActiveDatacenter: dcA, OpID: "old"})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				tt.setup(w)

				_, err := w.startPlan(w.standbyPlan(preflight.Repoint, 1<<40))
				require.Error(t, err)
				assert.Equal(t, errinfo.ReasonPreflightFailed, errinfo.ReasonOf(err), "no bound covers an amount that is not known")
				assert.Empty(t, w.infra.allCalls())
			})
		})
	}
}

// The step reads the same anew: a standby that turned to such a timeline after the
// preflight interrupts the repoint, telling to rebuild it.
func TestRepoint_unverifiedOnTheLostTimelineAtTheStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.detachedC(0)

		p := w.standbyPlan(preflight.Repoint, 0)

		w.onLostTimeline(6)
		w.infra.do(func(dcs map[string]*dcState) { dcs[dcC].timeline, dcs[dcC].received = 4, 400 })
		w.atSecondRead(dcC, func(d *dcState) { d.timeline, d.received = 6, 2500 })

		op, err := w.startPlan(p)
		require.NoError(t, err)

		require.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
		repoint := stepOf(t, op, dcctlv1.Operation_Step_PATRONI_REPOINT, 0)
		assert.Contains(t, repoint.GetDetail(), "rebuild dc_c by hand")
		assert.Empty(t, w.infra.allCalls())
	})
}

func TestRepoint_crashResumes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.detachedC(400)

		e, stop, id := w.crashStandby("repoint dc_c", w.standbyPlan(preflight.Repoint, 400))

		defer stop()

		op := w.resume(e, id, operation.ResumeRequest{Confirmations: check.Confirmations{MaxDiscardBytes: 400}})

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, dcA, w.infra.dc(dcC).upstream)
	})
}
