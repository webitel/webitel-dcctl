package cli

import (
	"sync"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"

	"github.com/webitel/webitel-go-kit/pkg/errors"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
)

func voterRef(dc string) *dcctlv1.VoterRef {
	if dc == "arbiter" {
		return &dcctlv1.VoterRef{Type: dcctlv1.VoterRef_ARBITER}
	}

	return &dcctlv1.VoterRef{Type: dcctlv1.VoterRef_DATACENTER, Datacenter: "datacenters/" + dc}
}

func stateRecord(generation, revision int64, active string, voters ...string) *dcctlv1.StateRecord {
	r := &dcctlv1.StateRecord{
		Generation:       generation,
		Revision:         revision,
		ActiveDatacenter: "datacenters/" + active,
		UpdateTime:       ts(-time.Hour),
	}

	for _, v := range voters {
		r.Voters = append(r.Voters, voterRef(v))
	}

	return r
}

// splitStatus is a status with a payload split of the effective record of
// generation 7 of dc_a, held by dc_a, and by dc_b with the arbiter, and one of
// a side of a conflict. A split record is not settled, so the status has no
// effective_record.
func splitStatus() *dcctlv1.Status {
	st := testStatus()

	st.ConflictRecords = []*dcctlv1.StateRecord{stateRecord(7, 0, "dc_b", "dc_c", "dc_d")}
	st.PayloadSplitRecords = []*dcctlv1.StateRecord{
		stateRecord(7, 2, "dc_a", "dc_a"),
		stateRecord(7, 2, "dc_a", "dc_b", "arbiter"),
		stateRecord(7, 0, "dc_b", "dc_c"),
		stateRecord(7, 0, "dc_b", "dc_d"),
	}
	st.PayloadSplitRecords[1].Forced = true
	st.PayloadSplitRecords[3].Operation = "operations/op3"

	return st
}

func serveStatuses(e *env, sts ...*dcctlv1.Status) {
	var (
		mu sync.Mutex
		n  int
	)

	e.api.status = func(*dcctlv1.GetStatusRequest) (*dcctlv1.Status, error) {
		mu.Lock()
		defer mu.Unlock()

		st := sts[min(n, len(sts)-1)]
		n++

		return proto.Clone(st).(*dcctlv1.Status), nil
	}
}

func discardedCheck() *dcctlv1.Check {
	return confirmCheck("choose.discarded_records", confDiscardedRecords, map[string]any{"records": "listed"})
}

func reseedCheck() *dcctlv1.Check {
	return confirmCheck("reseed.record", confReseedRecord, map[string]any{"records": "listed"})
}

// reseedStatus is a warm_standby status whose Consul KV of dc_b answers
// without the record.
func reseedStatus() *dcctlv1.Status {
	st := testStatus()
	st.EffectiveRecord = stateRecord(7, 1, "dc_a", "dc_a", "arbiter")
	st.EffectiveRecord.NeedsRecoveryDatacenters = []string{"datacenters/dc_b"}
	st.Voters = []*dcctlv1.Status_Voter{
		{Type: dcctlv1.VoterRef_DATACENTER, Datacenter: "datacenters/dc_a", Reachable: true, Generation: 7},
		{Type: dcctlv1.VoterRef_DATACENTER, Datacenter: "datacenters/dc_b", Reachable: true},
		{Type: dcctlv1.VoterRef_ARBITER, Reachable: true, Initialized: true, Generation: 7},
	}

	return st
}

// recordPreview is the preview of an action on the state records: the checks
// the server answers with, the record check as confirmable.
func recordPreview(typ dcctlv1.Operation_Type, target string, checks ...*dcctlv1.Check) *dcctlv1.Operation {
	op := planOf(checks...)
	op.Type = typ
	op.Target = "datacenters/" + target
	op.PreviousGeneration = 7
	op.Steps = []*dcctlv1.Operation_Step{
		{Index: 1, Type: dcctlv1.Operation_Step_GENERATION, State: dcctlv1.Operation_Step_PENDING, Datacenter: op.GetTarget()},
	}

	return op
}

func choosePreview(target string) *dcctlv1.Operation {
	return recordPreview(dcctlv1.Operation_CHOOSE_STATE_RECORD, target,
		testCheck("choose.record_split", dcctlv1.Check_PASS, dcctlv1.Check_BLOCK, "the voters hold 2 payloads of revision 2, none on a majority"),
		discardedCheck())
}

func reseedPreview(target string) *dcctlv1.Operation {
	return recordPreview(dcctlv1.Operation_RESEED_VOTER, target,
		testCheck("reseed.state_absent", dcctlv1.Check_PASS, dcctlv1.Check_BLOCK, "Consul KV answers without dcctl/state"),
		reseedCheck())
}

// watchRecordOperation makes the fake API follow an operation of the type that
// starts and succeeds, with the one step of such an operation.
func watchRecordOperation(e *env, typ dcctlv1.Operation_Type, target string) *dcctlv1.Operation {
	running := opAt(dcctlv1.Operation_RUNNING, dcctlv1.Operation_Step_RUNNING)
	done := opAt(dcctlv1.Operation_SUCCEEDED, dcctlv1.Operation_Step_SUCCEEDED)

	for _, op := range []*dcctlv1.Operation{running, done} {
		op.Type, op.Target = typ, "datacenters/"+target
		op.Steps[0].Type, op.Steps[0].Datacenter = dcctlv1.Operation_Step_GENERATION, op.GetTarget()
	}

	e.api.watch = stream(false, running, done)

	return running
}

// recordRefusal is the refusal of a record confirmation the request carried:
// the checks, and the violation named by the confirmation.
func recordRefusal(msg string, c *dcctlv1.Check) error {
	pf := &dcctlv1.Preflight{Checks: []*dcctlv1.Check{c}, Mode: dcctlv1.Operation_QUORUM}
	violation := &errdetails.PreconditionFailure_Violation{Type: "confirmation", Subject: c.GetConfirmation(), Description: c.GetDetail()}

	return errinfo.Error(errors.New(msg, errinfo.WithReason(errinfo.ReasonConfirmationRequired),
		errinfo.WithDetails(&errdetails.PreconditionFailure{Violations: []*errdetails.PreconditionFailure_Violation{violation}}, pf)))
}
