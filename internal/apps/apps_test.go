package apps_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/webitel/webitel-dcctl/internal/apps"
	"github.com/webitel/webitel-dcctl/internal/source/nomad"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestStopDatacenterFailover_guardCutByDeadlineIsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.stopNoop = true

		_, err := newApps(t).StopDatacenterFailover(t.Context(), f.dc(), apps.Options{Guard: remoteGuard(1500 * time.Millisecond)})
		require.ErrorIs(t, err, apps.ErrTimeout, "the failover goes on after a timeout")
		assert.NotErrorIs(t, err, apps.ErrGuard, "a refusal would abort the failover")
	})
}

func TestStartDatacenter_startCheckCutByDeadlineIsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("engine", "service", 2, false)

		dc := apps.Datacenter{Name: dcName, Nomad: noopStart{f}}

		_, err := newApps(t).StartDatacenter(t.Context(), dc, apps.Options{Guard: remoteGuard(3 * time.Second)})
		require.ErrorIs(t, err, apps.ErrTimeout)
		assert.NotErrorIs(t, err, apps.ErrGuard)
	})
}

func TestStopDatacenter_readCutByDeadlineKeepsLastObservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.stopDelays["opensips"] = never

		dc := apps.Datacenter{Name: dcName, Nomad: slowAfter{fakeNomad: f, from: time.Now().Add(110 * time.Second), slowJobs: true}}

		res, err := newApps(t).StopDatacenter(t.Context(), dc, apps.Options{Guard: allow})
		require.ErrorIs(t, err, apps.ErrTimeout)

		job := jobOf(t, res.Stages[0], "opensips")
		assert.Equal(t, apps.JobStopping, job.State, "a read cut by the deadline says nothing about the job")
		require.NoError(t, job.Err)
	})
}

func TestStopDatacenter_writeCutByDeadlineLeavesNoError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.stopNoop = true

		dc := apps.Datacenter{Name: dcName, Nomad: slowAfter{fakeNomad: f, from: time.Now().Add(110 * time.Second), slowStops: true}}

		res, err := newApps(t).StopDatacenter(t.Context(), dc, apps.Options{Guard: allow})
		require.ErrorIs(t, err, apps.ErrTimeout)

		job := jobOf(t, res.Stages[0], "opensips")
		assert.Equal(t, apps.JobStopping, job.State)
		require.NoError(t, job.Err, "a stop cut by the deadline is not a failure of the job")
	})
}

func TestStartDatacenter_slowReadDoesNotHideARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addNode(readyNode("n1", "freeswitch"))
		f.addJob("freeswitch", "system", 1, false)

		var healthyAt time.Time

		dc := apps.Datacenter{Name: dcName, Nomad: slowNodes{fakeNomad: f, d: 9 * time.Second}}
		done := background(func() (apps.Result, error) {
			return newApps(t).StartDatacenter(t.Context(), dc, apps.Options{
				Guard: allow,
				Progress: func(p apps.Progress) {
					if healthyAt.IsZero() && p.Stage.Jobs[0].State == apps.JobHealthy {
						healthyAt = time.Now()
					}
				},
			})
		})

		for len(f.callsOf("start", "freeswitch")) == 0 {
			time.Sleep(100 * time.Millisecond)
		}

		time.Sleep(time.Until(f.firstCall(t, "start", "freeswitch").Add(startDelay + 5*time.Second)))
		f.restartTasks("freeswitch")

		restartedAt := time.Now()

		out := <-done
		require.NoError(t, out.err)
		assert.GreaterOrEqual(t, healthyAt.Sub(restartedAt), cfg.MinHealthyTime,
			"the task restarted inside the window runs min_healthy_time before it counts")
	})
}

