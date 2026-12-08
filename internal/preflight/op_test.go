package preflight

import (
	"cmp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/collect"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/preflight/answer"
	"github.com/webitel/webitel-dcctl/internal/source/consul"
	"github.com/webitel/webitel-dcctl/internal/source/patroni"
	"github.com/webitel/webitel-dcctl/internal/status"
)

func opWithSteps(st dcctlv1.Operation_State, steps ...*dcctlv1.Operation_Step) *dcctlv1.Operation {
	op := operation("op-2", st, dcB, dcB)
	op.Steps = steps

	return op
}

func step(t dcctlv1.Operation_Step_Type, st dcctlv1.Operation_Step_State, pointOfNoReturn bool) *dcctlv1.Operation_Step {
	return &dcctlv1.Operation_Step{Type: t, State: st, PointOfNoReturn: pointOfNoReturn}
}

// The checks of a resume judge the copy every reader picks, see
// [coord.OpView.Of]: the higher revision, not the copy in the KV of the
// leader's datacenter, which missed the last changes.
func TestOperationOfCopies(t *testing.T) {
	behind := operation("op-2", dcctlv1.Operation_INTERRUPTED, dcA, dcB)
	behind.Revision, behind.UpdateTime = 6, timestamppb.New(lost.Add(time.Hour))

	ahead := operation("op-2", dcctlv1.Operation_INTERRUPTED, dcA, dcB)
	ahead.Revision = 8

	s := warm()
	setOp(t, s, ahead)

	b, err := kv.EncodeProto(behind)
	require.NoError(t, err)

	s.Voters[0].KV.Data.Op.Value = b

	in := &Input{Action: Resume, Params: Params{Operation: "op-2"}, Snapshot: s}

	got := in.operation()
	require.NotNil(t, got)
	assert.Equal(t, int64(8), got.GetRevision())
	assert.True(t, proto.Equal(status.Operations(s).Of("operations/op-2").Operation, got))
}

func TestOpInterrupted(t *testing.T) {
	p := Params{Operation: "op-2"}

	runCases(t, (*Input).opInterrupted, []caseOf{
		{name: "interrupted", snap: withOp(operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB), nil), action: Resume, params: p, want: check.Pass},
		{name: "running", snap: withOp(operation("op-2", dcctlv1.Operation_RUNNING, dcB, dcB), nil), action: Resume, params: p, want: check.Fail},
		{name: "finished_in_one_copy", snap: func(t *testing.T) *collect.Snapshot {
			t.Helper()

			s := withOp(operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB), nil)(t)
			b, err := kv.EncodeProto(operation("op-2", dcctlv1.Operation_ABANDONED, dcB, dcB))
			require.NoError(t, err)

			s.Voters[0].KV.Data.Op.Value = b

			return s
		}, action: Abandon, params: p, want: check.Fail},
		{name: "other_operation", snap: withOp(operation("op-3", dcctlv1.Operation_INTERRUPTED, dcB, dcB), nil), action: Resume, params: p, want: check.Fail},
		{name: "no_kv_answers", snap: withOp(operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB), func(s *collect.Snapshot) {
			for i := range s.Voters {
				s.Voters[i].KV = down[collect.KV]()
			}
		}), action: Resume, params: p, want: check.Fail},
	})
}

func TestOpInterrupted_facts(t *testing.T) {
	p := Params{Operation: "op-2"}

	tests := []struct {
		name string
		snap func(t *testing.T) *collect.Snapshot
		want map[string]any
	}{
		{
			name: "running",
			snap: withOp(operation("op-2", dcctlv1.Operation_RUNNING, dcB, dcB), nil),
			want: map[string]any{"operation": "operations/op-2", "state": "RUNNING"},
		},
		{
			name: "interrupted",
			snap: withOp(operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB), nil),
			want: map[string]any{"operation": "operations/op-2", "state": "INTERRUPTED"},
		},
		{
			name: "finished",
			snap: withOp(operation("op-2", dcctlv1.Operation_SUCCEEDED, dcB, dcB), nil),
			want: map[string]any{"operation": "operations/op-2", "state": "SUCCEEDED", "kv": dcA},
		},
		{
			name: "not_found",
			snap: snap(nil),
			want: map[string]any{"operation": "operations/op-2", "found": false},
		},
		{
			name: "not_found_where_kv_answers",
			snap: snap(func(s *collect.Snapshot) { s.Voters[1].KV = down[collect.KV]() }),
			want: map[string]any{"operation": "operations/op-2", "unreachable": []any{dcB}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newInput(tt.snap(t), Resume, p).opInterrupted()

			assert.Equal(t, tt.want, c.Facts, c.Detail)
			requireStruct(t, c)
		})
	}
}

func TestPointOfNoReturn(t *testing.T) {
	p := Params{Operation: "op-2"}
	before := opWithSteps(dcctlv1.Operation_INTERRUPTED,
		step(dcctlv1.Operation_Step_PATRONI_DEMOTE, dcctlv1.Operation_Step_SUCCEEDED, false),
		step(dcctlv1.Operation_Step_PATRONI_PROMOTE, dcctlv1.Operation_Step_PENDING, true))
	after := opWithSteps(dcctlv1.Operation_INTERRUPTED,
		step(dcctlv1.Operation_Step_PATRONI_DEMOTE, dcctlv1.Operation_Step_SUCCEEDED, false),
		step(dcctlv1.Operation_Step_PATRONI_PROMOTE, dcctlv1.Operation_Step_RUNNING, true))

	runCases(t, (*Input).pointOfNoReturn, []caseOf{
		{name: "before", snap: withOp(before, nil), action: Abandon, params: p, want: check.Pass},
		{name: "maybe_passed", snap: withOp(after, nil), action: Abandon, params: p, want: check.Warn},
		{name: "not_found", snap: snap(nil), action: Abandon, params: p, want: check.Warn},
		{
			name: "failed_step", snap: withOp(opWithSteps(dcctlv1.Operation_INTERRUPTED,
				step(dcctlv1.Operation_Step_PATRONI_PROMOTE, dcctlv1.Operation_Step_FAILED, true)), nil),
			action: Abandon, params: p, want: check.Warn,
		},
		{
			name: "unknown_step_state", snap: withOp(opWithSteps(dcctlv1.Operation_INTERRUPTED,
				step(dcctlv1.Operation_Step_PATRONI_PROMOTE, dcctlv1.Operation_Step_STATE_UNSPECIFIED, true)), nil),
			action: Abandon, params: p, want: check.Warn,
		},
		{
			name: "skipped_step", snap: withOp(opWithSteps(dcctlv1.Operation_INTERRUPTED,
				step(dcctlv1.Operation_Step_PATRONI_PROMOTE, dcctlv1.Operation_Step_SKIPPED, true)), nil),
			action: Abandon, params: p, want: check.Pass,
		},
	})
}

