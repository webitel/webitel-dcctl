package preflight

import (
	"cmp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/collect"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/preflight/answer"
	"github.com/webitel/webitel-dcctl/internal/source/consul"
)

// splitPayloads are the payloads payloadSplit leaves: x on dc_a, y on the arbiter.
func splitPayloads() (x, y kv.State) {
	x, y = state(5, dcA, dcB), state(5, dcA)
	x.Revision, y.Revision = 1, 1

	return x, y
}

func chooseInput(t *testing.T, chosen kv.State, fn func(s *collect.Snapshot)) *Input {
	t.Helper()

	return newInput(snap(fn)(t), Choose, Params{Datacenter: chosen.ActiveDatacenter, Record: &chosen})
}

// Keeping one payload of a split needs exactly the other payloads confirmed, also for a
// dry run; the refusal lists them in the facts of choose.discarded_records.
func TestChoose_confirmation(t *testing.T) {
	x, y := splitPayloads()
	in := chooseInput(t, y, payloadSplit)

	for _, given := range []check.Confirmations{{}, {DiscardedRecords: []kv.State{y}}, {DiscardedRecords: []kv.State{x, y}}} {
		v := verdict(t, in, given)
		require.Equal(t, check.NeedsConfirmation, v.Outcome, "failed: %v", v.Failed)
		require.Len(t, v.Unconfirmed, 1)
		assert.Equal(t, check.ChooseDiscardedRecords, v.Unconfirmed[0].ID)

		err := answer.Refusal(v, nil, dcctlv1.Operation_QUORUM)
		require.Equal(t, errinfo.ReasonConfirmationRequired, errinfo.ReasonOf(err), "%v", err)

		info, ok := errinfo.Status(err)
		require.True(t, ok)

		var pre *dcctlv1.Preflight

		for _, d := range info.Details() {
			if p, ok := d.(*dcctlv1.Preflight); ok {
				pre = p
			}
		}

		require.NotNil(t, pre)

		var discarded *dcctlv1.Check

		for _, c := range pre.GetChecks() {
			if c.GetId() == string(check.ChooseDiscardedRecords) {
				discarded = c
			}
		}

		require.NotNil(t, discarded)
		assert.Equal(t, dcctlv1.Check_FAIL, discarded.GetResult())
		assert.Equal(t, dcctlv1.Check_CONFIRM, discarded.GetEffect())
		assert.Equal(t, "discarded_records", discarded.GetConfirmation())

		records := discarded.GetFacts().AsMap()["records"].([]any) //nolint:forcetypeassert // the fact is a list
		require.Len(t, records, 1)
		assert.Equal(t, map[string]any{
			"generation": float64(5), "revision": float64(1), "active_datacenter": dcA, "op_id": "op-1", "forced": false,
			"patroni_timeline": float64(3), "needs_recovery": []any{dcB}, "voters": []any{dcA},
		}, records[0])
	}

	shown := x
	shown.UpdatedAt = observed

	v := verdict(t, in, check.Confirmations{DiscardedRecords: []kv.State{shown}})
	require.Equal(t, check.Allowed, v.Outcome, "failed: %v, unconfirmed: %v", v.Failed, v.Unconfirmed)
	assert.Equal(t, []kv.State{shown}, v.Confirmed.DiscardedRecords)
}

// The payload to keep must be one of a split record; nothing then needs confirming.
func TestChooseChecks_notSplit(t *testing.T) {
	x, _ := splitPayloads()
	other := x
	other.PatroniTimeline = 9

	tests := []struct {
		name   string
		chosen kv.State
		fn     func(s *collect.Snapshot)
	}{
		{name: "settled", chosen: state(5, dcA)},
		{name: "payload_nobody_holds", chosen: other, fn: payloadSplit},
		{name: "another_record", chosen: state(4, dcB), fn: payloadSplit},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := ChooseChecks(chooseInput(t, tt.chosen, tt.fn).Status.View, tt.chosen)
			require.Len(t, cs, 2)
			assert.Equal(t, check.Fail, cs[0].Result, cs[0].Detail)
			assert.Equal(t, check.Skip, cs[1].Result)
			requireStruct(t, cs...)

			v := check.Decide(cs, check.Confirmations{DiscardedRecords: []kv.State{x}})
			assert.Equal(t, check.Blocked, v.Outcome)
		})
	}
}

// A payload of a side of a conflict is chosen within that side.
func TestChooseChecks_conflictSide(t *testing.T) {
	x, y := state(6, dcA), state(6, dcA)
	x.Forced, y.Forced, x.Revision, y.Revision, y.PatroniTimeline = true, true, 1, 1, 4

	other := state(6, dcB)
	other.Forced = true

	in := chooseInput(t, x, func(s *collect.Snapshot) {
		s.Voters[0] = kvVoter(dcA, x)
		s.Voters[1] = kvVoter(dcB, other)
		s.Arbiter = arbiterWith(y)
	})
	require.Len(t, in.Status.View.Conflict, 2)

	cs := ChooseChecks(in.Status.View, x)
	assert.Equal(t, check.Pass, cs[0].Result, cs[0].Detail)
	assert.Equal(t, []kv.State{y}, cs[1].Records)
}

