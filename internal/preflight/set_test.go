package preflight

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/collect"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/preflight/answer"
	"github.com/webitel/webitel-dcctl/internal/source/consul"
	"github.com/webitel/webitel-dcctl/internal/source/patroni"
)

// item is a check of a set: its id, datacenter and effect.
type item struct {
	id     check.ID
	dc     string
	effect check.Effect
}

func itemsOf(cs []check.Check) []item {
	out := make([]item, len(cs))
	for i, c := range cs {
		out[i] = item{c.ID, c.Datacenter, c.Effect}
	}

	return out
}

const (
	b = check.Block
	w = check.WarnOnly
	c = check.Confirm
	n = check.EffectNone
)

func common() []item {
	return []item{
		{check.CoordStatePresent, "", b},
		{check.CoordNoOperation, "", b},
		{check.CoordLockFree, "", b},
		{check.CoordLeaderReachable, "", b},
		{check.CoordNoConflict, "", b},
		{check.CoordNoUncommitted, "", b},
		{check.CoordNoSplit, "", b},
	}
}

func basicItems(dc string) []item {
	return []item{
		{check.PatroniMembersFound, dc, b},
		{check.PatroniReachable, dc, b},
		{check.PatroniVersion, dc, b},
		{check.PatroniNotPaused, dc, b},
		{check.PatroniHasLeader, dc, b},
	}
}

func appsItems() []item {
	return []item{
		{check.NomadReachable, dcA, b},
		{check.NomadReachable, dcB, b},
		{check.NomadStagesValid, dcA, b},
		{check.NomadStagesValid, dcB, b},
		{check.NomadTargetJobsPresent, dcB, b},
		{check.NomadTargetJobsStopped, dcB, b},
		{check.NomadTargetPlan, dcB, b},
		{check.NomadTargetNodes, dcB, w},
	}
}

func cat(parts ...[]item) []item {
	var out []item
	for _, p := range parts {
		out = append(out, p...)
	}

	return out
}

