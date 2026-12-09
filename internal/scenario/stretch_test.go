package scenario_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/apps"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/operation"
	"github.com/webitel/webitel-dcctl/internal/pgctl"
	"github.com/webitel/webitel-dcctl/internal/preflight"
	"github.com/webitel/webitel-dcctl/internal/scenario"
	"github.com/webitel/webitel-dcctl/internal/source/patroni"
)

// stretchFailoverLost are the calls of a failover of stretch from dc_a, lost, to dc_b.
var stretchFailoverLost = []string{
	"failover stop dc_a from 3", "failover dc_b to b1", "start dc_b to 1", "start dc_b to 2", "start dc_b to all",
}

// stretchFailoverForward are the calls of a failover of stretch whose dc_a still answers
// Nomad, to dc_b.
var stretchFailoverForward = []string{
	"failover stop dc_a from 3", "failover stop dc_a from 2", "failover stop dc_a from 0",
	"failover dc_b to b1", "start dc_b to 1", "start dc_b to 2", "start dc_b to all",
}

// loseStretchA makes dc_a lost: its members of the cluster and its Nomad do not answer,
// and the cluster has no leader.
func (w *world) loseStretchA() {
	w.infra.pg(loseLeader)
	w.infra.fail("failover stop dc_a from 3", fmt.Errorf("stop apps of dc_a: %w: %w", apps.ErrNotListed, apps.ErrTimeout))
}

// stretchFailedOver is the record a failover of stretch to dc_b writes over generation
// 5, with the timeline of the new leader: no datacenter needs recovery.
func stretchFailedOver(op *dcctlv1.Operation, timeline int64) kv.State {
	return kv.State{Generation: 6, Revision: 1, ActiveDatacenter: dcB, OpID: operationID(op), PatroniTimeline: timeline}
}

func TestStretchFailover_sourceLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.loseStretchA()

		op := w.runFailover(isolation)

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, stretchFailoverLost, w.infra.allCalls())

		st := stepOf(t, op, dcctlv1.Operation_Step_PATRONI_FAILOVER, 0)
		assert.Equal(t, succeeded, st.GetState())
		assert.True(t, st.GetPointOfNoReturn())
		assert.Equal(t, []string{
			"member a1 of dc_a is not read; it may be primary", "member a2 of dc_a is not read; it may be primary",
		}, st.GetWarnings())

		assert.Contains(t, stepOf(t, op, dcctlv1.Operation_Step_VERIFY, 0).GetWarnings(), unconfirmedStop)
		assert.True(t, allRunning(w.infra.dc(dcB)))
		assert.Equal(t, "b1", w.infra.pgLeader())
		assert.Equal(t, int64(6), w.infra.pgMember("b1").timeline)
		assert.Equal(t, stretchFailedOver(op, 6), withoutTime(w.voters[0].state(t)))
		assert.Equal(t, dcctlv1.Operation_QUORUM, op.GetMode())
	})
}

// Patroni elected a leader in dc_b itself: the failover moves the apps only.
func TestStretchFailover_leaderInTargetSkipsFailover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.loseStretchA()
		w.infra.pg(func(c *stretchCluster) { c.lead("b2") })

		op := w.runFailover(isolation)

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, skipped, stepOf(t, op, dcctlv1.Operation_Step_PATRONI_FAILOVER, 0).GetState())
		assert.Equal(t, []string{"failover stop dc_a from 3", "start dc_b to 1", "start dc_b to 2", "start dc_b to all"},
			w.infra.allCalls())
		assert.Equal(t, stretchFailedOver(op, 6), withoutTime(w.voters[0].state(t)))
	})
}

// Every candidate lags: the failover needs the loss of the first one confirmed.
func TestStretchFailover_lossConfirmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.loseStretchA()
		w.infra.pg(func(c *stretchCluster) {
			c.member("b1").lag = lagOf(300)
			c.member("b2").lag = lagOf(500)
		})

		e := w.engine()
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		_, err := e.Start(t.Context(), w.failoverPlan(isolation))
		assert.Equal(t, errinfo.ReasonConfirmationRequired, errinfo.ReasonOf(err), "300 bytes are not confirmed")

		_, err = e.Start(t.Context(), w.failoverPlan(&dcctlv1.Confirmation{Isolation: true, MaxDiscardBytes: 300}))
		require.NoError(t, err)

		synctest.Wait()

		op := w.op()
		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assertDiscards(t, op, "b1", 300)
		assert.Equal(t, "b1", w.infra.pgLeader())
	})
}

// assertDiscards checks that the failover of op warns that it discards n bytes of WAL on
// promoting cand, and of what it does not count.
func assertDiscards(t *testing.T, op *dcctlv1.Operation, cand string, n int64) {
	t.Helper()

	warnings := stepOf(t, op, dcctlv1.Operation_Step_PATRONI_FAILOVER, 0).GetWarnings()
	want := fmt.Sprintf("the failover to %s discards %d bytes of WAL; %s", cand, n, preflight.LossNotCounted)
	assert.Contains(t, warnings, want)
}