func TestStopFrom_leavesLowerStages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.addJob("engine", "service", 2, true)
		f.addJob("freeswitch", "system", 1, true)
		f.addInvalidJob("legacy", true)

		res, err := newApps(t).StopFrom(t.Context(), f.dc(), 2, apps.Options{Guard: allow})
		require.NoError(t, err)

		assert.Equal(t, []int{3, 2}, stageNumbers(res))
		assert.True(t, f.isStopped("opensips"))
		assert.True(t, f.isStopped("engine"))
		assert.True(t, f.isStopped("legacy"), "a job with an invalid stage stops with the first stage")
		assert.False(t, f.isStopped("freeswitch"))
		assert.Empty(t, f.callsOf("stop", "freeswitch"))
	})
}

func TestStartUpTo_leavesHigherStages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := stoppedDC()

		res, err := newApps(t).StartUpTo(t.Context(), f.dc(), 2, apps.Options{Guard: allow})
		require.NoError(t, err)

		assert.Equal(t, []int{1, 2}, stageNumbers(res))
		assert.False(t, f.isStopped("freeswitch"))
		assert.False(t, f.isStopped("engine"))
		assert.True(t, f.isStopped("opensips"))
		assert.Empty(t, f.callsOf("start", "opensips"))
	})
}

func TestStartUpTo_refusesInvalidStageOfAnyStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := stoppedDC()
		f.addInvalidJob("legacy", false)

		_, err := newApps(t).StartUpTo(t.Context(), f.dc(), 1, apps.Options{Guard: allow})
		require.Error(t, err)
		assert.Empty(t, f.callsOf("start", "freeswitch"))
	})
}

func readyNode(id string, services ...string) nomad.Node {
	return nomad.Node{ID: id, Name: id, Status: "ready", SchedulingEligibility: "eligible", Services: services}
}

// stoppedDC is a passive datacenter: freeswitch on two nodes in stage 1, engine in
// stage 2, opensips in stage 3, all stopped.
func stoppedDC() *fakeNomad {
	f := newFake()
	f.addNode(readyNode("n1", "freeswitch", "engine"))
	f.addNode(readyNode("n2", "freeswitch", "opensips"))
	f.addJob("freeswitch", "system", 1, false)
	f.addJob("engine", "service", 2, false)
	f.addJob("opensips", "service", 3, false)

	return f
}

func TestStartDatacenter_startsStagesInOrderOnceHealthy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := stoppedDC()
		f.addJob("webitel-core", "service", 2, true)

		var rec recorder

		res, err := newApps(t).StartDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow, Progress: rec.record})
		require.NoError(t, err)

		assert.Equal(t, apps.ActionStart, res.Action)
		require.Equal(t, []int{1, 2, 3}, stageNumbers(res))

		for _, s := range res.Stages {
			assert.Equal(t, apps.StageSucceeded, s.State)
			assert.Empty(t, s.Warnings())

			for _, j := range s.Jobs {
				assert.Equal(t, apps.JobHealthy, j.State, j.ID)
			}
		}

		assert.GreaterOrEqual(t, f.firstCall(t, "start", "engine").Sub(f.firstCall(t, "start", "freeswitch")),
			startDelay+cfg.MinHealthyTime, "stage 2 starts once stage 1 runs min_healthy_time")
		assert.GreaterOrEqual(t, f.firstCall(t, "start", "opensips").Sub(f.firstCall(t, "start", "engine")),
			startDelay+cfg.MinHealthyTime)
		assert.Empty(t, f.callsOf("start", "webitel-core"), "a running job is not registered again")
		assert.Equal(t, []apps.JobState{apps.JobPending, apps.JobStarting, apps.JobHealthy}, rec.jobStates("engine"))
	})
}