func TestResolve(t *testing.T) {
	runCases(t, (*Input).resolveConflict, []caseOf{
		{name: "conflict", snap: snap(conflict), action: Resolve, want: check.Pass},
		{name: "no_conflict", snap: snap(nil), action: Resolve, want: check.Fail},
		{name: "no_voter_answers", snap: snap(func(s *collect.Snapshot) {
			for i := range s.Voters {
				s.Voters[i].KV = down[collect.KV]()
			}

			s.Arbiter = new(down[collect.Arbiter]())
		}), action: Resolve, want: check.Fail},
	})

	runCases(t, (*Input).resolveWinner, []caseOf{
		{name: "winner_of_a_record", snap: snap(conflict), action: Resolve, want: check.Pass},
		{name: "winner_of_no_record", snap: snap(func(s *collect.Snapshot) {
			conflict(s)
			withC(s, 4900)
		}), action: Resolve, params: Params{Datacenter: dcC}, want: check.Fail},
	})

	c := newInput(snap(conflict)(t), Resolve, Params{Datacenter: dcB}).resolveWinner()
	assert.Equal(t, map[string]any{dcA: "primary", dcB: "standby_leader"}, c.Facts["roles"])
}

func uninitialized(s *collect.Snapshot) {
	for i := range s.Voters {
		s.Voters[i].KV.Data.State = nil
	}

	s.Arbiter = new(up(collect.Arbiter{}))
}

func TestInit(t *testing.T) {
	a := Params{Datacenter: dcA}

	runCases(t, (*Input).initStateAbsent, []caseOf{
		{name: "absent", snap: snap(uninitialized), action: Init, params: a, want: check.Pass},
		{name: "present", snap: snap(nil), action: Init, params: a, want: check.Fail},
		{name: "kv_unreachable", snap: snap(func(s *collect.Snapshot) {
			uninitialized(s)
			s.Voters[1].KV = down[collect.KV]()
		}), action: Init, params: a, want: check.Fail},
		{name: "arbiter_holds_state", snap: snap(func(s *collect.Snapshot) {
			uninitialized(s)
			s.Arbiter = new(up(collect.Arbiter{Initialized: true}))
		}), action: Init, params: a, want: check.Fail},
		{name: "arbiter_unreachable", snap: snap(func(s *collect.Snapshot) {
			uninitialized(s)
			s.Arbiter = new(down[collect.Arbiter]())
		}), action: Init, params: a, want: check.Fail},
		{name: "no_arbiter", snap: snap(func(s *collect.Snapshot) {
			uninitialized(s)
			s.Arbiter = nil
		}), action: Init, params: a, want: check.Pass},
		{name: "stretch", snap: stretchSnap(func(s *collect.Snapshot) {
			for i := range s.Voters {
				s.Voters[i].KV.Data.State = nil
			}
		}), action: Init, params: a, want: check.Pass},
	})

	runCases(t, (*Input).initAllReachable, []caseOf{
		{name: "all", snap: snap(uninitialized), action: Init, params: a, want: check.Pass},
		{name: "one_down", snap: snap(func(s *collect.Snapshot) { s.Voters[1].KV = down[collect.KV]() }), action: Init, params: a, want: check.Fail},
		{name: "without_leader", snap: snap(func(s *collect.Snapshot) { s.Voters[1].KV.Data.Meta.KnownLeader = false }), action: Init, params: a, want: check.Fail},
	})

	runCases(t, (*Input).initActiveValid, []caseOf{
		{name: "configured", snap: snap(uninitialized), action: Init, params: a, want: check.Pass},
		{name: "unknown", snap: snap(uninitialized), action: Init, params: Params{Datacenter: "dc_x"}, want: check.Fail},
	})

	runCases(t, (*Input).initActiveHasPrimary, []caseOf{
		{name: "primary_there", snap: snap(uninitialized), action: Init, params: a, want: check.Pass},
		{name: "primary_elsewhere", snap: snap(uninitialized), action: Init, params: Params{Datacenter: dcB}, want: check.Fail},
		{name: "a_cluster_does_not_answer", snap: snap(func(s *collect.Snapshot) {
			uninitialized(s)
			cutPatroni(s, dcB)
		}), action: Init, params: a, want: check.Fail},
	})
}

func TestArbiter(t *testing.T) {
	empty := func(s *collect.Snapshot) { s.Arbiter = new(up(collect.Arbiter{})) }

	runCases(t, (*Input).arbiterReachable, []caseOf{
		{name: "answers", snap: snap(nil), action: ArbiterInit, want: check.Pass},
		{name: "down", snap: snap(func(s *collect.Snapshot) { s.Arbiter = new(down[collect.Arbiter]()) }), action: ArbiterInit, want: check.Fail},
		{name: "not_configured", snap: snap(func(s *collect.Snapshot) { s.Arbiter = nil }), action: ArbiterInit, want: check.Fail},
	})

	runCases(t, (*Input).arbiterEmpty, []caseOf{
		{name: "empty", snap: snap(empty), action: ArbiterInit, want: check.Pass},
		{name: "initialized", snap: snap(nil), action: ArbiterInit, want: check.Fail},
		{name: "down", snap: snap(func(s *collect.Snapshot) { s.Arbiter = new(down[collect.Arbiter]()) }), action: ArbiterInit, want: check.Fail},
	})

	runCases(t, (*Input).arbiterStatesEqual, []caseOf{
		{name: "equal", snap: snap(empty), action: ArbiterInit, want: check.Pass},
		{name: "different_generation", snap: snap(func(s *collect.Snapshot) {
			empty(s)
			s.Voters[1] = kvVoter(dcB, state(4, dcA))
		}), action: ArbiterInit, want: check.Fail},
		{name: "different_needs_recovery", snap: snap(func(s *collect.Snapshot) {
			empty(s)
			s.Voters[1] = kvVoter(dcB, state(5, dcA, dcB))
		}), action: ArbiterInit, want: check.Fail},
		{name: "kv_unreachable", snap: snap(func(s *collect.Snapshot) {
			empty(s)
			s.Voters[1].KV = down[collect.KV]()
		}), action: ArbiterInit, want: check.Fail},
		{name: "absent", snap: snap(func(s *collect.Snapshot) {
			empty(s)
			uninitialized(s)
		}), action: ArbiterInit, want: check.Fail},
	})
}