func TestChecks_sets(t *testing.T) {
	tests := []struct {
		name   string
		snap   func() *collect.Snapshot
		action Action
		params Params
		want   []item
	}{
		{
			name: "switch_warm_standby", snap: warm, action: Switch, params: Params{Datacenter: dcB},
			want: cat(common(),
				[]item{
					{check.CoordQuorum, "", b},
					{check.CoordPayloadSettled, "", b},
					{check.CoordTargetValid, dcB, b},
					{check.CoordTargetNotNeedsRecovery, dcB, b},
				},
				basicItems(dcA), basicItems(dcB),
				[]item{
					{check.PatroniSinglePrimary, "", b},
					{check.PatroniSourcePrimary, dcA, b},
					{check.PatroniTargetStandbyLeader, dcB, b},
					{check.PatroniTargetFollowsSource, dcB, b},
					{check.PatroniTargetLag, dcB, b},
					{check.PatroniOthersFollowSource, "", w},
				},
				appsItems(),
				[]item{{check.InfraTargetRabbitMQ, dcB, b}}),
		},
		{
			name: "switch_stretch", snap: stretch, action: Switch, params: Params{Datacenter: dcB},
			want: cat(common(),
				[]item{{check.CoordQuorum, "", b}, {check.CoordPayloadSettled, "", b}, {check.CoordTargetValid, dcB, b}},
				basicItems(""),
				[]item{{check.PatroniTargetCandidate, dcB, b}},
				appsItems(),
				[]item{{check.InfraTargetRabbitMQ, dcB, b}}),
		},
		{
			name: "failover_warm_standby", snap: warm, action: Failover, params: Params{Datacenter: dcB},
			want: cat(common(),
				[]item{
					{check.CoordQuorum, "", w},
					{check.CoordPayloadSettled, "", b},
					{check.CoordIsolation, "", c},
					{check.CoordTargetValid, dcB, b},
					{check.CoordTargetNotNeedsRecovery, dcB, b},
				},
				basicItems(dcB),
				[]item{
					{check.PatroniTargetStandbyLeader, dcB, b},
					{check.PatroniTargetNotStreaming, dcB, b},
					{check.PatroniTargetMaxLSN, dcB, c},
					{check.PatroniSourceDiscard, dcA, c},
					{check.NomadReachable, dcB, b},
					{check.NomadStagesValid, dcB, b},
					{check.NomadTargetPlan, dcB, b},
					{check.NomadTargetNodes, dcB, w},
					{check.InfraTargetRabbitMQ, dcB, w},
				}),
		},
		{
			name: "failover_stretch", snap: stretch, action: Failover, params: Params{Datacenter: dcB},
			want: cat(common(), []item{
				{check.CoordQuorum, "", b},
				{check.CoordPayloadSettled, "", b},
				{check.CoordIsolation, "", c},
				{check.CoordTargetValid, dcB, b},
				{check.PatroniMembersFound, dcB, b},
				{check.PatroniTargetLeader, dcB, b},
				{check.PatroniCandidateLoss, dcB, c},
				{check.NomadReachable, dcB, b},
				{check.NomadStagesValid, dcB, b},
				{check.NomadTargetPlan, dcB, b},
				{check.NomadTargetNodes, dcB, w},
				{check.InfraTargetRabbitMQ, dcB, w},
			}),
		},
		{
			name: "demote", snap: warm, action: Demote, params: Params{Datacenter: dcB},
			want: cat([]item{{check.CoordProfile, "", b}}, common(), []item{
				{check.CoordQuorum, "", b}, {check.CoordPayloadSettled, "", b}, {check.CoordDCNotActive, dcB, b},
			}, basicItems(dcB), basicItems(dcA), []item{
				{check.PatroniActivePrimary, dcA, b},
				{check.PatroniDCPrimary, dcB, b},
				{check.PatroniDivergence, dcB, c},
				{check.NomadDCAppsStopped, dcB, w},
			}),
		},
		{
			name: "repoint", snap: warm, action: Repoint, params: Params{Datacenter: dcB},
			want: cat([]item{{check.CoordProfile, "", b}}, common(), []item{{check.CoordDCNotActive, dcB, b}}, basicItems(dcB), basicItems(dcA), []item{
				{check.PatroniActivePrimary, dcA, b}, {check.PatroniDCStandby, dcB, b}, {check.PatroniDivergence, dcB, c},
			}),
		},
		{
			name: "mark_recovered", snap: warm, action: MarkRecovered, params: Params{Datacenter: dcB},
			want: cat([]item{{check.CoordProfile, "", b}}, common(), []item{
				{check.CoordQuorum, "", b},
				{check.CoordPayloadSettled, "", b},
				{check.CoordDCNeedsRecovery, dcB, b},
				{check.PatroniDCRecovered, dcB, b},
			}),
		},
		{
			name: "resume", snap: warm, action: Resume, params: Params{Operation: "op-2"},
			want: []item{
				{check.OpInterrupted, "", b},
				{check.CoordNoOtherOperation, "", b},
				{check.OpCopiesRead, "", c},
				{check.OpStepsKnown, "", b},
				{check.OpNotRolledBack, "", b},
				{check.CoordLockFree, "", b},
				{check.CoordLeaderReachable, "", b},
				{check.CoordNoConflict, "", b},
				{check.CoordQuorum, "", w},
			},
		},
		{
			name: "resume_to_forced", snap: warm, action: Resume, params: Params{Operation: "op-2", ToForced: true},
			want: []item{
				{check.OpInterrupted, "", b},
				{check.CoordNoOtherOperation, "", b},
				{check.OpCopiesRead, "", c},
				{check.OpStepsKnown, "", b},
				{check.OpNotRolledBack, "", b},
				{check.CoordLockFree, "", b},
				{check.CoordLeaderReachable, "", b},
				{check.CoordNoConflict, "", b},
				{check.CoordQuorum, "", w},
				{check.CoordIsolation, "", c},
			},
		},
		{
			name: "abandon", snap: warm, action: Abandon, params: Params{Operation: "op-2"},
			want: []item{
				{check.OpInterrupted, "", b},
				{check.OpCopiesRead, "", c},
				{check.OpGenerationDetermined, "", c},
				{check.OpPointOfNoReturn, "", w},
			},
		},
		{
			name: "resolve", snap: warm, action: Resolve, params: Params{Datacenter: dcB},
			want: []item{
				{check.ResolveConflict, "", b},
				{check.ResolveWinner, dcB, b},
				{check.CoordNoOperation, "", b},
				{check.CoordLockFree, "", b},
				{check.CoordLeaderReachable, "", b},
				{check.CoordQuorum, "", w},
				{check.CoordIsolation, "", c},
			},
		},
		{
			name: "init", snap: warm, action: Init, params: Params{Datacenter: dcA},
			want: []item{
				{check.InitStateAbsent, "", b},
				{check.InitAllReachable, "", b},
				{check.InitActiveValid, dcA, b},
				{check.InitActiveHasPrimary, dcA, b},
			},
		},
		{
			name: "arbiter_init", snap: warm, action: ArbiterInit,
			want: []item{
				{check.CoordNoOperation, "", b},
				{check.InitAllReachable, "", b},
				{check.ArbiterReachable, "", b},
				{check.ArbiterEmpty, "", b},
				{check.ArbiterStatesEqual, "", b},
			},
		},
		{
			name: "choose", snap: warm, action: Choose, params: Params{Datacenter: dcA, Record: new(state(5, dcA))},
			want: []item{
				{check.CoordNoOperation, "", b},
				{check.CoordLockFree, "", b},
				{check.CoordQuorum, "", b},
				{check.ChooseRecordSplit, dcA, b},
				{check.ChooseDiscardedRecords, dcA, c},
			},
		},
		{
			name: "reseed", snap: warm, action: Reseed, params: Params{Datacenter: dcB},
			want: []item{
				{check.CoordProfile, "", b},
				{check.CoordNoOperation, "", b},
				{check.CoordLockFree, "", b},
				{check.ReseedStateAbsent, dcB, b},
				{check.ReseedRecordSettled, "", b},
				{check.ReseedRecord, dcB, c},
			},
		},
		{
			name: "apps_sync", snap: warm, action: AppsSync,
			want: cat(common(), []item{
				{check.PatroniActivePrimary, dcA, b},
				{check.NomadReachable, dcA, b},
				{check.NomadStagesValid, dcA, b},
				{check.NomadActivePlan, dcA, b},
			}),
		},
		{
			name: "verify", snap: warm, action: Verify,
			want: []item{
				{check.VerifyPatroni, dcA, n},
				{check.VerifyPatroni, dcB, n},
				{check.VerifyJobs, dcA, n},
				{check.VerifyJobs, dcB, n},
				{check.VerifyState, "", n},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs, err := Checks(newInput(tt.snap(), tt.action, tt.params))
			require.NoError(t, err)

			assert.Equal(t, tt.want, itemsOf(cs))
			requireStruct(t, cs...)
		})
	}
}

func TestChecks_unknownAction(t *testing.T) {
	_, err := Checks(newInput(warm(), "rejoin", Params{}))
	require.ErrorIs(t, err, ErrUnknownAction)
}

// verdict decides the checks of the action with the given confirmations.
func verdict(t *testing.T, in *Input, given check.Confirmations) check.Verdict {
	t.Helper()

	cs, err := Checks(in)
	require.NoError(t, err)

	return check.Decide(cs, given)
}

func TestChecks_healthyInstallationAllowsSwitch(t *testing.T) {
	v := verdict(t, newInput(warm(), Switch, Params{Datacenter: dcB}), check.Confirmations{})
	assert.Equal(t, check.Allowed, v.Outcome, "failed: %v", v.Failed)

	v = verdict(t, newInput(stretch(), Switch, Params{Datacenter: dcB}), check.Confirmations{})
	assert.Equal(t, check.Allowed, v.Outcome, "failed: %v", v.Failed)
}

func TestChecks_invalidStageBlocksSwitch(t *testing.T) {
	for _, dc := range []string{dcA, dcB} {
		t.Run(dc, func(t *testing.T) {
			s := warm()
			invalidStage(s, dc)

			v := verdict(t, newInput(s, Switch, Params{Datacenter: dcB}), check.Confirmations{})
			require.Equal(t, check.Blocked, v.Outcome)
			assert.Equal(t, []check.Check{find(t, v.Checks, check.NomadStagesValid, dc)}, v.Failed)
		})
	}
}

