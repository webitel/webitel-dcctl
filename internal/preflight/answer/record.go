package answer

import (
	"strings"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/kv"
)

// StateRecord returns the payload s as the API shows it, without the voters and the
// update time, which are not part of a payload.
func StateRecord(s kv.State) *dcctlv1.StateRecord {
	out := &dcctlv1.StateRecord{
		Generation:       s.Generation,
		Revision:         s.Revision,
		ActiveDatacenter: datacenterName(s.ActiveDatacenter),
		Forced:           s.Forced,
		PatroniTimeline:  s.PatroniTimeline,
	}

	if s.OpID != "" {
		out.Operation = "operations/" + s.OpID
	}

	for _, dc := range s.NeedsRecovery {
		out.NeedsRecoveryDatacenters = append(out.NeedsRecoveryDatacenters, datacenterName(dc))
	}

	return out
}

// StateOf returns the payload r names, the inverse of [StateRecord]: the update time
// and the voters of r are left out.
func StateOf(r *dcctlv1.StateRecord) kv.State {
	s := kv.State{
		Generation:       r.GetGeneration(),
		Revision:         r.GetRevision(),
		ActiveDatacenter: strings.TrimPrefix(r.GetActiveDatacenter(), "datacenters/"),
		OpID:             strings.TrimPrefix(r.GetOperation(), "operations/"),
		Forced:           r.GetForced(),
		PatroniTimeline:  r.GetPatroniTimeline(),
	}

	for _, dc := range r.GetNeedsRecoveryDatacenters() {
		s.NeedsRecovery = append(s.NeedsRecovery, strings.TrimPrefix(dc, "datacenters/"))
	}

	return s
}