// startFailover starts the failover to dc_b with c on a running engine and returns the
// error of the start and the operation as it ended.
func (w *world) startFailover(c *dcctlv1.Confirmation) (*dcctlv1.Operation, error) {
	w.t.Helper()

	e := w.engine()
	stop := start(w.t, e)

	defer stop()

	synctest.Wait()

	_, err := e.Start(w.t.Context(), w.failoverPlan(c))

	synctest.Wait()

	return w.op(), err
}

// c1 of dc_c received 5000 bytes more WAL than b1, the candidate, whose lag reads 0 as
// the DCS keeps the last position of the lost leader: the failover discards them.
func TestStretchFailover_lossCountsMoreAdvancedSurvivor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.loseStretchA()
		w.infra.pg(func(c *stretchCluster) { c.member("c1").received = lagOf(15000) })

		_, err := w.startFailover(isolation)
		assert.Equal(t, errinfo.ReasonConfirmationRequired, errinfo.ReasonOf(err))

		op, err := w.startFailover(&dcctlv1.Confirmation{Isolation: true, MaxDiscardBytes: 5000})
		require.NoError(t, err)
		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assertDiscards(t, op, "b1", 5000)
		assert.Equal(t, "b1", w.infra.pgLeader())
	})
}

// b1 stayed on timeline 4 while the cluster is on 5: promoting it would fork the history,
// so b2, on timeline 5, is the candidate.
func TestStretchFailover_candidateOnOldTimeline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.loseStretchA()
		w.infra.pg(func(c *stretchCluster) { c.member("b1").timeline = 4 })

		op, err := w.startFailover(&dcctlv1.Confirmation{Isolation: true, MaxDiscardBytes: 20})
		require.NoError(t, err)
		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, "b2", w.infra.pgLeader())
		assertDiscards(t, op, "b2", 20)
	})
}

// Every member lags more than maximum_lag_on_failover, so Patroni elects nobody: the
// failover promotes the candidate once the loss is confirmed.
func TestStretchFailover_everyMemberOverTheLagLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.loseStretchA()
		w.infra.pg(func(c *stretchCluster) {
			c.maxLag = lagOf(100)
			c.member("b1").lag = lagOf(300)
			c.member("b2").lag = lagOf(500)
			c.member("c1").lag = lagOf(400)
		})

		_, err := w.startFailover(&dcctlv1.Confirmation{Isolation: true, MaxDiscardBytes: 299})
		assert.Equal(t, errinfo.ReasonConfirmationRequired, errinfo.ReasonOf(err))

		op, err := w.startFailover(&dcctlv1.Confirmation{Isolation: true, MaxDiscardBytes: 300})
		require.NoError(t, err)
		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, "b1", w.infra.pgLeader())
		assertDiscards(t, op, "b1", 300)
	})
}

// Patroni elects b2 itself between the read of the step and its request: the step is
// interrupted, and the resume finds the leader in dc_b.
func TestStretchFailover_patroniElectsBeforeTheRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.loseStretchA()
		w.infra.hook("failover dc_b to b1", func(context.Context) error {
			w.infra.pg(func(c *stretchCluster) { c.lead("b2") })

			return nil
		})

		e := w.engine()
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		first, err := e.Start(t.Context(), w.failoverPlan(isolation))
		require.NoError(t, err)

		synctest.Wait()

		op := w.op()
		require.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())

		op = w.resume(e, operationID(first), isolatedOnly)

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, succeeded, stepOf(t, op, dcctlv1.Operation_Step_PATRONI_FAILOVER, 0).GetState())
		assert.Equal(t, "b2", w.infra.pgLeader())
	})
}

// The candidate lags more at the step than the preflight measured: the failover is
// interrupted, and its resume confirms the loss anew.
func TestStretchFailover_lossGrowsBeforeTheStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.loseStretchA()
		w.infra.pg(func(c *stretchCluster) {
			c.member("b1").lag = lagOf(300)
			c.member("b2").lag = lagOf(500)
		})
		w.infra.hook("failover stop dc_a from 3", func(context.Context) error {
			w.infra.pg(func(c *stretchCluster) {
				c.member("b1").lag = lagOf(400)
				c.member("b2").lag = lagOf(600)
			})

			return fmt.Errorf("stop apps of dc_a: %w: %w", apps.ErrNotListed, apps.ErrTimeout)
		})

		e := w.engine()
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		first, err := e.Start(t.Context(), w.failoverPlan(&dcctlv1.Confirmation{Isolation: true, MaxDiscardBytes: 300}))
		require.NoError(t, err)

		synctest.Wait()

		op := w.op()
		require.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
		assert.Contains(t, op.GetError().GetDetail(), "max_discard_bytes of 400")
		assert.NotContains(t, w.infra.allCalls(), "failover dc_b to b1")

		id := operationID(first)

		_, err = e.Resume(t.Context(), operation.ResumeRequest{
			Operation: id, Etag: w.etag(id), Initiator: initiator, Confirmations: check.Confirmations{Isolation: true, MaxDiscardBytes: 300},
		})
		assert.Equal(t, errinfo.ReasonConfirmationRequired, errinfo.ReasonOf(err), "the resume measures 400 bytes")

		op = w.resume(e, id, operation.ResumeRequest{Confirmations: check.Confirmations{Isolation: true, MaxDiscardBytes: 400}})

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, "b1", w.infra.pgLeader())
	})
}

