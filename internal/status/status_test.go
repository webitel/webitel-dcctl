package status_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/collect"
	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/operation"
	"github.com/webitel/webitel-dcctl/internal/source"
	"github.com/webitel/webitel-dcctl/internal/source/consul"
	"github.com/webitel/webitel-dcctl/internal/source/nomad"
	"github.com/webitel/webitel-dcctl/internal/source/patroni"
	"github.com/webitel/webitel-dcctl/internal/status"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestBuild_summary(t *testing.T) {
	st := status.Build(warm(), testConfig(), now)

	assert.Equal(t, collect.Instance{Datacenter: dcA, Node: "dcctl-a"}, st.Observer)
	assert.Equal(t, observed, st.ObserveTime)
	assert.Equal(t, 800*time.Millisecond, st.CycleDuration)
	assert.Equal(t, 5*time.Second, st.Interval)
	assert.Equal(t, config.ProfileWarmStandby, st.Profile)
	assert.True(t, st.Initialized)
	assert.Equal(t, dcA, st.DetectedActiveDatacenter)
	require.NotNil(t, st.Effective)
	assert.Equal(t, int64(5), st.Effective.Generation)
	assert.Equal(t, dcA, st.Effective.ActiveDatacenter)
	assert.Equal(t, int64(3), st.Effective.PatroniTimeline)
	assert.Equal(t, []string{dcA, dcB}, []string{st.Datacenters[0].Name, st.Datacenters[1].Name})
}

func TestBuild_voters(t *testing.T) {
	s := warm()
	setVoterState(s, dcB, nil)

	st := status.Build(s, testConfig(), now)

	assert.Equal(t, []status.Voter{
		{
			Name: dcA, Type: status.VoterDatacenter, Datacenter: dcA, Reachable: true, Status: coord.StatusPresent,
			Generation: 5, ActiveDatacenter: dcA, Valid: true,
		},
		{
			Name: dcB, Type: status.VoterDatacenter, Datacenter: dcB, Reachable: true, Status: coord.StatusAbsent,
			Stale: true, KeyMissing: true,
		},
		{
			Name: coord.ArbiterName, Type: status.VoterArbiter, Reachable: true, Status: coord.StatusPresent,
			Generation: 5, ActiveDatacenter: dcA, Valid: true, Initialized: true,
		},
	}, st.Voters)
	assert.Equal(t, status.Quorum{
		Available: true, Mode: status.QuorumQuorum, ReachableCount: 3, RequiredCount: 2, TotalCount: 3,
	}, st.Quorum)
}

func TestBuild_voterStatuses(t *testing.T) {
	tests := []struct {
		name string
		edit func(s *collect.Snapshot)
		want status.Voter
	}{
		{
			name: "unreachable",
			edit: func(s *collect.Snapshot) { voterDown(s, dcB) },
			want: status.Voter{
				Name: dcB, Type: status.VoterDatacenter, Datacenter: dcB, Status: coord.StatusUnreachable,
				Reason: source.ReasonRefused,
			},
		},
		{
			name: "invalid",
			edit: func(s *collect.Snapshot) {
				setVoterState(s, dcB, &consul.KVEntry{Key: kv.StateKey, Value: []byte("{")})
			},
			want: status.Voter{
				Name: dcB, Type: status.VoterDatacenter, Datacenter: dcB, Reachable: true, Status: coord.StatusInvalid,
				Reason: source.ReasonInvalid,
			},
		},
		{
			name: "stale",
			edit: func(s *collect.Snapshot) { setVoterState(s, dcB, stateEntry(4, dcB)) },
			want: status.Voter{
				Name: dcB, Type: status.VoterDatacenter, Datacenter: dcB, Reachable: true, Status: coord.StatusPresent,
				Generation: 4, ActiveDatacenter: dcB, Stale: true,
			},
		},
		{
			name: "consul_without_leader",
			edit: func(s *collect.Snapshot) { s.Voters[1].KV.Data.Meta.KnownLeader = false },
			want: status.Voter{
				Name: dcB, Type: status.VoterDatacenter, Datacenter: dcB, Status: coord.StatusStale,
				Reason: source.ReasonNoLeader, Generation: 5, ActiveDatacenter: dcA,
			},
		},
		{
			name: "consul_without_leader_newer",
			edit: func(s *collect.Snapshot) {
				setVoterState(s, dcB, stateEntry(6, dcB))
				s.Voters[1].KV.Data.Meta.KnownLeader = false
			},
			want: status.Voter{
				Name: dcB, Type: status.VoterDatacenter, Datacenter: dcB, Status: coord.StatusStale,
				Reason: source.ReasonNoLeader, Generation: 6, ActiveDatacenter: dcB,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := warm()
			tt.edit(s)

			assert.Equal(t, tt.want, status.Build(s, testConfig(), now).Voters[1])
		})
	}
}