func TestVerifyPatroni(t *testing.T) {
	eval := func(dc string) func(in *Input) check.Check {
		return func(in *Input) check.Check { return find(t, in.verifyPatroni(), check.VerifyPatroni, dc) }
	}

	runCases(t, eval(dcA), []caseOf{
		{name: "active_primary", snap: snap(nil), action: Verify, want: check.Pass},
		{name: "active_not_primary", snap: snap(func(s *collect.Snapshot) {
			editPatroni(s, dcA, func(p *collect.Patroni) { memberNamed(p, "pg-a1").Role = patroni.ClusterRoleStandbyLeader })
		}), action: Verify, want: check.Fail},
	})

	runCases(t, eval(dcB), []caseOf{
		{name: "standby_follows", snap: snap(nil), action: Verify, want: check.Pass},
		{name: "standby_not_streaming", snap: snap(func(s *collect.Snapshot) {
			editProbe(s, dcB, "pg-dc_b-1", func(p *patroni.State) { p.ReplicationState = "stopped" })
		}), action: Verify, want: check.Fail},
		{name: "standby_unreachable_warns", snap: snap(func(s *collect.Snapshot) { cutPatroni(s, dcB) }), action: Verify, want: check.Warn},
	})

	runCases(t, eval(""), []caseOf{
		{name: "stretch_leader_in_active", snap: stretchSnap(nil), action: Verify, want: check.Pass},
		{name: "active_not_known", snap: snap(conflict), action: Verify, want: check.Fail},
	})
}

func TestVerifyJobs(t *testing.T) {
	eval := func(dc string) func(in *Input) check.Check {
		return func(in *Input) check.Check { return find(t, in.verifyJobs(), check.VerifyJobs, dc) }
	}

	runCases(t, eval(dcA), []caseOf{
		{name: "active_healthy", snap: snap(nil), action: Verify, want: check.Pass},
		{name: "active_stopped", snap: snap(func(s *collect.Snapshot) {
			d, _ := s.Datacenter(dcA)
			d.Nomad = up(stoppedNomad())
		}), action: Verify, want: check.Fail},
	})

	runCases(t, eval(dcB), []caseOf{
		{name: "standby_stopped", snap: snap(nil), action: Verify, want: check.Pass},
		{name: "standby_running", snap: snap(func(s *collect.Snapshot) {
			d, _ := s.Datacenter(dcB)
			d.Nomad = up(runningNomad())
		}), action: Verify, want: check.Fail},
		{name: "standby_unreachable_warns", snap: snap(func(s *collect.Snapshot) { cutNomad(s, dcB) }), action: Verify, want: check.Warn},
	})
}

func TestVerifyState(t *testing.T) {
	runCases(t, (*Input).verifyState, []caseOf{
		{name: "everywhere", snap: snap(nil), action: Verify, want: check.Pass},
		{name: "voter_behind", snap: snap(func(s *collect.Snapshot) { s.Voters[1] = kvVoter(dcB, state(4, dcA)) }), action: Verify, want: check.Fail},
		{name: "unreachable_voter_is_not_required", snap: snap(func(s *collect.Snapshot) { s.Voters[1].KV = down[collect.KV]() }), action: Verify, want: check.Pass},
		{name: "forced_without_majority", snap: snap(func(s *collect.Snapshot) {
			f := state(6, dcB)
			f.Forced = true
			s.Voters[1] = kvVoter(dcB, f)
			s.Voters[0].KV = down[collect.KV]()
			s.Arbiter = new(down[collect.Arbiter]())
		}), action: Verify, want: check.Fail},
		{name: "no_effective_state", snap: snap(conflict), action: Verify, want: check.Fail},
	})
}

// The record of a resolve or an initialization is never reverted by an abandon: the
// abandon is refused while voters hold it, unless an initialization committed it, and
// needs the voters that may hold it unseen confirmed lost.
func TestAbandonable(t *testing.T) {
	present := func(name string, s kv.State) coord.VoterState {
		return coord.PresentState(name, coord.KindKV, entry(kv.StateKey, s).Value, 42)
	}
	absent := func(name string) coord.VoterState {
		return coord.VoterState{Name: name, Kind: coord.KindKV, Status: coord.StatusAbsent}
	}
	down := func(name string) coord.VoterState {
		return coord.VoterState{Name: name, Kind: coord.KindKV, Status: coord.StatusUnreachable, Err: errDown}
	}

	a, b := state(6, dcA), state(6, dcB)
	a.Forced, b.Forced = true, true
	resolved := kv.State{Generation: 7, ActiveDatacenter: dcB, OpID: "op-r"}
	first := kv.State{Generation: 1, ActiveDatacenter: dcA, OpID: "op-i"}

	resolve := &dcctlv1.Operation{
		Name: "operations/op-r", Type: dcctlv1.Operation_RESOLVE_CONFLICT, Target: "datacenters/" + dcB,
		PreviousGeneration: 6, NewGeneration: 7,
	}
	initialize := &dcctlv1.Operation{
		Name: "operations/op-i", Type: dcctlv1.Operation_INITIALIZE, Target: "datacenters/" + dcA,
		NewGeneration: 1,
	}

	tests := []struct {
		name   string
		op     *dcctlv1.Operation
		voters []coord.VoterState
		want   check.Result
		effect check.Effect
	}{
		{name: "resolve not written", op: resolve, voters: []coord.VoterState{present(dcA, a), present(dcB, b)}, want: check.Pass},
		{name: "resolve written in part", op: resolve, voters: []coord.VoterState{present(dcA, a), present(dcB, resolved)}, want: check.Fail},
		{name: "init not written", op: initialize, voters: []coord.VoterState{absent(dcA), absent(dcB)}, want: check.Pass},
		{name: "init written in part", op: initialize, voters: []coord.VoterState{present(dcA, first), absent(dcB)}, want: check.Fail},
		{name: "init committed", op: initialize, voters: []coord.VoterState{present(dcA, first), present(dcB, first)}, want: check.Pass},
		{
			name: "resolve may be held where not read", op: resolve,
			voters: []coord.VoterState{present(dcA, a), present(dcB, b), down(dcC)}, want: check.Fail, effect: check.Confirm,
		},
		{
			name: "resolve may be held where the key is lost", op: resolve,
			voters: []coord.VoterState{present(dcA, a), present(dcB, b), absent(dcC)}, want: check.Fail, effect: check.Confirm,
		},
		{
			name: "resolve held while another does not answer", op: resolve,
			voters: []coord.VoterState{present(dcA, a), present(dcB, resolved), down(dcC)}, want: check.Fail,
		},
		{
			name: "init may be held where not read", op: initialize,
			voters: []coord.VoterState{absent(dcA), down(dcB)}, want: check.Fail, effect: check.Confirm,
		},
		{
			name: "init held while another does not answer", op: initialize,
			voters: []coord.VoterState{present(dcA, first), absent(dcB), down(dcC)}, want: check.Fail,
		},
		{
			name: "init committed while another does not answer", op: initialize,
			voters: []coord.VoterState{present(dcA, first), present(dcB, first), down(dcC)}, want: check.Pass,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := GenerationDetermined(tt.op, coord.Evaluate(tt.voters))
			assert.Equal(t, tt.want, c.Result, c.Detail)
			assert.Equal(t, cmp.Or(tt.effect, check.Block), c.Effect)
			requireStruct(t, c)
		})
	}

	c := GenerationDetermined(initialize, coord.Evaluate([]coord.VoterState{present(dcA, first), absent(dcB)}))
	assert.Contains(t, c.Detail, "consul kv delete -cas")
	assert.Equal(t, map[string]any{dcA: uint64(42)}, c.Facts["modify_index"])

	const dcD = "dc_d"

	c = GenerationDetermined(resolve, coord.Evaluate([]coord.VoterState{present(dcA, a), present(dcB, b), down(dcC), absent(dcD)}))
	assert.Contains(t, c.Detail, "abandon once every voter answers")
	assert.Equal(t, check.ConfirmLostVoters, c.Confirmation)
	assert.Equal(t, []any{dcC, dcD}, c.Facts["unknown"])
	assert.Equal(t, check.Allowed, check.Decide([]check.Check{c}, check.Confirmations{
		LostVoters: []check.Voter{{Datacenter: dcD}, {Datacenter: dcC}},
	}).Outcome)
	assert.Equal(t, check.NeedsConfirmation, check.Decide([]check.Check{c}, check.Confirmations{Isolation: true}).Outcome)

	c = GenerationDetermined(initialize, coord.Evaluate([]coord.VoterState{absent(dcA), down(dcB)}))
	assert.Equal(t, []check.Voter{{Datacenter: dcB}}, c.LostVoters, "a KV without the key holds nothing of an initialization")

	c = GenerationDetermined(initialize, coord.Evaluate([]coord.VoterState{down(coord.StretchName)}))
	assert.Equal(t, []any{coord.StretchName}, c.Facts["unknown"])
	assert.Equal(t, []check.Voter{{}}, c.LostVoters, "the Consul of stretch has no datacenter")
	assert.Equal(t, check.Allowed, check.Decide([]check.Check{c}, check.Confirmations{LostVoters: []check.Voter{{}}}).Outcome)
	assert.Equal(t, check.NeedsConfirmation,
		check.Decide([]check.Check{c}, check.Confirmations{LostVoters: []check.Voter{{Datacenter: coord.StretchName}}}).Outcome)
}

