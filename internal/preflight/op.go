package preflight

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/buildinfo"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/preflight/answer"
	"github.com/webitel/webitel-dcctl/internal/status"
)

// passing is the Consul check status of a healthy instance.
const passing = "passing"

// operation returns the operation of [Params.Operation] as [coord.OpView.Of]
// picks it, as the engine does; nil when no copy that answered holds it.
func (in *Input) operation() *dcctlv1.Operation {
	if c := status.Operations(in.Snapshot).Of("operations/" + in.Params.Operation); c != nil {
		return c.Operation
	}

	return nil
}

// failoverRoute is the route of a failover as its steps record it.
type failoverRoute struct {
	// source is the datacenter failed over from, others the standbys that follow target.
	source, target string
	others         []string
}

// failoverRouteOf returns the route of op and whether it is a failover whose target is
// not promoted yet.
func failoverRouteOf(op *dcctlv1.Operation) (failoverRoute, bool) {
	if op.GetType() != dcctlv1.Operation_FAILOVER {
		return failoverRoute{}, false
	}

	r := failoverRoute{target: datacenterID(op.GetTarget())}
	promoted := false

	for _, st := range op.GetSteps() {
		dc := datacenterID(st.GetDatacenter())

		// the other steps do not tell the route
		//exhaustive:ignore
		switch st.GetType() {
		case dcctlv1.Operation_Step_PATRONI_DEMOTE, dcctlv1.Operation_Step_APPS_STOP:
			r.source = dc
		case dcctlv1.Operation_Step_PATRONI_REPOINT:
			r.others = append(r.others, dc)
		case dcctlv1.Operation_Step_PATRONI_PROMOTE:
			promoted = st.GetState() == dcctlv1.Operation_Step_SUCCEEDED
		case dcctlv1.Operation_Step_PATRONI_FAILOVER:
			// A failover in stretch skips the step when the leader runs in the target already.
			promoted = st.GetState() == dcctlv1.Operation_Step_SUCCEEDED || st.GetState() == dcctlv1.Operation_Step_SKIPPED
		}
	}

	return r, !promoted
}

// datacenterID returns the datacenter of a name that may be the resource name
// datacenters/{datacenter}.
func datacenterID(name string) string {
	return strings.TrimPrefix(name, "datacenters/")
}

// opInterrupted fails unless the operation is interrupted. Its facts name the operation
// and its state, the enum name; found is false only when every KV answered without it.
func (in *Input) opInterrupted() check.Check {
	c := block(check.OpInterrupted, "")

	ok, unreachable := in.kvAnswers()
	if !ok {
		return c.fail("no Consul KV answers", map[string]any{"unreachable": unreachable})
	}

	name := "operations/" + in.Params.Operation

	for _, cp := range status.Operations(in.Snapshot).Copies {
		if cp.Status == coord.StatusPresent && cp.Operation.GetName() == name && coord.Finished(cp.Operation.GetState()) {
			st := cp.Operation.GetState()

			return c.fail(name+" is "+stateName(st),
				map[string]any{"operation": name, "state": st.String(), "kv": cp.Name})
		}
	}

	op := in.operation()
	if op == nil {
		if len(unreachable) > 0 {
			return c.fail(name+" is not found in the Consul KVs that answer",
				map[string]any{"operation": name, "unreachable": unreachable})
		}

		return c.fail(name+" is not found", map[string]any{"operation": name, "found": false})
	}

	facts := map[string]any{"operation": name, "state": op.GetState().String()}

	if op.GetState() != dcctlv1.Operation_INTERRUPTED {
		return c.fail(name+" is "+stateName(op.GetState()), facts)
	}

	return c.pass(name+" is interrupted", facts)
}

// pointOfNoReturn warns when the operation may have passed its point of no return:
// abandoning it then leaves the datacenters as the steps left them. Every step that
// started counts, also one that failed or is in a state this dcctl does not know.
func (in *Input) pointOfNoReturn() check.Check {
	c := warnOnly(check.OpPointOfNoReturn, "")

	op := in.operation()
	if op == nil {
		return c.fail("the operation is not found", nil)
	}

	var started []any

	passed := false

	for _, st := range op.GetSteps() {
		if st.GetState() == dcctlv1.Operation_Step_PENDING || st.GetState() == dcctlv1.Operation_Step_SKIPPED {
			continue
		}

		started = append(started, map[string]any{"type": st.GetType().String(), "state": st.GetState().String()})
		passed = passed || st.GetPointOfNoReturn()
	}

	facts := map[string]any{"steps": started}

	if passed {
		return c.fail("the operation may have passed its point of no return", facts)
	}

	return c.pass("the point of no return is not passed", facts)
}

