package cli

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
)

// Confirmations an action can need, as the checks name them.
const (
	confIsolation  = "isolation"
	confNotMaxLSN  = "not_max_lsn"
	confMaxDiscard = "max_discard_bytes"
	// confDiscardedRecords and confReseedRecord name the state records the
	// operator agrees to discard or to copy.
	confDiscardedRecords = "discarded_records"
	confReseedRecord     = "reseed_record"
	// confLostVoters names the voters that do not answer and that the operator
	// gives up, so that an abandon goes on although they may hold its write.
	confLostVoters = "lost_voters"
	// confUnreadCopies names the datacenters whose copy of the operation was
	// not read and that the operator agrees to go on without.
	confUnreadCopies = "unread_operation_copies"
)

// checkQuorum is the check that tells whether a majority of voters answers.
const checkQuorum = "coord.quorum"

// need is one confirmation an action asks for, with the checks that ask.
type need struct {
	kind   string
	checks []*dcctlv1.Check
	// amount is the most data the checks would discard, -1 when the checks do
	// not tell. It is set for max_discard_bytes only.
	amount int64
	// voters are the voters the checks of a lost_voters need ask to confirm as
	// lost, as the checks give them.
	voters []*dcctlv1.VoterRef
	// copies are the datacenters (datacenters/{dc}) the checks of an
	// unread_operation_copies need ask to confirm as not read.
	copies []string
	// facts identifies what the operator is shown: when it changes, an answer
	// given to the earlier facts no longer counts.
	facts string
}

// discardFacts names the fact of a check that holds the bytes it discards.
// The API has no field for the amount yet.
var discardFacts = map[string]string{
	"patroni.divergence":     "divergence_bytes",
	"patroni.candidate_loss": "lag_bytes",
}

// needsOf returns the confirmations the checks ask for: the failed checks
// whose effect is CONFIRM. A confirmation this client does not know is an
// error, so the action does not go on with an answer the operator was not
// able to give.
//
// With resuming set, no quorum is a need for isolation as well: the resume
// goes on in forced mode only with it, so the client asks for it only when
// the checks show the quorum is lost.
func needsOf(checks []*dcctlv1.Check, resuming bool) ([]need, error) {
	byKind := make(map[string]*need)

	add := func(kind string, c *dcctlv1.Check) {
		n := byKind[kind]
		if n == nil {
			n = &need{kind: kind}
			byKind[kind] = n
		}

		n.checks = append(n.checks, c)
	}

	for _, c := range checks {
		if c.GetEffect() != dcctlv1.Check_CONFIRM || c.GetResult() != dcctlv1.Check_FAIL {
			continue
		}

		switch kind := c.GetConfirmation(); kind {
		case confIsolation, confNotMaxLSN, confMaxDiscard, confDiscardedRecords, confReseedRecord, confLostVoters, confUnreadCopies:
			add(kind, c)
		default:
			return nil, fmt.Errorf("the check %s asks for the confirmation %q, which this client does not know: "+
				"update webitel-dcctl", c.GetId(), kind)
		}
	}

	if resuming {
		for _, c := range checks {
			if c.GetId() == checkQuorum && (c.GetResult() == dcctlv1.Check_WARN || c.GetResult() == dcctlv1.Check_FAIL) {
				add(confIsolation, c)
			}
		}
	}

	needs := make([]need, 0, len(byKind))

	for _, n := range byKind {
		n.facts = factsOf(n.checks)
		n.amount = amountOf(n)

		if n.kind == confLostVoters {
			voters, err := lostVotersOf(n.checks)
			if err != nil {
				return nil, err
			}

			n.voters = voters
		}

		if n.kind == confUnreadCopies {
			copies, err := unreadCopiesOf(n.checks)
			if err != nil {
				return nil, err
			}

			n.copies = copies
		}

		needs = append(needs, *n)
	}

	slices.SortFunc(needs, func(a, b need) int { return cmp.Compare(a.kind, b.kind) })

	return needs, nil
}