// The needs_recovery a demotion or a mark-recovered writes is never reverted by an
// abandon: the abandon is refused while a voter holds it as the newest payload without a
// majority and the voters that answer are a quorum, and needs the voters that may hold
// it unseen confirmed lost.
func TestAbandonable_recovery(t *testing.T) {
	present := func(name string, s kv.State) coord.VoterState {
		return coord.PresentState(name, coord.KindKV, entry(kv.StateKey, s).Value, 42)
	}
	down := func(name string) coord.VoterState {
		return coord.VoterState{Name: name, Kind: coord.KindKV, Status: coord.StatusUnreachable, Err: errDown}
	}
	opOf := func(typ dcctlv1.Operation_Type, write dcctlv1.Operation_Step_State) *dcctlv1.Operation {
		return &dcctlv1.Operation{
			Name: "operations/op-n", Type: typ, Target: "datacenters/" + dcC, PreviousGeneration: 5,
			Steps: []*dcctlv1.Operation_Step{
				{Type: dcctlv1.Operation_Step_PATRONI_FOLLOW, State: dcctlv1.Operation_Step_SUCCEEDED},
				{Type: dcctlv1.Operation_Step_GENERATION, State: write},
			},
		}
	}

	needing, clean := state(5, dcA, dcC), state(5, dcA)
	recovered, marked := clean, needing
	recovered.Revision, marked.Revision = 1, 1
	raced := needing
	raced.Revision, raced.PatroniTimeline = 1, 4
	forcedRecovered := recovered
	forcedRecovered.Forced = true
	later := state(6, dcB)

	const failed = dcctlv1.Operation_Step_FAILED

	const mark, demote = dcctlv1.Operation_MARK_RECOVERED, dcctlv1.Operation_DEMOTE

	tests := []struct {
		name   string
		op     *dcctlv1.Operation
		voters []coord.VoterState
		want   check.Result
		effect check.Effect
		detail string
	}{
		{
			name: "mark_not_written", op: opOf(mark, dcctlv1.Operation_Step_PENDING),
			voters: []coord.VoterState{present(dcA, needing), present(dcB, needing), down(dcC)}, want: check.Pass,
		},
		{
			name: "mark_written", op: opOf(mark, dcctlv1.Operation_Step_SUCCEEDED),
			voters: []coord.VoterState{present(dcA, recovered), present(dcB, recovered), down(dcC)}, want: check.Pass,
		},
		{
			name: "mark_may_be_held", op: opOf(mark, failed),
			voters: []coord.VoterState{present(dcA, needing), present(dcB, needing), down(dcC)}, want: check.Fail,
			effect: check.Confirm, detail: "abandon once every voter answers",
		},
		{
			name: "mark_held_where_not_read", op: opOf(mark, failed),
			voters: []coord.VoterState{down(dcA), present(dcB, needing), present(dcC, needing)}, want: check.Fail,
			effect: check.Confirm, detail: "abandon once every voter answers",
		},
		{
			name: "mark_held_without_majority", op: opOf(mark, failed),
			voters: []coord.VoterState{present(dcA, recovered), present(dcB, needing), present(dcC, needing)}, want: check.Fail,
			detail: "resume the operation",
		},
		{
			name: "mark_held_with_quorum", op: opOf(mark, failed),
			voters: []coord.VoterState{present(dcA, recovered), present(dcB, needing), down(dcC)}, want: check.Fail,
			detail: "held by dc_a without a majority",
		},
		{
			name: "mark_held_without_quorum", op: opOf(mark, failed),
			voters: []coord.VoterState{present(dcA, recovered), down(dcB), down(dcC)}, want: check.Fail,
			effect: check.Confirm, detail: "with exactly them in lost_voters",
		},
		{
			name: "mark_written_majority_lost", op: opOf(mark, dcctlv1.Operation_Step_SUCCEEDED),
			voters: []coord.VoterState{present(dcA, recovered), down(dcB), down(dcC)}, want: check.Pass,
			detail: "on a majority of voters and stays",
		},
		{
			name: "mark_held_by_majority", op: opOf(mark, failed),
			voters: []coord.VoterState{present(dcA, recovered), present(dcB, recovered), down(dcC)}, want: check.Pass,
			detail: "on a majority of voters and stays",
		},
		{
			name: "mark_held_by_none", op: opOf(mark, failed),
			voters: []coord.VoterState{present(dcA, needing), present(dcB, needing), present(dcC, needing)}, want: check.Pass,
			detail: "nothing comes back",
		},
		{
			name: "mark_split", op: opOf(mark, failed),
			voters: []coord.VoterState{present(dcA, recovered), present(dcB, needing), present(dcC, raced)}, want: check.Pass,
			detail: "a choice of a payload decides it",
		},
		{
			name: "mark_held_forced_without_quorum", op: opOf(mark, failed),
			voters: []coord.VoterState{present(dcA, forcedRecovered), down(dcB), down(dcC)}, want: check.Fail,
			effect: check.Confirm, detail: "with exactly them in lost_voters",
		},
		{
			name: "mark_split_with_lost_voter", op: opOf(mark, failed),
			voters: []coord.VoterState{present(dcA, recovered), present(dcB, raced), down(dcC)}, want: check.Fail,
			effect: check.Confirm, detail: "with exactly them in lost_voters",
		},
		{
			name: "mark_record_moved_on", op: opOf(mark, failed),
			voters: []coord.VoterState{down(dcA), present(dcB, later), present(dcC, later)}, want: check.Pass,
			detail: "moved on to generation 6",
		},
		{
			name: "demote_not_written", op: opOf(demote, dcctlv1.Operation_Step_PENDING),
			voters: []coord.VoterState{present(dcA, clean), present(dcB, clean), down(dcC)}, want: check.Pass,
		},
		{
			name: "demote_skipped", op: opOf(demote, dcctlv1.Operation_Step_SKIPPED),
			voters: []coord.VoterState{present(dcA, needing), present(dcB, needing), down(dcC)}, want: check.Pass,
		},
		{
			name: "demote_may_be_held", op: opOf(demote, failed),
			voters: []coord.VoterState{present(dcA, clean), present(dcB, clean), down(dcC)}, want: check.Fail,
			effect: check.Confirm, detail: "abandon once every voter answers",
		},
		{
			name: "demote_held_without_majority", op: opOf(demote, failed),
			voters: []coord.VoterState{present(dcA, marked), present(dcB, clean), present(dcC, clean)}, want: check.Fail,
			detail: "resume the operation",
		},
		{
			name: "demote_held_by_none", op: opOf(demote, failed),
			voters: []coord.VoterState{present(dcA, clean), present(dcB, clean), present(dcC, clean)}, want: check.Pass,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := GenerationDetermined(tt.op, coord.Evaluate(tt.voters))
			assert.Equal(t, tt.want, c.Result, c.Detail)
			assert.Equal(t, cmp.Or(tt.effect, check.Block), c.Effect)
			assert.Contains(t, c.Detail, tt.detail)
			requireStruct(t, c)
		})
	}

	arbiter := coord.VoterState{Name: coord.ArbiterName, Kind: coord.KindArbiter, Status: coord.StatusUnreachable, Err: errDown}
	c := GenerationDetermined(opOf(mark, failed), coord.Evaluate([]coord.VoterState{present(dcA, needing), down(dcB), arbiter}))
	assert.Equal(t, check.ConfirmLostVoters, c.Confirmation)
	assert.Equal(t, []any{dcB, coord.ArbiterName}, c.Facts["unknown"])
	assert.Equal(t, []check.Voter{{Datacenter: dcB}, {Arbiter: true}}, c.LostVoters)

	decide := func(given check.Confirmations) check.Outcome { return check.Decide([]check.Check{c}, given).Outcome }
	assert.Equal(t, check.NeedsConfirmation, decide(check.Confirmations{}))
	assert.Equal(t, check.NeedsConfirmation, decide(check.Confirmations{Isolation: true}), "isolation is not lost_voters")
	assert.Equal(t, check.NeedsConfirmation, decide(check.Confirmations{LostVoters: []check.Voter{{Datacenter: dcB}}}), "a voter missing")
	assert.Equal(t, check.NeedsConfirmation, decide(check.Confirmations{
		LostVoters: []check.Voter{{Datacenter: dcB}, {Arbiter: true}, {Datacenter: dcC}},
	}), "an extra voter")
	assert.Equal(t, check.Allowed, decide(check.Confirmations{LostVoters: []check.Voter{{Arbiter: true}, {Datacenter: dcB}}}))

	split := coord.Evaluate([]coord.VoterState{present(dcA, recovered), present(dcB, raced), down(dcC)})
	require.True(t, split.Quorum)
	require.False(t, split.Effective.Settled, "the voters hold a payload split")
	c = GenerationDetermined(opOf(mark, failed), split)
	assert.Equal(t, []any{dcA}, c.Facts["held_by"], "dc_a holds the change inside the split")
	assert.Equal(t, check.Allowed, check.Decide([]check.Check{c}, check.Confirmations{LostVoters: []check.Voter{{Datacenter: dcC}}}).Outcome,
		"the resume refuses a split, so a holder inside it does not refuse the abandon")

	c = GenerationDetermined(opOf(mark, failed), coord.Evaluate([]coord.VoterState{present(dcA, recovered), present(dcB, needing), down(dcC)}))
	assert.Equal(t, check.Blocked, check.Decide([]check.Check{c}, check.Confirmations{LostVoters: []check.Voter{{Datacenter: dcC}}}).Outcome,
		"a holder that answers is resumed, lost voters notwithstanding")
}