func (in *Input) resolveConflict() check.Check {
	c := block(check.ResolveConflict, "")

	if in.noVoterAnswers() {
		return c.fail("no voter answers", map[string]any{"voters": in.votersFacts()})
	}

	if cf := in.Status.View.Conflict; len(cf) > 0 {
		return c.pass(fmt.Sprintf("generation %d has %d conflicting records", cf[0].State.Generation, len(cf)),
			map[string]any{"records": recordFacts(cf)})
	}

	return c.fail("there is no conflict", nil)
}

func (in *Input) resolveWinner() check.Check {
	w := in.Params.Datacenter
	c := block(check.ResolveWinner, w)
	cf := in.Status.View.Conflict

	roles := make(map[string]any)

	for _, r := range cf {
		dc := r.State.ActiveDatacenter
		if d, ok := in.datacenter(dc); ok && d.Source(status.SystemPatroni).Reachable {
			roles[dc] = string(d.Patroni.Role)
		} else {
			roles[dc] = "unknown"
		}
	}

	facts := map[string]any{"records": recordFacts(cf), "roles": roles}

	if !slices.ContainsFunc(cf, func(r coord.Record) bool { return r.State.ActiveDatacenter == w }) {
		return c.fail(fmt.Sprintf("%q is not the active datacenter of a conflicting record", w), facts)
	}

	return c.pass(w+" is the active datacenter of a conflicting record", facts)
}

// kvVoters returns the voters that are a Consul KV.
func (in *Input) kvVoters() []status.Voter {
	var out []status.Voter

	for _, v := range in.Status.Voters {
		if v.Type == status.VoterDatacenter {
			out = append(out, v)
		}
	}

	return out
}

func (in *Input) initStateAbsent() check.Check {
	c := block(check.InitStateAbsent, "")
	facts := map[string]any{"voters": in.votersFacts()}

	for _, v := range in.kvVoters() {
		switch v.Status {
		case coord.StatusAbsent:
		case coord.StatusUnreachable, coord.StatusStale:
			return c.fail("Consul KV of "+v.Name+" does not answer, it may hold dcctl/state", facts)
		case coord.StatusPresent, coord.StatusInvalid, coord.StatusUninitialized:
			return c.fail("Consul KV of "+v.Name+" holds dcctl/state", facts)
		}
	}

	// The arbiter is never written by init: one that holds a state from before, or may
	// as it does not answer, would hold a record the KVs do not, above or beside the
	// new one.
	switch a := in.Snapshot.Arbiter; {
	case a == nil:
	case !a.Reachable:
		return c.fail("the arbiter does not answer and may hold dcctl/state from before; bring it back, or clear its "+
			"data_dir", facts)
	case a.Data.Initialized:
		return c.fail("the arbiter holds dcctl/state; clear its data_dir first", facts)
	}

	return c.pass("no Consul KV and no arbiter holds dcctl/state", facts)
}

func (in *Input) initAllReachable() check.Check {
	c := block(check.InitAllReachable, "")

	var down []string

	for _, v := range in.kvVoters() {
		if !v.Reachable {
			down = append(down, v.Name)
		}
	}

	if len(down) > 0 {
		return c.fail("Consul KV does not answer: "+strings.Join(down, ", "), map[string]any{"unreachable": strs(down)})
	}

	return c.pass("every Consul KV answers", nil)
}

func (in *Input) initActiveValid() check.Check {
	a := in.Params.Datacenter
	c := block(check.InitActiveValid, a)

	if !in.configured(a) {
		return c.fail(fmt.Sprintf("%q is not a configured datacenter", a), nil)
	}

	return c.pass(a+" is a configured datacenter", nil)
}

