// Package answer turns the verdict of a preflight into what the API answers an action
// with: the planned operation of a validate_only request, or the refusal that the
// request and its validate_only get alike.
//
// A refusal is a dcctl error ([errinfo]) with the details google.rpc.PreconditionFailure
// and webitel.dcctl.v1.Preflight after its google.rpc.ErrorInfo. Its reason is PREFLIGHT_FAILED, or
// CONFIRMATION_REQUIRED when only confirmations are missing, unless one of the
// coordination checks failed. Those give their own reason; when several fail, the first
// of this list wins:
//
//  1. op.interrupted of resume and abandon: OPERATION_NOT_FOUND when every Consul KV
//     answered without the operation, OPERATION_NOT_INTERRUPTED when it is in another
//     state;
//  2. coord.no_operation found an operation: OPERATION_RUNNING. A copy of dcctl/op
//     that cannot be read is not one, there is no operation to go to;
//     coord.no_other_operation of a resume gives OPERATION_RUNNING for it too,
//     without an operation, as the engine refuses the resume so;
//  3. coord.lock_free found a holder: LOCK_BUSY;
//  4. coord.lock_free or coord.no_operation got no answer from any Consul KV:
//     LOCK_UNAVAILABLE;
//  5. coord.leader_reachable: LEADER_UNAVAILABLE.
//
// A check whose facts do not tell what the reason needs gives PREFLIGHT_FAILED. What is
// known about the operations comes first: the operation a resume names answers it best,
// and a running operation usually holds the lock too, so the client goes to the
// operation rather than retrying. Sources that do not answer come after.
package answer

import (
	"fmt"
	"slices"
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"

	"github.com/webitel/webitel-go-kit/pkg/errors"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
	"github.com/webitel/webitel-dcctl/internal/kv"
)

// PreconditionFailure violation types.
const (
	violationCheck        = "check"
	violationConfirmation = "confirmation"
)

// Facts of the coordination checks that pick the reason of a refusal.
const (
	// factReachable is false when no Consul KV answered coord.no_operation or
	// coord.lock_free.
	factReachable = "reachable"
	// factUnreachable lists the datacenters whose KV did not answer.
	factUnreachable = "unreachable"
	// factOperation is the resource name of the operation coord.no_operation found.
	factOperation = "op_id"
	// The holder of the lock coord.lock_free found: the KV it is held in, the instance,
	// its datacenter and the ID of the operation.
	factLockKV         = "kv"
	factLockHolder     = "holder"
	factLockDatacenter = "datacenter"
	factLockOperation  = "operation"
	// The operation op.interrupted judged, its state as the enum name, and found=false
	// when every KV answered without it.
	factOpName  = "operation"
	factOpState = "state"
	factOpFound = "found"
	// factLeaderInstance is the instance coord.leader_reachable judged.
	factLeaderInstance = "instance"
	// factLeaderDatacenters is set when this instance does not lead the action: the
	// datacenters whose instance does.
	factLeaderDatacenters = "leader_datacenters"
)

// Refusal returns the error the action is refused with, the same for the request and
// its validate_only, and nil when v allows it. plan is the steps the operation would
// run, in order; the Preflight detail shows them PENDING and leaves plan unchanged. mode
// is how the operation would write the generation; the mode fact of coord.quorum is the
// mode of the voters, not this one.
//
// The PreconditionFailure lists the failed checks, then the missing confirmations. An
// outcome Refusal does not know and a check whose facts google.protobuf.Struct cannot
// hold give a plain error, not a dcctl error: its text may carry facts the client must
// not see.
func Refusal(v check.Verdict, plan []*dcctlv1.Operation_Step, mode dcctlv1.Operation_Mode) error {
	switch v.Outcome {
	case check.Allowed:
		return nil
	case check.Blocked, check.NeedsConfirmation:
	default:
		return fmt.Errorf("preflight answer: outcome %q is not known", v.Outcome)
	}

	checks, err := Checks(v.Checks)
	if err != nil {
		return fmt.Errorf("preflight answer: %w", err)
	}

	violations := append(checkViolations(v.Failed), confirmationViolations(v.Unconfirmed)...)

	return errors.Wrap(reasonOf(v), errinfo.WithDetails(
		&errdetails.PreconditionFailure{Violations: violations},
		&dcctlv1.Preflight{Checks: checks, Steps: pending(plan), Mode: mode},
	))
}

// reasonOf returns the refusal before the preflight details.
func reasonOf(v check.Verdict) error {
	if v.Outcome == check.NeedsConfirmation {
		return newRefusal(errinfo.ReasonConfirmationRequired,
			"confirmation required: "+strings.Join(confirmationNames(v.Unconfirmed), ", "), nil)
	}

	if err := special(v.Failed); err != nil {
		return err
	}

	ids := make([]string, 0, len(v.Failed))
	for _, c := range v.Failed {
		if !slices.Contains(ids, string(c.ID)) {
			ids = append(ids, string(c.ID))
		}
	}

	return newRefusal(errinfo.ReasonPreflightFailed, "preflight failed: "+strings.Join(ids, ", "), nil)
}

func newRefusal(r errinfo.Reason, msg string, md map[string]string) error {
	return errors.New(msg, errinfo.WithReason(r), errinfo.WithMetadata(md))
}