// absentKV is the Consul KV of dc answering without dcctl/state.
func absentKV(dc string) collect.Voter {
	return collect.Voter{Datacenter: dc, KV: up(collect.KV{Meta: consul.QueryMeta{KnownLeader: true}})}
}

// lostKey is 2 datacenters without an arbiter where the Consul KV of dc_b lost the key.
func lostKey(s *collect.Snapshot) {
	s.Voters[1] = absentKV(dcB)
	s.Arbiter = nil
}

func TestReseed_confirmation(t *testing.T) {
	in := newInput(snap(lostKey)(t), Reseed, Params{Datacenter: dcB})
	held := state(5, dcA)

	v := verdict(t, in, check.Confirmations{})
	require.Equal(t, check.NeedsConfirmation, v.Outcome, "failed: %v", v.Failed)
	require.Len(t, v.Unconfirmed, 1)
	assert.Equal(t, check.ReseedRecord, v.Unconfirmed[0].ID)
	assert.Equal(t, []kv.State{held}, v.Unconfirmed[0].Records)

	err := answer.Refusal(v, nil, dcctlv1.Operation_MODE_UNSPECIFIED)
	require.Equal(t, errinfo.ReasonConfirmationRequired, errinfo.ReasonOf(err), "%v", err)

	info, ok := errinfo.Status(err)
	require.True(t, ok)

	for _, d := range info.Details() {
		if pf, ok := d.(*errdetails.PreconditionFailure); ok {
			require.Len(t, pf.GetViolations(), 1)
			assert.Equal(t, "reseed_record", pf.GetViolations()[0].GetSubject())
		}
	}

	other := held
	other.Revision = 1

	v = verdict(t, in, check.Confirmations{ReseedRecord: &other})
	assert.Equal(t, check.NeedsConfirmation, v.Outcome)

	v = verdict(t, in, check.Confirmations{ReseedRecord: &held})
	assert.Equal(t, check.Allowed, v.Outcome, "failed: %v", v.Failed)
}

// A reseed is refused by name in stretch, for a KV that holds a record or does not
// answer, and when the other voters give nothing to copy.
func TestReseed_refused(t *testing.T) {
	tests := []struct {
		name   string
		snap   func() *collect.Snapshot
		dc     string
		failed check.ID
	}{
		{name: "stretch", snap: stretch, dc: dcB, failed: check.CoordProfile},
		{name: "holds_a_record", snap: warm, dc: dcB, failed: check.ReseedStateAbsent},
		{name: "does_not_answer", snap: func() *collect.Snapshot {
			s := warm()
			lostKey(s)
			s.Voters[1].KV = down[collect.KV]()

			return s
		}, dc: dcB, failed: check.ReseedStateAbsent},
		{name: "arbiter", snap: func() *collect.Snapshot {
			s := warm()
			lostKey(s)

			return s
		}, dc: "arbiter", failed: check.ReseedStateAbsent},
		{name: "nothing_to_copy", snap: func() *collect.Snapshot {
			s := warm()
			lostKey(s)
			s.Voters[0] = absentKV(dcA)

			return s
		}, dc: dcB, failed: check.ReseedRecordSettled},
		{name: "other_voter_unknown", snap: func() *collect.Snapshot {
			s := withC(warm(), 4900)
			lostKey(s)
			s.Voters[2].KV = down[collect.KV]()

			return s
		}, dc: dcB, failed: check.ReseedRecordSettled},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			held := state(5, dcA)
			v := verdict(t, newInput(tt.snap(), Reseed, Params{Datacenter: tt.dc}), check.Confirmations{ReseedRecord: &held})

			require.Equal(t, check.Blocked, v.Outcome)

			var ids []check.ID
			for _, c := range v.Failed {
				ids = append(ids, c.ID)
			}

			assert.Contains(t, ids, tt.failed)
			requireStruct(t, v.Checks...)
		})
	}
}