// initActiveHasPrimary needs the primary in the datacenter init makes active. The
// primary is known only when every cluster answers, as another may hold one too.
func (in *Input) initActiveHasPrimary() check.Check {
	a := in.Params.Datacenter
	c := block(check.InitActiveHasPrimary, a)
	detected := in.Status.DetectedActiveDatacenter
	facts := map[string]any{"detected_active": detected}

	switch {
	case detected == "":
		return c.fail("where the primary runs is not known: a cluster does not answer, or there is not exactly one primary", facts)
	case detected != a:
		return c.fail("the primary runs in "+detected, facts)
	}

	return c.pass("the primary runs in "+a, facts)
}

func (in *Input) arbiterReachable() check.Check {
	c := block(check.ArbiterReachable, "")

	a := in.Snapshot.Arbiter
	switch {
	case a == nil:
		return c.fail("no arbiter is configured", nil)
	case !a.Reachable:
		return c.fail("the arbiter does not answer: "+string(a.Reason), map[string]any{"reason": string(a.Reason)})
	}

	return c.pass("the arbiter answers", nil)
}

func (in *Input) arbiterEmpty() check.Check {
	c := block(check.ArbiterEmpty, "")

	a := in.Snapshot.Arbiter
	switch {
	case a == nil:
		return c.fail("no arbiter is configured", nil)
	case !a.Reachable:
		return c.fail("the arbiter does not answer: "+string(a.Reason), nil)
	case a.Data.Initialized:
		return c.fail("the arbiter is initialized", nil)
	}

	return c.pass("the arbiter is empty", nil)
}

// arbiterStatesEqual needs the same dcctl/state in every Consul KV: the arbiter gets
// it, and must not take a side.
func (in *Input) arbiterStatesEqual() check.Check {
	c := block(check.ArbiterStatesEqual, "")

	var (
		first  *kv.State
		states = make(map[string]any)
		why    string
	)

	for _, v := range in.Status.View.Voters {
		if v.Kind != coord.KindKV {
			continue
		}

		if v.Status != coord.StatusPresent {
			states[v.Name] = string(v.Status)
			why = cmp.Or(why, "dcctl/state of "+v.Name+" is "+string(v.Status))

			continue
		}

		states[v.Name] = map[string]any{"generation": v.State.Generation, "active_datacenter": v.State.ActiveDatacenter}

		switch {
		case first == nil:
			first = &v.State
		case !samePayload(*first, v.State):
			why = cmp.Or(why, "dcctl/state of "+v.Name+" differs")
		}
	}

	facts := map[string]any{"states": states}

	if why != "" {
		return c.fail(why, facts)
	}

	if first == nil {
		return c.fail("no Consul KV holds dcctl/state", facts)
	}

	return c.pass("every Consul KV holds the same dcctl/state", facts)
}

func samePayload(a, b kv.State) bool {
	return a.Generation == b.Generation && a.ActiveDatacenter == b.ActiveDatacenter && a.OpID == b.OpID &&
		a.Forced == b.Forced && a.PatroniTimeline == b.PatroniTimeline && slices.Equal(a.NeedsRecovery, b.NeedsRecovery)
}

// KnownStepType reports whether this dcctl knows the step type t. A step written by a
// newer dcctl with a type it does not know reads as TYPE_UNSPECIFIED, or as a number
// without a name.
func KnownStepType(t dcctlv1.Operation_Step_Type) bool {
	_, ok := dcctlv1.Operation_Step_Type_name[int32(t)]

	return ok && t != dcctlv1.Operation_Step_TYPE_UNSPECIFIED
}

// StepsKnown is op.steps_known of op: it fails when a step of op has a type this dcctl
// does not know. The engine decides it again under the lock.
func StepsKnown(op *dcctlv1.Operation) check.Check {
	c := block(check.OpStepsKnown, "")

	var unknown []any

	first := -1

	for i, st := range op.GetSteps() {
		if KnownStepType(st.GetType()) {
			continue
		}

		if first < 0 {
			first = i
		}

		unknown = append(unknown, map[string]any{"index": i, "type": int32(st.GetType())})
	}

	if len(unknown) == 0 {
		return c.pass("every step type is known", nil)
	}

	return c.fail(fmt.Sprintf("step %d has type %d, which dcctl %s does not know; resume it with the version that started it, or abandon it",
		first, op.GetSteps()[first].GetType(), buildinfo.Version),
		map[string]any{"steps": unknown, "version": buildinfo.Version})
}

