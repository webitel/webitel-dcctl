package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/urfave/cli/v2"
	"google.golang.org/genproto/googleapis/rpc/errdetails"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
)

const flagKeep = "keep"

// chooseRecordCommand keeps one payload of a state record whose voters hold
// different payloads.
func (o Options) chooseRecordCommand() *cli.Command {
	return o.action(actionSpec{
		fromStatus: true,
		name:       "choose-record",
		usage:      "Keep one payload of a split state record; the other payloads of it are discarded",
		flags: []cli.Flag{&cli.StringFlag{Name: flagKeep, Usage: "keep the payload that this voter holds: " +
			"a datacenter, arbiter, or consul in stretch (default: ask; required with --" + flagYes + ")"}},
		before: func(c *cli.Context) error {
			if err := noArgs(c); err != nil {
				return err
			}

			if c.IsSet(flagKeep) && strings.TrimSpace(c.String(flagKeep)) == "" {
				return usageErrorf("choose-record: --%s needs a voter", flagKeep)
			}

			if c.Bool(flagYes) && !c.IsSet(flagKeep) {
				return usageErrorf("choose-record: --%s is required with --%s: nothing is chosen for you", flagKeep, flagYes)
			}

			return nil
		},
		plan: func(ctx context.Context, c *cli.Context, s *session) (plan, error) {
			st, err := readStatus(ctx, s)
			if err != nil {
				return plan{}, err
			}

			choices := st.GetPayloadSplitRecords()
			if len(choices) == 0 {
				return plan{}, errors.New("no state record has a payload split: there is nothing to choose")
			}

			chosen, err := s.pickPayload(ctx, c, st)
			if err != nil {
				return plan{}, err
			}

			discarded := discardedBy(choices, chosen)
			if len(discarded) == 0 {
				return plan{}, errors.New("the voters of this record hold no other payload: there is nothing to discard")
			}

			active := shortName(chosen.GetActiveDatacenter())

			return plan{
				invoke: func(ctx context.Context, validateOnly bool, conf *dcctlv1.Confirmation, requestID string) (*dcctlv1.Operation, error) {
					return s.datacenters.ChooseStateRecord(ctx, &dcctlv1.ChooseStateRecordRequest{
						Record: chosen, Confirmation: conf, ValidateOnly: validateOnly, RequestId: requestID,
					})
				},
				describe: fmt.Sprintf("keep the payload held by %s and discard %d other payload(s) of the record of %s",
					holdersText(chosen), len(discarded), active),
				guard:        active,
				confirmation: &dcctlv1.Confirmation{DiscardedRecords: discarded},
				idempotent:   true,
				details: func(w io.Writer) {
					_, _ = fmt.Fprintf(w, "Kept:\n  %s\n", recordText(chosen))
					_, _ = fmt.Fprintln(w, "Discarded, overwritten on the voters that hold them:")

					for _, r := range discarded {
						_, _ = fmt.Fprintf(w, "  %s\n", recordText(r))
					}
				},
			}, nil
		},
	})
}

// reseedCommand copies the state record to the Consul KV of a datacenter that
// lost it.
func (o Options) reseedCommand() *cli.Command {
	return o.action(actionSpec{
		fromStatus: true,
		name:       "reseed",
		usage:      "Copy the state record to the Consul KV of <dc> that lost it (warm_standby)",
		argsUsage:  "<dc>",
		before: func(c *cli.Context) error {
			if c.NArg() != 1 {
				return usageErrorf("reseed: expected a datacenter, got %d argument(s)", c.NArg())
			}

			_, err := datacenterArg(c.Args().First())

			return err
		},
		plan: func(ctx context.Context, c *cli.Context, s *session) (plan, error) {
			dc, _ := datacenterArg(c.Args().First())

			st, err := readStatus(ctx, s)
			if err != nil {
				return plan{}, err
			}

			record, err := reseedTarget(st, dc)
			if err != nil {
				return plan{}, fmt.Errorf("reseed %s: %w", dc, err)
			}

			return plan{
				invoke: func(ctx context.Context, validateOnly bool, conf *dcctlv1.Confirmation, requestID string) (*dcctlv1.Operation, error) {
					return s.datacenters.ReseedVoter(ctx, &dcctlv1.ReseedVoterRequest{
						Name: "datacenters/" + dc, Confirmation: conf, ValidateOnly: validateOnly, RequestId: requestID,
					})
				},
				describe:     "copy the record to the Consul KV of " + dc,
				guard:        dc,
				confirmation: &dcctlv1.Confirmation{ReseedRecord: record},
				idempotent:   true,
				details: func(w io.Writer) {
					_, _ = fmt.Fprintf(w, "Copied to the Consul KV of %s:\n  %s\n", dc, recordText(record))
				},
			}, nil
		},
	})
}

func readStatus(ctx context.Context, s *session) (*dcctlv1.Status, error) {
	return call(ctx, s, func(ctx context.Context) (*dcctlv1.Status, error) {
		return s.status.GetStatus(ctx, &dcctlv1.GetStatusRequest{})
	})
}

