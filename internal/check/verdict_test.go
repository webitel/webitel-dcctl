package check_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/kv"
)

func pass(id check.ID) check.Check {
	return check.Check{ID: id, Result: check.Pass, Effect: check.Block}
}

func blockFail(id check.ID) check.Check {
	return check.Check{ID: id, Result: check.Fail, Effect: check.Block}
}

func confirm(id check.ID, c check.Confirmation) check.Check {
	return check.Check{ID: id, Result: check.Fail, Effect: check.Confirm, Confirmation: c}
}

func discard(id check.ID, n *int64) check.Check {
	c := confirm(id, check.ConfirmMaxDiscardBytes)
	c.DiscardBytes = n

	return c
}

func i64(v int64) *int64 { return &v }

func TestDecide(t *testing.T) {
	isolation := confirm(check.CoordIsolation, check.ConfirmIsolation)
	notMax := confirm(check.PatroniTargetMaxLSN, check.ConfirmNotMaxLSN)
	diverged := discard(check.PatroniDivergence, i64(100))
	unknown := discard(check.PatroniDivergence, nil)
	warned := check.Check{ID: check.PatroniOthersFollowSource, Result: check.Warn, Effect: check.WarnOnly}
	skipped := check.Check{ID: check.PatroniTargetCandidate, Result: check.Skip, Effect: check.Block}
	lockBusy := blockFail(check.CoordLockFree)

	tests := []struct {
		name   string
		checks []check.Check
		given  check.Confirmations
		want   check.Verdict
	}{
		{
			name:   "all_pass",
			checks: []check.Check{pass(check.CoordStatePresent), skipped},
			want:   check.Verdict{Outcome: check.Allowed},
		},
		{
			name:   "block_wins_over_confirmation",
			checks: []check.Check{lockBusy, isolation},
			want: check.Verdict{
				Outcome: check.Blocked, Failed: []check.Check{lockBusy}, Unconfirmed: []check.Check{isolation},
			},
		},
		{
			name:   "isolation_missing",
			checks: []check.Check{isolation, notMax},
			given:  check.Confirmations{NotMaxLSN: true},
			want: check.Verdict{
				Outcome: check.NeedsConfirmation, Unconfirmed: []check.Check{isolation},
			},
		},
		{
			name:   "isolation_given",
			checks: []check.Check{isolation},
			given:  check.Confirmations{Isolation: true, NotMaxLSN: true, MaxDiscardBytes: 7},
			want:   check.Verdict{Outcome: check.Allowed, Confirmed: check.Confirmations{Isolation: true}},
		},
		{
			name:   "bound_equals_discard",
			checks: []check.Check{diverged},
			given:  check.Confirmations{MaxDiscardBytes: 100},
			want:   check.Verdict{Outcome: check.Allowed, Confirmed: check.Confirmations{MaxDiscardBytes: 100}},
		},
		{
			name:   "bound_below_discard",
			checks: []check.Check{diverged},
			given:  check.Confirmations{MaxDiscardBytes: 99},
			want:   check.Verdict{Outcome: check.NeedsConfirmation, Unconfirmed: []check.Check{diverged}},
		},
		{
			name:   "unknown_discard_blocks",
			checks: []check.Check{unknown, isolation},
			given:  check.Confirmations{MaxDiscardBytes: 1 << 62},
			want: check.Verdict{
				Outcome: check.Blocked, Failed: []check.Check{unknown}, Unconfirmed: []check.Check{isolation},
			},
		},
		{
			name:   "unknown_result_blocks",
			checks: []check.Check{{ID: check.CoordQuorum, Effect: check.Block}},
			want: check.Verdict{
				Outcome: check.Blocked, Failed: []check.Check{{ID: check.CoordQuorum, Effect: check.Block}},
			},
		},
		{
			name:   "unknown_confirmation_blocks",
			checks: []check.Check{confirm(check.CoordIsolation, "reason")},
			given:  check.Confirmations{Isolation: true, NotMaxLSN: true, MaxDiscardBytes: 1 << 62},
			want: check.Verdict{
				Outcome: check.Blocked, Failed: []check.Check{confirm(check.CoordIsolation, "reason")},
			},
		},
		{
			name:   "warn_does_not_block",
			checks: []check.Check{warned, pass(check.CoordQuorum)},
			want:   check.Verdict{Outcome: check.Allowed, Warnings: []check.Check{warned}},
		},
		{
			name:   "fail_of_informational_check_blocks",
			checks: []check.Check{{ID: check.VerifyState, Result: check.Fail}},
			want: check.Verdict{
				Outcome: check.Blocked, Failed: []check.Check{{ID: check.VerifyState, Result: check.Fail}},
			},
		},
		{
			name:   "confirm_without_field_blocks",
			checks: []check.Check{{ID: check.CoordIsolation, Result: check.Fail, Effect: check.Confirm}},
			given:  check.Confirmations{Isolation: true},
			want: check.Verdict{
				Outcome: check.Blocked,
				Failed:  []check.Check{{ID: check.CoordIsolation, Result: check.Fail, Effect: check.Confirm}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := check.Decide(tt.checks, tt.given)

			tt.want.Checks = tt.checks
			assert.Equal(t, tt.want, got)
		})
	}
}

func records(id check.ID, c check.Confirmation, rs ...kv.State) check.Check {
	out := confirm(id, c)
	out.Records = rs

	return out
}

// A record confirmation covers its check only when it lists exactly the records of the
// check, compared without updated_at.
func TestDecide_records(t *testing.T) {
	x := kv.State{Generation: 5, Revision: 1, ActiveDatacenter: "dc_a", OpID: "op5"}
	y := x
	y.PatroniTimeline = 6
	shown := y
	shown.UpdatedAt = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	discarded := records(check.ChooseDiscardedRecords, check.ConfirmDiscardedRecords, x, y)
	reseed := records(check.ReseedRecord, check.ConfirmReseedRecord, x)

	tests := []struct {
		name   string
		checks []check.Check
		given  check.Confirmations
		want   check.Verdict
	}{
		{
			name:   "discarded_exact",
			checks: []check.Check{discarded},
			given:  check.Confirmations{DiscardedRecords: []kv.State{shown, x}},
			want: check.Verdict{
				Outcome: check.Allowed, Confirmed: check.Confirmations{DiscardedRecords: []kv.State{shown, x}},
			},
		},
		{
			name:   "discarded_missing",
			checks: []check.Check{discarded},
			want:   check.Verdict{Outcome: check.NeedsConfirmation, Unconfirmed: []check.Check{discarded}},
		},
		{
			name:   "discarded_other",
			checks: []check.Check{discarded},
			given:  check.Confirmations{DiscardedRecords: []kv.State{x}},
			want:   check.Verdict{Outcome: check.NeedsConfirmation, Unconfirmed: []check.Check{discarded}},
		},
		{
			name:   "discarded_without_records_blocks",
			checks: []check.Check{confirm(check.ChooseDiscardedRecords, check.ConfirmDiscardedRecords)},
			given:  check.Confirmations{DiscardedRecords: []kv.State{x}},
			want: check.Verdict{
				Outcome: check.Blocked,
				Failed:  []check.Check{confirm(check.ChooseDiscardedRecords, check.ConfirmDiscardedRecords)},
			},
		},
		{
			name:   "reseed_exact",
			checks: []check.Check{reseed},
			given:  check.Confirmations{ReseedRecord: &x},
			want:   check.Verdict{Outcome: check.Allowed, Confirmed: check.Confirmations{ReseedRecord: &x}},
		},
		{
			name:   "reseed_other",
			checks: []check.Check{reseed},
			given:  check.Confirmations{ReseedRecord: &y},
			want:   check.Verdict{Outcome: check.NeedsConfirmation, Unconfirmed: []check.Check{reseed}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := check.Decide(tt.checks, tt.given)

			tt.want.Checks = tt.checks
			assert.Equal(t, tt.want, got)
		})
	}
}

// A lost voters confirmation covers its check only when it names exactly the voters of
// the check, each once, in any order; isolation does not cover it.
func TestDecide_lostVoters(t *testing.T) {
	arbiter, dcB, dcC, consul := check.Voter{Arbiter: true}, check.Voter{Datacenter: "dc_b"}, check.Voter{Datacenter: "dc_c"}, check.Voter{}

	lost := confirm(check.OpGenerationDetermined, check.ConfirmLostVoters)
	lost.LostVoters = []check.Voter{dcB, arbiter}
	stretch := confirm(check.OpGenerationDetermined, check.ConfirmLostVoters)
	stretch.LostVoters = []check.Voter{consul}
	none := confirm(check.OpGenerationDetermined, check.ConfirmLostVoters)

	needs := func(c check.Check) check.Verdict {
		return check.Verdict{Outcome: check.NeedsConfirmation, Unconfirmed: []check.Check{c}}
	}

	tests := []struct {
		name   string
		checks []check.Check
		given  check.Confirmations
		want   check.Verdict
	}{
		{
			name: "exact_any_order", checks: []check.Check{lost},
			given: check.Confirmations{LostVoters: []check.Voter{arbiter, dcB}},
			want:  check.Verdict{Outcome: check.Allowed, Confirmed: check.Confirmations{LostVoters: []check.Voter{arbiter, dcB}}},
		},
		{name: "missing_voter", checks: []check.Check{lost}, given: check.Confirmations{LostVoters: []check.Voter{dcB}}, want: needs(lost)},
		{
			name: "extra_voter", checks: []check.Check{lost},
			given: check.Confirmations{LostVoters: []check.Voter{dcB, arbiter, dcC}}, want: needs(lost),
		},
		{
			name: "other_voter", checks: []check.Check{lost},
			given: check.Confirmations{LostVoters: []check.Voter{dcB, dcC}}, want: needs(lost),
		},
		{
			name: "repeated_voter", checks: []check.Check{lost},
			given: check.Confirmations{LostVoters: []check.Voter{dcB, dcB}}, want: needs(lost),
		},
		{
			name: "datacenter_is_not_the_arbiter", checks: []check.Check{lost},
			given: check.Confirmations{LostVoters: []check.Voter{dcB, {Datacenter: "arbiter"}}}, want: needs(lost),
		},
		{
			name: "stretch_consul", checks: []check.Check{stretch},
			given: check.Confirmations{LostVoters: []check.Voter{consul}},
			want:  check.Verdict{Outcome: check.Allowed, Confirmed: check.Confirmations{LostVoters: []check.Voter{consul}}},
		},
		{name: "isolation_does_not_cover", checks: []check.Check{lost}, given: check.Confirmations{Isolation: true}, want: needs(lost)},
		{
			name: "without_voters_blocks", checks: []check.Check{none},
			given: check.Confirmations{LostVoters: []check.Voter{dcB}},
			want:  check.Verdict{Outcome: check.Blocked, Failed: []check.Check{none}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := check.Decide(tt.checks, tt.given)

			tt.want.Checks = tt.checks
			assert.Equal(t, tt.want, got)
		})
	}
}

// An unread copies confirmation covers its check only when it names exactly the
// datacenters of the check, each once, in any order.
func TestDecide_unreadCopies(t *testing.T) {
	unread := confirm(check.OpCopiesRead, check.ConfirmUnreadOperationCopies)
	unread.UnreadCopies = []string{"dc_a", "dc_c"}
	none := confirm(check.OpCopiesRead, check.ConfirmUnreadOperationCopies)

	needs := func(c check.Check) check.Verdict {
		return check.Verdict{Outcome: check.NeedsConfirmation, Unconfirmed: []check.Check{c}}
	}

	tests := []struct {
		name   string
		checks []check.Check
		given  check.Confirmations
		want   check.Verdict
	}{
		{
			name: "exact_any_order", checks: []check.Check{unread},
			given: check.Confirmations{UnreadCopies: []string{"dc_c", "dc_a"}},
			want:  check.Verdict{Outcome: check.Allowed, Confirmed: check.Confirmations{UnreadCopies: []string{"dc_c", "dc_a"}}},
		},
		{name: "none", checks: []check.Check{unread}, want: needs(unread)},
		{name: "subset", checks: []check.Check{unread}, given: check.Confirmations{UnreadCopies: []string{"dc_a"}}, want: needs(unread)},
		{
			name: "superset", checks: []check.Check{unread},
			given: check.Confirmations{UnreadCopies: []string{"dc_a", "dc_b", "dc_c"}}, want: needs(unread),
		},
		{
			name: "repeated", checks: []check.Check{unread},
			given: check.Confirmations{UnreadCopies: []string{"dc_a", "dc_a"}}, want: needs(unread),
		},
		{
			name: "lost_voters_do_not_cover", checks: []check.Check{unread},
			given: check.Confirmations{LostVoters: []check.Voter{{Datacenter: "dc_a"}, {Datacenter: "dc_c"}}}, want: needs(unread),
		},
		{
			name: "without_datacenters_blocks", checks: []check.Check{none},
			given: check.Confirmations{UnreadCopies: []string{"dc_a"}},
			want:  check.Verdict{Outcome: check.Blocked, Failed: []check.Check{none}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := check.Decide(tt.checks, tt.given)

			tt.want.Checks = tt.checks
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestConfirmationsIsZero(t *testing.T) {
	assert.True(t, check.Confirmations{}.IsZero())
	assert.False(t, check.Confirmations{DiscardedRecords: []kv.State{{Generation: 1}}}.IsZero())
	assert.False(t, check.Confirmations{ReseedRecord: &kv.State{}}.IsZero())
	assert.False(t, check.Confirmations{MaxDiscardBytes: 1}.IsZero())
	assert.False(t, check.Confirmations{LostVoters: []check.Voter{{Arbiter: true}}}.IsZero())
	assert.False(t, check.Confirmations{UnreadCopies: []string{"dc_a"}}.IsZero())
}