// factsOf returns a string that is the same for the same checks, whatever
// their order.
func factsOf(checks []*dcctlv1.Check) string {
	parts := make([]string, len(checks))

	for i, c := range checks {
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(c)
		if err != nil {
			// A check that cannot be encoded cannot be told from another one; its
			// text stands for it.
			b = []byte(c.String())
		}

		parts[i] = string(b)
	}

	slices.Sort(parts)

	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))

	return hex.EncodeToString(sum[:])
}

// amountOf returns the largest amount of discarded data the checks of a
// max_discard_bytes need show, or -1 when one of them shows none.
func amountOf(n *need) int64 {
	if n.kind != confMaxDiscard {
		return -1
	}

	var most int64

	for _, c := range n.checks {
		fact := cmp.Or(discardFacts[c.GetId()], "discard_bytes")

		v, ok := c.GetFacts().AsMap()[fact].(float64)
		if !ok || v < 0 || v != math.Trunc(v) || v > math.MaxInt64/2 {
			return -1
		}

		most = max(most, int64(v))
	}

	return most
}

// lostVotersOf returns the voters the checks ask to confirm as lost. The
// client does not merge sets: checks that ask for different ones are an error,
// and so is a check that names no voter.
func lostVotersOf(checks []*dcctlv1.Check) ([]*dcctlv1.VoterRef, error) {
	var first *dcctlv1.Check

	for _, c := range checks {
		if len(c.GetLostVoters()) == 0 {
			return nil, fmt.Errorf("the check %s asks to confirm lost voters but names none", c.GetId())
		}

		switch {
		case first == nil:
			first = c
		case !sameVoters(first.GetLostVoters(), c.GetLostVoters()):
			return nil, fmt.Errorf("the checks %s and %s ask to confirm different sets of lost voters: "+
				"nothing is confirmed for you", first.GetId(), c.GetId())
		}
	}

	if first == nil {
		return nil, nil
	}

	return cloneVoters(first.GetLostVoters()), nil
}

// unreadCopiesOf returns the datacenters the checks ask to confirm as not
// read. The client does not merge sets: checks that ask for different ones are
// an error, and so is a check that names none.
func unreadCopiesOf(checks []*dcctlv1.Check) ([]string, error) {
	var first *dcctlv1.Check

	for _, c := range checks {
		if len(c.GetUnreadOperationCopies()) == 0 {
			return nil, fmt.Errorf("the check %s asks to confirm unread operation copies but names none", c.GetId())
		}

		switch {
		case first == nil:
			first = c
		case !sameCopies(first.GetUnreadOperationCopies(), c.GetUnreadOperationCopies()):
			return nil, fmt.Errorf("the checks %s and %s ask to confirm different sets of unread operation copies: "+
				"nothing is confirmed for you", first.GetId(), c.GetId())
		}
	}

	if first == nil {
		return nil, nil
	}

	return slices.Clone(first.GetUnreadOperationCopies()), nil
}

// sameCopies reports whether a and b are the same datacenters, in any order.
func sameCopies(a, b []string) bool {
	sa, sb := slices.Clone(a), slices.Clone(b)

	slices.Sort(sa)
	slices.Sort(sb)

	return slices.Equal(sa, sb)
}

// unreadCopiesWarning is what the operator accepts by going on without the
// copies.
const unreadCopiesWarning = "A change only they hold is lost. If one of them holds the operation finished, that wins once it answers, and a resumed run stops."

// copyLabels names the datacenters in one line.
func copyLabels(dcs []string) string {
	labels := make([]string, len(dcs))
	for i, dc := range dcs {
		labels[i] = shortName(dc)
	}

	return strings.Join(labels, ", ")
}

// voterKey is what the server tells a voter by.
func voterKey(v *dcctlv1.VoterRef) string {
	return fmt.Sprintf("%d/%s", v.GetType(), v.GetDatacenter())
}