func TestStartDatacenter_stageTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := stoppedDC()
		f.startDelays["engine"] = never

		var stage2 time.Time

		res, err := newApps(t).StartDatacenter(t.Context(), f.dc(), apps.Options{
			Guard: allow,
			Progress: func(p apps.Progress) {
				if p.Stage.Number == 2 && stage2.IsZero() {
					stage2 = time.Now()
				}
			},
		})
		require.ErrorIs(t, err, apps.ErrTimeout)
		assert.ErrorContains(t, err, "engine")
		assert.Equal(t, cfg.StageStartTimeout, time.Since(stage2), "each stage has its own stage_start_timeout")

		require.Equal(t, []int{1, 2}, stageNumbers(res))
		assert.Equal(t, apps.StageSucceeded, res.Stages[0].State)
		assert.Equal(t, apps.StageFailed, res.Stages[1].State)

		job := jobOf(t, res.Stages[1], "engine")
		assert.Equal(t, apps.JobUnhealthy, job.State)
		assert.Equal(t, "no allocation", job.Detail)
		assert.Empty(t, f.callsOf("start", "opensips"))
	})
}

func TestStartDatacenter_systemJobSkipsNodeOutOfService(t *testing.T) {
	tests := []struct {
		name    string
		node    nomad.Node
		warning string
	}{
		{
			"draining",
			nomad.Node{ID: "n3", Name: "n3", Status: "ready", SchedulingEligibility: "ineligible", Drain: true, Services: []string{"freeswitch"}},
			"freeswitch: node n3 is draining and has no healthy allocation",
		},
		{
			"down",
			nomad.Node{ID: "n3", Name: "n3", Status: "down", SchedulingEligibility: "eligible", Services: []string{"freeswitch"}},
			"freeswitch: node n3 is down and has no healthy allocation",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := stoppedDC()
				f.addNode(tt.node)

				res, err := newApps(t).StartDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow})
				require.NoError(t, err)

				assert.Equal(t, apps.JobHealthy, jobOf(t, res.Stages[0], "freeswitch").State)
				assert.Equal(t, []string{tt.warning}, res.Stages[0].Warnings())
			})
		})
	}
}

func TestStartDatacenter_systemJobWithoutHealthyAllocFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addNode(nomad.Node{ID: "n1", Name: "n1", Status: "ready", SchedulingEligibility: "ineligible", Drain: true, Services: []string{"freeswitch"}})
		f.addJob("freeswitch", "system", 1, false)

		res, err := newApps(t).StartDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow})
		require.ErrorIs(t, err, apps.ErrTimeout)

		job := jobOf(t, res.Stages[0], "freeswitch")
		assert.Equal(t, apps.JobUnhealthy, job.State)
		assert.Equal(t, "no healthy allocation: no allocation", job.Detail)
		assert.Equal(t, []string{"node n1 is draining and has no healthy allocation"}, job.Warnings)
	})
}

func TestStartDatacenter_restartRearmsMinHealthyTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("engine", "service", 2, false)
		f.addJob("call-center", "service", 2, false)
		f.startDelays["call-center"] = 30 * time.Second

		var rec recorder

		start := time.Now()
		done := background(func() (apps.Result, error) {
			return newApps(t).StartDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow, Progress: rec.record})
		})

		time.Sleep(35 * time.Second)
		f.restartTasks("engine")

		out := <-done
		require.NoError(t, out.err)
		assert.GreaterOrEqual(t, time.Since(start), 35*time.Second+cfg.MinHealthyTime,
			"the stage waits until the restarted job runs min_healthy_time again")
		assert.Equal(t, []apps.JobState{
			apps.JobPending, apps.JobStarting, apps.JobHealthy, apps.JobUnhealthy, apps.JobHealthy,
		}, rec.jobStates("engine"))
	})
}

func TestStartDatacenter_startsAgainAJobStoppedDuringStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("engine", "service", 2, false)
		f.addJob("call-center", "service", 2, false)
		f.startDelays["call-center"] = 30 * time.Second

		done := background(func() (apps.Result, error) {
			return newApps(t).StartDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow})
		})

		time.Sleep(15 * time.Second)
		f.stopBehindBack("engine")

		out := <-done
		require.NoError(t, out.err)
		assert.Len(t, f.callsOf("start", "engine"), 2)
		assert.Equal(t, apps.JobHealthy, jobOf(t, out.res.Stages[0], "engine").State)
	})
}

