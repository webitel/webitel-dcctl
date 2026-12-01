package scenario

import (
	"context"
	"fmt"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/operation"
	"github.com/webitel/webitel-dcctl/internal/preflight"
	"github.com/webitel/webitel-dcctl/internal/preflight/answer"
)

// ReseedVoter creates dcctl/state on the Consul KV of a datacenter that answers without
// it, as a copy of the record every other voter holds, see [coord.Coordinator.Reseed]:
// with 2 datacenters and no arbiter, a record on one voter of two is not in effect, so
// alignment does not copy it. The operator confirms the record to copy. It changes
// neither apps nor Patroni, and is an action of warm_standby: stretch has one Consul KV.
type ReseedVoter struct {
	core
}

// NewReseedVoter returns the reseed of a Consul KV acting through d.
func NewReseedVoter(d Deps) (*ReseedVoter, error) {
	if err := d.validate(); err != nil {
		return nil, err
	}

	return &ReseedVoter{core{d: d}}, nil
}

// Plan returns the plan of req on the state pre was decided on, whatever its verdict, so
// that a refusal can show the plan too. It fails with [ErrCannotPlan] in stretch or for
// a datacenter that is not configured. The engine starts the operation only while the
// voters give the record to copy that req confirms.
func (r *ReseedVoter) Plan(req *dcctlv1.ReseedVoterRequest, initiator *dcctlv1.Initiator, pre preflight.Result) (
	operation.Plan, error,
) {
	if p := pre.Status.Profile; p != config.ProfileWarmStandby {
		return operation.Plan{}, fmt.Errorf("%w: reseed_voter applies to %s only, not to %s", ErrCannotPlan,
			config.ProfileWarmStandby, p)
	}

	dc := datacenterID(req.GetName())
	if err := r.d.known(dc); err != nil {
		return operation.Plan{}, fmt.Errorf("%w: %w", ErrCannotPlan, err)
	}

	p := operation.Plan{
		Type:      dcctlv1.Operation_RESEED_VOTER,
		Target:    dc,
		Request:   req,
		RequestID: req.GetRequestId(),
		Initiator: initiator,
		Preflight: preflight.Request{
			Action: preflight.Reseed, Params: preflight.Params{Datacenter: dc},
			Confirmations: answer.ConfirmationsOf(req.GetConfirmation()),
		},
		BaseChecks: func(view coord.View) []check.Check { return preflight.ReseedChecks(view, dc) },
		Steps:      r.steps(dc),
	}

	if rec, err := coord.ReseedRecord(pre.Status.View, dc); err == nil {
		p.PreviousGeneration, p.PreviousActive = rec.State.Generation, rec.State.ActiveDatacenter
	}

	return p, nil
}

// Resume rebuilds the steps of the interrupted reseed op, see [operation.Resumer].
func (r *ReseedVoter) Resume(_ context.Context, op *dcctlv1.Operation) ([]operation.Step, error) {
	dc := datacenterID(op.GetTarget())

	if op.GetType() != dcctlv1.Operation_RESEED_VOTER {
		return nil, fmt.Errorf("reseed_voter %s: operation of type %s is not of type %s", op.GetName(), op.GetType(),
			dcctlv1.Operation_RESEED_VOTER)
	}

	if err := r.d.known(dc); err != nil {
		return nil, fmt.Errorf("reseed_voter %s: %w", op.GetName(), err)
	}

	return r.steps(dc), nil
}

func (r *ReseedVoter) steps(dc string) []operation.Step {
	return []operation.Step{{Type: dcctlv1.Operation_Step_GENERATION, Datacenter: dc, Run: r.copy(dc)}}
}

// copy copies the record the operation records as confirmed to the Consul KV of dc. A
// KV that holds it already, as after an earlier run, needs nothing; a refusal after an
// earlier run interrupts the operation.
func (r *ReseedVoter) copy(dc string) operation.StepFunc {
	return func(ctx context.Context, x *operation.Exec) error {
		confirmed := answer.ConfirmationsOf(x.Operation().GetConfirmation()).ReseedRecord
		if confirmed == nil {
			return fmt.Errorf("the operation records no record to copy to %s: %w", dc, coord.ErrConfirmationRequired)
		}

		view, err := r.d.Coordinator.Read(ctx)
		if err != nil {
			return err
		}

		if holdsPayload(view, dc, *confirmed) {
			detail := fmt.Sprintf("Consul KV of %s holds generation %d of %s already", dc, confirmed.Generation,
				confirmed.ActiveDatacenter)
			if x.Resumed() {
				x.Progress(detail)
			} else {
				x.Skip(detail)
			}

			return nil
		}

		x.Progress(fmt.Sprintf("copying generation %d of %s at revision %d to the Consul KV of %s", confirmed.Generation,
			confirmed.ActiveDatacenter, confirmed.Revision, dc))

		_, err = x.Reseed(ctx, dc, *confirmed)
		if err != nil && x.Resumed() {
			return interrupt(err)
		}

		return err
	}
}

// holdsPayload reports whether the voter dc of view holds the payload s.
func holdsPayload(view coord.View, dc string, s kv.State) bool {
	for _, vs := range view.Voters {
		if vs.Name == dc {
			return vs.Status == coord.StatusPresent && kv.SamePayload(vs.State, s)
		}
	}

	return false
}