// A Consul without a leader answers with what it last knew; its record never votes.
func TestBuild_staleReadDoesNotVote(t *testing.T) {
	s := warm()
	setVoterState(s, dcB, stateEntry(6, dcB))
	s.Voters[1].KV.Data.Meta.KnownLeader = false

	st := status.Build(s, testConfig(), now)

	require.NotNil(t, st.Effective)
	assert.Equal(t, int64(5), st.Effective.Generation)
	assert.Equal(t, dcA, st.Effective.ActiveDatacenter)
	assert.Empty(t, st.View.Uncommitted)
	assert.Empty(t, st.View.Undetermined)
	assert.False(t, st.View.Voters[1].Stale, "a stale read is not aligned")
	assert.Equal(t, 2, st.Quorum.ReachableCount)
}

func TestBuild_arbiterVoter(t *testing.T) {
	tests := []struct {
		name    string
		arbiter collect.Source[collect.Arbiter]
		want    status.Voter
	}{
		{
			name:    "uninitialized",
			arbiter: up(collect.Arbiter{}),
			want: status.Voter{
				Name: coord.ArbiterName, Type: status.VoterArbiter, Reachable: true, Status: coord.StatusUninitialized,
			},
		},
		{
			name:    "initialized_without_state",
			arbiter: up(collect.Arbiter{Initialized: true}),
			want: status.Voter{
				Name: coord.ArbiterName, Type: status.VoterArbiter, Reachable: true, Status: coord.StatusUninitialized,
			},
		},
		{
			name:    "unreachable",
			arbiter: unreachable(up(collect.Arbiter{Initialized: true})),
			want: status.Voter{
				Name: coord.ArbiterName, Type: status.VoterArbiter, Status: coord.StatusUnreachable,
				Reason: source.ReasonRefused,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := warm()
			s.Arbiter = &tt.arbiter

			st := status.Build(s, testConfig(), now)
			assert.Equal(t, tt.want, st.Voters[2])
			assert.Equal(t, 2, st.Quorum.ReachableCount, "an arbiter that does not vote is not counted")
		})
	}
}

func TestBuild_stretchVoter(t *testing.T) {
	st := status.Build(stretch(), testConfig(), now)

	require.Len(t, st.Voters, 1)
	assert.Equal(t, coord.StretchName, st.Voters[0].Name)
	assert.Equal(t, status.VoterDatacenter, st.Voters[0].Type)
	assert.Empty(t, st.Voters[0].Datacenter)
	assert.Equal(t, status.Quorum{
		Available: true, Mode: status.QuorumQuorum, ReachableCount: 1, RequiredCount: 1, TotalCount: 1,
	}, st.Quorum)
}

// A record read from a Consul without a leader does not vote, yet it shows the state
// exists.
func TestBuild_initializedByVoterWithoutLeader(t *testing.T) {
	s := stretch()
	s.Voters[0].KV.Data.Meta.KnownLeader = false

	st := status.Build(s, testConfig(), now)

	assert.True(t, st.Initialized)
	assert.False(t, st.View.Initialized)
	assert.Nil(t, st.Effective)
	assert.False(t, st.Quorum.Available, "no quorum without a Consul leader")
	assert.Equal(t, status.QuorumForcedOnly, st.Quorum.Mode)
}

// A key missing in one voter is an alarm only once the state exists somewhere.
func TestBuild_keyMissingOnlyWhenInitialized(t *testing.T) {
	s := warm()
	uninitialized(s)

	for _, v := range status.Build(s, testConfig(), now).Voters {
		assert.False(t, v.KeyMissing, v.Name)
	}
}