// Every operation whose write is never reverted returns the voters to confirm as lost
// in Check.lost_voters, as the API names voters, besides the unknown fact.
func TestAbandonable_lostVotersInAPI(t *testing.T) {
	present := func(name string, s kv.State) coord.VoterState {
		return coord.PresentState(name, coord.KindKV, entry(kv.StateKey, s).Value, 42)
	}
	absent := func(name string) coord.VoterState {
		return coord.VoterState{Name: name, Kind: coord.KindKV, Status: coord.StatusAbsent}
	}
	down := func(name string) coord.VoterState {
		return coord.VoterState{Name: name, Kind: coord.KindKV, Status: coord.StatusUnreachable, Err: errDown}
	}
	arbiter := coord.VoterState{Name: coord.ArbiterName, Kind: coord.KindArbiter, Status: coord.StatusUnreachable, Err: errDown}
	ref := func(dc string) *dcctlv1.VoterRef {
		return &dcctlv1.VoterRef{Type: dcctlv1.VoterRef_DATACENTER, Datacenter: "datacenters/" + dc}
	}
	failed := []*dcctlv1.Operation_Step{{Type: dcctlv1.Operation_Step_GENERATION, State: dcctlv1.Operation_Step_FAILED}}

	a, b := state(6, dcA), state(6, dcB)
	a.Forced, b.Forced = true, true
	x, y := splitPayloads()
	held := state(5, dcA)

	tests := []struct {
		name   string
		op     *dcctlv1.Operation
		voters []coord.VoterState
		want   []*dcctlv1.VoterRef
	}{
		{
			name: "resolve",
			op: &dcctlv1.Operation{
				Name: "operations/op-r", Type: dcctlv1.Operation_RESOLVE_CONFLICT, Target: "datacenters/" + dcB,
				PreviousGeneration: 6, NewGeneration: 7,
			},
			voters: []coord.VoterState{present(dcA, a), present(dcB, b), down(dcC), arbiter},
			want:   []*dcctlv1.VoterRef{ref(dcC), {Type: dcctlv1.VoterRef_ARBITER}},
		},
		{
			name: "initialize",
			op: &dcctlv1.Operation{
				Name: "operations/op-i", Type: dcctlv1.Operation_INITIALIZE, Target: "datacenters/" + dcA, NewGeneration: 1,
			},
			voters: []coord.VoterState{absent(dcA), down(coord.StretchName)},
			want:   []*dcctlv1.VoterRef{{Type: dcctlv1.VoterRef_DATACENTER}},
		},
		{
			name: "choose",
			op: &dcctlv1.Operation{
				Name: "operations/op-c", Type: dcctlv1.Operation_CHOOSE_STATE_RECORD, Target: "datacenters/" + dcA,
				PreviousGeneration: 5,
				Request: &dcctlv1.Operation_ChooseStateRecord{
					ChooseStateRecord: &dcctlv1.ChooseStateRecordRequest{Record: answer.StateRecord(x)},
				},
				Confirmation: &dcctlv1.Confirmation{DiscardedRecords: []*dcctlv1.StateRecord{answer.StateRecord(y)}},
			},
			voters: []coord.VoterState{present(dcA, x), present(dcC, y), down(dcB)},
			want:   []*dcctlv1.VoterRef{ref(dcB)},
		},
		{
			name: "reseed",
			op: &dcctlv1.Operation{
				Name: "operations/op-s", Type: dcctlv1.Operation_RESEED_VOTER, Target: "datacenters/" + dcB,
				PreviousGeneration: 5, Confirmation: &dcctlv1.Confirmation{ReseedRecord: answer.StateRecord(held)},
			},
			voters: []coord.VoterState{present(dcA, held), down(dcB)},
			want:   []*dcctlv1.VoterRef{ref(dcB)},
		},
		{
			name: "demote",
			op: &dcctlv1.Operation{
				Name: "operations/op-d", Type: dcctlv1.Operation_DEMOTE, Target: "datacenters/" + dcC, PreviousGeneration: 5,
				Steps: failed,
			},
			voters: []coord.VoterState{present(dcA, state(5, dcA)), present(dcB, state(5, dcA)), down(dcC)},
			want:   []*dcctlv1.VoterRef{ref(dcC)},
		},
		{
			name: "mark_recovered",
			op: &dcctlv1.Operation{
				Name: "operations/op-m", Type: dcctlv1.Operation_MARK_RECOVERED, Target: "datacenters/" + dcC,
				PreviousGeneration: 5, Steps: failed,
			},
			voters: []coord.VoterState{present(dcA, state(5, dcA, dcC)), down(dcB), arbiter},
			want:   []*dcctlv1.VoterRef{ref(dcB), {Type: dcctlv1.VoterRef_ARBITER}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := GenerationDetermined(tt.op, coord.Evaluate(tt.voters))
			require.Equal(t, check.ConfirmLostVoters, c.Confirmation, c.Detail)

			got, err := answer.Check(c)
			require.NoError(t, err)
			require.Len(t, got.GetLostVoters(), len(tt.want))

			for i, w := range tt.want {
				assert.True(t, proto.Equal(w, got.GetLostVoters()[i]), "lost_voters[%d] = %v; want %v", i, got.GetLostVoters()[i], w)
			}

			assert.Len(t, c.Facts["unknown"], len(tt.want), "the unknown fact names the same voters")
		})
	}
}