// isolatedA is warm after dc_a went away: the standby of dc_b stopped streaming.
func isolatedA() *collect.Snapshot {
	s := warm()
	cut(s, dcA)
	editProbe(s, dcB, "pg-dc_b-1", func(p *patroni.State) { p.ReplicationState = "stopped" })

	return s
}

func TestChecks_failoverNeedsIsolation(t *testing.T) {
	in := newInput(isolatedA(), Failover, Params{Datacenter: dcB})

	v := verdict(t, in, check.Confirmations{})
	require.Equal(t, check.NeedsConfirmation, v.Outcome, "failed: %v", v.Failed)
	assert.Equal(t, []check.Check{find(t, v.Checks, check.CoordIsolation, "")}, v.Unconfirmed)

	v = verdict(t, in, check.Confirmations{Isolation: true, MaxDiscardBytes: 10})
	require.Equal(t, check.Allowed, v.Outcome)
	assert.Equal(t, check.Confirmations{Isolation: true}, v.Confirmed)
	assert.Empty(t, v.Warnings, "the old active datacenter is not one that may be split")
}

func TestChecks_partialAdvance(t *testing.T) {
	s := isolatedA()
	s.Voters[0].KV = down[collect.KV]()
	s.Voters[1] = kvVoter(dcB, state(6, dcB))

	for _, a := range []Action{Switch, Demote, Repoint, MarkRecovered, AppsSync} {
		t.Run(string(a), func(t *testing.T) {
			v := verdict(t, newInput(s, a, Params{Datacenter: dcB}), check.Confirmations{Isolation: true})
			assert.Equal(t, check.Blocked, v.Outcome)
			assert.Contains(t, v.Failed, find(t, v.Checks, check.CoordNoUncommitted, ""))
		})
	}
}

// A failover proceeds from the highest record that unreachable voters may hold: none of
// the coordination checks blocks it.
func TestChecks_partialAdvanceAllowsFailover(t *testing.T) {
	s := warm()
	partial(s)
	s.Observer = collect.Instance{Datacenter: dcA, Node: "dcctl-" + dcA}

	// Generation 6 makes dc_b active: dc_a stopped its apps and was demoted before dc_b
	// went away.
	d, _ := s.Datacenter(dcA)
	d.Nomad = up(stoppedNomad())

	editPatroni(s, dcA, func(p *collect.Patroni) { memberNamed(p, "pg-a1").Role = patroni.ClusterRoleStandbyLeader })

	v := verdict(t, newInput(s, Failover, Params{Datacenter: dcA}), check.Confirmations{Isolation: true})

	for _, f := range v.Failed {
		assert.NotContains(t, string(f.ID), "coord.", "%s: %s", f.ID, f.Detail)
	}

	assert.Equal(t, check.Pass, find(t, v.Checks, check.CoordNoUncommitted, "").Result)
	assert.Equal(t, check.Pass, find(t, v.Checks, check.CoordTargetValid, dcA).Result)
}

// TestRefusal_factsOfCoordinationChecks pins the facts the refusal reads to what the
// coordination checks write.
func TestRefusal_factsOfCoordinationChecks(t *testing.T) {
	tests := []struct {
		name     string
		snap     func(t *testing.T) *collect.Snapshot
		action   Action
		params   Params
		code     codes.Code
		reason   errinfo.Reason
		metadata map[string]string
	}{
		{
			name: "no_kv_answers",
			snap: snap(func(s *collect.Snapshot) {
				for i := range s.Voters {
					s.Voters[i].KV = down[collect.KV]()
				}
			}),
			code: codes.Unavailable, reason: errinfo.ReasonLockUnavailable,
			metadata: map[string]string{"datacenters": "dc_a,dc_b"},
		},
		{
			name: "lock_held",
			snap: snap(func(s *collect.Snapshot) { s.Voters[1].KV.Data.Lock = lockEntry("s-1") }),
			code: codes.Aborted, reason: errinfo.ReasonLockBusy,
			metadata: map[string]string{"holder": "dcctl-dc_a", "datacenter": "datacenters/" + dcA, "operation": "operations/op-9"},
		},
		{
			name: "operation_running",
			snap: withOp(operation("op-2", dcctlv1.Operation_RUNNING, dcB, dcB), nil),
			code: codes.FailedPrecondition, reason: errinfo.ReasonOperationRunning,
			metadata: map[string]string{"operation": "operations/op-2"},
		},
		{
			name: "operation_copy_unreadable",
			snap: snap(func(s *collect.Snapshot) {
				s.Voters[0].KV.Data.Op = &consul.KVEntry{Key: kv.OpKey, Value: []byte("{")}
			}),
			code: codes.FailedPrecondition, reason: errinfo.ReasonPreflightFailed,
		},
		{
			name:   "resume_running_operation",
			snap:   withOp(operation("op-2", dcctlv1.Operation_RUNNING, dcB, dcB), nil),
			action: Resume, params: Params{Operation: "op-2"},
			code: codes.FailedPrecondition, reason: errinfo.ReasonOperationNotInterrupted,
			metadata: map[string]string{"operation": "operations/op-2", "state": "RUNNING"},
		},
		{
			name:   "abandon_finished_operation",
			snap:   withOp(operation("op-2", dcctlv1.Operation_SUCCEEDED, dcB, dcB), nil),
			action: Abandon, params: Params{Operation: "op-2"},
			code: codes.FailedPrecondition, reason: errinfo.ReasonOperationNotInterrupted,
			metadata: map[string]string{"operation": "operations/op-2", "state": "SUCCEEDED"},
		},
		{
			name: "resume_missing_operation",
			snap: snap(nil), action: Resume, params: Params{Operation: "op-2"},
			code: codes.NotFound, reason: errinfo.ReasonOperationNotFound,
			metadata: map[string]string{"operation": "operations/op-2"},
		},
		{
			name: "abandon_where_no_kv_answers",
			snap: withOp(operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB), func(s *collect.Snapshot) {
				for i := range s.Voters {
					s.Voters[i].KV = down[collect.KV]()
				}
			}),
			action: Abandon, params: Params{Operation: "op-2"},
			code: codes.FailedPrecondition, reason: errinfo.ReasonPreflightFailed,
		},
		{
			name: "abandon_with_unread_copy",
			snap: withOp(operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB), func(s *collect.Snapshot) {
				s.Voters[0].KV = down[collect.KV]()
			}),
			action: Abandon, params: Params{Operation: "op-2"},
			code: codes.FailedPrecondition, reason: errinfo.ReasonConfirmationRequired,
		},
		{
			name: "resume_with_invalid_copy",
			snap: withOp(operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB), func(s *collect.Snapshot) {
				s.Voters[0].KV.Data.Op = &consul.KVEntry{Key: kv.OpKey, Value: []byte("{")}
			}),
			action: Resume, params: Params{Operation: "op-2"},
			code: codes.FailedPrecondition, reason: errinfo.ReasonOperationRunning,
		},
		{
			name: "resume_with_other_operation",
			snap: func(t *testing.T) *collect.Snapshot {
				t.Helper()

				s := withOp(operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB), nil)(t)
				b, err := kv.EncodeProto(operation("op-3", dcctlv1.Operation_INTERRUPTED, dcA, dcA))
				require.NoError(t, err)

				s.Voters[0].KV.Data.Op.Value = b

				return s
			},
			action: Resume, params: Params{Operation: "op-2"},
			code: codes.FailedPrecondition, reason: errinfo.ReasonOperationRunning,
			metadata: map[string]string{"operation": "operations/op-3"},
		},
		{
			name: "resume_with_unread_copy",
			snap: withOp(operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB), func(s *collect.Snapshot) {
				s.Voters[0].KV = down[collect.KV]()
			}),
			action: Resume, params: Params{Operation: "op-2"},
			code: codes.FailedPrecondition, reason: errinfo.ReasonConfirmationRequired,
		},
		{
			name: "another_datacenter_leads",
			snap: snap(nil), action: Demote, params: Params{Datacenter: dcA},
			code: codes.Unavailable, reason: errinfo.ReasonLeaderUnavailable,
			metadata: map[string]string{"datacenters": dcA},
		},
		{
			name: "leading_instance_critical",
			snap: snap(func(s *collect.Snapshot) {
				d, _ := s.Datacenter(dcB)
				d.Services.Data.Dcctl[0].Status = "critical"
			}),
			code: codes.Unavailable, reason: errinfo.ReasonLeaderUnavailable,
			metadata: map[string]string{"instance": "dcctl-" + dcB},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			action, params := tt.action, tt.params
			if action == "" {
				action, params = Switch, Params{Datacenter: dcB}
			}

			v := verdict(t, newInput(tt.snap(t), action, params), check.Confirmations{})

			st, ok := errinfo.Status(answer.Refusal(v, nil, dcctlv1.Operation_MODE_UNSPECIFIED))
			require.True(t, ok)
			assert.Equal(t, tt.code, st.Code(), st.Message())

			var info *errdetails.ErrorInfo

			for _, d := range st.Details() {
				if d, ok := d.(*errdetails.ErrorInfo); ok {
					info = d
				}
			}

			require.NotNil(t, info)
			assert.Equal(t, string(tt.reason), info.GetReason())
			assert.Equal(t, tt.metadata, info.GetMetadata())
		})
	}
}