func opEntry(t *testing.T, name string, state dcctlv1.Operation_State, created time.Time) *consul.KVEntry {
	t.Helper()

	b, err := kv.EncodeProto(&dcctlv1.Operation{
		Name: name, State: state, CreateTime: timestamppb.New(created), UpdateTime: timestamppb.New(created),
		Leader: &dcctlv1.Instance{Datacenter: dcB},
	})
	require.NoError(t, err)

	return &consul.KVEntry{Key: kv.OpKey, Value: b}
}

func TestBuild_operation(t *testing.T) {
	t.Run("running", func(t *testing.T) {
		s := warm()
		s.Voters[0].KV.Data.Op = opEntry(t, "operations/old", dcctlv1.Operation_SUCCEEDED, lost)
		s.Voters[1].KV.Data.Op = opEntry(t, "operations/new", dcctlv1.Operation_RUNNING, observed)

		op := status.Build(s, testConfig(), now).Operation
		require.NotNil(t, op)
		assert.Equal(t, "operations/new", op.GetName())
	})

	t.Run("finished_in_another_copy", func(t *testing.T) {
		s := warm()
		s.Voters[0].KV.Data.Op = opEntry(t, "operations/x", dcctlv1.Operation_RUNNING, lost)
		s.Voters[1].KV.Data.Op = opEntry(t, "operations/x", dcctlv1.Operation_SUCCEEDED, lost)

		assert.Nil(t, status.Build(s, testConfig(), now).Operation)
	})

	// The leader's datacenter dc_a missed the last changes: the copy with the
	// higher revision is the operation, as every reader picks it.
	t.Run("higher_revision_over_leader_copy", func(t *testing.T) {
		behind := &dcctlv1.Operation{
			Name: "operations/x", State: dcctlv1.Operation_INTERRUPTED, Revision: 6,
			Leader: &dcctlv1.Instance{Datacenter: "datacenters/" + dcA}, UpdateTime: timestamppb.New(observed),
		}
		ahead := proto.CloneOf(behind)
		ahead.Revision, ahead.UpdateTime = 8, timestamppb.New(lost)

		s := warm()

		for i, op := range []*dcctlv1.Operation{behind, ahead} {
			b, err := kv.EncodeProto(op)
			require.NoError(t, err)

			s.Voters[i].KV.Data.Op = &consul.KVEntry{Key: kv.OpKey, Value: b}
		}

		st := status.Build(s, testConfig(), now)
		require.NotNil(t, st.Operation)
		assert.Equal(t, int64(8), st.Operation.GetRevision())
		assert.Equal(t, operation.Etag(ahead), operation.Etag(st.Operation))
	})

	t.Run("none", func(t *testing.T) {
		st := status.Build(warm(), testConfig(), now)
		assert.Nil(t, st.Operation)
		assert.Nil(t, status.Operations(warm()).Blocking())
	})

	t.Run("invalid_copy", func(t *testing.T) {
		s := warm()
		s.Voters[1].KV.Data.Op = &consul.KVEntry{Key: kv.OpKey, Value: []byte("{")}

		st := status.Build(s, testConfig(), now)
		assert.Nil(t, st.Operation)

		blocking := status.Operations(s).Blocking()
		require.NotNil(t, blocking)
		assert.Equal(t, dcB, blocking.Name)
		assert.Equal(t, coord.StatusInvalid, blocking.Status)
	})
}

func TestConfigFrom(t *testing.T) {
	cfg := &config.Serve{
		Consul:  config.Consul{NodeMetaKey: "dc"},
		Apps:    config.Apps{MinHealthyTime: time.Minute},
		Patroni: config.Patroni{PlannedMaxLagBytes: 42},
		Status: config.Status{
			Interval: 5 * time.Second, RabbitMQService: "rabbitmq-{datacenter}", InfoServices: []string{"engine"},
		},
	}

	assert.Equal(t, status.Config{
		Interval: 5 * time.Second, NodeMetaKey: "dc", MinHealthyTime: time.Minute, PlannedMaxLagBytes: 42,
		RabbitMQService: "rabbitmq-{datacenter}", InfoServices: []string{"engine"},
	}, status.ConfigFrom(cfg))
}