// A failover of stretch interrupts, never rolls back, and never promotes next to another
// leader or primary.
func TestStretchFailover_interrupts(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(w *world)
		detail string
	}{
		{
			name: "leader_returns_in_source",
			setup: func(w *world) {
				w.infra.hook("failover stop dc_a from 3", func(context.Context) error {
					w.infra.pg(func(c *stretchCluster) {
						c.member("a1").unread = false
						c.lead("a1")
					})

					return nil
				})
			},
			detail: "the leader a1 runs in dc_a",
		},
		{
			name:   "leader_elsewhere",
			setup:  func(w *world) { w.infra.pg(func(c *stretchCluster) { c.lead("c1") }) },
			detail: "the leader c1 runs in dc_c",
		},
		{
			name: "consul_primary_of_unknown_datacenter",
			setup: func(w *world) {
				w.infra.pg(func(c *stretchCluster) { c.consulPrimaries = map[string][]string{"": {"10.0.9.9"}} })
			},
			detail: "consul instance 10.0.9.9 of a datacenter that is not known",
		},
		{
			name: "member_primary",
			setup: func(w *world) {
				w.infra.pg(func(c *stretchCluster) { c.member("c1").role = patroni.RolePrimary })
			},
			detail: "member c1 of dc_c",
		},
		{
			name: "consul_primary",
			setup: func(w *world) {
				w.infra.pg(func(c *stretchCluster) { c.consulPrimaries = map[string][]string{dcA: {"a1"}} })
			},
			detail: "consul instance a1 of dc_a",
		},
		{
			// What the candidates received became unknown after the preflight: the loss
			// is not known.
			name: "position_unknown",
			setup: func(w *world) {
				w.infra.hook("failover stop dc_a from 3", func(context.Context) error {
					w.infra.pg(func(c *stretchCluster) {
						c.member("b1").lag = nil
						c.member("b2").lag = nil
					})

					return nil
				})
			},
			detail: "the WAL a failover discards is not known",
		},
		{
			name: "timeline_unknown",
			setup: func(w *world) {
				w.infra.hook("failover stop dc_a from 3", func(context.Context) error {
					w.infra.pg(func(c *stretchCluster) { c.member("c1").timelineUnknown = true })

					return nil
				})
			},
			detail: "the timeline of c1 is not known",
		},
		{
			// The loss grows past the confirmed bound after the preflight.
			name: "loss_not_covered",
			setup: func(w *world) {
				w.infra.hook("failover stop dc_a from 3", func(context.Context) error {
					w.infra.pg(func(c *stretchCluster) { c.member("c1").received = lagOf(10100) })

					return nil
				})
			},
			detail: "max_discard_bytes of 100",
		},
		{
			// A member on a node of no configured datacenter does not answer: whose
			// isolation it is, is not known.
			name: "member_of_unknown_datacenter_not_read",
			setup: func(w *world) {
				w.infra.pg(func(c *stretchCluster) {
					c.members = append(c.members, &pgMember{name: "x1", dc: "dc_x", role: patroni.RoleReplica, timeline: 5, unread: true, priority: 1})
				})
			},
			detail: "member x1 of a datacenter that is not known is not read",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newStretchWorld(t)
				w.infra.pg(loseLeader)
				tt.setup(w)

				op := w.runFailover(isolation)

				require.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
				assert.Contains(t, op.GetError().GetDetail(), tt.detail)
				assert.Equal(t, failed, stepOf(t, op, dcctlv1.Operation_Step_PATRONI_FAILOVER, 0).GetState())
				assert.False(t, slices.ContainsFunc(w.infra.allCalls(), func(c string) bool { return c == "failover dc_b to b1" }))
				assert.True(t, noneRunning(w.infra.dc(dcB)))
				assert.Equal(t, int64(6), w.voters[0].state(t).Generation, "the generation stays")
				assert.True(t, w.lockFree())
			})
		})
	}
}

// The instance crashes in each phase of the failover; the resume, with the isolation
// confirmed anew while the cluster has not failed over, finishes it.
func TestStretchFailover_crashResumes(t *testing.T) {
	tests := []struct {
		key string
		req operation.ResumeRequest
	}{
		{key: "failover stop dc_a from 2", req: isolatedOnly},
		{key: "failover dc_b to b1", req: isolatedOnly},
		{key: "start dc_b to 2"},
	}

	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newStretchWorld(t)
				w.infra.pg(loseLeader)

				op := w.crashFailoverAndResume(tt.key, tt.req)

				require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())

				i := slices.Index(stretchFailoverForward, tt.key)
				assert.Equal(t, slices.Concat(stretchFailoverForward[:i+1], stretchFailoverForward[i:]), w.infra.allCalls())
				assert.Equal(t, "b1", w.infra.pgLeader())
				assert.True(t, allRunning(w.infra.dc(dcB)))
				assert.Equal(t, stretchFailedOver(op, 6), withoutTime(w.voters[0].state(t)), "the generation and its timeline are written once")
			})
		})
	}
}