func TestStartDatacenter_refusesInvalidStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := stoppedDC()
		f.addInvalidJob("broken", false)

		guarded := false
		guard := func(context.Context) error {
			guarded = true

			return nil
		}

		res, err := newApps(t).StartDatacenter(t.Context(), f.dc(), apps.Options{Guard: guard})
		require.ErrorIs(t, err, nomad.ErrInvalidStage)
		assert.ErrorContains(t, err, "broken")
		assert.Empty(t, res.Stages)
		assert.Zero(t, f.callCount(), "nothing is started")
		assert.False(t, guarded)
	})
}

func TestStartDatacenter_guardFailureEndsBeforeNextStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := stoppedDC()

		guard := func(context.Context) error {
			if !f.isStopped("freeswitch") {
				return errLost
			}

			return nil
		}

		res, err := newApps(t).StartDatacenter(t.Context(), f.dc(), apps.Options{Guard: guard})
		require.ErrorIs(t, err, errLost)
		require.ErrorIs(t, err, apps.ErrGuard)

		require.Equal(t, []int{1, 2}, stageNumbers(res))
		assert.Equal(t, apps.StageFailed, res.Stages[1].State)
		assert.Equal(t, apps.JobPending, jobOf(t, res.Stages[1], "engine").State)
		assert.Empty(t, f.callsOf("start", "engine"))
	})
}

func TestStartDatacenter_guardRefusesStartAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := stoppedDC()

		calls := 0
		guard := func(context.Context) error {
			calls++
			if calls > 1 {
				return errLost
			}

			return nil
		}

		res, err := newApps(t).StartDatacenter(t.Context(), f.dc(), apps.Options{Guard: guard})
		require.ErrorIs(t, err, errLost)
		require.ErrorIs(t, err, apps.ErrGuard)
		assert.Equal(t, 2, calls, "the guard runs before the stage and before the start attempt")
		assert.Zero(t, f.callCount(), "the refused attempt registers nothing")
		require.Len(t, res.Stages, 1)
		assert.Equal(t, apps.StageFailed, res.Stages[0].State)
	})
}

func TestStartDatacenter_readErrorsAreNotSuccess(t *testing.T) {
	tests := []struct {
		name string
		fail func(f *fakeNomad)
	}{
		{"job_list", func(f *fakeNomad) { f.jobsErr = errDown }},
		{"allocations", func(f *fakeNomad) { f.allocsErr["freeswitch"] = errDown }},
		{"nodes", func(f *fakeNomad) { f.nodesErr = errDown }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := stoppedDC()

				done := background(func() (apps.Result, error) {
					return newApps(t).StartDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow})
				})

				synctest.Wait()
				f.set(tt.fail)

				out := <-done
				require.ErrorIs(t, out.err, apps.ErrTimeout, "freeswitch runs, but dcctl could not see it")

				job := jobOf(t, out.res.Stages[0], "freeswitch")
				assert.Equal(t, apps.JobUnknown, job.State)
				require.ErrorIs(t, job.Err, errDown)
			})
		})
	}
}

func TestNew_rejectsBadConfig(t *testing.T) {
	bad := cfg
	bad.MinHealthyTime = 0

	_, err := apps.New(bad, nil)
	require.Error(t, err)
}

func TestStopDatacenter_needsGuard(t *testing.T) {
	f := newFake()
	f.addJob("opensips", "service", 3, true)

	_, err := newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{})
	require.Error(t, err)
	assert.Zero(t, f.callCount())
}