// with returns a snapshot built by base and changed by fn.
func with(base func() *collect.Snapshot, fn func(s *collect.Snapshot)) func() *collect.Snapshot {
	return func() *collect.Snapshot {
		s := base()
		fn(s)

		return s
	}
}

func setVoterState(s *collect.Snapshot, dc string, state *consul.KVEntry) {
	for i := range s.Voters {
		if s.Voters[i].Datacenter == dc {
			s.Voters[i].KV.Data.State = state
		}
	}
}

func voterDown(s *collect.Snapshot, dc string) {
	for i := range s.Voters {
		if s.Voters[i].Datacenter == dc {
			s.Voters[i].KV = unreachable(s.Voters[i].KV)
		}
	}
}

func dcOf(s *collect.Snapshot, name string) *collect.Datacenter {
	d, ok := s.Datacenter(name)
	if !ok {
		panic("no datacenter " + name)
	}

	return d
}

func allSourcesDown(s *collect.Snapshot, dc string) {
	d := dcOf(s, dc)
	d.Services = unreachable(d.Services)
	d.Nomad = unreachable(d.Nomad)

	cl, _ := s.ClusterOf(dc)
	cl.Patroni = unreachable(cl.Patroni)
}

func startEngine(s *collect.Snapshot, dc string) {
	d := dcOf(s, dc)
	n := d.Nomad.Data
	n.Managed = append([]nomad.Job(nil), n.Managed...)
	n.Managed[0].Stop = false
	n.Allocs = map[string][]nomad.Alloc{"engine": {healthyAlloc("engine", "n1")}}
	d.Nomad.Data = n
}

func promote(s *collect.Snapshot, dc, name string) {
	editPatroni(s, dc, func(p *collect.Patroni) {
		m := memberNamed(p, name)
		m.Role = patroni.ClusterRoleLeader
		m.State = "running"
		m.Probe = probe(patroni.RolePrimary, "running", "", patroni.Xlog{Location: i64(4950)})
	})
}

func uninitialized(s *collect.Snapshot) {
	for i := range s.Voters {
		s.Voters[i].KV.Data.State = nil
		s.Voters[i].KV.Data.Lease = nil
	}

	s.Arbiter.Data = collect.Arbiter{}
}