// The failover took effect before the crash: the resumed step finds the leader in dc_b
// and succeeds without another request.
func TestStretchFailover_resumeAfterFailoverTookEffect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.infra.pg(loseLeader)

		var saved map[string][]byte

		w.infra.hook("failover dc_b to b1", func(ctx context.Context) error {
			saved = w.rawOps()
			w.infra.pg(func(c *stretchCluster) { c.lead("b1") })
			<-ctx.Done()

			return context.Cause(ctx)
		})

		e := w.engine()
		stop := start(t, e)

		synctest.Wait()

		first, err := e.Start(t.Context(), w.failoverPlan(isolation))
		require.NoError(t, err)

		synctest.Wait()
		stop()

		require.NotNil(t, saved)
		w.setRawOps(saved)

		e = w.engine()
		stop = start(t, e)

		defer stop()

		synctest.Wait()

		op := w.resume(e, operationID(first), isolatedOnly)

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, succeeded, stepOf(t, op, dcctlv1.Operation_Step_PATRONI_FAILOVER, 0).GetState())
		assert.Equal(t, 1, countCalls(w.infra.allCalls(), "failover dc_b to b1"))
		assert.Equal(t, stretchFailedOver(op, 6), withoutTime(w.voters[0].state(t)))
	})
}

// The failover always needs the isolation of the old active datacenter (D4).
func TestStretchFailover_needsIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.loseStretchA()

		e := w.engine()
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		_, err := e.Start(t.Context(), w.failoverPlan(nil))
		assert.Equal(t, errinfo.ReasonConfirmationRequired, errinfo.ReasonOf(err))
		assert.Empty(t, w.infra.allCalls())
	})
}

// c1 of dc_c answers but reports no WAL position, as with Postgres in a crash loop: like
// a member that does not answer, its WAL is not counted, and it is named.
func TestStretchFailover_memberWithoutWALIsNotCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.loseStretchA()
		w.infra.pg(func(c *stretchCluster) { c.member("c1").lag, c.member("c1").received = nil, nil })

		op := w.runFailover(isolation)

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, "b1", w.infra.pgLeader())
		assert.Contains(t, stepOf(t, op, dcctlv1.Operation_Step_PATRONI_FAILOVER, 0).GetWarnings(),
			"member c1 reports no WAL position, the WAL it holds is not counted")
	})
}

// c1 of dc_c does not answer: whatever it holds is not counted.
func TestStretchFailover_unreadMemberIsNotCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.loseStretchA()
		w.infra.pg(func(c *stretchCluster) {
			c.member("c1").unread = true
			c.member("c1").received = lagOf(99999)
		})

		op := w.runFailover(isolation)

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, "b1", w.infra.pgLeader())
		assert.Contains(t, stepOf(t, op, dcctlv1.Operation_Step_PATRONI_FAILOVER, 0).GetWarnings(),
			"member c1 of dc_c is not read; it may be primary")
	})
}

// c1 on timeline 4 holds WAL past the fork, off the history of timeline 5: the failover
// to b1 does not discard it.
func TestStretchFailover_survivorOnLowerTimelineIsNotALoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.loseStretchA()
		w.infra.pg(func(c *stretchCluster) {
			c.member("c1").timeline = 4
			c.member("c1").received = lagOf(50000)
		})

		op := w.runFailover(isolation)

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, "b1", w.infra.pgLeader())

		for _, warning := range stepOf(t, op, dcctlv1.Operation_Step_PATRONI_FAILOVER, 0).GetWarnings() {
			assert.NotContains(t, warning, "discards")
		}
	})
}

// stretchForward are the calls of a switch of stretch from dc_a to dc_b that succeeds.
var stretchForward = []string{
	"stop dc_a from 3", "stop dc_a from 2", "stop dc_a from 0",
	"switchover dc_b to b1",
	"start dc_b to 1", "start dc_b to 2", "start dc_b to all",
	"rejoin dc_a",
}

var stretchStops = []string{"stop dc_a from 3", "stop dc_a from 2", "stop dc_a from 0"}

// startA are the calls of the rollback once every stage of dc_a stopped.
var startA = []string{"start dc_a to 1", "start dc_a to 2", "start dc_a to all"}

// stretchSwitched is the record a switch of stretch to dc_b writes over generation 5,
// with the timeline of the new leader.
func stretchSwitched(op *dcctlv1.Operation, timeline int64) kv.State {
	return kv.State{Generation: 6, Revision: 1, ActiveDatacenter: dcB, OpID: operationID(op), PatroniTimeline: timeline}
}

