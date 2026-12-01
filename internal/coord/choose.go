package coord

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/webitel/webitel-dcctl/internal/kv"
)

// ErrNotSplit means the voters agree on the payload of the record: there is nothing to
// choose. Nothing is written.
var ErrNotSplit = errors.New("payload of the record is not split")

// Choice is a payload of a split record and what keeping it discards.
type Choice struct {
	// Record is the split record: the effective one, a side of the conflict or an
	// undetermined one.
	Record Record
	// Kept is the chosen payload with the voters that hold it.
	Kept Payload
	// Discarded are the other payloads of the revision of Record with the voters that
	// hold each, in the order of the voters.
	Discarded []Payload
}

// DiscardedStates returns the payloads c discards.
func (c Choice) DiscardedStates() []kv.State {
	out := make([]kv.State, len(c.Discarded))
	for i, p := range c.Discarded {
		out[i] = p.State
	}

	return out
}

// ChoiceOf returns the choice of chosen on view: chosen is a payload of a record whose
// voters hold different payloads of its revision, none of them on a majority, as a
// voter holds it. The record is the effective one, a side of the conflict or an
// undetermined one ([ErrBaseNotFound]) and is split ([ErrNotSplit]); a voter holds
// chosen at the revision of the record ([ErrBaseChanged]).
func ChoiceOf(view View, chosen kv.State) (Choice, error) {
	rec := findRecord(chosen, effectiveList(view), view.Conflict, view.Undetermined)

	switch {
	case rec == nil:
		return Choice{}, fmt.Errorf("%s is neither effective, a side of a conflict nor undetermined: %w", recordName(chosen),
			ErrBaseNotFound)
	case rec.Settled:
		return Choice{}, fmt.Errorf("%s revision %d: %w", recordName(rec.State), rec.State.Revision, ErrNotSplit)
	case rec.State.Revision != chosen.Revision:
		return Choice{}, fmt.Errorf("%s is at revision %d, the choice is of revision %d: %w", recordName(chosen),
			rec.State.Revision, chosen.Revision, ErrBaseChanged)
	}

	c := Choice{Record: *rec}

	for _, p := range Payloads(view, *rec) {
		if kv.SamePayload(p.State, chosen) {
			c.Kept = p
		} else {
			c.Discarded = append(c.Discarded, p)
		}
	}

	if len(c.Kept.Members) == 0 {
		return Choice{}, fmt.Errorf("no voter holds the chosen payload of %s revision %d: %w", recordName(chosen),
			chosen.Revision, ErrBaseChanged)
	}

	return c, nil
}

// ChoosePayload ends a payload split, see [ChoiceOf]: chosen is the payload the operator
// keeps, and discarded the other payloads of its revision, as the operator confirmed
// them: without them the result is [ErrConfirmationRequired], and when the voters hold
// other payloads besides chosen, [ErrConfirmedRecordChanged]. Nothing picks a payload by
// itself.
//
// chosen is written one revision above, so that it orders above every payload of the
// split, with the fields this dcctl does not know kept from a voter that holds it. The
// voters that hold the record at any revision are written, each by a CAS at the version
// just read; so are the stale ones, but only for the effective record: the record of a
// conflict side or an undetermined one is not what they are aligned to. A record that
// holds chosen one revision above already, settled, as after an earlier call, is
// finished on the voters of the record that do not hold it yet; the voters that do
// count as accepted.
//
// The choice needs a majority of voters to be committed, also on a forced record: it
// decides which payload is lost. The result comes with [ErrUncommitted] or
// [ErrUndetermined] otherwise.
func (c *Coordinator) ChoosePayload(ctx context.Context, chosen kv.State, discarded []kv.State) (WriteResult, error) {
	if len(discarded) == 0 {
		return WriteResult{}, fmt.Errorf("choosing a payload of %s needs the discarded payloads confirmed: %w",
			recordName(chosen), ErrConfirmationRequired)
	}

	view, err := c.Read(ctx)
	if err != nil {
		return WriteResult{}, err
	}

	rec, next, value, err := choiceWrite(view, chosen, discarded)
	if err != nil {
		return WriteResult{}, err
	}

	holds := func(s kv.State) bool { return kv.SamePayload(s, next) }
	effective := view.Effective != nil && sameRecord(view.Effective.State, rec.State)
	plans := make([]voterPlan, len(view.Voters))

	for i, vs := range view.Voters {
		present := vs.Status == StatusPresent

		switch {
		case present && holds(vs.State):
			plans[i] = voterPlan{held: true}
		case present && sameRecord(vs.State, rec.State), effective && vs.Stale:
			plans[i] = voterPlan{value: value, version: vs.Version}
		default:
			plans[i] = skipped(vs)
		}
	}

	res := WriteResult{Mode: WriteQuorum, Majority: view.Majority}
	if next.Forced {
		res.Mode = WriteForced
	}

	res.Voters = c.execute(ctx, plans, holds)
	res.Commitment = commitment(res.Voters, view, false)

	c.logWrite(ctx, "payload chosen", next, res)

	if err := ctx.Err(); err != nil {
		return res, fmt.Errorf("choose payload of %s: %w", recordName(next), err)
	}

	return res, resultError(res, fmt.Sprintf("%s revision %d", recordName(next), next.Revision))
}

// choiceWrite returns the record of view chosen is a payload of, the payload
// [Coordinator.ChoosePayload] writes over it and its value, or why nothing is written.
func choiceWrite(view View, chosen kv.State, discarded []kv.State) (*Record, kv.State, []byte, error) {
	next := chosen
	next.Revision++

	if rec := findRecord(next, effectiveList(view), view.Conflict, view.Undetermined); rec != nil && rec.Settled &&
		kv.SamePayload(rec.State, next) {
		return rec, rec.State, rec.Raw, nil
	}

	choice, err := ChoiceOf(view, chosen)
	if err != nil {
		return nil, kv.State{}, nil, err
	}

	if !kv.SamePayloads(choice.DiscardedStates(), discarded) {
		return nil, kv.State{}, nil, fmt.Errorf("the voters of %s revision %d hold %d payloads besides the chosen one, %d confirmed: %w",
			recordName(chosen), chosen.Revision, len(choice.Discarded), len(discarded), ErrConfirmedRecordChanged)
	}

	holder := view.Voters[choice.Kept.Members[0]]
	next = holder.State
	next.Revision++
	next.UpdatedAt = time.Now().UTC()

	value, err := kv.EncodeState(next, holder.Raw)
	if err != nil {
		return nil, kv.State{}, nil, err
	}

	return &choice.Record, next, value, nil
}
