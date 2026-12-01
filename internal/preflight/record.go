package preflight

import (
	"fmt"
	"slices"
	"strings"

	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/kv"
)

// ChooseChecks are choose.record_split and choose.discarded_records of keeping chosen on
// view, see [coord.ChoiceOf]: chosen is a payload of a split record, and keeping it loses
// the other payloads of its revision, which the operator confirms one by one. The engine
// decides them again under the lock.
func ChooseChecks(view coord.View, chosen kv.State) []check.Check {
	split := block(check.ChooseRecordSplit, chosen.ActiveDatacenter)
	discarded := confirm(check.ChooseDiscardedRecords, check.ConfirmDiscardedRecords, chosen.ActiveDatacenter)
	facts := map[string]any{
		"generation": chosen.Generation, "revision": chosen.Revision, "active_datacenter": chosen.ActiveDatacenter,
	}

	c, err := coord.ChoiceOf(view, chosen)
	if err != nil {
		facts["voters"] = voterFacts(view)

		return []check.Check{
			split.fail("the payload cannot be chosen: "+err.Error(), facts),
			discarded.skip("no payload of a split record is chosen"),
		}
	}

	facts["payloads"] = list(slices.Concat([]coord.Payload{c.Kept}, c.Discarded), func(p coord.Payload) any { return payloadFact(p) })

	return []check.Check{
		split.pass(fmt.Sprintf("the voters of generation %d of %s hold %d payloads of revision %d, none on a majority",
			chosen.Generation, chosen.ActiveDatacenter, len(c.Discarded)+1, chosen.Revision), facts),
		discarded.records(fmt.Sprintf("keeping the payload of %s loses %d other payloads of revision %d of generation %d",
			strings.Join(c.Kept.Voters, ", "), len(c.Discarded), chosen.Revision, chosen.Generation),
			map[string]any{"records": list(c.Discarded, func(p coord.Payload) any { return recordFact(p) })},
			c.DiscardedStates()),
	}
}

// ReseedChecks are reseed.state_absent, reseed.record_settled and reseed.record of
// reseeding the Consul KV of dc on view, see [coord.ReseedRecord]: the KV answers without
// dcctl/state, every other voter answers and those that hold it hold one settled record,
// and the operator confirms that record. The engine decides them again under the lock.
func ReseedChecks(view coord.View, dc string) []check.Check {
	absent := block(check.ReseedStateAbsent, dc)
	settled := block(check.ReseedRecordSettled, "")
	record := confirm(check.ReseedRecord, check.ConfirmReseedRecord, dc)
	voters := map[string]any{"voters": voterFacts(view)}

	i := slices.IndexFunc(view.Voters, func(vs coord.VoterState) bool { return vs.Name == dc && vs.Kind == coord.KindKV })
	if i < 0 {
		return []check.Check{
			absent.fail(fmt.Sprintf("%q has no Consul KV among the voters", dc), voters),
			settled.skip("there is no voter to reseed"), record.skip("there is no voter to reseed"),
		}
	}

	if st := view.Voters[i].Status; st != coord.StatusAbsent {
		why := "it holds dcctl/state, there is nothing to reseed"
		if st.Unknown() {
			why = "it may hold dcctl/state: its read is " + string(st)
		}

		return []check.Check{
			absent.fail("Consul KV of "+dc+" does not answer without dcctl/state: "+why, voters),
			settled.skip("the Consul KV of " + dc + " is not to be reseeded"), record.skip("the Consul KV of " + dc + " is not to be reseeded"),
		}
	}

	rec, err := coord.ReseedRecord(view, dc)
	if err != nil {
		return []check.Check{
			absent.pass("Consul KV of "+dc+" answers without dcctl/state", voters),
			settled.fail("the other voters give no record to copy: "+err.Error(), voters),
			record.skip("there is no record to copy"),
		}
	}

	held := coord.Payload{State: rec.State, Voters: rec.Voters, Members: rec.Members}

	return []check.Check{
		absent.pass("Consul KV of "+dc+" answers without dcctl/state", voters),
		settled.pass(fmt.Sprintf("%s hold generation %d of %s at revision %d", strings.Join(rec.Voters, ", "), rec.State.Generation,
			rec.State.ActiveDatacenter, rec.State.Revision), voters),
		record.records(fmt.Sprintf("the Consul KV of %s gets generation %d of %s at revision %d, which makes it held by %d voters",
			dc, rec.State.Generation, rec.State.ActiveDatacenter, rec.State.Revision, len(rec.Voters)+1),
			map[string]any{"records": []any{recordFact(held)}}, []kv.State{rec.State}),
	}
}

// recordFact is the fact of p as a record of its own: its generation, revision and
// active datacenter with the payload.
func recordFact(p coord.Payload) map[string]any {
	f := payloadFact(p)
	f["generation"], f["revision"], f["active_datacenter"] = p.State.Generation, p.State.Revision, p.State.ActiveDatacenter

	return f
}

// voterFacts lists what every voter of view holds.
func voterFacts(view coord.View) []any {
	return list(view.Voters, func(vs coord.VoterState) any {
		f := map[string]any{"name": vs.Name, "status": string(vs.Status)}
		if vs.Status == coord.StatusPresent {
			f["generation"], f["revision"], f["active_datacenter"] = vs.State.Generation, vs.State.Revision, vs.State.ActiveDatacenter
		}

		return f
	})
}