func TestStretchSwitch_succeeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)

		op := w.run()

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())

		for _, st := range op.GetSteps() {
			assert.Equal(t, succeeded, st.GetState(), "%s: %s", st.GetType(), st.GetDetail())
			assert.Empty(t, st.GetWarnings(), st.GetType())
		}

		assert.Equal(t, stretchForward, w.infra.allCalls())
		assert.True(t, stepOf(t, op, dcctlv1.Operation_Step_PATRONI_SWITCHOVER, 0).GetPointOfNoReturn())

		assert.True(t, noneRunning(w.infra.dc(dcA)))
		assert.True(t, allRunning(w.infra.dc(dcB)))
		assert.True(t, noneRunning(w.infra.dc(dcC)))
		assert.Equal(t, "b1", w.infra.pgLeader())
		assert.Equal(t, int64(6), w.infra.pgMember("b1").timeline)

		a1 := w.infra.pgMember("a1")
		assert.Equal(t, patroni.RoleReplica, a1.role, "the old leader rejoins as a replica")
		assert.True(t, a1.streaming)
		assert.Equal(t, int64(6), a1.timeline)

		assert.Equal(t, stretchSwitched(op, 6), withoutTime(w.voters[0].state(t)))

		l := w.voters[0].lease(t)
		require.NotNil(t, l)
		assert.Equal(t, dcB, l.Holder)
		assert.True(t, l.Fencing, "fencing of the lease")
		assert.True(t, w.lockFree())
	})
}

// Patroni moved the leader to dc_b without dcctl: the switch moves the apps only, and
// the step of Patroni is skipped.
func TestStretchSwitch_leaderInTargetSkipsSwitchover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.infra.pg(func(c *stretchCluster) {
			c.lead("b2")
			c.member("a1").streaming = true
			c.member("a1").timeline = 6
		})

		op := w.run()

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())

		st := stepOf(t, op, dcctlv1.Operation_Step_PATRONI_SWITCHOVER, 0)
		assert.Equal(t, skipped, st.GetState())
		assert.Contains(t, st.GetDetail(), "b2 already runs in dc_b")

		assert.Equal(t, slices.DeleteFunc(slices.Clone(stretchForward), func(c string) bool { return c == "switchover dc_b to b1" }),
			w.infra.allCalls())
		assert.Equal(t, "b2", w.infra.pgLeader())
		assert.Equal(t, stretchSwitched(op, 6), withoutTime(w.voters[0].state(t)), "the timeline of the leader is recorded")
	})
}

func TestStretchSwitch_failureBeforeGenerationRollsBack(t *testing.T) {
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
			name:  "stop_last_stage",
			setup: func(w *world) { w.infra.fail("stop dc_a from 0", apps.ErrTimeout) },
			step:  dcctlv1.Operation_Step_APPS_STOP, stage: 1,
			calls: slices.Concat(stretchStops, startA),
		},
		{
			// Another writer changes the base between the read of the step and the write:
			// nothing is written.
			name: "generation_base_changed",
			setup: func(w *world) {
				w.infra.hook("stop dc_a from 0", func(context.Context) error {
					reads := 0

					w.voters[0].set(func(v *fakeVoter) {
						v.onGet = func(v *fakeVoter) {
							if reads++; reads == 2 {
								b, err := kv.EncodeState(kv.State{Generation: 5, Revision: 1, ActiveDatacenter: dcA, OpID: "old", PatroniTimeline: 9}, nil)
								require.NoError(w.t, err)
								v.store(coord.KeyState, b)
							}
						}
					})

					return nil
				})
			},
			step:  dcctlv1.Operation_Step_GENERATION,
			calls: slices.Concat(stretchStops, startA),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newStretchWorld(t)
				tt.setup(w)

				op := w.run()

				assert.Equal(t, dcctlv1.Operation_FAILED, op.GetState(), op.GetError().GetDetail())
				assert.Equal(t, tt.calls, w.infra.allCalls())
				assert.Equal(t, failed, stepOf(t, op, tt.step, tt.stage).GetState())
				assert.Equal(t, dcctlv1.Operation_Step_ROLLBACK_DONE, stepOf(t, op, dcctlv1.Operation_Step_APPS_STOP, 3).GetRollback(), "the apps of dc_a start again")

				assert.True(t, allRunning(w.infra.dc(dcA)))
				assert.True(t, noneRunning(w.infra.dc(dcB)))
				assert.Equal(t, "a1", w.infra.pgLeader())
				assert.Equal(t, int64(5), w.voters[0].state(t).Generation)
				assert.Equal(t, dcA, w.voters[0].state(t).ActiveDatacenter)
				assert.True(t, w.lockFree())
			})
		})
	}
}