// recordKey tells the payloads of one record: its generation, revision and
// active datacenter.
func recordKey(r *dcctlv1.StateRecord) string {
	return fmt.Sprintf("%d|%d|%s", r.GetGeneration(), r.GetRevision(), r.GetActiveDatacenter())
}

// discardedBy returns what keeping chosen discards: the other entries with its
// generation, revision and active datacenter, as the status returned them.
func discardedBy(choices []*dcctlv1.StateRecord, chosen *dcctlv1.StateRecord) []*dcctlv1.StateRecord {
	key := recordKey(chosen)

	var out []*dcctlv1.StateRecord

	for _, r := range choices {
		if r != chosen && recordKey(r) == key {
			out = append(out, r)
		}
	}

	return out
}

// payloadGroup is the payloads of one record.
type payloadGroup struct {
	kind    string
	entries []*dcctlv1.StateRecord
}

// payloadGroups returns the payload choices by record, in the order of the
// status: the effective record, a side of a conflict, or an undetermined one.
func payloadGroups(st *dcctlv1.Status) []payloadGroup {
	var groups []payloadGroup

	index := make(map[string]int)

	for _, r := range st.GetPayloadSplitRecords() {
		key := recordKey(r)
		if i, ok := index[key]; ok {
			groups[i].entries = append(groups[i].entries, r)

			continue
		}

		kind := "undetermined"

		switch {
		case isEffective(st, r):
			kind = "effective"
		case slices.ContainsFunc(st.GetConflictRecords(), func(c *dcctlv1.StateRecord) bool { return recordKey(c) == key }):
			kind = "conflict side"
		}

		index[key] = len(groups)
		groups = append(groups, payloadGroup{kind: kind, entries: []*dcctlv1.StateRecord{r}})
	}

	return groups
}

// isEffective reports whether r is a record of the generation and the active
// datacenter of the status. The effective record of a split is not settled, so
// the status does not carry it as effective_record.
func isEffective(st *dcctlv1.Status, r *dcctlv1.StateRecord) bool {
	return st.GetGeneration() != 0 && r.GetGeneration() == st.GetGeneration() &&
		r.GetActiveDatacenter() == st.GetActiveDatacenter()
}

// recordsRefused reports whether err is a refusal that asks again for a record
// confirmation in sent: the records changed since the status was read.
// A refusal without such a violation is not that.
func recordsRefused(err error, sent *dcctlv1.Confirmation) bool {
	if errinfo.ReasonOf(err) != errinfo.ReasonConfirmationRequired {
		return false
	}

	st, ok := statusOf(err)
	if !ok {
		return false
	}

	_, violations := detailsOf(st)

	return slices.ContainsFunc(violations, func(v *errdetails.PreconditionFailure_Violation) bool {
		if v.GetType() != "confirmation" {
			return false
		}

		switch v.GetSubject() {
		case confDiscardedRecords:
			return len(sent.GetDiscardedRecords()) > 0
		case confReseedRecord:
			return sent.GetReseedRecord() != nil
		}

		return false
	})
}

// pickPayload returns the payload the operator keeps: the one the voter of
// --keep holds, else the one they choose from the list.
func (s *session) pickPayload(ctx context.Context, c *cli.Context, st *dcctlv1.Status) (*dcctlv1.StateRecord, error) {
	if keep := strings.TrimSpace(c.String(flagKeep)); keep != "" {
		return payloadOfVoter(st.GetPayloadSplitRecords(), keep)
	}

	w := s.errOut

	var all []*dcctlv1.StateRecord

	for _, g := range payloadGroups(st) {
		_, _ = fmt.Fprintf(w, "\n%s record, active %s:\n", g.kind, shortName(g.entries[0].GetActiveDatacenter()))

		for _, r := range g.entries {
			all = append(all, r)

			_, _ = fmt.Fprintf(w, "  %d) %s\n", len(all), recordText(r))
		}
	}

	_, _ = fmt.Fprintf(w, "\nKeep which payload [1-%d]? ", len(all))

	line, err := s.readLine(ctx)
	if errors.Is(err, errNoInput) {
		return nil, errors.New("no answer on the input: run the command in a terminal, " +
			"or pass --" + flagKeep + " <voter> with --" + flagYes)
	}

	if err != nil {
		return nil, err
	}

	n, err := strconv.Atoi(line)
	if err != nil || n < 1 || n > len(all) {
		return nil, fmt.Errorf("%q is not a payload number from 1 to %d: nothing was started", line, len(all))
	}

	return all[n-1], nil
}

