package coord_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/kv"
)

// The payloads of a split: revision 1 of generation 5 written by two writers that raced
// while dc_b was down.
var (
	payloadX = kv.State{Generation: 5, Revision: 1, ActiveDatacenter: "dc_a", OpID: "op5", PatroniTimeline: 6}
	payloadY = kv.State{Generation: 5, Revision: 1, ActiveDatacenter: "dc_a", OpID: "op5", PatroniTimeline: 6, NeedsRecovery: []string{"dc_b"}}
)

// splitVoters are dc_a holding X, the arbiter holding Y and dc_b down.
func splitVoters(t *testing.T) (a, b, arb *fakeVoter) {
	t.Helper()

	a = newFake("dc_a", coord.KindKV, stateJSON(t, payloadX))
	b = newFake("dc_b", coord.KindKV, nil)
	b.getErr = errUnreachable("dc_b")
	arb = newFake(coord.ArbiterName, coord.KindArbiter, stateJSON(t, payloadY))

	return a, b, arb
}

func revision(s kv.State, rev int64) kv.State {
	s.Revision = rev

	return s
}

func TestChoiceOf(t *testing.T) {
	a, b, arb := splitVoters(t)

	view, err := newCoordinator(t, time.Second, a, b, arb).Read(t.Context())
	require.NoError(t, err)

	c, err := coord.ChoiceOf(view, payloadY)
	require.NoError(t, err)
	assert.Equal(t, coord.RecordKey{Generation: 5, ActiveDatacenter: "dc_a"}, coord.KeyOf(c.Record.State))
	assert.Equal(t, []string{coord.ArbiterName}, c.Kept.Voters)
	assert.Equal(t, []kv.State{payloadX}, c.DiscardedStates())
	assert.Equal(t, []string{"dc_a"}, c.Discarded[0].Voters)
}

func TestChoosePayload(t *testing.T) {
	a, b, arb := splitVoters(t)
	co := newCoordinator(t, time.Second, a, b, arb)

	res, err := co.ChoosePayload(t.Context(), payloadY, []kv.State{payloadX})
	require.NoError(t, err)
	assert.Equal(t, coord.Committed, res.Commitment)
	assert.Equal(t, []string{"dc_a", coord.ArbiterName}, res.Accepted())

	for _, f := range []*fakeVoter{a, arb} {
		assert.Equal(t, revision(payloadY, 2), written(t, f), f.name)
	}

	view, err := co.Read(t.Context())
	require.NoError(t, err)
	assert.True(t, view.Effective.Settled)
}

// A KV without the key is stale against the effective record and takes the chosen
// payload with the voters of the record.
func TestChoosePayload_writesStaleOfEffective(t *testing.T) {
	a, b, arb := splitVoters(t)
	b.getErr = nil

	res, err := newCoordinator(t, time.Second, a, b, arb).ChoosePayload(t.Context(), payloadX, []kv.State{payloadY})
	require.NoError(t, err)
	assert.Equal(t, []string{"dc_a", "dc_b", coord.ArbiterName}, res.Accepted())
	assert.Equal(t, revision(payloadX, 2), written(t, b))
}

// A payload is chosen within one side of a conflict: only the voters of that side are
// written, the other side keeps its record.
func TestChoosePayload_conflictSide(t *testing.T) {
	x, y := payloadX, payloadY
	x.Forced, y.Forced = true, true
	other := kv.State{Generation: 5, ActiveDatacenter: "dc_b", OpID: "op5b", Forced: true}

	a := newFake("dc_a", coord.KindKV, stateJSON(t, x))
	b := newFake("dc_b", coord.KindKV, stateJSON(t, other))
	arb := newFake(coord.ArbiterName, coord.KindArbiter, stateJSON(t, y))
	co := newCoordinator(t, time.Second, a, b, arb)

	view, err := co.Read(t.Context())
	require.NoError(t, err)
	require.Len(t, view.Conflict, 2)

	res, err := co.ChoosePayload(t.Context(), x, []kv.State{y})
	require.NoError(t, err)
	assert.Equal(t, coord.Committed, res.Commitment)
	assert.Equal(t, []string{"dc_a", coord.ArbiterName}, res.Accepted())
	requireNoCAS(t, b)

	view, err = co.Read(t.Context())
	require.NoError(t, err)
	require.Len(t, view.Conflict, 2, "the choice does not resolve the conflict")
	assert.True(t, view.Conflict[0].Settled)
	assert.Equal(t, revision(x, 2), withoutTime(view.Conflict[0].State))
}