func TestOpStepsKnown(t *testing.T) {
	p := Params{Operation: "op-2"}
	known := opWithSteps(dcctlv1.Operation_INTERRUPTED,
		step(dcctlv1.Operation_Step_PATRONI_DEMOTE, dcctlv1.Operation_Step_SUCCEEDED, false),
		step(dcctlv1.Operation_Step_PATRONI_PROMOTE, dcctlv1.Operation_Step_PENDING, true))
	unknown := opWithSteps(dcctlv1.Operation_INTERRUPTED,
		step(dcctlv1.Operation_Step_PATRONI_DEMOTE, dcctlv1.Operation_Step_SUCCEEDED, false),
		step(99, dcctlv1.Operation_Step_PENDING, true))
	unspecified := opWithSteps(dcctlv1.Operation_INTERRUPTED,
		step(dcctlv1.Operation_Step_TYPE_UNSPECIFIED, dcctlv1.Operation_Step_PENDING, false))

	runCases(t, (*Input).opStepsKnown, []caseOf{
		{name: "known", snap: withOp(known, nil), action: Resume, params: p, want: check.Pass},
		{name: "unknown_number", snap: withOp(unknown, nil), action: Resume, params: p, want: check.Fail},
		{name: "unspecified", snap: withOp(unspecified, nil), action: Resume, params: p, want: check.Fail},
		{name: "not_found", snap: snap(nil), action: Resume, params: p, want: check.Skip},
	})

	c := StepsKnown(unknown)
	assert.Contains(t, c.Detail, "step 1")
	assert.Contains(t, c.Detail, "dev")
	assert.Equal(t, []any{map[string]any{"index": 1, "type": int32(99)}}, c.Facts["steps"])
}

func TestOpNotRolledBack(t *testing.T) {
	p := Params{Operation: "op-2"}
	stop := func(rollback dcctlv1.Operation_Step_Rollback) *dcctlv1.Operation_Step {
		st := step(dcctlv1.Operation_Step_APPS_STOP, dcctlv1.Operation_Step_SUCCEEDED, false)
		st.Rollback = rollback

		return st
	}
	failed := step(dcctlv1.Operation_Step_PATRONI_CATCHUP, dcctlv1.Operation_Step_FAILED, false)

	runCases(t, (*Input).opNotRolledBack, []caseOf{
		{
			name:   "not_rolled_back",
			snap:   withOp(opWithSteps(dcctlv1.Operation_INTERRUPTED, stop(dcctlv1.Operation_Step_ROLLBACK_UNSPECIFIED), failed), nil),
			action: Resume, params: p, want: check.Pass,
		},
		{
			name:   "rolled_back",
			snap:   withOp(opWithSteps(dcctlv1.Operation_INTERRUPTED, stop(dcctlv1.Operation_Step_ROLLBACK_DONE), failed), nil),
			action: Resume, params: p, want: check.Fail,
		},
		{
			name:   "rollback_failed",
			snap:   withOp(opWithSteps(dcctlv1.Operation_INTERRUPTED, stop(dcctlv1.Operation_Step_ROLLBACK_FAILED), failed), nil),
			action: Resume, params: p, want: check.Fail,
		},
		{name: "not_found", snap: snap(nil), action: Resume, params: p, want: check.Skip},
	})

	c := NotRolledBack(opWithSteps(dcctlv1.Operation_INTERRUPTED, stop(dcctlv1.Operation_Step_ROLLBACK_DONE), failed))
	assert.Contains(t, c.Detail, "abandon")
}