// special returns the refusal of the coordination check that gives it its own reason,
// in the order of the package doc, or nil when none failed.
func special(failed []check.Check) error {
	op, hasOp := failedCheck(failed, check.OpInterrupted)
	noOp, hasNoOp := failedCheck(failed, check.CoordNoOperation)
	other, hasOther := failedCheck(failed, check.CoordNoOtherOperation)
	lock, hasLock := failedCheck(failed, check.CoordLockFree)
	leader, hasLeader := failedCheck(failed, check.CoordLeaderReachable)

	switch {
	case hasOp && notFound(op):
		return newRefusal(errinfo.ReasonOperationNotFound, op.Detail,
			map[string]string{"operation": fact(op, factOpName)})
	case hasOp && fact(op, factOpName) != "" && fact(op, factOpState) != "":
		return newRefusal(errinfo.ReasonOperationNotInterrupted, op.Detail,
			map[string]string{"operation": fact(op, factOpName), "state": fact(op, factOpState)})
	case hasNoOp && fact(noOp, factOperation) != "":
		return operationRunning(noOp)
	case hasOther:
		return operationRunning(other)
	case hasLock && !unreachable(lock):
		return lockBusy(lock)
	case hasLock && unreachable(lock):
		return lockUnavailable(lock)
	case hasNoOp && unreachable(noOp):
		return lockUnavailable(noOp)
	case hasLeader:
		return leaderUnavailable(leader)
	}

	return nil
}

// failedCheck returns the first check id among cs that failed; a result that is not
// known gives no special reason.
func failedCheck(cs []check.Check, id check.ID) (check.Check, bool) {
	i := slices.IndexFunc(cs, func(c check.Check) bool { return c.ID == id && c.Result == check.Fail })
	if i < 0 {
		return check.Check{}, false
	}

	return cs[i], true
}

// notFound reports whether op.interrupted failed because no KV holds the operation.
func notFound(c check.Check) bool {
	found, ok := c.Facts[factOpFound].(bool)

	return ok && !found && fact(c, factOpName) != ""
}

// unreachable reports whether c failed because no Consul KV answered.
func unreachable(c check.Check) bool {
	r, ok := c.Facts[factReachable].(bool)

	return ok && !r
}

// operationRunning is OPERATION_RUNNING of c, with the operation when c names one.
func operationRunning(c check.Check) error {
	var md map[string]string
	if op := fact(c, factOperation); op != "" {
		md = map[string]string{"operation": op}
	}

	return newRefusal(errinfo.ReasonOperationRunning, c.Detail, md)
}

func lockBusy(c check.Check) error {
	return &coord.LockBusyError{
		Name: fact(c, factLockKV),
		Holder: kv.Lock{
			Instance:   fact(c, factLockHolder),
			Datacenter: fact(c, factLockDatacenter),
			Operation:  fact(c, factLockOperation),
		},
	}
}

func lockUnavailable(c check.Check) error {
	err := &coord.LockUnavailableError{}
	for _, name := range strs(c, factUnreachable) {
		err.Unreachable = append(err.Unreachable, coord.Unreachable{Name: name})
	}

	return err
}

func leaderUnavailable(c check.Check) error {
	md := make(map[string]string, 1)

	if dcs := strs(c, factLeaderDatacenters); len(dcs) > 0 {
		md["datacenters"] = strings.Join(dcs, ",")
	} else if instance := fact(c, factLeaderInstance); instance != "" {
		md["instance"] = instance
	}

	return newRefusal(errinfo.ReasonLeaderUnavailable, c.Detail, md)
}

// fact returns the string fact key of c, or "".
func fact(c check.Check, key string) string {
	if s, ok := c.Facts[key].(string); ok {
		return s
	}

	return ""
}

// strs returns the strings of the list fact key of c.
func strs(c check.Check, key string) []string {
	list, ok := c.Facts[key].([]any)
	if !ok {
		return nil
	}

	out := make([]string, 0, len(list))

	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}

	return out
}

func checkViolations(failed []check.Check) []*errdetails.PreconditionFailure_Violation {
	out := make([]*errdetails.PreconditionFailure_Violation, 0, len(failed))

	for _, c := range failed {
		desc := c.Detail
		if c.Result == check.Fail && c.Effect == check.Confirm &&
			c.Confirmation == check.ConfirmMaxDiscardBytes && c.DiscardBytes == nil {
			desc += " (the amount to discard is not known, no max_discard_bytes covers it)"
		}

		out = append(out, &errdetails.PreconditionFailure_Violation{
			Type: violationCheck, Subject: string(c.ID), Description: desc,
		})
	}

	return out
}

// confirmationViolations returns one violation for each confirmation the checks need,
// in the order they first need it.
func confirmationViolations(unconfirmed []check.Check) []*errdetails.PreconditionFailure_Violation {
	names := confirmationNames(unconfirmed)
	out := make([]*errdetails.PreconditionFailure_Violation, 0, len(names))

	for _, name := range names {
		var (
			details []string
			bound   *int64
		)

		for _, c := range unconfirmed {
			if string(c.Confirmation) != name {
				continue
			}

			details = append(details, c.Detail)

			if c.DiscardBytes != nil && (bound == nil || *c.DiscardBytes > *bound) {
				bound = c.DiscardBytes
			}
		}

		if bound != nil {
			details = append(details, fmt.Sprintf("%s must be at least %d", check.ConfirmMaxDiscardBytes, *bound))
		}

		out = append(out, &errdetails.PreconditionFailure_Violation{
			Type: violationConfirmation, Subject: name, Description: strings.Join(details, "; "),
		})
	}

	return out
}

func confirmationNames(unconfirmed []check.Check) []string {
	var out []string

	for _, c := range unconfirmed {
		if !slices.Contains(out, string(c.Confirmation)) {
			out = append(out, string(c.Confirmation))
		}
	}

	return out
}

// pending returns copies of plan with their position and PENDING.
func pending(plan []*dcctlv1.Operation_Step) []*dcctlv1.Operation_Step {
	out := make([]*dcctlv1.Operation_Step, len(plan))

	for i, s := range plan {
		step := proto.CloneOf(s)
		step.Index = int32(i)
		step.State = dcctlv1.Operation_Step_PENDING
		out[i] = step
	}

	return out
}