// precondition is a change of a healthy snapshot that breaks the check id of an action;
// without mutate, the datacenter of the action is one that is not configured.
type precondition struct {
	id     check.ID
	mutate func(t *testing.T, s *collect.Snapshot)
}

func onSnap(fn func(s *collect.Snapshot)) func(t *testing.T, s *collect.Snapshot) {
	return func(_ *testing.T, s *collect.Snapshot) { fn(s) }
}

func runningOp(t *testing.T, s *collect.Snapshot) {
	t.Helper()
	setOp(t, s, operation("op-2", dcctlv1.Operation_RUNNING, dcB, dcB))
}

func lockHeld(s *collect.Snapshot) { s.Voters[1].KV.Data.Lock = lockEntry("s-1") }

func emptyArbiter(s *collect.Snapshot) { s.Arbiter = new(up(collect.Arbiter{})) }

// Every precondition of apps sync, resolve, init and the arbiter initialization refuses
// the action on its own, through the set of the action and the decision on it; the
// healthy installation is allowed.
func TestPreconditions_installation(t *testing.T) {
	tests := []struct {
		name    string
		action  Action
		params  Params
		healthy func(s *collect.Snapshot)
		given   check.Confirmations
		pre     []precondition
	}{
		{
			name: "apps_sync", action: AppsSync,
			healthy: func(s *collect.Snapshot) { s.Observer = collect.Instance{Datacenter: dcA, Node: "dcctl-" + dcA} },
			pre: []precondition{
				{check.CoordStatePresent, onSnap(uninitialized)},
				{check.CoordNoOperation, runningOp},
				{check.CoordLockFree, onSnap(lockHeld)},
				{check.CoordLeaderReachable, onSnap(func(s *collect.Snapshot) {
					d, _ := s.Datacenter(dcA)
					d.Services.Data.Dcctl[0].Status = "critical"
				})},
				{check.CoordNoConflict, onSnap(conflict)},
				{check.CoordNoUncommitted, onSnap(partial)},
				{check.CoordNoSplit, onSnap(func(s *collect.Snapshot) {
					d, _ := s.Datacenter(dcB)
					d.Nomad = up(runningNomad())
				})},
				{check.PatroniActivePrimary, onSnap(func(s *collect.Snapshot) { cutPatroni(s, dcA) })},
				{check.NomadReachable, onSnap(func(s *collect.Snapshot) { cutNomad(s, dcA) })},
				{check.NomadStagesValid, onSnap(func(s *collect.Snapshot) { invalidStage(s, dcA) })},
				{check.NomadActivePlan, onSnap(func(s *collect.Snapshot) { cutNomad(s, dcA) })},
			},
		},
		{
			name: "resolve", action: Resolve, params: Params{Datacenter: dcB}, healthy: conflict,
			given: check.Confirmations{Isolation: true},
			pre: []precondition{
				{check.ResolveConflict, onSnap(func(s *collect.Snapshot) {
					s.Voters[0] = kvVoter(dcA, state(6, dcB))
					s.Voters[1] = kvVoter(dcB, state(6, dcB))
				})},
				{check.ResolveWinner, nil},
				{check.CoordNoOperation, runningOp},
				{check.CoordLockFree, onSnap(lockHeld)},
				{check.CoordLeaderReachable, onSnap(func(s *collect.Snapshot) {
					d, _ := s.Datacenter(dcB)
					d.Services.Data.Dcctl = nil
				})},
			},
		},
		{
			name: "init", action: Init, params: Params{Datacenter: dcA}, healthy: uninitialized,
			pre: []precondition{
				{check.InitStateAbsent, onSnap(func(s *collect.Snapshot) { s.Voters[1] = kvVoter(dcB, state(2, dcA)) })},
				{check.InitAllReachable, onSnap(func(s *collect.Snapshot) { s.Voters[1].KV = down[collect.KV]() })},
				{check.InitActiveValid, nil},
				{check.InitActiveHasPrimary, onSnap(func(s *collect.Snapshot) { cutPatroni(s, dcB) })},
			},
		},
		{
			name: "arbiter_init", action: ArbiterInit, healthy: emptyArbiter,
			pre: []precondition{
				{check.CoordNoOperation, runningOp},
				{check.InitAllReachable, onSnap(func(s *collect.Snapshot) { s.Voters[1].KV = down[collect.KV]() })},
				{check.ArbiterReachable, onSnap(func(s *collect.Snapshot) { s.Arbiter = new(down[collect.Arbiter]()) })},
				{check.ArbiterEmpty, onSnap(func(s *collect.Snapshot) { s.Arbiter = new(up(collect.Arbiter{Initialized: true})) })},
				{check.ArbiterStatesEqual, onSnap(func(s *collect.Snapshot) { s.Voters[1] = kvVoter(dcB, state(5, dcA, dcB)) })},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			healthy := func() *collect.Snapshot {
				s := warm()
				tt.healthy(s)

				return s
			}

			v := verdict(t, newInput(healthy(), tt.action, tt.params), tt.given)
			require.Equal(t, check.Allowed, v.Outcome, "failed: %v, unconfirmed: %v", v.Failed, v.Unconfirmed)

			ids := make([]check.ID, 0, len(v.Checks))
			for _, c := range v.Checks {
				ids = append(ids, c.ID)
			}

			for _, p := range tt.pre {
				require.Contains(t, ids, p.id, "%s is in the set of %s", p.id, tt.action)

				t.Run(string(p.id), func(t *testing.T) {
					s, params := healthy(), tt.params
					if p.mutate != nil {
						p.mutate(t, s)
					} else {
						params.Datacenter = "dc_x"
					}

					v := verdict(t, newInput(s, tt.action, params), tt.given)
					assert.NotEqual(t, check.Allowed, v.Outcome)
					assert.True(t, slices.ContainsFunc(v.Failed, func(c check.Check) bool { return c.ID == p.id }),
						"%s fails: %v", p.id, v.Failed)
				})
			}
		})
	}
}