func TestOpGenerationDetermined(t *testing.T) {
	p := Params{Operation: "op-2"}
	op := operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB)
	op.PreviousGeneration, op.NewGeneration = 5, 6

	taken := state(6, dcB)
	taken.OpID = "op-2"

	withSteps := func(gen dcctlv1.Operation_Step_State) *dcctlv1.Operation {
		o := proto.Clone(op).(*dcctlv1.Operation)
		o.Steps = []*dcctlv1.Operation_Step{
			step(dcctlv1.Operation_Step_PATRONI_DEMOTE, dcctlv1.Operation_Step_SUCCEEDED, false),
			step(dcctlv1.Operation_Step_GENERATION, gen, true),
		}

		return o
	}

	other := taken
	other.OpID = "op-1"

	held := func(s *collect.Snapshot) { s.Voters[1].KV.Data.State = entry(kv.StateKey, taken) }
	heldUndetermined := func(s *collect.Snapshot) {
		held(s)
		s.Voters[0].KV = down[collect.KV]()
	}

	runCases(t, (*Input).opGenerationDetermined, []caseOf{
		{name: "not_written", snap: withOp(op, nil), action: Abandon, params: p, want: check.Pass},
		{name: "pending_no_holder", snap: withOp(withSteps(dcctlv1.Operation_Step_PENDING), nil), action: Abandon, params: p, want: check.Pass},
		{name: "pending_holder_visible", snap: withOp(withSteps(dcctlv1.Operation_Step_PENDING), held), action: Abandon, params: p, want: check.Pass},
		{name: "pending_undetermined_holder", snap: withOp(withSteps(dcctlv1.Operation_Step_PENDING), heldUndetermined), action: Abandon, params: p, want: check.Fail},
		{name: "running_undetermined_holder", snap: withOp(withSteps(dcctlv1.Operation_Step_RUNNING), heldUndetermined), action: Abandon, params: p, want: check.Fail},
		{name: "succeeded_undetermined_holder", snap: withOp(withSteps(dcctlv1.Operation_Step_SUCCEEDED), heldUndetermined), action: Abandon, params: p, want: check.Fail},
		{name: "running_no_holder", snap: withOp(withSteps(dcctlv1.Operation_Step_RUNNING), nil), action: Abandon, params: p, want: check.Pass},
		{name: "holder_of_another_operation", snap: withOp(withSteps(dcctlv1.Operation_Step_PENDING), func(s *collect.Snapshot) {
			s.Voters[1].KV.Data.State = entry(kv.StateKey, other)
			s.Voters[0].KV = down[collect.KV]()
		}), action: Abandon, params: p, want: check.Pass},
		{name: "uncommitted", snap: withOp(op, func(s *collect.Snapshot) {
			s.Voters[1].KV.Data.State = entry(kv.StateKey, taken)
		}), action: Abandon, params: p, want: check.Pass},
		{name: "undetermined", snap: withOp(op, func(s *collect.Snapshot) {
			s.Voters[1].KV.Data.State = entry(kv.StateKey, taken)
			s.Voters[0].KV = down[collect.KV]()
		}), action: Abandon, params: p, want: check.Fail},
		{
			name: "no_generation", snap: withOp(operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB), nil),
			action: Abandon, params: p, want: check.Skip,
		},
	})

	c := newInput(withOp(withSteps(dcctlv1.Operation_Step_PENDING), func(s *collect.Snapshot) {
		s.Voters[1].KV.Data.State = entry(kv.StateKey, other)
	})(t), Abandon, p).opGenerationDetermined()
	assert.Contains(t, c.Detail, "reverts nothing")

	c = newInput(withOp(op, func(s *collect.Snapshot) {
		s.Voters[1].KV.Data.State = entry(kv.StateKey, taken)
		s.Voters[0].KV = down[collect.KV]()
	})(t), Abandon, p).opGenerationDetermined()
	assert.Equal(t, check.Confirm, c.Effect)
	assert.Equal(t, check.ConfirmIsolation, c.Confirmation)
	assert.Equal(t, check.Allowed, check.Decide([]check.Check{c}, check.Confirmations{Isolation: true}).Outcome)
}

// A copy of dcctl/op that was not read may hold a newer change of the operation, which
// the etag cannot see: a resume or an abandon needs exactly those datacenters confirmed.
func TestOpCopiesRead(t *testing.T) {
	op := operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB)
	invalid := func(s *collect.Snapshot) { s.Voters[0].KV.Data.Op = &consul.KVEntry{Key: kv.OpKey, Value: []byte("{")} }

	tests := []struct {
		name     string
		snap     func(t *testing.T) *collect.Snapshot
		want     check.Result
		unread   []string
		statuses map[string]any
		// invalid is a copy that cannot be decoded, which refuses a resume as another
		// operation first: its op.copies_read is skipped.
		invalid bool
	}{
		{name: "all_read", snap: withOp(op, nil), want: check.Pass},
		{name: "absent_is_read", snap: withOp(op, func(s *collect.Snapshot) { s.Voters[0].KV.Data.Op = nil }), want: check.Pass},
		{
			name: "other_operation_is_read",
			snap: func(t *testing.T) *collect.Snapshot {
				t.Helper()

				s := withOp(op, nil)(t)
				b, err := kv.EncodeProto(operation("op-1", dcctlv1.Operation_SUCCEEDED, dcA, dcA))
				require.NoError(t, err)

				s.Voters[0].KV.Data.Op.Value = b

				return s
			},
			want: check.Pass,
		},
		{
			name: "dc_a_unreachable", snap: withOp(op, func(s *collect.Snapshot) { s.Voters[0].KV = down[collect.KV]() }),
			want: check.Fail, unread: []string{dcA}, statuses: map[string]any{dcA: "unreachable"},
		},
		{
			name: "invalid", snap: withOp(op, invalid),
			want: check.Fail, unread: []string{dcA}, statuses: map[string]any{dcA: "invalid"}, invalid: true,
		},
		{
			name: "sorted",
			snap: func(t *testing.T) *collect.Snapshot {
				t.Helper()

				s := withC(warm(), 4900)
				setOp(t, s, op)
				s.Voters[2].KV = down[collect.KV]()
				invalid(s)

				return s
			},
			want: check.Fail, unread: []string{dcA, dcC}, statuses: map[string]any{dcA: "invalid", dcC: "unreachable"},
			invalid: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, action := range []Action{Resume, Abandon} {
				cs, err := Checks(newInput(tt.snap(t), action, Params{Operation: "op-2"}))
				require.NoError(t, err)

				c := find(t, cs, check.OpCopiesRead, "")
				assert.Equal(t, check.Confirm, c.Effect)

				if tt.invalid && action == Resume {
					assert.Equal(t, check.Skip, c.Result, c.Detail)
					assert.Equal(t, check.Fail, find(t, cs, check.CoordNoOtherOperation, "").Result)

					continue
				}

				assert.Equal(t, tt.want, c.Result, c.Detail)
				assert.Equal(t, check.ConfirmUnreadOperationCopies, c.Confirmation)
				assert.Equal(t, tt.unread, c.UnreadCopies)
				assert.Equal(t, strs(tt.unread), c.Facts["unread"])
				requireStruct(t, c)

				if tt.statuses != nil {
					assert.Equal(t, tt.statuses, c.Facts["statuses"])
				}
			}
		})
	}
}