// The choice within an undetermined record never writes the voters that are stale
// against a forced effective record below it: they are not aligned to that record.
func TestChoosePayload_undeterminedKeepsStale(t *testing.T) {
	x := kv.State{Generation: 6, Revision: 1, ActiveDatacenter: "dc_b", OpID: "op6"}
	y := x
	y.PatroniTimeline = 7

	a := newFake("dc_a", coord.KindKV, stateJSON(t, x))
	b := newFake("dc_b", coord.KindKV, nil)
	b.getErr = errUnreachable("dc_b")
	c := newFake("dc_c", coord.KindKV, stateJSON(t, kv.State{Generation: 5, ActiveDatacenter: "dc_a", OpID: "op5", Forced: true}))
	d := newFake("dc_d", coord.KindKV, nil)
	arb := newFake(coord.ArbiterName, coord.KindArbiter, stateJSON(t, y))
	co := newCoordinator(t, time.Second, a, b, c, d, arb)

	view, err := co.Read(t.Context())
	require.NoError(t, err)
	require.Len(t, view.Undetermined, 1)
	require.True(t, view.Voters[3].Stale, "dc_d is stale against the forced effective record")

	res, err := co.ChoosePayload(t.Context(), x, []kv.State{y})
	require.NoError(t, err, "every voter of the record that answers holds the choice")
	assert.Equal(t, []string{"dc_a", coord.ArbiterName}, res.Accepted())
	requireNoCAS(t, c, d)
}

func TestChoosePayload_refused(t *testing.T) {
	notHeld := payloadX
	notHeld.PatroniTimeline = 9

	tests := []struct {
		name      string
		chosen    kv.State
		discarded []kv.State
		setup     func(a, b, arb *fakeVoter)
		want      error
	}{
		{name: "payload_nobody_holds", chosen: notHeld, discarded: []kv.State{payloadX, payloadY}, want: coord.ErrBaseChanged},
		{
			name: "another_revision", chosen: kv.State{Generation: 5, ActiveDatacenter: "dc_a", OpID: "op5"},
			discarded: []kv.State{payloadX}, want: coord.ErrBaseChanged,
		},
		{
			name: "not_split", chosen: payloadX, discarded: []kv.State{payloadY},
			setup: func(_, _, arb *fakeVoter) { arb.set(stateJSON(t, payloadX)) }, want: coord.ErrNotSplit,
		},
		{
			name: "another_record", chosen: kv.State{Generation: 4, ActiveDatacenter: "dc_b", OpID: "op4"},
			discarded: []kv.State{payloadX}, want: coord.ErrBaseNotFound,
		},
		{name: "discarded_not_confirmed", chosen: payloadY, want: coord.ErrConfirmationRequired},
		{name: "discarded_another_payload", chosen: payloadY, discarded: []kv.State{notHeld}, want: coord.ErrConfirmedRecordChanged},
		{
			name: "discarded_too_many", chosen: payloadY, discarded: []kv.State{payloadX, payloadY},
			want: coord.ErrConfirmedRecordChanged,
		},
		{
			name: "third_payload_appeared", chosen: payloadY, discarded: []kv.State{payloadX},
			setup: func(_, b, _ *fakeVoter) {
				b.getErr = nil
				b.set(stateJSON(t, notHeld))
			},
			want: coord.ErrConfirmedRecordChanged,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, b, arb := splitVoters(t)
			if tt.setup != nil {
				tt.setup(a, b, arb)
			}

			_, err := newCoordinator(t, time.Second, a, b, arb).ChoosePayload(t.Context(), tt.chosen, tt.discarded)
			require.ErrorIs(t, err, tt.want)
			requireNoCAS(t, a, b, arb)
		})
	}
}

// A choice is done only once every voter of the record that answers holds it: a voter
// that does not take it, or whose outcome is not known, leaves it to be finished.
func TestChoosePayload_unfinished(t *testing.T) {
	tests := []struct {
		name   string
		casErr error
		want   error
	}{
		{name: "voter_fails", casErr: errUnreachable("arbiter"), want: coord.ErrChoiceUnfinished},
		{name: "outcome_unknown", casErr: coord.ErrOutcomeUnknown, want: coord.ErrOutcomeUnknown},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, b, arb := splitVoters(t)
			arb.casErr = tt.casErr

			res, err := newCoordinator(t, time.Second, a, b, arb).ChoosePayload(t.Context(), payloadX, []kv.State{payloadY})
			require.ErrorIs(t, err, tt.want)
			assert.Equal(t, []string{"dc_a"}, res.Accepted())
		})
	}
}

