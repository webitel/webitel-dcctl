package answer_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/preflight/answer"
)

func TestCheck(t *testing.T) {
	tests := []struct {
		name string
		in   check.Check
		want *dcctlv1.Check
	}{
		{
			name: "pass_block",
			in:   check.Check{ID: check.CoordLockFree, Result: check.Pass, Effect: check.Block, Detail: "the lock is free"},
			want: &dcctlv1.Check{Id: "coord.lock_free", Result: dcctlv1.Check_PASS, Effect: dcctlv1.Check_BLOCK, Detail: "the lock is free"},
		},
		{
			name: "fail_confirm",
			in: check.Check{
				ID: check.PatroniDivergence, Result: check.Fail, Effect: check.Confirm,
				Confirmation: check.ConfirmMaxDiscardBytes, Datacenter: "dc_a", DiscardBytes: new(int64(4096)),
			},
			want: &dcctlv1.Check{
				Id: "patroni.divergence", Result: dcctlv1.Check_FAIL, Effect: dcctlv1.Check_CONFIRM,
				Confirmation: "max_discard_bytes", Datacenter: "datacenters/dc_a", DiscardBytes: new(int64(4096)),
			},
		},
		{
			name: "fail_confirm_lost_voters",
			in: check.Check{
				ID: check.OpGenerationDetermined, Result: check.Fail, Effect: check.Confirm, Confirmation: check.ConfirmLostVoters,
				LostVoters: []check.Voter{{Datacenter: "dc_b"}, {Arbiter: true}, {}},
			},
			want: &dcctlv1.Check{
				Id: "op.generation_determined", Result: dcctlv1.Check_FAIL, Effect: dcctlv1.Check_CONFIRM, Confirmation: "lost_voters",
				LostVoters: []*dcctlv1.VoterRef{
					{Type: dcctlv1.VoterRef_DATACENTER, Datacenter: "datacenters/dc_b"},
					{Type: dcctlv1.VoterRef_ARBITER},
					{Type: dcctlv1.VoterRef_DATACENTER},
				},
			},
		},
		{
			name: "fail_confirm_unread_copies",
			in: check.Check{
				ID: check.OpCopiesRead, Result: check.Fail, Effect: check.Confirm,
				Confirmation: check.ConfirmUnreadOperationCopies, UnreadCopies: []string{"dc_a", "dc_c"},
			},
			want: &dcctlv1.Check{
				Id: "op.copies_read", Result: dcctlv1.Check_FAIL, Effect: dcctlv1.Check_CONFIRM,
				Confirmation: "unread_operation_copies", UnreadOperationCopies: []string{"datacenters/dc_a", "datacenters/dc_c"},
			},
		},
		{
			name: "fail_confirm_amount_unknown",
			in: check.Check{
				ID: check.PatroniDivergence, Result: check.Fail, Effect: check.Confirm,
				Confirmation: check.ConfirmMaxDiscardBytes, Datacenter: "dc_a",
			},
			want: &dcctlv1.Check{
				Id: "patroni.divergence", Result: dcctlv1.Check_FAIL, Effect: dcctlv1.Check_CONFIRM,
				Confirmation: "max_discard_bytes", Datacenter: "datacenters/dc_a",
			},
		},
		{
			name: "warn_warn_only",
			in:   check.Check{ID: check.NomadTargetNodes, Result: check.Warn, Effect: check.WarnOnly},
			want: &dcctlv1.Check{Id: "nomad.target_nodes", Result: dcctlv1.Check_WARN, Effect: dcctlv1.Check_WARN_ONLY},
		},
		{
			name: "skip_without_effect",
			in:   check.Check{ID: check.VerifyJobs, Result: check.Skip},
			want: &dcctlv1.Check{Id: "verify.jobs", Result: dcctlv1.Check_SKIP},
		},
		{
			name: "unknown_result_and_effect",
			in:   check.Check{ID: "x.y", Result: "maybe", Effect: "later"},
			want: &dcctlv1.Check{Id: "x.y"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := answer.Check(tt.in)
			require.NoError(t, err)
			assert.True(t, proto.Equal(tt.want, got), "Check() = %v; want %v", got, tt.want)
		})
	}
}