func TestBuild_state(t *testing.T) {
	tests := []struct {
		name    string
		snap    func() *collect.Snapshot
		dc      string
		want    status.State
		skipped []status.State
	}{
		{name: "active", snap: warm, dc: dcA, want: status.StateActive},
		{name: "standby", snap: warm, dc: dcB, want: status.StateStandby},
		{
			name: "unreachable",
			snap: with(warm, func(s *collect.Snapshot) { allSourcesDown(s, dcB) }),
			dc:   dcB, want: status.StateUnreachable,
		},
		{
			name: "unreachable_before_active",
			snap: with(warm, func(s *collect.Snapshot) { allSourcesDown(s, dcA) }),
			dc:   dcA, want: status.StateUnreachable,
		},
		{
			name: "one_source_left_is_reachable",
			snap: with(warm, func(s *collect.Snapshot) {
				allSourcesDown(s, dcB)
				dcOf(s, dcB).Nomad.Reachable = true
			}),
			dc: dcB, want: status.StateStandby, skipped: []status.State{status.StateDBSplit},
		},
		{
			name: "uninitialized",
			snap: with(warm, uninitialized),
			dc:   dcA, want: status.StateUninitialized,
		},
		{
			name: "uninitialized_unknown_with_a_voter_unreachable",
			snap: with(warm, func(s *collect.Snapshot) {
				uninitialized(s)
				voterDown(s, dcB)
			}),
			dc: dcA, want: status.StateUndetermined, skipped: []status.State{status.StateUninitialized},
		},
		{
			name: "split_brain",
			snap: with(warm, func(s *collect.Snapshot) { startEngine(s, dcB) }),
			dc:   dcB, want: status.StateSplitBrain,
		},
		{
			name: "split_brain_skipped_without_nomad",
			snap: with(warm, func(s *collect.Snapshot) {
				startEngine(s, dcB)
				d := dcOf(s, dcB)
				d.Nomad = unreachable(d.Nomad)
			}),
			dc: dcB, want: status.StateStandby, skipped: []status.State{status.StateSplitBrain},
		},
		{
			name: "split_brain_while_stopping",
			snap: with(warm, func(s *collect.Snapshot) {
				d := dcOf(s, dcB)
				n := d.Nomad.Data
				n.Allocs = map[string][]nomad.Alloc{"engine": {healthyAlloc("engine", "n1")}}
				d.Nomad.Data = n
			}),
			dc: dcB, want: status.StateSplitBrain,
		},
		{
			name: "db_split",
			snap: with(warm, func(s *collect.Snapshot) { promote(s, dcB, "pg-b1") }),
			dc:   dcB, want: status.StateDBSplit,
		},
		{
			name: "db_split_skipped_without_patroni",
			snap: with(warm, func(s *collect.Snapshot) {
				promote(s, dcB, "pg-b1")
				cl, _ := s.ClusterOf(dcB)
				cl.Patroni = unreachable(cl.Patroni)
			}),
			dc: dcB, want: status.StateStandby, skipped: []status.State{status.StateDBSplit},
		},
		{
			name: "no_db_split_in_stretch",
			snap: with(stretch, func(s *collect.Snapshot) {
				editPatroni(s, dcB, func(p *collect.Patroni) {
					memberNamed(p, "pg-1").Role = patroni.ClusterRoleReplica
					memberNamed(p, "pg-3").Role = patroni.ClusterRoleLeader
					p.Leader = "pg-3"
				})
			}),
			dc: dcB, want: status.StateStandby,
		},
		{
			name: "stale",
			snap: with(warm, func(s *collect.Snapshot) { setVoterState(s, dcB, stateEntry(4, dcA)) }),
			dc:   dcB, want: status.StateStale,
		},
		{
			name: "stale_skipped_without_the_voter",
			snap: with(warm, func(s *collect.Snapshot) {
				setVoterState(s, dcB, stateEntry(4, dcA))
				voterDown(s, dcB)
			}),
			dc: dcB, want: status.StateStandby, skipped: []status.State{status.StateStale},
		},
		{
			name: "missing_key_is_stale",
			snap: with(warm, func(s *collect.Snapshot) { setVoterState(s, dcB, nil) }),
			dc:   dcB, want: status.StateStale,
		},
		{
			name: "needs_recovery",
			snap: with(warm, func(s *collect.Snapshot) {
				setVoterState(s, dcA, stateEntry(5, dcA, dcB))
				setVoterState(s, dcB, stateEntry(5, dcA, dcB))
			}),
			dc: dcB, want: status.StateNeedsRecovery,
		},
		{
			name: "conflict_is_undetermined",
			snap: with(warm, func(s *collect.Snapshot) {
				forced := func(active string) *consul.KVEntry {
					e := stateEntry(6, active)
					e.Value = []byte(`{"generation":6,"active_datacenter":"` + active + `","forced":true}`)

					return e
				}
				setVoterState(s, dcA, forced(dcA))
				setVoterState(s, dcB, forced(dcB))
			}),
			dc: dcA, want: status.StateUndetermined,
		},
		{
			name: "record_without_majority_is_undetermined",
			snap: with(warm, func(s *collect.Snapshot) {
				setVoterState(s, dcA, stateEntry(6, dcB))
				voterDown(s, dcB)
			}),
			dc: dcB, want: status.StateUndetermined,
		},
		{
			name: "stretch_active",
			snap: stretch,
			dc:   dcA, want: status.StateActive,
		},
		{
			name: "stretch_standby",
			snap: stretch,
			dc:   dcB, want: status.StateStandby,
		},
		{
			name: "stretch_consul_without_leader_is_undetermined",
			snap: with(stretch, func(s *collect.Snapshot) { s.Voters[0].KV.Data.Meta.KnownLeader = false }),
			dc:   dcA, want: status.StateUndetermined,
		},
		{
			name: "forced_below_an_undetermined_other_active_is_undetermined",
			snap: forcedBelowUndetermined(dcA),
			dc:   dcA, want: status.StateUndetermined,
		},
		{
			name: "forced_below_an_undetermined_other_active_is_undetermined_for_the_forced",
			snap: forcedBelowUndetermined(dcA),
			dc:   dcB, want: status.StateUndetermined,
		},
		{
			name: "forced_below_an_undetermined_same_active",
			snap: forcedBelowUndetermined(dcB),
			dc:   dcB, want: status.StateActive,
		},
		{
			name: "forced_seen_alone_is_undetermined_for_its_active",
			snap: forcedSeenAlone,
			dc:   dcA, want: status.StateUndetermined,
		},
		{
			name: "forced_seen_alone_is_undetermined_for_the_other",
			snap: forcedSeenAlone,
			dc:   dcB, want: status.StateUndetermined,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := status.Build(tt.snap(), testConfig(), now)

			d := datacenter(t, st, tt.dc)
			assert.Equal(t, tt.want, d.State)
			assert.Equal(t, tt.skipped, d.Skipped)
		})
	}
}