// A failure once the generation may be written, or is, interrupts the switch: the
// generation names dc_b, so the apps of dc_a do not start again.
func TestStretchSwitch_interrupts(t *testing.T) {
	refused := fmt.Errorf("%w: 412 switchover is not possible", pgctl.ErrRefused)

	tests := []struct {
		name  string
		setup func(w *world)
		step  dcctlv1.Operation_Step_Type
		stage int32
		calls []string
		// detail is in the error of the operation.
		detail string
		// generation is the one the voter holds after the switch.
		generation int64
	}{
		{
			// The voter does not take the record: it is not committed.
			name: "generation_uncommitted",
			setup: func(w *world) {
				w.infra.hook("stop dc_a from 0", func(context.Context) error {
					w.voters[0].set(func(v *fakeVoter) { v.casErr = errors.New("cas refused") })

					return nil
				})
			},
			step: dcctlv1.Operation_Step_GENERATION, calls: stretchStops, detail: "not committed", generation: 5,
		},
		{
			// Patroni refused, the leader stays in dc_a.
			name:  "switchover_refused",
			setup: func(w *world) { w.infra.fail("switchover dc_b to b1", refused) },
			step:  dcctlv1.Operation_Step_PATRONI_SWITCHOVER, calls: slices.Concat(stretchStops, []string{"switchover dc_b to b1"}),
			detail: `ended with the leader "a1"`, generation: 6,
		},
		{
			// The leader is in another datacenter.
			name:  "leader_elsewhere",
			setup: func(w *world) { w.infra.pg(func(c *stretchCluster) { c.lead("c1") }) },
			step:  dcctlv1.Operation_Step_PATRONI_SWITCHOVER, calls: stretchStops,
			detail: "the leader c1 runs in dc_c", generation: 6,
		},
		{
			name: "leader_lost",
			setup: func(w *world) {
				w.infra.hook("stop dc_a from 0", func(context.Context) error {
					w.infra.pg(func(c *stretchCluster) { c.leader = "" })

					return nil
				})
			},
			step: dcctlv1.Operation_Step_PATRONI_SWITCHOVER, calls: stretchStops, detail: "no leader", generation: 6,
		},
		{
			name: "another_primary",
			setup: func(w *world) {
				w.infra.pg(func(c *stretchCluster) { c.member("c1").role = patroni.RolePrimary })
			},
			step: dcctlv1.Operation_Step_PATRONI_SWITCHOVER, calls: stretchStops, detail: "member c1 of dc_c", generation: 6,
		},
		{
			name: "no_candidate",
			setup: func(w *world) {
				w.infra.pg(func(c *stretchCluster) {
					c.member("b1").streaming = false
					c.member("b2").lag = nil
				})
			},
			step: dcctlv1.Operation_Step_PATRONI_SWITCHOVER, calls: stretchStops, detail: "no member of dc_b streams", generation: 6,
		},
		{
			name:  "config_not_read",
			setup: func(w *world) { w.infra.pg(func(c *stretchCluster) { c.maxLag = nil }) },
			step:  dcctlv1.Operation_Step_PATRONI_SWITCHOVER, calls: stretchStops,
			detail: "maximum_lag_on_failover is not known", generation: 6,
		},
		{
			// The leader moves to c1 between the read of the step and the request: the
			// switchover is pinned to a1 and refused.
			name: "leader_moves_before_the_request",
			setup: func(w *world) {
				w.infra.hook("switchover dc_b to b1", func(context.Context) error {
					w.infra.pg(func(c *stretchCluster) { c.lead("c1") })

					return nil
				})
			},
			step: dcctlv1.Operation_Step_PATRONI_SWITCHOVER, calls: slices.Concat(stretchStops, []string{"switchover dc_b to b1"}),
			detail: "leader is c1, not a1", generation: 6,
		},
		{
			name:  "start_target",
			setup: func(w *world) { w.infra.fail("start dc_b to 2", apps.ErrTimeout) },
			step:  dcctlv1.Operation_Step_APPS_START, stage: 2,
			calls:  slices.Concat(stretchStops, []string{"switchover dc_b to b1", "start dc_b to 1", "start dc_b to 2"}),
			detail: apps.ErrTimeout.Error(), generation: 6,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newStretchWorld(t)
				tt.setup(w)

				op := w.run()

				require.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState())
				assert.Contains(t, op.GetError().GetDetail(), tt.detail)
				assert.Equal(t, tt.calls, w.infra.allCalls())
				assert.Equal(t, failed, stepOf(t, op, tt.step, tt.stage).GetState())

				for _, st := range op.GetSteps() {
					assert.Equal(t, dcctlv1.Operation_Step_ROLLBACK_UNSPECIFIED, st.GetRollback(), "%s stage %d", st.GetType(), st.GetStage())
				}

				assert.True(t, noneRunning(w.infra.dc(dcA)), "the apps of dc_a stay stopped")
				assert.Equal(t, tt.generation, w.voters[0].state(t).Generation)
				assert.True(t, w.lockFree())
			})
		})
	}
}

// firstOf returns the first step of op of type typ.
func firstOf(t *testing.T, op *dcctlv1.Operation, typ dcctlv1.Operation_Step_Type) *dcctlv1.Operation_Step {
	t.Helper()

	i := slices.IndexFunc(op.GetSteps(), func(st *dcctlv1.Operation_Step) bool { return st.GetType() == typ })
	require.GreaterOrEqual(t, i, 0, "operation has no step %s", typ)

	return op.GetSteps()[i]
}