// Resolve needs the isolation confirmed, whatever the mode.
func TestPreconditions_resolveNeedsIsolation(t *testing.T) {
	s := warm()
	conflict(s)

	v := verdict(t, newInput(s, Resolve, Params{Datacenter: dcB}), check.Confirmations{})
	require.Equal(t, check.NeedsConfirmation, v.Outcome)
	require.Len(t, v.Unconfirmed, 1)
	assert.Equal(t, check.CoordIsolation, v.Unconfirmed[0].ID)
}

// A resolve that did not write its record resumes over the conflict, which then does not
// refuse it, and confirms the isolation anew.
func TestResume_resolve(t *testing.T) {
	op := operation("op-r", dcctlv1.Operation_INTERRUPTED, dcB, dcB)
	op.Type = dcctlv1.Operation_RESOLVE_CONFLICT
	op.PreviousGeneration, op.NewGeneration = 6, 7
	op.Steps = []*dcctlv1.Operation_Step{{Type: dcctlv1.Operation_Step_GENERATION, State: dcctlv1.Operation_Step_FAILED}}

	s := warm()
	conflict(s)
	setOp(t, s, op)

	in := newInput(s, Resume, Params{Operation: "op-r"})

	assert.Equal(t, check.Skip, in.noConflict().Result)

	v := verdict(t, in, check.Confirmations{})
	require.Equal(t, check.NeedsConfirmation, v.Outcome, "failed: %v", v.Failed)
	assert.Equal(t, check.CoordIsolation, v.Unconfirmed[0].ID)

	v = verdict(t, in, check.Confirmations{Isolation: true})
	assert.Equal(t, check.Allowed, v.Outcome, "failed: %v", v.Failed)
}

// A choice within a side of a conflict resumes over the conflict, which does not refuse
// it, and needs no confirmation anew: the step judges the payloads the operation records.
func TestResume_choice(t *testing.T) {
	op := operation("op-c", dcctlv1.Operation_INTERRUPTED, dcB, dcA)
	op.Type = dcctlv1.Operation_CHOOSE_STATE_RECORD
	op.Steps = []*dcctlv1.Operation_Step{{Type: dcctlv1.Operation_Step_GENERATION, State: dcctlv1.Operation_Step_FAILED}}

	s := warm()
	conflict(s)
	setOp(t, s, op)

	in := newInput(s, Resume, Params{Operation: "op-c"})

	assert.Equal(t, check.Skip, in.noConflict().Result)

	v := verdict(t, in, check.Confirmations{})
	assert.Equal(t, check.Allowed, v.Outcome, "failed: %v", v.Failed)
}

// splitInput is the input of action on s whose record the action starts from is split,
// as the voters of warm_standby leave it in payloadSplit. Stretch has a single voter,
// which cannot split, so its view is split by hand.
func splitInput(t *testing.T, s *collect.Snapshot, action Action, p Params) *Input {
	t.Helper()

	if s.Profile != warm().Profile {
		in := newInput(s, action, p)
		require.NotNil(t, in.Status.View.Effective)
		in.Status.View.Effective.Settled = false

		return in
	}

	op := s.Voters[0].KV.Data.Op

	payloadSplit(s)

	s.Voters[0].KV.Data.Op = op

	return newInput(s, action, p)
}

