package scenario

import (
	"context"
	"fmt"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/operation"
	"github.com/webitel/webitel-dcctl/internal/preflight"
	"github.com/webitel/webitel-dcctl/internal/preflight/answer"
)

// ChooseStateRecord ends a payload split: the voters of a record, the effective one, a
// side of a conflict or an undetermined one, hold different payloads of its revision and
// none of them is on a majority. The operator keeps one of them and confirms the others,
// which are lost; the kept payload is written one revision above, see
// [coord.Coordinator.ChoosePayload]. It changes neither apps nor Patroni, and the record
// keeps its generation and active datacenter.
type ChooseStateRecord struct {
	core
}

// NewChooseStateRecord returns the choice of a payload acting through d.
func NewChooseStateRecord(d Deps) (*ChooseStateRecord, error) {
	if err := d.validate(); err != nil {
		return nil, err
	}

	return &ChooseStateRecord{core{d: d}}, nil
}

// Plan returns the plan of req, whatever the verdict of its preflight, so that a refusal
// can show the plan too. It fails with [ErrCannotPlan] when the record of
// req does not name a configured datacenter. The engine starts the operation only while
// the voters hold the split req chooses from with the payloads it confirms.
func (c *ChooseStateRecord) Plan(req *dcctlv1.ChooseStateRecordRequest, initiator *dcctlv1.Initiator, _ preflight.Result) (
	operation.Plan, error,
) {
	chosen := answer.StateOf(req.GetRecord())
	if err := c.d.known(chosen.ActiveDatacenter); err != nil {
		return operation.Plan{}, fmt.Errorf("%w: %w", ErrCannotPlan, err)
	}

	return operation.Plan{
		Type:      dcctlv1.Operation_CHOOSE_STATE_RECORD,
		Target:    chosen.ActiveDatacenter,
		Request:   req,
		RequestID: req.GetRequestId(),
		Initiator: initiator,
		Preflight: preflight.Request{
			Action:        preflight.Choose,
			Params:        preflight.Params{Datacenter: chosen.ActiveDatacenter, Record: &chosen},
			Confirmations: answer.ConfirmationsOf(req.GetConfirmation()),
		},
		Mode:               dcctlv1.Operation_QUORUM,
		PreviousGeneration: chosen.Generation,
		BaseChecks:         func(view coord.View) []check.Check { return preflight.ChooseChecks(view, chosen) },
		Steps:              c.steps(chosen.ActiveDatacenter),
	}, nil
}

// Resume rebuilds the steps of the interrupted choice op, see [operation.Resumer].
func (c *ChooseStateRecord) Resume(_ context.Context, op *dcctlv1.Operation) ([]operation.Step, error) {
	chosen := answer.StateOf(op.GetChooseStateRecord().GetRecord())

	switch {
	case op.GetType() != dcctlv1.Operation_CHOOSE_STATE_RECORD:
		return nil, fmt.Errorf("choose_state_record %s: operation of type %s is not of type %s", op.GetName(), op.GetType(),
			dcctlv1.Operation_CHOOSE_STATE_RECORD)
	case chosen.Generation <= 0:
		return nil, fmt.Errorf("choose_state_record %s: the operation records no payload to keep", op.GetName())
	}

	if err := c.d.known(chosen.ActiveDatacenter); err != nil {
		return nil, fmt.Errorf("choose_state_record %s: %w", op.GetName(), err)
	}

	return c.steps(chosen.ActiveDatacenter), nil
}

func (c *ChooseStateRecord) steps(dc string) []operation.Step {
	return []operation.Step{{Type: dcctlv1.Operation_Step_GENERATION, Datacenter: dc, Run: c.write}}
}

// write writes the payload the operation keeps over the split, with the payloads the
// operation records as confirmed discarded. The voters are read right before the write:
// a split that changed is refused, and the record of an earlier run is finished. A write
// that some voters took and others did not, or a refusal after an earlier run may have
// written some voters, interrupts the operation, for the resume to finish it.
func (c *ChooseStateRecord) write(ctx context.Context, x *operation.Exec) error {
	op := x.Operation()
	chosen := answer.StateOf(op.GetChooseStateRecord().GetRecord())
	discarded := answer.ConfirmationsOf(op.GetConfirmation()).DiscardedRecords

	x.Progress(fmt.Sprintf("keeping a payload of revision %d of generation %d of %s, %d other payloads are lost, at revision %d",
		chosen.Revision, chosen.Generation, chosen.ActiveDatacenter, len(discarded), chosen.Revision+1))

	res, err := x.Write(ctx, "choose payload", func(ctx context.Context) (coord.WriteResult, error) {
		return c.d.Coordinator.ChoosePayload(ctx, chosen, discarded)
	})

	if err != nil && (x.Resumed() || len(res.Accepted()) > 0) {
		return interrupt(err)
	}

	return err
}