// NotRolledBack is op.not_rolled_back of op: it fails when the rollback of a step of
// op ran, as running op forward would leave the undone steps undone. The engine
// decides it again under the lock.
func NotRolledBack(op *dcctlv1.Operation) check.Check {
	c := block(check.OpNotRolledBack, "")

	var rolled []any

	for i, st := range op.GetSteps() {
		if st.GetRollback() != dcctlv1.Operation_Step_ROLLBACK_UNSPECIFIED {
			rolled = append(rolled, map[string]any{"index": i, "type": st.GetType().String()})
		}
	}

	if len(rolled) == 0 {
		return c.pass("no step was rolled back", nil)
	}

	return c.fail("the operation was interrupted during or after its rollback and cannot run forward; abandon it",
		map[string]any{"rolled_back": rolled})
}

// NeverReverted reports whether an abandon of an operation of type t leaves what it
// wrote, see [Abandonable]: a resolve, an initialization, a choice of a payload, a
// reseed, and the needs_recovery a demotion or a mark-recovered writes.
func NeverReverted(t dcctlv1.Operation_Type) bool {
	// the other operations revert their new generation, or write no record
	//exhaustive:ignore
	switch t {
	case dcctlv1.Operation_RESOLVE_CONFLICT, dcctlv1.Operation_INITIALIZE, dcctlv1.Operation_CHOOSE_STATE_RECORD,
		dcctlv1.Operation_RESEED_VOTER, dcctlv1.Operation_DEMOTE, dcctlv1.Operation_MARK_RECOVERED:
		return true
	}

	return false
}

// GenerationDetermined is op.generation_determined of op on view: abandoning op
// reverts its new generation, which needs [check.ConfirmIsolation] when voters that
// do not answer may hold it. The revert decides it again under the lock.
//
// What the operations of [NeverReverted] wrote is never reverted, see [Abandonable].
func GenerationDetermined(op *dcctlv1.Operation, view coord.View) check.Check {
	c := confirm(check.OpGenerationDetermined, check.ConfirmIsolation, "")

	if NeverReverted(op.GetType()) {
		return Abandonable(op, view)
	}

	if op.GetNewGeneration() <= 0 || op.GetTarget() == "" {
		return c.skip("the operation writes no generation")
	}

	to := writtenBy(op)
	facts := map[string]any{"generation": to.Generation, "active_datacenter": to.ActiveDatacenter}

	// a step that did not start left no voter with the generation
	if i := slices.IndexFunc(op.GetSteps(), func(st *dcctlv1.Operation_Step) bool {
		return st.GetType() == dcctlv1.Operation_Step_GENERATION
	}); i >= 0 && op.GetSteps()[i].GetState() == dcctlv1.Operation_Step_PENDING {
		return c.pass(fmt.Sprintf("the operation did not write generation %d of %s; it is abandoned without reverting",
			to.Generation, to.ActiveDatacenter), facts)
	}

	if coord.RevertNeedsConfirmation(view, to) {
		return c.fail(fmt.Sprintf("generation %d of %s may be committed on voters that do not answer or lost the key; "+
			"reverting it needs the isolation confirmed", to.Generation, to.ActiveDatacenter), facts)
	}

	return c.pass(fmt.Sprintf("generation %d of %s can be reverted without a confirmation", to.Generation, to.ActiveDatacenter), facts)
}

// writtenBy returns the key and the operation of the new generation op writes.
func writtenBy(op *dcctlv1.Operation) kv.State {
	return kv.State{
		Generation:       op.GetNewGeneration(),
		ActiveDatacenter: datacenterID(op.GetTarget()),
		OpID:             strings.TrimPrefix(op.GetName(), "operations/"),
	}
}