func TestStretchSwitch_warnings(t *testing.T) {
	tests := []struct {
		name  string
		setup func(w *world)
		step  dcctlv1.Operation_Step_Type
		want  string
	}{
		{
			name:  "old_leader_does_not_rejoin",
			setup: func(w *world) { w.infra.fail("rejoin dc_a", fmt.Errorf("a1 not streaming: %w", pgctl.ErrTimeout)) },
			step:  dcctlv1.Operation_Step_PATRONI_FOLLOW, want: "dc_a needs attention",
		},
		{
			name:  "member_not_read",
			setup: func(w *world) { w.infra.pg(func(c *stretchCluster) { c.member("a2").unread = true }) },
			step:  dcctlv1.Operation_Step_PATRONI_FOLLOW, want: "member a2 of dc_a is not read",
		},
		{
			name: "instance_missing_from_cluster",
			setup: func(w *world) {
				w.infra.pg(func(c *stretchCluster) { c.missing = map[string][]string{dcA: {"10.0.1.9"}} })
			},
			step: dcctlv1.Operation_Step_PATRONI_FOLLOW, want: "instance on host 10.0.1.9 of dc_a is not in the Patroni cluster",
		},
		{
			name: "verify",
			setup: func(w *world) {
				w.verifier.checks = []check.Check{{ID: check.VerifyJobs, Result: check.Fail, Detail: "job x is not healthy in dc_b"}}
			},
			step: dcctlv1.Operation_Step_VERIFY, want: "job x is not healthy in dc_b",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newStretchWorld(t)
				tt.setup(w)

				op := w.run()

				require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())

				st := firstOf(t, op, tt.step)
				assert.Equal(t, succeeded, st.GetState())
				require.Len(t, st.GetWarnings(), 1)
				assert.Contains(t, st.GetWarnings()[0], tt.want)
			})
		})
	}
}

// The instance crashes in each phase of the switch; after the restart the operation is
// interrupted, and the resume runs the step that was running again and finishes.
func TestStretchSwitch_crashResumes(t *testing.T) {
	for _, key := range []string{"stop dc_a from 2", "switchover dc_b to b1", "start dc_b to 2", "rejoin dc_a"} {
		t.Run(key, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newStretchWorld(t)

				op := w.crashAndResume(key)

				require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())

				i := slices.Index(stretchForward, key)
				assert.Equal(t, slices.Concat(stretchForward[:i+1], stretchForward[i:]), w.infra.allCalls())

				assert.True(t, noneRunning(w.infra.dc(dcA)))
				assert.True(t, allRunning(w.infra.dc(dcB)))
				assert.Equal(t, "b1", w.infra.pgLeader())
				assert.Equal(t, stretchSwitched(op, 6), withoutTime(w.voters[0].state(t)), "the generation and its timeline are written once")
			})
		})
	}
}

// The switchover took effect before the crash: the resumed step finds the leader in dc_b
// and succeeds without another request, as the point of no return is passed.
func TestStretchSwitch_resumeAfterSwitchoverTookEffect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)

		var saved map[string][]byte

		w.infra.hook("switchover dc_b to b1", func(ctx context.Context) error {
			saved = w.rawOps()
			w.infra.pg(func(c *stretchCluster) { c.lead("b1") })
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

		require.NotNil(t, saved)
		w.setRawOps(saved)

		e = w.engine()
		stop = start(t, e)

		defer stop()

		synctest.Wait()

		op := w.resume(e, operationID(first), operation.ResumeRequest{})

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())

		st := stepOf(t, op, dcctlv1.Operation_Step_PATRONI_SWITCHOVER, 0)
		assert.Equal(t, succeeded, st.GetState(), "a resumed step that finds the leader in dc_b is not skipped")
		assert.Equal(t, 1, countCalls(w.infra.allCalls(), "switchover dc_b to b1"))
		assert.Equal(t, stretchSwitched(op, 6), withoutTime(w.voters[0].state(t)))
	})
}

func countCalls(calls []string, call string) int {
	n := 0

	for _, c := range calls {
		if c == call {
			n++
		}
	}

	return n
}

// The record of the switch is left undetermined on the voter; the resume finishes it.
func TestStretchSwitch_resumeUndeterminedGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		e := w.engine()
		stop := start(t, e)

		defer stop()

		w.infra.hook("stop dc_a from 0", func(context.Context) error {
			w.voters[0].set(func(v *fakeVoter) { v.casErr = coord.ErrOutcomeUnknown })

			return nil
		})

		synctest.Wait()

		first, err := e.Start(t.Context(), w.plan())
		require.NoError(t, err)

		synctest.Wait()

		op := w.op()
		require.Equal(t, dcctlv1.Operation_INTERRUPTED, op.GetState(), op.GetError().GetDetail())
		require.Equal(t, failed, stepOf(t, op, dcctlv1.Operation_Step_GENERATION, 0).GetState())

		w.voters[0].set(func(v *fakeVoter) { v.casErr = nil })

		op = w.resume(e, operationID(first), operation.ResumeRequest{})

		require.Equal(t, dcctlv1.Operation_SUCCEEDED, op.GetState(), op.GetError().GetDetail())
		assert.Equal(t, stretchForward, w.infra.allCalls())
		assert.Equal(t, stretchSwitched(op, 6), withoutTime(w.voters[0].state(t)))
	})
}

const (
	stepStop       = dcctlv1.Operation_Step_APPS_STOP
	stepStart      = dcctlv1.Operation_Step_APPS_START
	stepGeneration = dcctlv1.Operation_Step_GENERATION
	stepVerify     = dcctlv1.Operation_Step_VERIFY
)