// A switch and a failover of both profiles are refused on a payload split by name,
// before anything stops: the generation they write cannot start from such a record.
func TestPayloadSplitRefusesSwitchAndFailover(t *testing.T) {
	for _, profile := range []struct {
		name string
		snap func() *collect.Snapshot
	}{{name: "warm_standby", snap: warm}, {name: "stretch", snap: stretch}} {
		for _, action := range []Action{Switch, Failover} {
			t.Run(profile.name+"/"+string(action), func(t *testing.T) {
				cs, err := Checks(newInput(profile.snap(), action, Params{Datacenter: dcB}))
				require.NoError(t, err)
				assert.Equal(t, check.Pass, find(t, cs, check.CoordPayloadSettled, "").Result)

				cs, err = Checks(splitInput(t, profile.snap(), action, Params{Datacenter: dcB}))
				require.NoError(t, err)

				c := find(t, cs, check.CoordPayloadSettled, "")
				assert.Equal(t, check.Fail, c.Result)
				assert.Contains(t, c.Detail, "chosen explicitly")

				v := check.Decide(cs, check.Confirmations{Isolation: true, NotMaxLSN: true, MaxDiscardBytes: 1 << 40})
				assert.Equal(t, check.Blocked, v.Outcome)
				assert.Contains(t, v.Failed, c)
			})
		}
	}
}

// A switch or a failover resumed before its generation is written sees the split too.
func TestPayloadSplitRefusesResumeBeforeGeneration(t *testing.T) {
	for _, profile := range []struct {
		name string
		snap func() *collect.Snapshot
	}{{name: "warm_standby", snap: warm}, {name: "stretch", snap: stretch}} {
		for _, typ := range []dcctlv1.Operation_Type{dcctlv1.Operation_SWITCH, dcctlv1.Operation_FAILOVER} {
			t.Run(profile.name+"/"+typ.String(), func(t *testing.T) {
				op := recoveryOp(typ,
					stepIn(dcctlv1.Operation_Step_GENERATION, dcctlv1.Operation_Step_FAILED),
					stepIn(dcctlv1.Operation_Step_APPS_START, dcctlv1.Operation_Step_PENDING),
				)

				s := profile.snap()
				setOp(t, s, op)

				cs, err := Checks(splitInput(t, s, Resume, Params{Operation: "op-2"}))
				require.NoError(t, err)
				assert.Equal(t, check.Fail, find(t, cs, check.CoordPayloadSettled, "").Result)

				op.Steps[0].State = dcctlv1.Operation_Step_SUCCEEDED
				s = profile.snap()
				setOp(t, s, op)

				cs, err = Checks(splitInput(t, s, Resume, Params{Operation: "op-2"}))
				require.NoError(t, err)

				for _, c := range cs {
					assert.NotEqual(t, check.CoordPayloadSettled, c.ID, "the generation is written, nothing starts from the record")
				}
			})
		}
	}
}

// A switch interrupted in its generation step: generation 6 of dc_b reached the KV of
// dc_b only, the KV of dc_a holds 5. The voters do not tell the record the operation
// starts from, so the resume does not fail on a split it cannot read: the write of the
// step finishes the record.
func TestPayloadSplitSkipsUndeterminedRecordOnResume(t *testing.T) {
	for _, arbiterDown := range []bool{true, false} {
		s := warm()
		old, next := state(5, dcA), state(6, dcB)
		next.OpID = "op-2"
		s.Voters[0] = kvVoter(dcA, old)
		s.Voters[1] = kvVoter(dcB, next)

		if arbiterDown {
			s.Arbiter = new(down[collect.Arbiter]())
		} else {
			s.Arbiter = arbiterWith(old)
		}

		op := operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB)
		op.PreviousGeneration, op.NewGeneration = 5, 6
		op.Steps = []*dcctlv1.Operation_Step{
			{Type: dcctlv1.Operation_Step_APPS_STOP, State: dcctlv1.Operation_Step_SUCCEEDED},
			{Type: dcctlv1.Operation_Step_GENERATION, State: dcctlv1.Operation_Step_FAILED},
			{Type: dcctlv1.Operation_Step_PATRONI_SWITCHOVER, State: dcctlv1.Operation_Step_PENDING, PointOfNoReturn: true},
		}
		setOp(t, s, op)

		cs, err := Checks(newInput(s, Resume, Params{Operation: "op-2"}))
		require.NoError(t, err)

		c := find(t, cs, check.CoordPayloadSettled, "")
		assert.NotEqual(t, check.Fail, c.Result, "arbiter down %v", arbiterDown)

		v := check.Decide(cs, check.Confirmations{Isolation: true})
		assert.NotContains(t, v.Failed, c)
	}
}

// failoverOp is an interrupted failover from dc_a to dc_b whose promotion is in state
// promote; with others it repoints them.
func failoverOp(promote dcctlv1.Operation_Step_State, others ...string) *dcctlv1.Operation {
	op := operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB)
	op.Type = dcctlv1.Operation_FAILOVER

	step := func(typ dcctlv1.Operation_Step_Type, dc string, st dcctlv1.Operation_Step_State) *dcctlv1.Operation_Step {
		return &dcctlv1.Operation_Step{Type: typ, Datacenter: "datacenters/" + dc, State: st}
	}

	op.Steps = []*dcctlv1.Operation_Step{
		step(dcctlv1.Operation_Step_GENERATION, dcB, dcctlv1.Operation_Step_SUCCEEDED),
		step(dcctlv1.Operation_Step_APPS_STOP, dcA, dcctlv1.Operation_Step_SUCCEEDED),
		step(dcctlv1.Operation_Step_PATRONI_DEMOTE, dcA, dcctlv1.Operation_Step_SUCCEEDED),
		step(dcctlv1.Operation_Step_PATRONI_PROMOTE, dcB, promote),
		step(dcctlv1.Operation_Step_APPS_START, dcB, dcctlv1.Operation_Step_PENDING),
	}

	for _, dc := range others {
		op.Steps = append(op.Steps, step(dcctlv1.Operation_Step_PATRONI_REPOINT, dc, dcctlv1.Operation_Step_PENDING))
	}

	return op
}