// Abandonable is op.generation_determined of op on view, an operation of
// [NeverReverted] whose write an abandon never reverts. The abandon passes while the
// write can no longer come back, and is refused, the operation resumed instead, while
// a voter that answers holds it. Short of that, the voters that may hold it where it
// cannot be seen whether they do must be confirmed lost, see lostVoters; with none, the
// abandon passes. A choice of a payload, a reseed, a demotion and a mark-recovered
// have rules of their own, see choiceAbandonable, reseedAbandonable and
// recoveryAbandonable; those of a resolve and an initialization follow.
//
// A resolve reverted on some voters would give the conflict back with the record of
// the other side on them, which may then be the only valid one: it is refused while a
// voter that answers holds its record, as a resume always writes forward. Besides the
// voters that do not answer or cannot be read, a KV without the key may hold it unseen,
// as it may have taken it and lost it since. An initialization has no record to go
// back to: one committed stays; one held otherwise is resumed or deleted by hand.
func Abandonable(op *dcctlv1.Operation, view coord.View) check.Check {
	// a resolve and an initialization are decided below
	//exhaustive:ignore
	switch op.GetType() {
	case dcctlv1.Operation_CHOOSE_STATE_RECORD:
		return choiceAbandonable(op, view)
	case dcctlv1.Operation_RESEED_VOTER:
		return reseedAbandonable(op, view)
	case dcctlv1.Operation_DEMOTE, dcctlv1.Operation_MARK_RECOVERED:
		return recoveryAbandonable(op, view)
	}

	c := block(check.OpGenerationDetermined, "")
	to := writtenBy(op)
	what := fmt.Sprintf("generation %d of %s", to.Generation, to.ActiveDatacenter)
	facts := map[string]any{"generation": to.Generation, "active_datacenter": to.ActiveDatacenter}
	resolve := op.GetType() == dcctlv1.Operation_RESOLVE_CONFLICT

	var (
		holders []string
		unknown []coord.VoterState
		indexes = make(map[string]any)
	)

	for _, vs := range view.Voters {
		switch {
		case vs.Status == coord.StatusPresent && coord.KeyOf(vs.State) == coord.KeyOf(to) && vs.State.OpID == to.OpID:
			holders = append(holders, vs.Name)
			indexes[vs.Name] = uint64(vs.Version)
		case vs.Status.Unknown(), resolve && vs.Status == coord.StatusAbsent && vs.Kind == coord.KindKV:
			unknown = append(unknown, vs)
		}
	}

	facts["held_by"], facts["unknown"] = strs(holders), voterNames(unknown)

	switch {
	case !resolve && view.Effective != nil && coord.KeyOf(view.Effective.State) == coord.KeyOf(to):
		return c.pass(what+" is committed and stays", facts)
	case resolve && len(holders) > 0:
		return c.fail(fmt.Sprintf("%s is held by %s; a resolve is never reverted, as that may leave the side the operator "+
			"rejected the only valid record: resume the operation", what, strings.Join(holders, ", ")), facts)
	case len(holders) > 0:
		facts["modify_index"] = indexes

		return c.fail(fmt.Sprintf("%s is held by %s and is not committed, and there is no record to revert to: resume the "+
			"operation, or delete the key by hand on each of them with consul kv delete -cas -modify-index=<index> "+
			"dcctl/state, the index as facts show it", what, strings.Join(holders, ", ")), facts)
	case len(unknown) > 0:
		return lostVoters("", unknown, what, facts)
	}

	return c.pass(fmt.Sprintf("no voter holds %s; nothing is reverted", what), facts)
}

// lostVoters fails op.generation_determined of a write that is never reverted, what, on
// dc, asking to confirm unknown as lost: the voters that may hold the write where it
// cannot be seen whether they do. The confirmation names exactly them; one that comes
// back with the write may bring it back over the record.
func lostVoters(dc string, unknown []coord.VoterState, what string, facts map[string]any) check.Check {
	names := make([]string, 0, len(unknown))
	voters := make([]check.Voter, 0, len(unknown))

	for _, vs := range unknown {
		names = append(names, vs.Name)
		voters = append(voters, voterOf(vs))
	}

	c := confirm(check.OpGenerationDetermined, check.ConfirmLostVoters, dc).fail(fmt.Sprintf("%s may hold %s and bring "+
		"it back over the record: resume, or abandon once every voter answers or with exactly them in lost_voters",
		strings.Join(names, ", "), what), facts)
	c.LostVoters = voters

	return c
}

// voterOf returns vs as a confirmation names it.
func voterOf(vs coord.VoterState) check.Voter {
	switch {
	case vs.Kind == coord.KindArbiter:
		return check.Voter{Arbiter: true}
	case vs.Name == coord.StretchName:
		return check.Voter{}
	}

	return check.Voter{Datacenter: vs.Name}
}