// forcedBelowUndetermined: dc_b failed over in forced mode to generation 6, then a
// return to active wrote generation 7 to the arbiter, and the KV of dc_a, which may
// hold 7 as well, does not answer.
func forcedBelowUndetermined(active string) func() *collect.Snapshot {
	return with(warm, func(s *collect.Snapshot) {
		forced := stateEntry(6, dcB)
		forced.Value = []byte(`{"generation":6,"active_datacenter":"dc_b","forced":true}`)
		setVoterState(s, dcB, forced)
		voterDown(s, dcA)
		s.Arbiter.Data.State = arbiterRecord(kv.State{Generation: 7, ActiveDatacenter: active})
	})
}

// forcedSeenAlone: only the KV of dc_b answers, with a forced generation 5 that names
// dc_a; the KV of dc_a and the arbiter, a majority, may hold a newer one.
func forcedSeenAlone() *collect.Snapshot {
	return with(warm, func(s *collect.Snapshot) {
		forced := stateEntry(5, dcA)
		forced.Value = []byte(`{"generation":5,"active_datacenter":"dc_a","forced":true}`)
		setVoterState(s, dcB, forced)
		voterDown(s, dcA)
		s.Arbiter = new(unreachable(*s.Arbiter))
	})()
}

func TestBuild_needsRecoveryUnderHigherState(t *testing.T) {
	s := warm()
	setVoterState(s, dcA, stateEntry(5, dcA, dcB))
	setVoterState(s, dcB, stateEntry(5, dcA, dcB))
	startEngine(s, dcB)

	d := datacenter(t, status.Build(s, testConfig(), now), dcB)
	assert.Equal(t, status.StateSplitBrain, d.State)
	assert.True(t, d.NeedsRecovery)
}

// An effective state that cannot be told never names an active or standby
// datacenter, and nothing derived from a role is reported as fine.
func TestBuild_undeterminedNeverGuesses(t *testing.T) {
	snaps := map[string]*collect.Snapshot{
		"majority_unreachable": with(warm, func(s *collect.Snapshot) {
			voterDown(s, dcB)
			s.Arbiter = new(unreachable(*s.Arbiter))
		})(),
		"stretch_no_leader":         with(stretch, func(s *collect.Snapshot) { s.Voters[0].KV.Data.Meta.KnownLeader = false })(),
		"forced_below_undetermined": forcedBelowUndetermined(dcA)(),
		"forced_seen_alone":         forcedSeenAlone(),
	}

	for name, snap := range snaps {
		t.Run(name, func(t *testing.T) {
			st := status.Build(snap, testConfig(), now)

			assert.Nil(t, st.Effective)

			for _, d := range st.Datacenters {
				assert.Equal(t, status.StateUndetermined, d.State, d.Name)
				assert.Equal(t, status.HealthUnknown, d.Health, d.Name)
				assert.Contains(t, d.HealthReasons, status.ReasonRoleUndetermined, d.Name)
			}
		})
	}
}

// withEndpoints sets the servers that answered the sources of dc.
func withEndpoints(s *collect.Snapshot, dc, consulAddr, nomadURL, patroniURL string) {
	d := dcOf(s, dc)
	d.Services.Data.Meta.Endpoint = consulAddr
	d.Nomad.Data.Endpoint = nomadURL

	cl, _ := s.ClusterOf(dc)
	cl.Patroni.Data.Endpoint = patroniURL
}