// A failover resumed before its promotion decides the isolation and the WAL its
// promotion discards anew, against the standbys it repoints only.
func TestResumeFailoverBeforePromote(t *testing.T) {
	s := withC(warm(), 4950)
	setOp(t, s, failoverOp(dcctlv1.Operation_Step_FAILED, dcC))

	cs, err := Checks(newInput(s, Resume, Params{Operation: "op-2"}))
	require.NoError(t, err)

	iso := find(t, cs, check.CoordIsolation, "")
	assert.Equal(t, check.ConfirmIsolation, iso.Confirmation)
	assert.Equal(t, []any{map[string]any{"datacenter": dcA, "patroni_reachable": true, "role": "primary"}}, iso.Facts["datacenters"])

	lsn := find(t, cs, check.PatroniTargetMaxLSN, dcB)
	assert.Equal(t, check.Fail, lsn.Result)
	assert.Contains(t, lsn.Detail, dcC)
	requireStruct(t, cs...)

	v := check.Decide(cs, check.Confirmations{Isolation: true})
	assert.Equal(t, check.NeedsConfirmation, v.Outcome)

	// dc_a is primary at 5000, dc_b received 4900: the demotion of dc_a discards 100.
	discard := find(t, cs, check.PatroniSourceDiscard, dcA)
	assert.Equal(t, check.Fail, discard.Result)
	assert.Equal(t, int64(100), discard.Facts["divergence_bytes"])

	v = check.Decide(cs, check.Confirmations{Isolation: true, NotMaxLSN: true})
	assert.Equal(t, check.NeedsConfirmation, v.Outcome)

	v = check.Decide(cs, check.Confirmations{Isolation: true, NotMaxLSN: true, MaxDiscardBytes: 100})
	assert.Equal(t, check.Allowed, v.Outcome)
	assert.Equal(t, check.Confirmations{Isolation: true, NotMaxLSN: true, MaxDiscardBytes: 100}, v.Confirmed)
}

func TestResumeFailoverChecks(t *testing.T) {
	tests := []struct {
		name string
		op   *dcctlv1.Operation
		// lsn is the result of patroni.target_max_lsn; empty when the set has none.
		lsn       check.Result
		isolation bool
	}{
		{
			name: "standby_not_on_route", op: failoverOp(dcctlv1.Operation_Step_PENDING),
			lsn: check.Skip, isolation: true,
		},
		{name: "promoted", op: failoverOp(dcctlv1.Operation_Step_SUCCEEDED, dcC)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := withC(warm(), 4950)
			setOp(t, s, tt.op)

			cs, err := Checks(newInput(s, Resume, Params{Operation: "op-2"}))
			require.NoError(t, err)

			var (
				lsn       check.Result
				isolation bool
			)

			for _, c := range cs {
				if c.ID == check.PatroniTargetMaxLSN {
					lsn = c.Result

					assert.Contains(t, c.Facts, "target", "the facts of the target are kept whatever the result")
				}

				isolation = isolation || c.ID == check.CoordIsolation
			}

			assert.Equal(t, tt.lsn, lsn)
			assert.Equal(t, tt.isolation, isolation)
		})
	}
}

// recoveryOp is an interrupted operation of typ on dc_b whose steps are in the states
// given, in order.
func recoveryOp(typ dcctlv1.Operation_Type, steps ...*dcctlv1.Operation_Step) *dcctlv1.Operation {
	op := operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB)
	op.Type, op.Steps = typ, steps

	return op
}

func stepIn(typ dcctlv1.Operation_Step_Type, st dcctlv1.Operation_Step_State) *dcctlv1.Operation_Step {
	return &dcctlv1.Operation_Step{Type: typ, Datacenter: "datacenters/" + dcB, State: st}
}

// A resumed demote or repoint whose Patroni step did not succeed confirms the discard
// anew, on the divergence measured now; once the step succeeded nothing is asked.
func TestResumeRecoveryDiscard(t *testing.T) {
	const (
		demote  = dcctlv1.Operation_Step_PATRONI_DEMOTE
		repoint = dcctlv1.Operation_Step_PATRONI_REPOINT
		follow  = dcctlv1.Operation_Step_PATRONI_FOLLOW
		ok      = dcctlv1.Operation_Step_SUCCEEDED
	)

	tests := []struct {
		name string
		op   *dcctlv1.Operation
		// asked is set when patroni.divergence of dc_b fails in the set; took makes dc_b a
		// standby of dc_a, which skips it.
		asked, took bool
	}{
		{
			name:  "demote_failed",
			op:    recoveryOp(dcctlv1.Operation_DEMOTE, stepIn(demote, dcctlv1.Operation_Step_FAILED), stepIn(follow, dcctlv1.Operation_Step_PENDING)),
			asked: true,
		},
		{
			name: "demote_done",
			op:   recoveryOp(dcctlv1.Operation_DEMOTE, stepIn(demote, ok), stepIn(follow, dcctlv1.Operation_Step_FAILED)),
		},
		{
			name:  "repoint_failed",
			op:    recoveryOp(dcctlv1.Operation_REPOINT, stepIn(repoint, dcctlv1.Operation_Step_FAILED)),
			asked: true,
		},
		{
			name: "demote_took_before_the_crash",
			op:   recoveryOp(dcctlv1.Operation_DEMOTE, stepIn(demote, dcctlv1.Operation_Step_FAILED), stepIn(follow, dcctlv1.Operation_Step_PENDING)),
			took: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := warm()
			if !tt.took {
				diverged(s)
			}

			setOp(t, s, tt.op)

			cs, err := Checks(newInput(s, Resume, Params{Operation: "op-2"}))
			require.NoError(t, err)
			requireStruct(t, cs...)

			if tt.took {
				assert.Equal(t, check.Skip, find(t, cs, check.PatroniDivergence, dcB).Result)

				return
			}

			found := false

			for _, c := range cs {
				if c.ID == check.PatroniDivergence {
					found = true

					assert.Equal(t, dcB, c.Datacenter)
					assert.Equal(t, check.Fail, c.Result)
					require.NotNil(t, c.DiscardBytes)
					assert.Equal(t, int64(400), *c.DiscardBytes)
				}
			}

			assert.Equal(t, tt.asked, found)

			if !tt.asked {
				return
			}

			v := check.Decide(cs, check.Confirmations{MaxDiscardBytes: 399})
			assert.Equal(t, check.NeedsConfirmation, v.Outcome)

			v = check.Decide(cs, check.Confirmations{MaxDiscardBytes: 400})
			assert.Equal(t, check.Allowed, v.Outcome)
			assert.Equal(t, int64(400), v.Confirmed.MaxDiscardBytes)
		})
	}
}