// voterNames returns the names of vs, as facts name voters.
func voterNames(vs []coord.VoterState) []any {
	return list(vs, func(v coord.VoterState) any { return v.Name })
}

// choiceAbandonable is op.generation_determined of a choice op on view. The payload it
// keeps, written one revision above the split, ends the split on every voter that holds
// it and is never reverted. A choice the resume can no longer write, as the record moved
// on, is abandoned once every voter answers. One it can still write is resumed while a
// voter that answers holds that payload and the voters that answer are a quorum.
// Otherwise a voter that does not answer, or whose record cannot be read, may hold the
// payload and bring it back over whatever the record holds then: it is confirmed lost,
// see lostVoters.
func choiceAbandonable(op *dcctlv1.Operation, view coord.View) check.Check {
	c := block(check.OpGenerationDetermined, "")
	chosen := answer.StateOf(op.GetChooseStateRecord().GetRecord())
	discarded := answer.ConfirmationsOf(op.GetConfirmation()).DiscardedRecords
	next := coord.ChosenPayload(chosen, discarded)

	var (
		holders []string
		unknown []coord.VoterState
	)

	for _, vs := range view.Voters {
		switch {
		case vs.Status == coord.StatusPresent && kv.SamePayload(vs.State, next):
			holders = append(holders, vs.Name)
		case vs.Status.Unknown():
			unknown = append(unknown, vs)
		}
	}

	what := fmt.Sprintf("revision %d of generation %d of %s, the payload the choice keeps", next.Revision, next.Generation,
		next.ActiveDatacenter)
	facts := map[string]any{
		"generation": next.Generation, "revision": next.Revision, "active_datacenter": next.ActiveDatacenter,
		"held_by": strs(holders), "unknown": voterNames(unknown),
	}
	held := fmt.Sprintf("%s, is held by %s; a choice is never reverted: resume the operation", what, strings.Join(holders, ", "))
	resumable := coord.ChoiceWritable(view, chosen, discarded)

	switch {
	case !resumable && len(unknown) == 0:
		return c.pass(fmt.Sprintf("the resume can no longer write %s; nothing is reverted", what), facts)
	case resumable && len(holders) > 0 && view.Quorum:
		return c.fail(held, facts)
	case len(unknown) > 0:
		return lostVoters("", unknown, what, facts)
	case len(holders) > 0:
		return c.fail(held, facts)
	}

	return c.pass(fmt.Sprintf("no voter holds %s; nothing is reverted", what), facts)
}

// reseedAbandonable is op.generation_determined of a reseed op on view. The record it
// copies to the Consul KV of its target is never deleted: the reseed is resumed while
// that KV holds the record; while the KV does not answer, or its record cannot be read,
// it is confirmed lost, see lostVoters. No other voter counts.
func reseedAbandonable(op *dcctlv1.Operation, view coord.View) check.Check {
	dc := datacenterID(op.GetTarget())
	c := block(check.OpGenerationDetermined, dc)
	copied := answer.StateOf(op.GetConfirmation().GetReseedRecord())
	what := fmt.Sprintf("generation %d of %s that the reseed copies", copied.Generation, copied.ActiveDatacenter)
	facts := map[string]any{
		"generation": copied.Generation, "active_datacenter": copied.ActiveDatacenter, "voters": voterFacts(view),
		"unknown": make([]any, 0),
	}

	i := slices.IndexFunc(view.Voters, func(vs coord.VoterState) bool { return vs.Name == dc && vs.Kind == coord.KindKV })

	switch {
	case i < 0:
		return c.pass(fmt.Sprintf("%q has no Consul KV among the voters; nothing is reverted", dc), facts)
	case view.Voters[i].Status == coord.StatusPresent && kv.SamePayload(view.Voters[i].State, copied):
		return c.fail(fmt.Sprintf("Consul KV of %s holds %s; a reseed is never reverted: resume the operation", dc, what), facts)
	case view.Voters[i].Status.Unknown():
		target := view.Voters[i : i+1]
		facts["unknown"] = voterNames(target)

		return lostVoters(dc, target, what, facts)
	}

	return c.pass(fmt.Sprintf("Consul KV of %s does not hold the record the reseed copies; nothing is reverted", dc), facts)
}