func TestStopDatacenter_stopsStagesInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.addJob("webitel-core-api", "service", 3, true)
		f.addJob("engine", "service", 2, true)
		f.addJob("freeswitch", "system", 1, true)
		f.addJob("rtpengine", "system", 1, false)
		f.stopDelays["webitel-core-api"] = 7 * time.Second

		var rec recorder

		res, err := newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow, Progress: rec.record})
		require.NoError(t, err)

		assert.Equal(t, dcName, res.Datacenter)
		assert.Equal(t, apps.ActionStop, res.Action)
		require.Equal(t, []int{3, 2, 1}, stageNumbers(res))

		for _, s := range res.Stages {
			assert.Equal(t, apps.StageSucceeded, s.State)

			for _, j := range s.Jobs {
				assert.Equal(t, apps.JobStopped, j.State, j.ID)
			}
		}

		stage3 := f.firstCall(t, "stop", "opensips")
		assert.Equal(t, stage3, f.firstCall(t, "stop", "webitel-core-api"), "jobs of a stage stop together")
		assert.GreaterOrEqual(t, f.firstCall(t, "stop", "engine").Sub(stage3), 7*time.Second,
			"the next stage waits for the slowest job of the previous one")
		assert.GreaterOrEqual(t, f.firstCall(t, "stop", "freeswitch").Sub(f.firstCall(t, "stop", "engine")), stopDelay)
		assert.Empty(t, f.callsOf("stop", "rtpengine"), "a stopped job is not stopped again")

		reports := rec.all()
		require.NotEmpty(t, reports)
		assert.Equal(t, 3, reports[0].Stage.Number)
		assert.Equal(t, apps.StageRunning, reports[0].Stage.State)
		assert.Equal(t, apps.JobPending, jobOf(t, reports[0].Stage, "opensips").State)
		assert.Equal(t, []apps.JobState{apps.JobPending, apps.JobStopping, apps.JobStopped}, rec.jobStates("opensips"))

		last := reports[len(reports)-1]
		assert.Equal(t, 1, last.Stage.Number)
		assert.Equal(t, apps.StageSucceeded, last.Stage.State)
		assert.Equal(t, dcName, last.Datacenter)
		assert.Equal(t, apps.ActionStop, last.Action)
	})
}

func TestStopDatacenter_noManagedJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		res, err := newApps(t).StopDatacenter(t.Context(), newFake().dc(), apps.Options{Guard: allow})
		require.NoError(t, err)
		assert.Empty(t, res.Stages)
	})
}

func TestStopDatacenter_deregisterWithoutEffectIsNotDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.stopNoop = true

		start := time.Now()

		res, err := newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow})
		require.ErrorIs(t, err, apps.ErrTimeout)
		assert.Equal(t, cfg.StopTimeout, time.Since(start))

		require.Len(t, res.Stages, 1)
		assert.Equal(t, apps.StageFailed, res.Stages[0].State)
		job := jobOf(t, res.Stages[0], "opensips")
		assert.Equal(t, apps.JobStopping, job.State)
		assert.Greater(t, len(f.callsOf("stop", "opensips")), 1, "a job still not stopped is stopped again")
	})
}

func TestStopDatacenter_activeAllocsAreNotDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.addJob("engine", "service", 2, true)
		f.stopDelays["opensips"] = never

		res, err := newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow})
		require.ErrorIs(t, err, apps.ErrTimeout)
		assert.ErrorContains(t, err, "opensips")

		require.Equal(t, []int{3}, stageNumbers(res), "the next stage does not start")
		job := jobOf(t, res.Stages[0], "opensips")
		assert.Equal(t, apps.JobStopping, job.State, "the last observation is kept, not replaced at the deadline")
		assert.Contains(t, job.Detail, "1 allocations active")
		require.NoError(t, job.Err)
		assert.Len(t, f.callsOf("stop", "opensips"), 1, "a job with Stop set is waited for, not stopped again")
		assert.Empty(t, f.callsOf("stop", "engine"))
	})
}