// Stretch has one Consul, so one copy: the check never applies there.
func TestOpCopiesRead_stretch(t *testing.T) {
	s := stretch()
	setOp(t, s, operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB))
	s.Voters[0].KV = down[collect.KV]()

	for _, action := range []Action{Resume, Abandon} {
		cs, err := Checks(newInput(s, action, Params{Operation: "op-2"}))
		require.NoError(t, err)

		c := find(t, cs, check.OpCopiesRead, "")
		assert.Equal(t, check.Skip, c.Result, c.Detail)
	}
}

// The confirmation covers op.copies_read only with exactly the datacenters not read.
func TestOpCopiesRead_confirmation(t *testing.T) {
	s := withC(warm(), 4900)
	setOp(t, s, operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB))
	s.Voters[0].KV = down[collect.KV]()
	s.Voters[2].KV = down[collect.KV]()

	tests := []struct {
		name  string
		given []string
		want  check.Outcome
	}{
		{name: "none", want: check.NeedsConfirmation},
		{name: "exact", given: []string{dcC, dcA}, want: check.Allowed},
		{name: "subset", given: []string{dcA}, want: check.NeedsConfirmation},
		{name: "superset", given: []string{dcA, dcB, dcC}, want: check.NeedsConfirmation},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := check.Decide([]check.Check{CopiesRead(status.Operations(s))}, check.Confirmations{UnreadCopies: tt.given})

			assert.Equal(t, tt.want, v.Outcome)

			if tt.want == check.Allowed {
				assert.Equal(t, tt.given, v.Confirmed.UnreadCopies)
			}
		})
	}
}

// A resume refuses, as the engine does, a copy that holds another operation that is not
// finished, or that cannot be decoded; a finished one, or the operation itself, does
// not count.
func TestNoOtherOperation(t *testing.T) {
	name := "operations/op-2"
	own := operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB)

	tests := []struct {
		name   string
		other  coord.OpCopy
		want   check.Result
		facts  map[string]any
		reason string
	}{
		{name: "own_operation", other: coord.OpCopy{Name: dcA, Status: coord.StatusPresent, Operation: own}, want: check.Pass},
		{name: "absent", other: coord.OpCopy{Name: dcA, Status: coord.StatusAbsent}, want: check.Pass},
		{name: "unreachable", other: coord.OpCopy{Name: dcA, Status: coord.StatusUnreachable}, want: check.Pass},
		{
			name:  "other_finished",
			other: coord.OpCopy{Name: dcA, Status: coord.StatusPresent, Operation: operation("op-1", dcctlv1.Operation_SUCCEEDED, dcA, dcA)},
			want:  check.Pass,
		},
		{
			name:  "other_interrupted",
			other: coord.OpCopy{Name: dcA, Status: coord.StatusPresent, Operation: operation("op-3", dcctlv1.Operation_INTERRUPTED, dcA, dcA)},
			want:  check.Fail, facts: map[string]any{"op_id": "operations/op-3", "status": "interrupted", "kv": dcA},
		},
		{
			name:  "invalid",
			other: coord.OpCopy{Name: dcA, Status: coord.StatusInvalid, Reason: "invalid"},
			want:  check.Fail, facts: map[string]any{"kv": dcA, "reason": "invalid"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			view := coord.OpView{Copies: []coord.OpCopy{tt.other, {Name: dcB, Status: coord.StatusPresent, Operation: own}}}
			c := NoOtherOperation(view, name)

			assert.Equal(t, tt.want, c.Result, c.Detail)
			assert.Equal(t, check.Block, c.Effect)
			assert.Equal(t, tt.facts, c.Facts)
			requireStruct(t, c)
		})
	}
}

// A resume with a copy that cannot be decoded is refused as OPERATION_RUNNING, as the
// engine refuses it, without asking for a confirmation it would not take.
func TestResumeWithInvalidCopyAsksNoConfirmation(t *testing.T) {
	s := withOp(operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB), func(s *collect.Snapshot) {
		s.Voters[0].KV.Data.Op = &consul.KVEntry{Key: kv.OpKey, Value: []byte("{")}
	})(t)

	cs, err := Checks(newInput(s, Resume, Params{Operation: "op-2"}))
	require.NoError(t, err)

	v := check.Decide(cs, check.Confirmations{UnreadCopies: []string{dcA}})
	assert.Equal(t, check.Blocked, v.Outcome)
	assert.Empty(t, v.Unconfirmed)

	st, ok := errinfo.Status(answer.Refusal(v, nil, dcctlv1.Operation_MODE_UNSPECIFIED))
	require.True(t, ok)

	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			assert.Equal(t, string(errinfo.ReasonOperationRunning), info.GetReason())
		}

		if pf, ok := d.(*errdetails.PreconditionFailure); ok {
			for _, viol := range pf.GetViolations() {
				assert.NotEqual(t, "confirmation", viol.GetType())
			}
		}
	}
}

// The detail names one copy or several.
func TestCopiesRead_detail(t *testing.T) {
	one := CopiesRead(coord.OpView{Copies: []coord.OpCopy{{Name: dcA, Status: coord.StatusUnreachable}, {Name: dcB, Status: coord.StatusAbsent}}})
	assert.Contains(t, one.Detail, "dcctl/op copy of dc_a is not read")

	two := CopiesRead(coord.OpView{Copies: []coord.OpCopy{{Name: dcC, Status: coord.StatusInvalid}, {Name: dcA, Status: coord.StatusUnreachable}}})
	assert.Contains(t, two.Detail, "dcctl/op copies of dc_a, dc_c are not read")
}

// Only a copy that answered with an operation or without the key was read. A stale or
// uninitialized copy, which no reader of dcctl/op gives now, counts as not read: it may
// hold any change.
func TestCopiesRead_statuses(t *testing.T) {
	for _, st := range []coord.Status{coord.StatusUnreachable, coord.StatusInvalid, coord.StatusStale, coord.StatusUninitialized} {
		t.Run(string(st), func(t *testing.T) {
			c := CopiesRead(coord.OpView{Copies: []coord.OpCopy{{Name: dcA, Status: st}, {Name: dcB, Status: coord.StatusAbsent}}})

			assert.Equal(t, check.Fail, c.Result)
			assert.Equal(t, []string{dcA}, c.UnreadCopies)
		})
	}
}