// recoveryAbandonable is op.generation_determined of a demotion or a mark-recovered op
// on view. Its generation step writes the record the operation started from one revision
// up, with the target in needs_recovery or out of it, and the newest revision of a record
// wins on however few voters. A step that did not start wrote nothing; one that
// succeeded or was skipped left the change on a majority, so a copy elsewhere is that
// change or older.
//
// Otherwise the change stays once a majority holds it as the newest payload, and is
// never brought back once the voters moved on to a later generation; a payload split
// of the record is left, once every voter answers, to a choice of a payload, which the
// resume refuses to write over. A change the newest payload carries without a majority,
// outside a split, is resumed while the voters that answer are a quorum, as it would
// come back the same way when its voters stop answering, and an alignment or the resume
// commits it. Short
// of that, a voter that does not answer, or whose record cannot be read, may hold the
// change and bring it back over whatever the record holds then: it is confirmed lost,
// see lostVoters. Once every voter answers, a holder still refuses the abandon.
func recoveryAbandonable(op *dcctlv1.Operation, view coord.View) check.Check {
	dc := datacenterID(op.GetTarget())
	c := block(check.OpGenerationDetermined, dc)
	add := op.GetType() == dcctlv1.Operation_DEMOTE
	generation := op.GetPreviousGeneration()

	what := fmt.Sprintf("generation %d with %s out of needs_recovery", generation, dc)
	if add {
		what = fmt.Sprintf("generation %d with %s in needs_recovery", generation, dc)
	}

	i := slices.IndexFunc(op.GetSteps(), func(st *dcctlv1.Operation_Step) bool {
		return st.GetType() == dcctlv1.Operation_Step_GENERATION
	})

	var step dcctlv1.Operation_Step_State
	if i >= 0 {
		step = op.GetSteps()[i].GetState()
	}

	facts := map[string]any{"generation": generation, "needs_recovery": add, "step": step.String()}

	// the other states may have left the change on any voter
	//exhaustive:ignore
	switch step {
	case dcctlv1.Operation_Step_PENDING:
		return c.pass("the operation did not write "+what+"; nothing is reverted", facts)
	case dcctlv1.Operation_Step_SUCCEEDED, dcctlv1.Operation_Step_SKIPPED:
		return c.pass(what+" is on a majority of voters and stays", facts)
	}

	var (
		holders []string
		unknown []coord.VoterState
	)

	eff := view.Effective
	newest := eff != nil && eff.State.Generation == generation && slices.Contains(eff.State.NeedsRecovery, dc) == add

	for _, vs := range view.Voters {
		switch {
		case vs.Status.Unknown():
			unknown = append(unknown, vs)
		case newest && vs.Status == coord.StatusPresent && kv.SamePayload(vs.State, eff.State):
			holders = append(holders, vs.Name)
		}
	}

	facts["held_by"], facts["unknown"] = strs(holders), voterNames(unknown)

	held := fmt.Sprintf("%s is held by %s without a majority and would come back if they stopped answering: resume "+
		"the operation", what, strings.Join(holders, ", "))
	split := eff != nil && eff.State.Generation == generation && !eff.Settled

	switch {
	case eff != nil && eff.State.Generation > generation:
		return c.pass(fmt.Sprintf("the voters moved on to generation %d; %s is older and never comes back",
			eff.State.Generation, what), facts)
	case newest && len(holders) >= view.Majority:
		return c.pass(what+" is on a majority of voters and stays", facts)
	case split && len(unknown) == 0:
		return c.pass(fmt.Sprintf("the voters hold different payloads of revision %d of generation %d; a choice of a "+
			"payload decides it", eff.State.Revision, generation), facts)
	case newest && !split && len(holders) > 0 && view.Quorum:
		return c.fail(held, facts)
	case len(unknown) > 0:
		return lostVoters(dc, unknown, what, facts)
	case !newest:
		return c.pass(fmt.Sprintf("the newest payload of the record does not carry %s; nothing comes back", what), facts)
	}

	return c.fail(held, facts)
}