// unknownAfterStop registers opensips (stage 3), whose node stops answering once it
// is stopped, and engine (stage 2).
func unknownAfterStop() *fakeNomad {
	f := newFake()
	f.addJob("opensips", "service", 3, true)
	f.addJob("engine", "service", 2, true)
	f.stopDelays["opensips"] = never
	f.allocs["opensips"][0].ClientStatus = "unknown"

	return f
}

func TestStopDatacenter_unknownAllocsHoldTheStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := unknownAfterStop()

		res, err := newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow})
		require.ErrorIs(t, err, apps.ErrTimeout)

		require.Equal(t, []int{3}, stageNumbers(res))
		assert.Equal(t, apps.JobStopping, jobOf(t, res.Stages[0], "opensips").State)
		assert.Empty(t, f.callsOf("stop", "engine"))
	})
}

func TestStopDatacenter_tolerateUnknownGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := unknownAfterStop()

		res, err := newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow, TolerateUnknown: true})
		require.NoError(t, err)

		require.Equal(t, []int{3, 2}, stageNumbers(res))

		job := jobOf(t, res.Stages[0], "opensips")
		assert.Equal(t, apps.JobStopped, job.State)
		assert.Equal(t, []string{"opensips: 1 allocations unknown, their nodes do not answer"}, res.Stages[0].Warnings())
		assert.Len(t, f.callsOf("stop", "engine"), 1)
	})
}

func TestStopDatacenterFailover_givesUpAfterFailoverTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.stopDelays["opensips"] = never

		start := time.Now()

		_, err := newApps(t).StopDatacenterFailover(t.Context(), f.dc(), apps.Options{Guard: allow})
		require.ErrorIs(t, err, apps.ErrTimeout)
		assert.Equal(t, cfg.FailoverStopTimeout, time.Since(start))
	})
}

func TestStopFromFailover_givesUpAfterFailoverTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.addJob("engine", "service", 2, true)
		f.stopDelays["opensips"] = never

		start := time.Now()

		_, err := newApps(t).StopFromFailover(t.Context(), f.dc(), 3, apps.Options{Guard: allow})
		require.ErrorIs(t, err, apps.ErrTimeout)
		require.NotErrorIs(t, err, apps.ErrNotListed, "the Nomad answers")
		assert.Equal(t, cfg.FailoverStopTimeout, time.Since(start))
		assert.Empty(t, f.callsOf("stop", "engine"), "a stage below from is not stopped")
	})
}

// A Nomad that does not list the jobs is told apart from a stop that takes too long.
func TestStopFromFailover_nomadNotListed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.jobsErr = errDown

		_, err := newApps(t).StopFromFailover(t.Context(), f.dc(), 3, apps.Options{Guard: allow})
		require.ErrorIs(t, err, apps.ErrNotListed)
		require.ErrorIs(t, err, apps.ErrTimeout)
	})
}

// The jobs listed and stopped, a list that fails afterwards ends the stop in time but
// does not say that Nomad does not answer.
func TestStopFromFailover_listAfterTheStagesIsNotNotListed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		count := newFake()
		count.addJob("opensips", "service", 3, true)

		_, err := newApps(t).StopFromFailover(t.Context(), count.dc(), 3, apps.Options{Guard: allow})
		require.NoError(t, err)

		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.jobsErr, f.jobsAnswered = errDown, count.jobsCalls-1

		_, err = newApps(t).StopFromFailover(t.Context(), f.dc(), 3, apps.Options{Guard: allow})
		require.ErrorIs(t, err, apps.ErrTimeout)
		require.NotErrorIs(t, err, apps.ErrNotListed)
		assert.Len(t, f.callsOf("stop", "opensips"), 1, "the stage ran")
	})
}

func TestStopDatacenter_timeoutCoversEveryStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.addJob("engine", "service", 2, true)
		f.stopDelays["opensips"] = 100 * time.Second
		f.stopDelays["engine"] = 100 * time.Second

		start := time.Now()

		res, err := newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow})
		require.ErrorIs(t, err, apps.ErrTimeout)
		assert.Equal(t, cfg.StopTimeout, time.Since(start), "stop_timeout bounds all stages together")
		assert.Equal(t, []int{3, 2}, stageNumbers(res))
	})
}

