package coord

import (
	"slices"

	"github.com/webitel/webitel-dcctl/internal/kv"
)

// Payload is one payload of a record and the voters that hold it.
type Payload struct {
	State  kv.State
	Voters []string
	// Members are the indexes in [View.Voters] of the voters in Voters, in
	// the same order.
	Members []int
}

// Payloads returns the payloads of the revision of r that the voters of v
// hold, each with its voters, in the order of the voters. A voter at another
// revision of r is not counted.
func Payloads(v View, r Record) []Payload {
	var out []Payload

	for idx, vs := range v.Voters {
		if vs.Status != StatusPresent || !sameRecord(vs.State, r.State) || vs.State.Revision != r.State.Revision {
			continue
		}

		i := slices.IndexFunc(out, func(p Payload) bool { return kv.SamePayload(p.State, vs.State) })
		if i < 0 {
			out = append(out, Payload{State: vs.State})
			i = len(out) - 1
		}

		out[i].Voters = append(out[i].Voters, vs.Name)
		out[i].Members = append(out[i].Members, idx)
	}

	return out
}

// Splits returns the payloads of every record of v that is not
// [Record.Settled] and that an explicit choice of a payload may settle: the
// effective record, a side of the conflict and an undetermined record, in
// that order.
func Splits(v View) []Payload {
	var out []Payload

	for _, list := range [][]Record{effectiveList(v), v.Conflict, v.Undetermined} {
		for _, r := range list {
			if !r.Settled {
				out = append(out, Payloads(v, r)...)
			}
		}
	}

	return out
}