// A choice and a reseed are never reverted by an abandon either: the abandon is refused
// while a voter holds what they wrote, and needs the voters that may hold it unseen
// confirmed lost.
func TestAbandonable_choiceAndReseed(t *testing.T) {
	present := func(name string, s kv.State) coord.VoterState {
		return coord.PresentState(name, coord.KindKV, entry(kv.StateKey, s).Value, 42)
	}
	absent := func(name string) coord.VoterState {
		return coord.VoterState{Name: name, Kind: coord.KindKV, Status: coord.StatusAbsent}
	}
	down := func(name string) coord.VoterState {
		return coord.VoterState{Name: name, Kind: coord.KindKV, Status: coord.StatusUnreachable, Err: errDown}
	}

	x, y := splitPayloads()
	kept := x
	kept.Revision = 2

	choice := &dcctlv1.Operation{
		Name: "operations/op-c", Type: dcctlv1.Operation_CHOOSE_STATE_RECORD, Target: "datacenters/" + dcA,
		PreviousGeneration: 5,
		Request:            &dcctlv1.Operation_ChooseStateRecord{ChooseStateRecord: &dcctlv1.ChooseStateRecordRequest{Record: answer.StateRecord(x)}},
		Confirmation:       &dcctlv1.Confirmation{DiscardedRecords: []*dcctlv1.StateRecord{answer.StateRecord(y)}},
	}
	later := state(6, dcA)

	held := state(5, dcA)
	reseed := &dcctlv1.Operation{
		Name: "operations/op-s", Type: dcctlv1.Operation_RESEED_VOTER, Target: "datacenters/" + dcB,
		PreviousGeneration: 5, Confirmation: &dcctlv1.Confirmation{ReseedRecord: answer.StateRecord(held)},
	}

	tests := []struct {
		name   string
		op     *dcctlv1.Operation
		voters []coord.VoterState
		want   check.Result
		effect check.Effect
	}{
		{name: "choice_not_written", op: choice, voters: []coord.VoterState{present(dcA, x), present(dcC, y)}, want: check.Pass},
		{name: "choice_written_in_part", op: choice, voters: []coord.VoterState{present(dcA, kept), present(dcC, y)}, want: check.Fail},
		{name: "choice_may_be_held", op: choice, voters: []coord.VoterState{present(dcA, x), present(dcC, y), down(dcB)}, want: check.Fail, effect: check.Confirm},
		{
			name: "choice_held_where_not_read", op: choice,
			voters: []coord.VoterState{down(dcA), present(dcC, y), present(dcB, y)}, want: check.Fail, effect: check.Confirm,
		},
		{
			name: "choice_held_with_quorum", op: choice,
			voters: []coord.VoterState{present(dcA, kept), present(dcC, y), down(dcB)}, want: check.Fail,
		},
		{
			name: "choice_held_without_quorum", op: choice,
			voters: []coord.VoterState{present(dcA, kept), down(dcC), down(dcB)}, want: check.Fail, effect: check.Confirm,
		},
		{
			name: "choice_record_moved_on", op: choice,
			voters: []coord.VoterState{present(dcA, kept), present(dcC, later), present(dcB, later)}, want: check.Pass,
		},
		{name: "reseed_not_written", op: reseed, voters: []coord.VoterState{present(dcA, held), absent(dcB)}, want: check.Pass},
		{name: "reseed_written", op: reseed, voters: []coord.VoterState{present(dcA, held), present(dcB, held)}, want: check.Fail},
		{name: "reseed_may_be_held", op: reseed, voters: []coord.VoterState{present(dcA, held), down(dcB)}, want: check.Fail, effect: check.Confirm},
		{
			name: "reseed_counts_only_its_target", op: reseed,
			voters: []coord.VoterState{present(dcA, held), absent(dcB), down(dcC)}, want: check.Pass,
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

	c := GenerationDetermined(choice, coord.Evaluate([]coord.VoterState{present(dcA, x), present(dcC, y), down(dcB)}))
	assert.Equal(t, check.ConfirmLostVoters, c.Confirmation)
	assert.Equal(t, []any{dcB}, c.Facts["unknown"])
	assert.Equal(t, check.NeedsConfirmation, check.Decide([]check.Check{c}, check.Confirmations{Isolation: true}).Outcome)
	assert.Equal(t, check.Allowed, check.Decide([]check.Check{c}, check.Confirmations{LostVoters: []check.Voter{{Datacenter: dcB}}}).Outcome)

	c = GenerationDetermined(choice, coord.Evaluate([]coord.VoterState{present(dcA, kept), present(dcC, y), down(dcB)}))
	assert.Equal(t, check.Blocked, check.Decide([]check.Check{c}, check.Confirmations{LostVoters: []check.Voter{{Datacenter: dcB}}}).Outcome,
		"a holder that answers is resumed, lost voters notwithstanding")
	assert.Contains(t, c.Detail, "is held by dc_a")

	c = GenerationDetermined(reseed, coord.Evaluate([]coord.VoterState{present(dcA, held), down(dcB)}))
	assert.Equal(t, []any{dcB}, c.Facts["unknown"])
	assert.Equal(t, []check.Voter{{Datacenter: dcB}}, c.LostVoters)
	assert.Equal(t, check.Allowed, check.Decide([]check.Check{c}, check.Confirmations{LostVoters: []check.Voter{{Datacenter: dcB}}}).Outcome)
	assert.Equal(t, []any{}, GenerationDetermined(reseed, coord.Evaluate([]coord.VoterState{present(dcA, held), absent(dcB)})).Facts["unknown"])
}