func TestStopDatacenter_stopsAJobThatRunsAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.addJob("nginx-vip", "service", 3, true)
		f.stopDelays["nginx-vip"] = 20 * time.Second

		var rec recorder

		done := background(func() (apps.Result, error) {
			return newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow, Progress: rec.record})
		})

		time.Sleep(10 * time.Second)
		synctest.Wait()
		require.True(t, f.isStopped("opensips"))
		f.runAgain("opensips")

		out := <-done
		require.NoError(t, out.err)
		assert.Len(t, f.callsOf("stop", "opensips"), 2, "the job that runs again is stopped again")
		assert.Equal(t, []apps.JobState{
			apps.JobPending, apps.JobStopping, apps.JobStopped, apps.JobStopping, apps.JobStopped,
		}, rec.jobStates("opensips"))
	})
}

func TestStopDatacenter_stopsJobsThatRunAfterTheirStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.addJob("freeswitch", "service", 1, true)
		f.stopDelays["freeswitch"] = 20 * time.Second

		done := background(func() (apps.Result, error) {
			return newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow})
		})

		time.Sleep(10 * time.Second)
		f.runAgain("opensips")
		f.addJob("nginx-vip", "service", 3, true)

		out := <-done
		require.NoError(t, out.err)
		require.Equal(t, []int{3, 1, 3}, stageNumbers(out.res), "the jobs running after the stages get another pass")

		last := out.res.Stages[2]
		assert.Equal(t, apps.JobStopped, jobOf(t, last, "opensips").State)
		assert.Equal(t, apps.JobStopped, jobOf(t, last, "nginx-vip").State)
		assert.True(t, f.isStopped("nginx-vip"))
		assert.Len(t, f.callsOf("stop", "opensips"), 2)
	})
}

func TestStopDatacenter_guardFailureEndsBeforeNextStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.addJob("engine", "service", 2, true)

		guard := func(context.Context) error {
			if f.isStopped("opensips") {
				return errLost
			}

			return nil
		}

		res, err := newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: guard})
		require.ErrorIs(t, err, errLost)
		require.ErrorIs(t, err, apps.ErrGuard)

		require.Equal(t, []int{3, 2}, stageNumbers(res), "the refused stage shows where the stop ended")
		assert.Equal(t, apps.StageSucceeded, res.Stages[0].State)
		assert.Equal(t, apps.StageFailed, res.Stages[1].State)
		assert.Equal(t, apps.JobPending, jobOf(t, res.Stages[1], "engine").State)
		assert.Empty(t, f.callsOf("stop", "engine"), "stage 2 is not started")
	})
}

func TestStopDatacenter_guardRefusesStageWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)

		calls := 0
		guard := func(context.Context) error {
			calls++
			if calls > 1 {
				return errLost
			}

			return nil
		}

		res, err := newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: guard})
		require.ErrorIs(t, err, errLost)
		assert.Zero(t, f.callCount(), "nothing is stopped once the guard refuses")
		require.Len(t, res.Stages, 1)
		assert.Equal(t, apps.StageFailed, res.Stages[0].State)
	})
}

func TestStopDatacenter_invalidStageStopsFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.addJob("engine", "service", 2, true)
		f.addInvalidJob("broken", true)

		res, err := newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow})
		require.NoError(t, err)

		require.Equal(t, []int{3, 2}, stageNumbers(res))
		assert.Equal(t, apps.JobStopped, jobOf(t, res.Stages[0], "broken").State)
		assert.Equal(t, f.firstCall(t, "stop", "opensips"), f.firstCall(t, "stop", "broken"))
	})
}