// conflictOfFive is a conflict of generation 5 with 5 voters: the side of dc_a is forced
// on dc_a holding x and dc_c holding y, the side of dc_b forced on dc_b and dc_d, and the
// arbiter holds generation 4. Neither side is on a majority.
func conflictOfFive(t *testing.T, x, y kv.State) (*coord.Coordinator, []*fakeVoter) {
	t.Helper()

	other := kv.State{Generation: 5, ActiveDatacenter: "dc_b", OpID: "op5b", Forced: true}
	voters := []*fakeVoter{
		newFake("dc_a", coord.KindKV, stateJSON(t, x)),
		newFake("dc_b", coord.KindKV, stateJSON(t, other)),
		newFake("dc_c", coord.KindKV, stateJSON(t, y)),
		newFake("dc_d", coord.KindKV, stateJSON(t, other)),
		newFake(coord.ArbiterName, coord.KindArbiter, raw(t, 4, "dc_a", false)),
	}

	return newCoordinator(t, time.Second, voters...), voters
}

// A choice within a side held by a minority of voters is done once that side holds it:
// a choice changes neither the generation nor the active datacenter.
func TestChoosePayload_minoritySide(t *testing.T) {
	x, y := payloadX, payloadY
	x.Forced, y.Forced = true, true
	co, voters := conflictOfFive(t, x, y)

	res, err := co.ChoosePayload(t.Context(), y, []kv.State{x})
	require.NoError(t, err)
	assert.Equal(t, []string{"dc_a", "dc_c"}, res.Accepted())
	requireNoCAS(t, voters[1], voters[3], voters[4])

	view, err := co.Read(t.Context())
	require.NoError(t, err)
	require.Len(t, view.Conflict, 2, "the conflict stays for the resolve")
	assert.True(t, view.Conflict[0].Settled)
}

// Keeping a payload that is not forced over a forced one keeps the record forced: the
// choice neither drops a side of the conflict nor makes the other one effective.
func TestChoosePayload_keepsForced(t *testing.T) {
	x := payloadX
	x.Forced = true
	co, voters := conflictOfFive(t, x, payloadY)

	view, err := co.Read(t.Context())
	require.NoError(t, err)
	require.Len(t, view.Conflict, 2)

	_, err = co.ChoosePayload(t.Context(), payloadY, []kv.State{x})
	require.NoError(t, err)

	want := revision(payloadY, 2)
	want.Forced = true
	assert.Equal(t, want, written(t, voters[0]))
	assert.Equal(t, want, coord.ChosenPayload(payloadY, []kv.State{x}))

	view, err = co.Read(t.Context())
	require.NoError(t, err)
	assert.Nil(t, view.Effective, "the side of dc_b is not made effective")
	require.Len(t, view.Conflict, 2)
	assert.Equal(t, want, withoutTime(view.Conflict[0].State))
}

// A choice that reached some voters is finished by the same call later: the record holds
// the chosen payload one revision above, which the rest take as it is.
func TestChoosePayload_finishesEarlierChoice(t *testing.T) {
	a, b, arb := splitVoters(t)
	arb.casErr = errUnreachable("arbiter")
	co := newCoordinator(t, time.Second, a, b, arb)

	_, err := co.ChoosePayload(t.Context(), payloadX, []kv.State{payloadY})
	require.ErrorIs(t, err, coord.ErrChoiceUnfinished)

	arb.mu.Lock()
	arb.casErr, arb.cas = nil, nil
	arb.mu.Unlock()

	res, err := co.ChoosePayload(t.Context(), payloadX, []kv.State{payloadY})
	require.NoError(t, err)
	assert.Equal(t, coord.Committed, res.Commitment)
	assert.Equal(t, []string{"dc_a", coord.ArbiterName}, res.Accepted())

	held, _ := a.state()
	got, _ := arb.state()
	assert.Equal(t, held, got, "the payload of the earlier choice, as written")
}