// sameVoters reports whether a and b are the same voters, in any order.
func sameVoters(a, b []*dcctlv1.VoterRef) bool {
	keys := func(vs []*dcctlv1.VoterRef) []string {
		out := make([]string, len(vs))
		for i, v := range vs {
			out[i] = voterKey(v)
		}

		slices.Sort(out)

		return out
	}

	return slices.Equal(keys(a), keys(b))
}

func cloneVoters(vs []*dcctlv1.VoterRef) []*dcctlv1.VoterRef {
	out := make([]*dcctlv1.VoterRef, len(vs))
	for i, v := range vs {
		out[i] = &dcctlv1.VoterRef{Type: v.GetType(), Datacenter: v.GetDatacenter()}
	}

	return out
}

// lostVotersWarning is what the operator accepts by confirming voters as lost.
const lostVotersWarning = "A lost voter that comes back with its copy may bring the abandoned write back over the record."

// voterLabels names the voters in one line.
func voterLabels(vs []*dcctlv1.VoterRef) string {
	labels := make([]string, len(vs))
	for i, v := range vs {
		labels[i] = voterLabel(v)
	}

	return strings.Join(labels, ", ")
}

// voterLabel names a voter for the operator.
func voterLabel(v *dcctlv1.VoterRef) string {
	switch {
	case v.GetType() == dcctlv1.VoterRef_ARBITER:
		return "arbiter"
	case v.GetType() == dcctlv1.VoterRef_DATACENTER && v.GetDatacenter() == "":
		return "Consul (stretch)"
	case v.GetType() == dcctlv1.VoterRef_DATACENTER:
		return shortName(v.GetDatacenter())
	}

	return fmt.Sprintf("voter of an unknown type %d %s", v.GetType(), dash(shortName(v.GetDatacenter())))
}

// decision is what the operator confirmed.
type decision struct {
	// facts are those the operator was shown when they answered.
	facts string
	// amount is the bound of max_discard_bytes.
	amount int64
	// voters are the voters confirmed as lost.
	voters []*dcctlv1.VoterRef
	// copies are the datacenters confirmed as not read.
	copies []string
	// flag is set when the answer is a flag of the command, which stays given
	// when the facts change: the operator sees the facts of the last dry-run
	// before they type the name.
	flag bool
}

// decisions are the confirmations given so far, by kind.
type decisions map[string]decision

// covers reports whether the decision for n still stands.
func (d decisions) covers(n need) bool {
	dec, ok := d[n.kind]
	if !ok {
		return false
	}

	if n.kind == confMaxDiscard {
		if n.amount < 0 {
			// The server compares the bound with an amount the client is not told.
			return dec.flag
		}

		return dec.amount >= n.amount && (dec.flag || dec.facts == n.facts)
	}

	if n.kind == confLostVoters && !sameVoters(dec.voters, n.voters) {
		// A flag does not name the voters: they are those of the checks, and the
		// ones that were confirmed are not those anymore.
		return false
	}

	if n.kind == confUnreadCopies && !sameCopies(dec.copies, n.copies) {
		// As with the voters: the flag gives the set of the checks, and a set that
		// was confirmed is not the one asked for anymore.
		return false
	}

	return dec.flag || dec.facts == n.facts
}

// keep drops the decisions that no longer stand for the needs: those for
// something the action does not ask for, and those given to other facts.
func (d decisions) keep(needs []need) {
	for kind := range d {
		i := slices.IndexFunc(needs, func(n need) bool { return n.kind == kind })
		if i < 0 || !d.covers(needs[i]) {
			delete(d, kind)
		}
	}
}

