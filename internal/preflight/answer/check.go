package answer

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/types/known/structpb"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/check"
)

// Check returns c as the API message. It fails when the facts hold a value
// google.protobuf.Struct does not take.
func Check(c check.Check) (*dcctlv1.Check, error) {
	out := &dcctlv1.Check{
		Id:           string(c.ID),
		Result:       resultOf(c.Result),
		Effect:       effectOf(c.Effect),
		Confirmation: string(c.Confirmation),
		Datacenter:   datacenterName(c.Datacenter),
		Detail:       c.Detail,
		DiscardBytes: c.DiscardBytes,
		LostVoters:   voterRefs(c.LostVoters),
	}

	for _, dc := range c.UnreadCopies {
		out.UnreadOperationCopies = append(out.UnreadOperationCopies, datacenterName(dc))
	}

	if c.Facts != nil {
		facts, err := structpb.NewStruct(c.Facts)
		if err != nil {
			return nil, fmt.Errorf("facts of %s: %w", c.ID, err)
		}

		out.Facts = facts
	}

	return out, nil
}

// Checks returns cs as API messages, in their order.
func Checks(cs []check.Check) ([]*dcctlv1.Check, error) {
	out := make([]*dcctlv1.Check, len(cs))

	for i, c := range cs {
		m, err := Check(c)
		if err != nil {
			return nil, err
		}

		out[i] = m
	}

	return out, nil
}

// Confirmation returns the confirmations an operation records, nil when there are none.
func Confirmation(c check.Confirmations) *dcctlv1.Confirmation {
	if c.IsZero() {
		return nil
	}

	out := &dcctlv1.Confirmation{Isolation: c.Isolation, NotMaxLsn: c.NotMaxLSN, MaxDiscardBytes: c.MaxDiscardBytes}

	for _, s := range c.DiscardedRecords {
		out.DiscardedRecords = append(out.DiscardedRecords, StateRecord(s))
	}

	if c.ReseedRecord != nil {
		out.ReseedRecord = StateRecord(*c.ReseedRecord)
	}

	out.LostVoters = voterRefs(c.LostVoters)

	for _, dc := range c.UnreadCopies {
		out.UnreadOperationCopies = append(out.UnreadOperationCopies, datacenterName(dc))
	}

	return out
}

// voterRefs returns vs as the API names voters: the arbiter as an ARBITER, the Consul of
// stretch as a DATACENTER without a datacenter.
func voterRefs(vs []check.Voter) []*dcctlv1.VoterRef {
	out := make([]*dcctlv1.VoterRef, 0, len(vs))

	for _, v := range vs {
		ref := &dcctlv1.VoterRef{Type: dcctlv1.VoterRef_DATACENTER, Datacenter: datacenterName(v.Datacenter)}
		if v.Arbiter {
			ref = &dcctlv1.VoterRef{Type: dcctlv1.VoterRef_ARBITER}
		}

		out = append(out, ref)
	}

	return out
}

// ConfirmationsOf returns the confirmations c gives, as a request or an operation
// holds them.
func ConfirmationsOf(c *dcctlv1.Confirmation) check.Confirmations {
	out := check.Confirmations{Isolation: c.GetIsolation(), NotMaxLSN: c.GetNotMaxLsn(), MaxDiscardBytes: c.GetMaxDiscardBytes()}

	for _, r := range c.GetDiscardedRecords() {
		out.DiscardedRecords = append(out.DiscardedRecords, StateOf(r))
	}

	if r := c.GetReseedRecord(); r != nil {
		s := StateOf(r)
		out.ReseedRecord = &s
	}

	// The request is validated: a voter is an ARBITER without a datacenter or a
	// DATACENTER.
	for _, v := range c.GetLostVoters() {
		out.LostVoters = append(out.LostVoters, check.Voter{
			Arbiter: v.GetType() == dcctlv1.VoterRef_ARBITER, Datacenter: strings.TrimPrefix(v.GetDatacenter(), "datacenters/"),
		})
	}

	for _, dc := range c.GetUnreadOperationCopies() {
		out.UnreadCopies = append(out.UnreadCopies, strings.TrimPrefix(dc, "datacenters/"))
	}

	return out
}

func resultOf(r check.Result) dcctlv1.Check_Result {
	switch r {
	case check.Pass:
		return dcctlv1.Check_PASS
	case check.Fail:
		return dcctlv1.Check_FAIL
	case check.Warn:
		return dcctlv1.Check_WARN
	case check.Skip:
		return dcctlv1.Check_SKIP
	}

	return dcctlv1.Check_RESULT_UNSPECIFIED
}

func effectOf(e check.Effect) dcctlv1.Check_Effect {
	switch e {
	case check.Block:
		return dcctlv1.Check_BLOCK
	case check.WarnOnly:
		return dcctlv1.Check_WARN_ONLY
	case check.Confirm:
		return dcctlv1.Check_CONFIRM
	case check.EffectNone:
	}

	return dcctlv1.Check_EFFECT_UNSPECIFIED
}

// datacenterName returns the resource name of dc, or "" for none.
func datacenterName(dc string) string {
	if dc == "" {
		return ""
	}

	return "datacenters/" + dc
}