// payloadOfVoter returns the payload the voter named by keep holds.
func payloadOfVoter(choices []*dcctlv1.StateRecord, keep string) (*dcctlv1.StateRecord, error) {
	var found []*dcctlv1.StateRecord

	for _, r := range choices {
		if slices.ContainsFunc(r.GetVoters(), func(v *dcctlv1.VoterRef) bool { return voterIs(v, keep) }) {
			found = append(found, r)
		}
	}

	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		var all []string

		for _, r := range choices {
			all = append(all, voterTexts(r)...)
		}

		return nil, fmt.Errorf("no voter %q holds a payload of the split records; the voters that do: %s",
			keep, strings.Join(all, ", "))
	}

	return nil, fmt.Errorf("the voter %q holds more than one payload in the status: nothing is chosen for you", keep)
}

// voterIs reports whether name names v: arbiter, a datacenter with or without
// its resource prefix, or consul for the cluster-wide Consul of stretch.
func voterIs(v *dcctlv1.VoterRef, name string) bool {
	switch {
	case v.GetType() == dcctlv1.VoterRef_ARBITER:
		return name == "arbiter"
	case v.GetType() == dcctlv1.VoterRef_DATACENTER && v.GetDatacenter() == "":
		return name == "consul"
	}

	return name == shortName(v.GetDatacenter()) || name == v.GetDatacenter()
}

func voterTexts(r *dcctlv1.StateRecord) []string {
	out := make([]string, len(r.GetVoters()))

	for i, v := range r.GetVoters() {
		switch {
		case v.GetType() == dcctlv1.VoterRef_ARBITER:
			out[i] = "arbiter"
		case v.GetType() == dcctlv1.VoterRef_DATACENTER && v.GetDatacenter() == "":
			out[i] = "consul"
		default:
			out[i] = shortName(v.GetDatacenter())
		}
	}

	return out
}

func holdersText(r *dcctlv1.StateRecord) string {
	return dash(strings.Join(voterTexts(r), ", "))
}

// needsRecoveryText lists the datacenters of r that wait for recovery.
func needsRecoveryText(r *dcctlv1.StateRecord) string {
	dcs := r.GetNeedsRecoveryDatacenters()
	short := make([]string, len(dcs))

	for i, dc := range dcs {
		short[i] = shortName(dc)
	}

	return strings.Join(short, ", ")
}

// recordText describes a state record in one line.
func recordText(r *dcctlv1.StateRecord) string {
	parts := []string{fmt.Sprintf("generation %d, revision %d, active %s", r.GetGeneration(), r.GetRevision(),
		dash(shortName(r.GetActiveDatacenter())))}

	if r.GetForced() {
		parts = append(parts, "forced")
	}

	if r.GetOperation() != "" {
		parts = append(parts, "operation "+shortName(r.GetOperation()))
	}

	if r.GetPatroniTimeline() > 0 {
		parts = append(parts, fmt.Sprintf("patroni timeline %d", r.GetPatroniTimeline()))
	}

	if dcs := needsRecoveryText(r); dcs != "" {
		parts = append(parts, "needs recovery: "+dcs)
	}

	if r.GetUpdateTime() != nil {
		parts = append(parts, "updated "+timeOf(r.GetUpdateTime()))
	}

	parts = append(parts, "held by "+holdersText(r))

	return strings.Join(parts, "; ")
}

// reseedSource returns the record a reseed copies: the effective record, or
// without one the only uncommitted record.
func reseedSource(st *dcctlv1.Status) (*dcctlv1.StateRecord, error) {
	if r := st.GetEffectiveRecord(); r != nil {
		return r, nil
	}

	switch n := len(st.GetUncommittedRecords()); n {
	case 0:
		return nil, errors.New("there is no state record to copy: the status shows no effective and no uncommitted record")
	case 1:
		return st.GetUncommittedRecords()[0], nil
	default:
		return nil, fmt.Errorf("there are %d uncommitted records and no effective one: "+
			"a reseed copies a record only when it is the only one", n)
	}
}

// reseedTarget checks that dc is a warm_standby datacenter whose Consul KV
// answers without a record, and returns the record to copy.
func reseedTarget(st *dcctlv1.Status, dc string) (*dcctlv1.StateRecord, error) {
	if st.GetProfile() != dcctlv1.Status_WARM_STANDBY {
		return nil, fmt.Errorf("reseed is for warm_standby; the profile of this installation is %s", st.GetProfile())
	}

	i := slices.IndexFunc(st.GetVoters(), func(v *dcctlv1.Status_Voter) bool {
		return v.GetType() == dcctlv1.VoterRef_DATACENTER && shortName(v.GetDatacenter()) == dc
	})
	if i < 0 {
		return nil, fmt.Errorf("the status shows no Consul KV voter of %s", dc)
	}

	switch v := st.GetVoters()[i]; {
	case !v.GetReachable() || v.GetError() != dcctlv1.Source_ERROR_UNSPECIFIED:
		return nil, fmt.Errorf("the Consul KV of %s does not answer: a reseed fills only a KV that answers without the record", dc)
	case v.GetGeneration() != 0:
		return nil, fmt.Errorf("the Consul KV of %s holds a record (generation %d): there is nothing to reseed", dc, v.GetGeneration())
	}

	return reseedSource(st)
}