// confirmation returns the confirmation to send: only what the operator
// confirmed. The records of discarded_records and reseed_record are those of
// base, the confirmation the command built from the status.
func (d decisions) confirmation(base *dcctlv1.Confirmation) *dcctlv1.Confirmation {
	if len(d) == 0 {
		return nil
	}

	c := &dcctlv1.Confirmation{}

	_, c.Isolation = d[confIsolation]
	_, c.NotMaxLsn = d[confNotMaxLSN]

	if dec, ok := d[confMaxDiscard]; ok {
		c.MaxDiscardBytes = dec.amount
	}

	if _, ok := d[confDiscardedRecords]; ok {
		c.DiscardedRecords = base.GetDiscardedRecords()
	}

	if _, ok := d[confReseedRecord]; ok {
		c.ReseedRecord = base.GetReseedRecord()
	}

	if dec, ok := d[confLostVoters]; ok {
		c.LostVoters = cloneVoters(dec.voters)
	}

	if dec, ok := d[confUnreadCopies]; ok {
		c.UnreadOperationCopies = slices.Clone(dec.copies)
	}

	return c
}

// unmet returns the needs no decision covers.
func (d decisions) unmet(needs []need) []need {
	var out []need

	for _, n := range needs {
		if !d.covers(n) {
			out = append(out, n)
		}
	}

	return out
}

// offer is what the flags of the command give: the answers the operator
// gave up front.
type offer struct {
	isolation bool
	notMaxLSN bool
	// lostVoters is set by --confirm-lost-voters: the voters are those of the
	// check, so the flag gives the answer only where the checks are known.
	lostVoters bool
	// unreadCopies is set by --confirm-unread-copies: the copies are those of
	// the check, so the flag gives the answer only where the checks are known.
	unreadCopies bool
	// etagGiven is set when the command has --etag.
	etagGiven bool
	// discard is the bound of --max-discard-bytes, nil without the flag.
	discard *int64
	// base is the confirmation the command built from the status: the records
	// that choosing a payload discards, or that a reseed copies. The operator
	// gave them by picking the payload or the datacenter.
	base *dcctlv1.Confirmation
}

// answer returns the decision the flags give for n, if they give one. A bound
// below the amount the checks show is an error: the operator was told what is
// needed. A decision made from a flag holds the amount the checks show, not
// the bound of the flag, so that no more than what the operator was shown is
// confirmed; the bound is sent as it is only with --yes, which shows nothing.
func (o offer) answer(n need) (decision, bool, error) {
	switch n.kind {
	case confIsolation:
		return decision{flag: true}, o.isolation, nil
	case confNotMaxLSN:
		return decision{flag: true}, o.notMaxLSN, nil
	case confLostVoters:
		return decision{flag: true}, o.lostVoters, nil
	case confUnreadCopies:
		return decision{flag: true}, o.unreadCopies, nil
	case confDiscardedRecords:
		return decision{flag: true}, len(o.base.GetDiscardedRecords()) > 0, nil
	case confReseedRecord:
		return decision{flag: true}, o.base.GetReseedRecord() != nil, nil
	case confMaxDiscard:
		switch {
		case o.discard == nil:
		case n.amount < 0:
			// The server compares the bound with an amount the client is not told.
			return decision{flag: true, amount: *o.discard}, true, nil
		case *o.discard < n.amount:
			return decision{}, false, fmt.Errorf("the checks show %d bytes would be discarded, "+
				"--%s %d is not enough: needs --%s >= %d", n.amount, flagMaxDiscard, *o.discard, flagMaxDiscard, n.amount)
		default:
			return decision{flag: true, amount: n.amount}, true, nil
		}
	}

	return decision{}, false, nil
}

// confirmation returns the confirmation of the flags as they are, for a call
// that skips the dry-run.
func (o offer) confirmation() *dcctlv1.Confirmation {
	if !o.isolation && !o.notMaxLSN && o.discard == nil && len(o.base.GetDiscardedRecords()) == 0 && o.base.GetReseedRecord() == nil {
		return nil
	}

	c := &dcctlv1.Confirmation{
		Isolation: o.isolation, NotMaxLsn: o.notMaxLSN,
		DiscardedRecords: o.base.GetDiscardedRecords(), ReseedRecord: o.base.GetReseedRecord(),
	}
	if o.discard != nil {
		c.MaxDiscardBytes = *o.discard
	}

	return c
}