// A resumed demote or mark-recovered whose write did not succeed refuses a payload split.
func TestResumeMarkRecoveredPayloadSplit(t *testing.T) {
	demote := recoveryOp(dcctlv1.Operation_DEMOTE,
		stepIn(dcctlv1.Operation_Step_GENERATION, dcctlv1.Operation_Step_FAILED),
		stepIn(dcctlv1.Operation_Step_PATRONI_DEMOTE, dcctlv1.Operation_Step_SUCCEEDED),
		stepIn(dcctlv1.Operation_Step_PATRONI_FOLLOW, dcctlv1.Operation_Step_PENDING),
	)

	splitSnap := warm()
	payloadSplit(splitSnap)
	setOp(t, splitSnap, demote)

	demoteChecks, err := Checks(newInput(splitSnap, Resume, Params{Operation: "op-2"}))
	require.NoError(t, err)
	assert.Equal(t, check.Fail, find(t, demoteChecks, check.CoordPayloadSettled, "").Result)

	op := recoveryOp(dcctlv1.Operation_MARK_RECOVERED,
		stepIn(dcctlv1.Operation_Step_PATRONI_FOLLOW, dcctlv1.Operation_Step_SUCCEEDED),
		stepIn(dcctlv1.Operation_Step_GENERATION, dcctlv1.Operation_Step_FAILED),
	)

	for _, split := range []bool{false, true} {
		s := warm()
		if split {
			payloadSplit(s)
		}

		setOp(t, s, op)

		cs, err := Checks(newInput(s, Resume, Params{Operation: "op-2"}))
		require.NoError(t, err)

		want := check.Pass
		if split {
			want = check.Fail
		}

		assert.Equal(t, want, find(t, cs, check.CoordPayloadSettled, "").Result, "split %v", split)
	}

	s := warm()
	payloadSplit(s)

	op.Steps[1].State = dcctlv1.Operation_Step_SUCCEEDED
	setOp(t, s, op)

	cs, err := Checks(newInput(s, Resume, Params{Operation: "op-2"}))
	require.NoError(t, err)

	for _, c := range cs {
		assert.NotEqual(t, check.CoordPayloadSettled, c.ID, "the write succeeded, nothing is written on resume")
	}
}

// stretchFailoverOp is an interrupted failover of stretch from dc_a to dc_b whose step
// of Patroni is in state failover.
func stretchFailoverOp(failover dcctlv1.Operation_Step_State) *dcctlv1.Operation {
	op := operation("op-2", dcctlv1.Operation_INTERRUPTED, dcB, dcB)
	op.Type = dcctlv1.Operation_FAILOVER

	step := func(typ dcctlv1.Operation_Step_Type, dc string, st dcctlv1.Operation_Step_State) *dcctlv1.Operation_Step {
		return &dcctlv1.Operation_Step{Type: typ, Datacenter: "datacenters/" + dc, State: st}
	}

	op.Steps = []*dcctlv1.Operation_Step{
		step(dcctlv1.Operation_Step_GENERATION, dcB, dcctlv1.Operation_Step_SUCCEEDED),
		step(dcctlv1.Operation_Step_APPS_STOP, dcA, dcctlv1.Operation_Step_SUCCEEDED),
		step(dcctlv1.Operation_Step_PATRONI_FAILOVER, dcB, failover),
		step(dcctlv1.Operation_Step_APPS_START, dcB, dcctlv1.Operation_Step_PENDING),
	}

	return op
}

// A failover of stretch resumed before its step of Patroni decides the isolation of the
// datacenter it fails over from and the loss of the candidate anew.
func TestResumeStretchFailoverBeforeFailover(t *testing.T) {
	s := stretch()
	noLeader(s)
	editPatroni(s, dcA, func(p *collect.Patroni) { memberNamed(p, "pg-3").Lag = i64(300) })
	setOp(t, s, stretchFailoverOp(dcctlv1.Operation_Step_FAILED))

	cs, err := Checks(newInput(s, Resume, Params{Operation: "op-2"}))
	require.NoError(t, err)

	iso := find(t, cs, check.CoordIsolation, "")
	dcs, ok := iso.Facts["datacenters"].([]any)
	require.True(t, ok)
	require.Len(t, dcs, 1)
	assert.Equal(t, dcA, dcs[0].(map[string]any)["datacenter"])

	loss := find(t, cs, check.PatroniCandidateLoss, dcB)
	assert.Equal(t, check.Fail, loss.Result)
	require.NotNil(t, loss.DiscardBytes)
	assert.Equal(t, int64(300), *loss.DiscardBytes)

	for _, c := range cs {
		assert.NotEqual(t, check.PatroniTargetMaxLSN, c.ID, "stretch has no other standby cluster")
		assert.NotEqual(t, check.PatroniSourceDiscard, c.ID, "stretch demotes nothing")
	}

	assert.Equal(t, check.NeedsConfirmation, check.Decide(cs, check.Confirmations{Isolation: true, MaxDiscardBytes: 299}).Outcome)

	v := check.Decide(cs, check.Confirmations{Isolation: true, MaxDiscardBytes: 300})
	assert.Equal(t, check.Allowed, v.Outcome)
	assert.Equal(t, check.Confirmations{Isolation: true, MaxDiscardBytes: 300}, v.Confirmed)
}

func TestResumeStretchFailoverAfterFailover(t *testing.T) {
	for _, st := range []dcctlv1.Operation_Step_State{dcctlv1.Operation_Step_SUCCEEDED, dcctlv1.Operation_Step_SKIPPED} {
		t.Run(st.String(), func(t *testing.T) {
			s := stretch()
			setOp(t, s, stretchFailoverOp(st))

			cs, err := Checks(newInput(s, Resume, Params{Operation: "op-2"}))
			require.NoError(t, err)

			for _, c := range cs {
				assert.NotEqual(t, check.CoordIsolation, c.ID)
				assert.NotEqual(t, check.PatroniCandidateLoss, c.ID)
			}
		})
	}
}
