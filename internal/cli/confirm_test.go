package cli

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
)

func confirmCheck(id, kind string, facts map[string]any) *dcctlv1.Check {
	c := testCheck(id, dcctlv1.Check_FAIL, dcctlv1.Check_CONFIRM, id+" failed")
	c.Confirmation = kind

	if facts != nil {
		c.Facts = mustStruct(facts)
	}

	return c
}

func TestNeedsOf(t *testing.T) {
	isolation := confirmCheck("coord.isolation", confIsolation, map[string]any{"mode": "forced_only"})
	notMax := confirmCheck("patroni.target_max_lsn", confNotMaxLSN, nil)
	divergence := confirmCheck("patroni.divergence", confMaxDiscard, map[string]any{"divergence_bytes": 4096.0})
	loss := confirmCheck("patroni.candidate_loss", confMaxDiscard, map[string]any{"lag_bytes": 8192.0})
	passed := testCheck("coord.lock_free", dcctlv1.Check_PASS, dcctlv1.Check_BLOCK, "free")
	blocked := testCheck("patroni.reachable", dcctlv1.Check_FAIL, dcctlv1.Check_BLOCK, "down")
	coveredPass := testCheck("coord.isolation", dcctlv1.Check_PASS, dcctlv1.Check_CONFIRM, "ok")
	noQuorum := testCheck(checkQuorum, dcctlv1.Check_WARN, dcctlv1.Check_WARN_ONLY, "1 of 3 voters answer")
	quorum := testCheck(checkQuorum, dcctlv1.Check_PASS, dcctlv1.Check_WARN_ONLY, "3 of 3 voters answer")

	tests := []struct {
		name     string
		checks   []*dcctlv1.Check
		resuming bool
		want     map[string]int64 // kind -> amount
	}{
		{"nothing", []*dcctlv1.Check{passed, blocked, coveredPass}, false, map[string]int64{}},
		{"failover", []*dcctlv1.Check{passed, isolation, notMax}, false, map[string]int64{confIsolation: -1, confNotMaxLSN: -1}},
		{"discard is the largest amount", []*dcctlv1.Check{divergence, loss}, false, map[string]int64{confMaxDiscard: 8192}},
		{"no quorum asks for isolation on resume", []*dcctlv1.Check{passed, noQuorum}, true, map[string]int64{confIsolation: -1}},
		{"no quorum is not a need of another action", []*dcctlv1.Check{noQuorum}, false, map[string]int64{}},
		{"quorum asks for nothing on resume", []*dcctlv1.Check{quorum}, true, map[string]int64{}},
		{"isolation asked twice is one need", []*dcctlv1.Check{isolation, noQuorum}, true, map[string]int64{confIsolation: -1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			needs, err := needsOf(tt.checks, tt.resuming)
			require.NoError(t, err)

			got := make(map[string]int64)
			for _, n := range needs {
				got[n.kind] = n.amount
			}

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestUnknownConfirmationBlocks(t *testing.T) {
	for _, kind := range []string{"quantum_flux", "", "ISOLATION", "max_discard_bytes "} {
		_, err := needsOf([]*dcctlv1.Check{confirmCheck("x.new", kind, nil)}, false)

		require.Error(t, err, "%q", kind)
		assert.Contains(t, err.Error(), "x.new")
		assert.Contains(t, err.Error(), "does not know")
	}
}

func TestDiscardAmountIsOnlyAWholeNumber(t *testing.T) {
	for name, facts := range map[string]map[string]any{
		"missing":    {"other": 1.0},
		"no facts":   nil,
		"negative":   {"divergence_bytes": -1.0},
		"fractional": {"divergence_bytes": 1.5},
		"a string":   {"divergence_bytes": "10"},
		"huge":       {"divergence_bytes": 1e30},
	} {
		needs, err := needsOf([]*dcctlv1.Check{confirmCheck("patroni.divergence", confMaxDiscard, facts)}, false)

		require.NoError(t, err, name)
		require.Len(t, needs, 1, name)
		assert.EqualValues(t, -1, needs[0].amount, name)
	}
}

func TestFactsDoNotDependOnOrder(t *testing.T) {
	a := confirmCheck("patroni.divergence", confMaxDiscard, map[string]any{"divergence_bytes": 1.0})
	b := confirmCheck("patroni.candidate_loss", confMaxDiscard, map[string]any{"lag_bytes": 1.0})

	assert.Equal(t, factsOf([]*dcctlv1.Check{a, b}), factsOf([]*dcctlv1.Check{b, a}))

	c := confirmCheck("patroni.divergence", confMaxDiscard, map[string]any{"divergence_bytes": 2.0})

	assert.NotEqual(t, factsOf([]*dcctlv1.Check{a}), factsOf([]*dcctlv1.Check{c}))
}

func need1(kind string, amount int64, facts string) need {
	return need{kind: kind, amount: amount, facts: facts}
}

func TestDecisions(t *testing.T) {
	d := decisions{
		confIsolation:  {facts: "f1"},
		confMaxDiscard: {facts: "f2", amount: 100},
	}

	assert.True(t, d.covers(need1(confIsolation, -1, "f1")))
	assert.False(t, d.covers(need1(confIsolation, -1, "other facts")), "the facts changed")
	assert.False(t, d.covers(need1(confNotMaxLSN, -1, "f1")), "another kind")
	assert.True(t, d.covers(need1(confMaxDiscard, 100, "f2")))
	assert.False(t, d.covers(need1(confMaxDiscard, 101, "f2")), "more than the operator saw")
	assert.False(t, d.covers(need1(confMaxDiscard, 100, "f3")), "the facts changed")
	assert.False(t, d.covers(need1(confMaxDiscard, -1, "f2")), "an amount that is not known is not covered by an answer")

	flagged := decisions{confIsolation: {flag: true}, confMaxDiscard: {flag: true, amount: 100}}

	assert.True(t, flagged.covers(need1(confIsolation, -1, "any")))
	assert.True(t, flagged.covers(need1(confMaxDiscard, 50, "any")))
	assert.False(t, flagged.covers(need1(confMaxDiscard, 101, "any")), "a flag does not cover more than it says")
	assert.True(t, flagged.covers(need1(confMaxDiscard, -1, "any")), "the server compares a flag with the amount")
}

func TestDecisionsKeepOnlyWhatStands(t *testing.T) {
	d := decisions{
		confIsolation:  {facts: "old"},
		confNotMaxLSN:  {facts: "same"},
		confMaxDiscard: {flag: true, amount: 10},
	}

	d.keep([]need{need1(confIsolation, -1, "new"), need1(confNotMaxLSN, -1, "same")})

	assert.Equal(t, decisions{confNotMaxLSN: {facts: "same"}}, d, "isolation was given to other facts, the bound is not asked for")
}

func TestConfirmationSendsOnlyWhatWasDecided(t *testing.T) {
	assert.Nil(t, decisions{}.confirmation(nil))

	c := decisions{confNotMaxLSN: {}}.confirmation(nil)
	assert.True(t, c.GetNotMaxLsn())
	assert.False(t, c.GetIsolation(), "isolation is not sent unless it was confirmed")
	assert.Zero(t, c.GetMaxDiscardBytes())

	c = decisions{confIsolation: {}, confMaxDiscard: {amount: 77}}.confirmation(nil)
	assert.True(t, c.GetIsolation())
	assert.EqualValues(t, 77, c.GetMaxDiscardBytes())
}

func TestRecordConfirmationsComeFromTheBase(t *testing.T) {
	base := &dcctlv1.Confirmation{DiscardedRecords: []*dcctlv1.StateRecord{stateRecord(7, 1, "dc_a", "dc_a")}}

	c := decisions{confDiscardedRecords: {flag: true}}.confirmation(base)
	assert.Len(t, c.GetDiscardedRecords(), 1)
	assert.Nil(t, c.GetReseedRecord())

	assert.Empty(t, decisions{confIsolation: {}}.confirmation(base).GetDiscardedRecords(), "not decided, not sent")

	o := offer{base: base}
	assert.Len(t, o.confirmation().GetDiscardedRecords(), 1, "--yes sends the base as it is")

	_, ok, err := o.answer(need{kind: confDiscardedRecords})
	require.NoError(t, err)
	assert.True(t, ok)

	_, ok, err = o.answer(need{kind: confReseedRecord})
	require.NoError(t, err)
	assert.False(t, ok, "there is no record to copy to give")
}

func TestOfferAnswers(t *testing.T) {
	bound := int64(500)
	o := offer{isolation: true, discard: &bound}

	_, ok, err := o.answer(need1(confIsolation, -1, "f"))
	require.NoError(t, err)
	assert.True(t, ok)

	_, ok, err = o.answer(need1(confNotMaxLSN, -1, "f"))
	require.NoError(t, err)
	assert.False(t, ok, "a flag that was not given answers nothing")

	// The flag answers; what is confirmed is the amount that was shown.
	dec, ok, err := o.answer(need1(confMaxDiscard, 300, "f"))
	require.NoError(t, err)
	assert.True(t, ok)
	assert.EqualValues(t, 300, dec.amount, "not the bound of the flag")

	dec, ok, err = o.answer(need1(confMaxDiscard, 500, "f"))
	require.NoError(t, err)
	assert.True(t, ok)
	assert.EqualValues(t, 500, dec.amount)

	_, ok, err = o.answer(need1(confMaxDiscard, 501, "f"))
	require.Error(t, err, "the bound is below what the checks show")
	assert.False(t, ok)
	assert.Contains(t, err.Error(), "needs --max-discard-bytes >= 501")

	dec, ok, err = o.answer(need1(confMaxDiscard, -1, "f"))
	require.NoError(t, err)
	assert.True(t, ok, "an amount the server does not tell is compared by the server")
	assert.EqualValues(t, 500, dec.amount)

	assert.Nil(t, offer{}.confirmation())
	assert.EqualValues(t, 500, o.confirmation().GetMaxDiscardBytes(), "--yes sends the bound as it is")
	assert.True(t, o.confirmation().GetIsolation())
}

func TestLostVotersNeed(t *testing.T) {
	a := lostVotersCheck("op.generation_determined", datacenterVoter("datacenters/dc_a"), arbiterVoter())
	reordered := lostVotersCheck("op.other", arbiterVoter(), datacenterVoter("datacenters/dc_a"))
	other := lostVotersCheck("op.other", datacenterVoter("datacenters/dc_b"))
	empty := lostVotersCheck("op.generation_determined")
	weird := &dcctlv1.VoterRef{Type: 9, Datacenter: "x"}

	tests := []struct {
		name    string
		checks  []*dcctlv1.Check
		want    []*dcctlv1.VoterRef
		wantErr string
	}{
		{"the_set_of_the_check", []*dcctlv1.Check{a}, a.GetLostVoters(), ""},
		{"the_same_set_in_another_order", []*dcctlv1.Check{a, reordered}, a.GetLostVoters(), ""},
		{"different_sets", []*dcctlv1.Check{a, other}, nil, "different sets of lost voters"},
		{"no_voters", []*dcctlv1.Check{empty}, nil, "names none"},
		{"unknown_type_is_kept_as_it_is", []*dcctlv1.Check{lostVotersCheck("c", weird)}, []*dcctlv1.VoterRef{weird}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			needs, err := needsOf(tt.checks, false)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)

				return
			}

			require.NoError(t, err)
			require.Len(t, needs, 1)
			assert.Equal(t, confLostVoters, needs[0].kind)
			require.Len(t, needs[0].voters, len(tt.want))

			for i, v := range tt.want {
				assert.True(t, proto.Equal(v, needs[0].voters[i]), "%v", needs[0].voters[i])
			}
		})
	}
}

func TestLostVotersDecision(t *testing.T) {
	a, b := []*dcctlv1.VoterRef{datacenterVoter("datacenters/dc_a")}, []*dcctlv1.VoterRef{arbiterVoter()}
	n := need{kind: confLostVoters, facts: "f", voters: a}

	tests := []struct {
		name string
		dec  decision
		want bool
	}{
		{"same_facts_and_voters", decision{facts: "f", voters: a}, true},
		{"flag_with_the_same_voters", decision{flag: true, voters: a}, true},
		{"facts_changed", decision{facts: "g", voters: a}, false},
		{"flag_voters_changed", decision{flag: true, voters: b}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, decisions{confLostVoters: tt.dec}.covers(n))
		})
	}

	c := decisions{confLostVoters: {voters: a}}.confirmation(nil)
	require.Len(t, c.GetLostVoters(), 1)
	assert.True(t, proto.Equal(a[0], c.GetLostVoters()[0]))
	assert.Empty(t, decisions{confIsolation: {}}.confirmation(nil).GetLostVoters(), "not decided, not sent")

	_, ok, err := offer{}.answer(n)
	require.NoError(t, err)
	assert.False(t, ok)

	_, ok, err = offer{lostVoters: true}.answer(n)
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestVoterLabel(t *testing.T) {
	tests := []struct {
		voter *dcctlv1.VoterRef
		want  string
	}{
		{arbiterVoter(), "arbiter"},
		{datacenterVoter(""), "Consul (stretch)"},
		{datacenterVoter("datacenters/dc_a"), "dc_a"},
		{&dcctlv1.VoterRef{Type: 9, Datacenter: "datacenters/dc_a"}, "voter of an unknown type 9 dc_a"},
		{&dcctlv1.VoterRef{}, "voter of an unknown type 0 -"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, voterLabel(tt.voter))
	}
}