func TestCheck_facts(t *testing.T) {
	facts := map[string]any{
		"lag_bytes": int64(52428800), "holder": "dcctl-dc_a", "reachable": false,
		"voters": []any{map[string]any{"name": "dc_a", "generation": 7}},
	}

	got, err := answer.Check(check.Check{ID: check.PatroniTargetLag, Result: check.Fail, Facts: facts})
	require.NoError(t, err)

	want, err := structpb.NewStruct(facts)
	require.NoError(t, err)
	assert.True(t, proto.Equal(want, got.GetFacts()), "facts = %v; want %v", got.GetFacts(), want)
}

func TestCheck_factsStructCannotHold(t *testing.T) {
	_, err := answer.Check(check.Check{ID: check.PatroniTargetLag, Facts: map[string]any{"ch": make(chan int)}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "patroni.target_lag")
}

func TestChecks(t *testing.T) {
	got, err := answer.Checks([]check.Check{
		{ID: check.CoordLockFree, Result: check.Pass},
		{ID: check.CoordNoOperation, Result: check.Fail},
	})
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "coord.lock_free", got[0].GetId())
	assert.Equal(t, "coord.no_operation", got[1].GetId())

	_, err = answer.Checks([]check.Check{{ID: check.CoordQuorum, Facts: map[string]any{"f": func() {}}}})
	require.Error(t, err)
}

func TestConfirmation(t *testing.T) {
	assert.Nil(t, answer.Confirmation(check.Confirmations{}))

	got := answer.Confirmation(check.Confirmations{Isolation: true, MaxDiscardBytes: 1024})
	want := &dcctlv1.Confirmation{Isolation: true, MaxDiscardBytes: 1024}
	assert.True(t, proto.Equal(want, got), "Confirmation() = %v; want %v", got, want)
}

// The records of a confirmation go both ways, by name in the API and by ID in dcctl.
func TestConfirmationsOf(t *testing.T) {
	x := kv.State{Generation: 5, Revision: 1, ActiveDatacenter: "dc_a", OpID: "op5", PatroniTimeline: 6, NeedsRecovery: []string{"dc_b"}}
	y := kv.State{Generation: 5, Revision: 1, ActiveDatacenter: "dc_a", OpID: "op5", Forced: true}
	api := &dcctlv1.Confirmation{
		Isolation: true,
		DiscardedRecords: []*dcctlv1.StateRecord{{
			Generation: 5, Revision: 1, ActiveDatacenter: "datacenters/dc_a", Operation: "operations/op5", PatroniTimeline: 6,
			NeedsRecoveryDatacenters: []string{"datacenters/dc_b"},
		}},
		ReseedRecord: &dcctlv1.StateRecord{Generation: 5, Revision: 1, ActiveDatacenter: "datacenters/dc_a", Operation: "operations/op5", Forced: true},
		LostVoters: []*dcctlv1.VoterRef{
			{Type: dcctlv1.VoterRef_DATACENTER, Datacenter: "datacenters/dc_b"},
			{Type: dcctlv1.VoterRef_ARBITER},
			{Type: dcctlv1.VoterRef_DATACENTER},
		},
		UnreadOperationCopies: []string{"datacenters/dc_c", "datacenters/dc_a"},
	}

	got := answer.ConfirmationsOf(api)
	assert.Equal(t, check.Confirmations{
		Isolation: true, DiscardedRecords: []kv.State{x}, ReseedRecord: &y,
		LostVoters:   []check.Voter{{Datacenter: "dc_b"}, {Arbiter: true}, {}},
		UnreadCopies: []string{"dc_c", "dc_a"},
	}, got)

	back := answer.Confirmation(got)
	assert.True(t, proto.Equal(api, back), "Confirmation() = %v; want %v", back, api)

	assert.Equal(t, check.Confirmations{}, answer.ConfirmationsOf(nil))
}