// CopiesRead is op.copies_read on the copies of dcctl/op in view. The etag of a resume
// or an abandon is checked against the copies that were read, and a copy that was not,
// as its Consul KV does not answer or it cannot be decoded, may hold a newer change of
// the operation. The check fails on such copies, asking to confirm exactly their
// datacenters as not read. A copy that answers without the key, or with another
// operation, was read. With one KV, as in stretch, it does not apply: a copy not read
// there leaves no copy to act on. The engine decides it again under the lock.
func CopiesRead(view coord.OpView) check.Check {
	c := confirm(check.OpCopiesRead, check.ConfirmUnreadOperationCopies, "")

	if len(view.Copies) < 2 {
		return c.skip("there is one copy of " + kv.OpKey)
	}

	var unread []string

	statuses := make(map[string]any)

	for _, cp := range view.Copies {
		if cp.Status != coord.StatusPresent && cp.Status != coord.StatusAbsent {
			unread = append(unread, cp.Name)
			statuses[cp.Name] = string(cp.Status)
		}
	}

	slices.Sort(unread)

	facts := map[string]any{"unread": strs(unread)}

	if len(unread) == 0 {
		return c.pass("every copy of "+kv.OpKey+" is read", facts)
	}

	facts["statuses"] = statuses

	what := fmt.Sprintf("%s copy of %s is", kv.OpKey, unread[0])
	if len(unread) > 1 {
		what = fmt.Sprintf("%s copies of %s are", kv.OpKey, strings.Join(unread, ", "))
	}

	out := c.fail(what+" not read and may hold a newer change of the operation, which the etag cannot see: retry "+
		"once they answer, or confirm exactly them in unread_operation_copies", facts)
	out.UnreadCopies = unread

	return out
}

func (in *Input) opCopiesRead() check.Check {
	return CopiesRead(status.Operations(in.Snapshot))
}

// NoOtherOperation is coord.no_other_operation of a resume of the operation name on the
// copies of dcctl/op in view: it fails on a copy that holds another operation that is
// not finished, or that cannot be decoded and may hold one, as the engine refuses the
// resume under the lock. Its facts name the other operation in op_id, as those of
// coord.no_operation do.
func NoOtherOperation(view coord.OpView, name string) check.Check {
	c := block(check.CoordNoOtherOperation, "")

	for _, cp := range view.Copies {
		switch {
		case cp.Status == coord.StatusInvalid:
			return c.fail(fmt.Sprintf("%s in %s cannot be read and may hold another operation: %s", kv.OpKey, cp.Name, cp.Reason),
				map[string]any{"kv": cp.Name, "reason": string(cp.Reason)})
		case cp.Status != coord.StatusPresent || cp.Operation.GetName() == name:
			continue
		}

		if of := view.Of(cp.Operation.GetName()); !coord.Finished(of.Operation.GetState()) {
			op := of.Operation

			return c.fail(fmt.Sprintf("operation %s is %s", op.GetName(), stateName(op.GetState())), map[string]any{
				"op_id": op.GetName(), "status": stateName(op.GetState()), "kv": cp.Name,
			})
		}
	}

	return c.pass("no other operation is running or interrupted", nil)
}

// resumeCopiesRead is op.copies_read of a resume, skipped when other, its
// coord.no_other_operation, fails: the engine refuses the resume for that first, so no
// confirmation would let it through, as for a copy that cannot be decoded.
func (in *Input) resumeCopiesRead(other check.Check) check.Check {
	if other.Result != check.Pass {
		return confirm(check.OpCopiesRead, check.ConfirmUnreadOperationCopies, "").
			skip("another operation may be in a copy of " + kv.OpKey + ", which refuses the resume first")
	}

	return in.opCopiesRead()
}

func (in *Input) noOtherOperation() check.Check {
	return NoOtherOperation(status.Operations(in.Snapshot), "operations/"+in.Params.Operation)
}

func (in *Input) opStepsKnown() check.Check {
	op := in.operation()
	if op == nil {
		return block(check.OpStepsKnown, "").skip("the operation is not found")
	}

	return StepsKnown(op)
}

func (in *Input) opNotRolledBack() check.Check {
	op := in.operation()
	if op == nil {
		return block(check.OpNotRolledBack, "").skip("the operation is not found")
	}

	return NotRolledBack(op)
}

func (in *Input) opGenerationDetermined() check.Check {
	op := in.operation()
	if op == nil {
		return confirm(check.OpGenerationDetermined, check.ConfirmIsolation, "").skip("the operation is not found")
	}

	return GenerationDetermined(op, in.Status.View)
}