func TestStopDatacenter_onlyInvalidStages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addInvalidJob("broken", true)

		res, err := newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow})
		require.NoError(t, err)
		assert.Equal(t, []int{1}, stageNumbers(res))
		assert.True(t, f.isStopped("broken"))
	})
}

func TestStopDatacenter_readErrorsAreNotSuccess(t *testing.T) {
	tests := []struct {
		name string
		fail func(f *fakeNomad)
	}{
		{"job_list", func(f *fakeNomad) { f.jobsErr = errDown }},
		{"allocations", func(f *fakeNomad) { f.allocsErr["opensips"] = errDown }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake()
				f.addJob("opensips", "service", 3, true)

				done := background(func() (apps.Result, error) {
					return newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow})
				})

				synctest.Wait()
				f.set(tt.fail)

				out := <-done
				require.ErrorIs(t, out.err, apps.ErrTimeout, "the job is stopped in Nomad, but dcctl could not see it")

				job := jobOf(t, out.res.Stages[0], "opensips")
				assert.Equal(t, apps.JobUnknown, job.State)
				require.ErrorIs(t, job.Err, errDown)
			})
		})
	}
}

func TestStopDatacenter_stopsEvenWhileAllocsAreUnreadable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.allocsErr["opensips"] = errDown

		res, err := newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow})
		require.ErrorIs(t, err, apps.ErrTimeout)
		assert.Len(t, f.callsOf("stop", "opensips"), 1, "a job listed as running is stopped at once")
		assert.Equal(t, apps.JobUnknown, jobOf(t, res.Stages[0], "opensips").State)
	})
}

func TestStopDatacenter_readErrorsAreRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.stopDelays["opensips"] = 50 * time.Second
		f.jobsErr = errDown

		var rec recorder

		done := background(func() (apps.Result, error) {
			return newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow, Progress: rec.record})
		})

		time.Sleep(20 * time.Second)
		f.set(func(f *fakeNomad) { f.jobsErr = nil })

		time.Sleep(20 * time.Second)
		f.set(func(f *fakeNomad) { f.allocsErr["opensips"] = errDown })

		time.Sleep(20 * time.Second)
		f.set(func(f *fakeNomad) { delete(f.allocsErr, "opensips") })

		out := <-done
		require.NoError(t, out.err)
		assert.Contains(t, rec.jobStates("opensips"), apps.JobUnknown)
		assert.Equal(t, apps.JobStopped, jobOf(t, out.res.Stages[0], "opensips").State)
	})
}

func TestStopDatacenter_purgedJobStopsWithItsAllocs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.stopDelays["opensips"] = never

		var rec recorder

		done := background(func() (apps.Result, error) {
			return newApps(t).StopDatacenter(t.Context(), f.dc(), apps.Options{Guard: allow, Progress: rec.record})
		})

		time.Sleep(5 * time.Second)
		f.purge("opensips")
		time.Sleep(10 * time.Second)
		synctest.Wait()

		reports := rec.all()
		require.NotEmpty(t, reports)
		assert.Equal(t, apps.JobStopping, jobOf(t, reports[len(reports)-1].Stage, "opensips").State,
			"a job gone from the list with allocations running is not stopped")

		f.completeAllocs("opensips")

		out := <-done
		require.NoError(t, out.err)

		job := jobOf(t, out.res.Stages[0], "opensips")
		assert.Equal(t, apps.JobStopped, job.State)
		assert.Equal(t, []string{"job is no longer registered"}, job.Warnings)
		assert.Equal(t, []string{"opensips: job is no longer registered"}, out.res.Stages[0].Warnings())
	})
}

func TestStopDatacenter_cancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		f.addJob("opensips", "service", 3, true)
		f.stopDelays["opensips"] = never

		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(5*time.Second, cancel)

		_, err := newApps(t).StopDatacenter(ctx, f.dc(), apps.Options{Guard: allow})
		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, apps.ErrTimeout)
	})
}