func TestStretchSwitchPlan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)

		p := w.plan()

		assert.Equal(t, dcctlv1.Operation_SWITCH, p.Type)
		assert.Equal(t, dcB, p.Target)
		assert.Equal(t, dcctlv1.Operation_QUORUM, p.Mode)
		assert.Equal(t, int64(5), p.PreviousGeneration)
		assert.Equal(t, int64(6), p.NewGeneration)
		assert.Equal(t, dcA, p.PreviousActive)
		assert.Equal(t, preflight.Request{Action: preflight.Switch, Params: preflight.Params{Datacenter: dcB}}, p.Preflight)

		assert.Equal(t, []planStep{
			{Type: stepStop, Stage: 3, Datacenter: dcA, Rollback: true},
			{Type: stepStop, Stage: 2, Datacenter: dcA, Rollback: true},
			{Type: stepStop, Stage: 1, Datacenter: dcA, Rollback: true},
			{Type: stepGeneration, Datacenter: dcB, Rollback: true},
			{Type: dcctlv1.Operation_Step_PATRONI_SWITCHOVER, Datacenter: dcB, PNR: true},
			{Type: stepStart, Stage: 1, Datacenter: dcB},
			{Type: stepStart, Stage: 2, Datacenter: dcB},
			{Type: stepStart, Stage: 3, Datacenter: dcB},
			{Type: dcctlv1.Operation_Step_PATRONI_FOLLOW, Datacenter: dcA},
			{Type: stepVerify},
		}, planSteps(p.Steps))
	})
}

func TestStretchFailoverPlan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.infra.pg(loseLeader)

		p := w.failoverPlan(isolation)

		assert.Equal(t, dcctlv1.Operation_FAILOVER, p.Type)
		assert.Equal(t, dcctlv1.Operation_QUORUM, p.Mode)
		assert.Equal(t, int64(6), p.NewGeneration)

		assert.Equal(t, []planStep{
			{Type: stepGeneration, Datacenter: dcB, Rollback: true},
			{Type: stepStop, Stage: 3, Datacenter: dcA},
			{Type: stepStop, Stage: 2, Datacenter: dcA},
			{Type: stepStop, Stage: 1, Datacenter: dcA},
			{Type: dcctlv1.Operation_Step_PATRONI_FAILOVER, Datacenter: dcB, PNR: true},
			{Type: stepStart, Stage: 1, Datacenter: dcB},
			{Type: stepStart, Stage: 2, Datacenter: dcB},
			{Type: stepStart, Stage: 3, Datacenter: dcB},
			{Type: stepVerify},
		}, planSteps(p.Steps))
	})
}

// max_discard_bytes the preflight does not ask for, as the candidate does not lag, is
// refused, not ignored.
func TestStretchFailoverPlan_unaskedDiscard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		w.infra.pg(loseLeader)

		_, err := w.sfo.Plan(failoverTo(dcB, &dcctlv1.Confirmation{Isolation: true, MaxDiscardBytes: 500}), initiator,
			preflight.Result{Status: w.status()})
		require.ErrorIs(t, err, scenario.ErrCannotPlan)
	})
}

func TestStretchResume_rebuildsSteps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)

		p := w.plan()
		steps, err := w.ssw.Resume(t.Context(), recorded(p))
		require.NoError(t, err)
		assert.Equal(t, planSteps(p.Steps), planSteps(steps))

		w.infra.pg(loseLeader)

		p = w.failoverPlan(isolation)
		steps, err = w.sfo.Resume(t.Context(), recorded(p))
		require.NoError(t, err)
		assert.Equal(t, planSteps(p.Steps), planSteps(steps))
	})
}

// A scenario of one profile does not resume an operation of the other, nor one with a
// step of the other type of action.
func TestStretchResume_refuses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		stretchSwitch := recorded(w.plan())

		w.infra.pg(loseLeader)
		stretchFailover := recorded(w.failoverPlan(isolation))

		warm := newWorld(t)
		warmSwitch := recorded(warm.plan())
		warmFailover := recorded(warm.failoverPlan(isolation))

		withSwitchover := recorded(w.failoverPlan(isolation))
		withSwitchover.Steps[4].Type = dcctlv1.Operation_Step_PATRONI_SWITCHOVER

		tests := []struct {
			name string
			r    operation.Resumer
			op   *dcctlv1.Operation
		}{
			{name: "stretch_switch_of_warm", r: w.ssw, op: warmSwitch},
			{name: "stretch_failover_of_warm", r: w.sfo, op: warmFailover},
			{name: "warm_switch_of_stretch", r: w.sw, op: stretchSwitch},
			{name: "warm_failover_of_stretch", r: w.fo, op: stretchFailover},
			{name: "failover_with_switchover", r: w.sfo, op: withSwitchover},
			{name: "stretch_switch_of_failover", r: w.ssw, op: stretchFailover},
			{name: "stretch_failover_of_switch", r: w.sfo, op: stretchSwitch},
		}

		for _, tt := range tests {
			_, err := tt.r.Resume(t.Context(), tt.op)
			assert.Error(t, err, tt.name)
		}
	})
}
