package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/urfave/cli/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
)

// Flag names of the actions.
const (
	flagYes                 = "yes"
	flagDetach              = "detach"
	flagRequestID           = "request-id"
	flagDryRun              = "dry-run"
	flagEtag                = "etag"
	flagConfirmIsolation    = "confirm-isolation"
	flagConfirmNotMaxLSN    = "confirm-not-max-lsn"
	flagConfirmLostVoters   = "confirm-lost-voters"
	flagConfirmUnreadCopies = "confirm-unread-copies"
	flagMaxDiscard          = "max-discard-bytes"
)

const (
	// maxRounds bounds the dry-runs made to settle the confirmations: facts
	// that change on every one of them are not something to confirm.
	maxRounds = 5
	// maxStartAttempts bounds the attempts to start an action, and to confirm
	// it again after the facts changed under the typed name.
	maxStartAttempts = 3
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// invoke calls the RPC of an action. A nil confirmation sends none.
type invoke func(ctx context.Context, validateOnly bool, conf *dcctlv1.Confirmation, requestID string) (*dcctlv1.Operation, error)

// plan is what an action command knows after its arguments are read.
type plan struct {
	invoke invoke
	// describe says what the action does, for the question the operator
	// answers.
	describe string
	// guard is the name the operator types to start the action; without it
	// the target of the plan is, else fallbackGuard.
	guard         string
	fallbackGuard string
	// resuming marks resume: it goes on in forced mode only with the isolation
	// confirmed, so that is sent only when the checks show it is needed.
	resuming bool
	// abandoning marks abandon, which succeeds with the ABANDONED state.
	abandoning bool
	// confirmation holds the records the command read from the status and the
	// operator confirms by running it, see offer.
	confirmation *dcctlv1.Confirmation
	// details shows what the action does to the records, before the
	// confirmations.
	details func(w io.Writer)
	// fromStatus is set from the spec of the command: its request is built from
	// the status of this run, so a repeat in another run may differ.
	fromStatus bool
	// etag is what resume and abandon send, to say it in the hint of a call whose
	// outcome is not known.
	etag string
	// idempotent is set when the request carries a request_id, so a call that
	// failed on the way can be repeated.
	idempotent bool
}

type actionSpec struct {
	name      string
	usage     string
	argsUsage string
	flags     []cli.Flag
	before    cli.BeforeFunc
	// fromStatus marks a command that builds its request from the status it
	// reads: a refusal that the confirmed records changed makes it read the
	// status again, and a request ID cannot make a repeat safe, since the body
	// of the repeat is built again.
	fromStatus bool
	// noRequestID marks a command whose request has no request_id: it has no
	// --request-id.
	noRequestID bool
	plan        func(ctx context.Context, c *cli.Context, s *session) (plan, error)
}

func actionFlags(spec actionSpec) []cli.Flag {
	flags := make([]cli.Flag, 0, 4)
	flags = append(flags,
		&cli.BoolFlag{Name: flagDryRun, Usage: "only show the checks, the plan and the confirmations it needs"},
		&cli.BoolFlag{Name: flagYes, Usage: "do not check first and do not ask to type the name: " +
			"the confirmations are only those of the flags"},
		&cli.BoolFlag{Name: flagDetach, Usage: "print the operation and return, do not follow it"},
	)

	if spec.noRequestID {
		return flags
	}

	requestID := "UUID that makes a repeat of the command return the operation it started (default: a new one)"
	if spec.fromStatus {
		requestID += "; a repeat after the status changed does not: look at the operations with \"webitel-dcctl ops\""
	}

	return append(flags, &cli.StringFlag{Name: flagRequestID, Usage: requestID})
}

func isolationFlag() cli.Flag {
	return &cli.BoolFlag{Name: flagConfirmIsolation, Usage: "the old primary is isolated"}
}

func notMaxLSNFlag() cli.Flag {
	return &cli.BoolFlag{Name: flagConfirmNotMaxLSN, Usage: "accept a target that does not have the largest received LSN"}
}

func lostVotersFlag() cli.Flag {
	return &cli.BoolFlag{Name: flagConfirmLostVoters, Usage: "confirm as lost the voters the check names: the server cannot see whether they hold the write"}
}

func unreadCopiesFlag() cli.Flag {
	return &cli.BoolFlag{Name: flagConfirmUnreadCopies, Usage: "go on without the copies of the operation that were not read " +
		"(the check names the datacenters): a change only they hold is lost"}
}

func maxDiscardFlag() cli.Flag {
	return &cli.Int64Flag{Name: flagMaxDiscard, Usage: "accept discarding up to this many bytes of data", Value: 0}
}

func (o Options) action(spec actionSpec) *cli.Command {
	flags := append(connFlags(), actionFlags(spec)...)

	return leaf(&cli.Command{
		Name:      spec.name,
		Usage:     spec.usage,
		ArgsUsage: spec.argsUsage,
		Flags:     append(flags, spec.flags...),
		Before:    spec.before,
		Action: o.run(func(ctx context.Context, c *cli.Context, s *session) error {
			for attempt := 1; ; attempt++ {
				p, err := spec.plan(ctx, c, s)
				if err != nil {
					return err
				}

				p.fromStatus = spec.fromStatus

				err = s.runAction(ctx, c, p)
				if !spec.fromStatus || !recordsRefused(err, p.confirmation) {
					return err
				}

				// Without a question to put to the operator the command does not
				// choose again for them.
				if c.Bool(flagYes) || c.Bool(flagDryRun) || attempt >= maxStartAttempts {
					return withHint(err, "the state records changed since the status was read: nothing was started; "+
						"read the status and run the command again")
				}

				_, _ = fmt.Fprintln(s.errOut, "The state records changed after they were read: reading the status again.")
			}
		}),
	})
}

// newRequestID returns a random UUID v4.
func newRequestID() string {
	var b [16]byte

	_, _ = rand.Read(b[:])

	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80

	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func requestIDOf(c *cli.Context) (string, error) {
	id := c.String(flagRequestID)
	if id == "" {
		return newRequestID(), nil
	}

	if !uuidPattern.MatchString(id) {
		return "", usageErrorf("--%s %q is not a UUID", flagRequestID, id)
	}

	return strings.ToLower(id), nil
}

func offerOf(c *cli.Context) (offer, error) {
	o := offer{
		isolation: c.Bool(flagConfirmIsolation), notMaxLSN: c.Bool(flagConfirmNotMaxLSN), lostVoters: c.Bool(flagConfirmLostVoters),
		unreadCopies: c.Bool(flagConfirmUnreadCopies),
	}

	if c.IsSet(flagMaxDiscard) {
		n := c.Int64(flagMaxDiscard)
		if n < 0 {
			return offer{}, usageErrorf("--%s must not be negative", flagMaxDiscard)
		}

		o.discard = &n
	}

	return o, nil
}

// runAction runs an action the way the operator is protected: a dry-run
// shows the checks, the plan and the confirmations it needs, the operator
// confirms and types the name, and the action starts with one request ID,
// whatever happens to the call. Then the operation is followed until it is
// final.
//
// With --yes there is no dry-run and no question: the action starts with the
// confirmations of the flags, and a refusal that asks for more fails with
// the facts. The exceptions are --confirm-lost-voters and
// --confirm-unread-copies: only the server knows the voters and the copies, so
// a refusal that asks for them is answered once with the ones it names, when
// the flags cover everything else it asks for. With
// --dry-run nothing starts.
func (s *session) runAction(ctx context.Context, c *cli.Context, p plan) error {
	err := s.act(ctx, c, p)
	if err != nil && ctx.Err() != nil && ExitCode(err) == ExitFailed {
		err = &Error{Code: ExitCanceled, Err: err, JSON: s.asJSON}
	}

	return err
}

func (s *session) act(ctx context.Context, c *cli.Context, p plan) error {
	reqID, err := requestIDOf(c)
	if err != nil {
		return err
	}

	off, err := offerOf(c)
	if err != nil {
		return err
	}

	off.base = p.confirmation
	off.etagGiven = c.IsSet(flagEtag)

	dryRun := c.Bool(flagDryRun)

	if c.Bool(flagYes) && !dryRun {
		op, err := s.startYes(ctx, p, off, reqID)
		if err != nil {
			return err
		}

		return s.finish(ctx, c, p, op)
	}

	dec := make(decisions)

	for range maxStartAttempts {
		preview, err := s.settle(ctx, p, off, dec, reqID, dryRun)
		if dryRun {
			return s.showDryRun(preview, err)
		}

		if err != nil {
			return err
		}

		s.showPlan(p, preview, dec)

		if err := s.typeName(ctx, p, preview); err != nil {
			return err
		}

		op, err := s.start(ctx, p, dec.confirmation(p.confirmation), reqID)
		if errinfo.ReasonOf(err) == errinfo.ReasonConfirmationRequired {
			_, _ = fmt.Fprintln(s.errOut, "The facts changed after the check: checking again.")

			continue
		}

		if err != nil {
			return err
		}

		return s.finish(ctx, c, p, op)
	}

	return errors.New("the facts keep changing: nothing was started")
}

// startYes starts the action with the confirmations of the flags only. The
// lost voters and the unread copies are the exception: only the server knows
// them, so with --confirm-lost-voters or --confirm-unread-copies a refusal that
// asks for them is answered once with the ones it names, if the flags cover
// everything else the refusal asks for.
func (s *session) startYes(ctx context.Context, p plan, off offer, reqID string) (*dcctlv1.Operation, error) {
	conf := off.confirmation()

	op, err := s.start(ctx, p, conf, reqID)
	if err == nil || errinfo.ReasonOf(err) != errinfo.ReasonConfirmationRequired {
		return op, err
	}

	needs, nerr := needsOfRefusal(err, p.resuming)
	if nerr != nil {
		return nil, nerr
	}

	iv := slices.IndexFunc(needs, func(n need) bool { return n.kind == confLostVoters })
	ic := slices.IndexFunc(needs, func(n need) bool { return n.kind == confUnreadCopies })

	if iv < 0 && ic < 0 {
		return nil, err
	}

	var missing []string

	for _, n := range needs {
		_, ok, aerr := off.answer(n)
		if aerr != nil {
			return nil, aerr
		}

		if !ok {
			missing = append(missing, confirmationFlag(n.kind))
		}
	}

	if len(missing) > 0 {
		if ic >= 0 && !off.etagGiven && slices.Contains(missing, confirmationFlag(confUnreadCopies)) {
			return nil, withHint(err, "pass %s with --%s", strings.Join(missing, ", "), flagEtag)
		}

		return nil, withHint(err, "pass %s", strings.Join(missing, ", "))
	}

	if conf == nil {
		conf = &dcctlv1.Confirmation{}
	}

	if iv >= 0 {
		conf.LostVoters = needs[iv].voters

		_, _ = fmt.Fprintf(s.errOut, "Confirming as lost: %s.\n%s\n", voterLabels(conf.GetLostVoters()), lostVotersWarning)
	}

	if ic >= 0 {
		conf.UnreadOperationCopies = needs[ic].copies

		_, _ = fmt.Fprintf(s.errOut, "Confirming copies of the operation as not read: %s.\n%s\n", copyLabels(conf.GetUnreadOperationCopies()), unreadCopiesWarning)
	}

	return s.start(ctx, p, conf, reqID)
}

// needsOfRefusal returns the confirmations the checks of a refusal ask for.
func needsOfRefusal(err error, resuming bool) ([]need, error) {
	st, ok := statusOf(err)
	if !ok {
		return nil, nil
	}

	pf, _ := detailsOf(st)

	return needsOf(pf.GetChecks(), resuming)
}

// settle makes dry-runs until the confirmations in dec cover what the checks
// ask for, asking the operator for each one the flags do not give, and
// returns the plan of the last dry-run. It returns the plan, if there is
// one, with an error that stops the action as well.
func (s *session) settle(ctx context.Context, p plan, off offer, dec decisions, reqID string, dryRun bool) (*dcctlv1.Operation, error) {
	for range maxRounds {
		op, err := call(ctx, s, func(ctx context.Context) (*dcctlv1.Operation, error) {
			return p.invoke(ctx, true, dec.confirmation(p.confirmation), reqID)
		})

		refused := errinfo.ReasonOf(err) == errinfo.ReasonConfirmationRequired

		switch {
		case err == nil:
		case refused:
			st, _ := statusOf(err)

			pf, _ := detailsOf(st)
			if pf == nil {
				return nil, err
			}

			op = &dcctlv1.Operation{Checks: pf.GetChecks(), Steps: pf.GetSteps(), Mode: pf.GetMode()}
		default:
			return nil, err
		}

		needs, nerr := needsOf(op.GetChecks(), p.resuming)
		if nerr != nil {
			return op, nerr
		}

		dec.keep(needs)

		unmet := dec.unmet(needs)

		switch {
		case len(unmet) == 0 && !refused:
			return op, nil
		case len(unmet) == 0:
			// The server asks for something the checks do not show.
			return op, err
		}

		if p.resuming {
			unmet = s.showIsolationFacts(ctx, p, dec, reqID, unmet)
		}

		for _, n := range unmet {
			d, ok, aerr := off.answer(n)
			if aerr != nil {
				return op, aerr
			}

			switch {
			case ok:
			case dryRun:
				return op, confirmationRequired(unmet)
			default:
				if d, aerr = s.ask(ctx, n); aerr != nil {
					return op, aerr
				}
			}

			d.facts = n.facts
			if n.kind == confLostVoters {
				d.voters = n.voters
			}

			if n.kind == confUnreadCopies {
				d.copies = n.copies
			}

			if n.kind == confMaxDiscard && !d.flag {
				d.amount = n.amount
			}

			dec[n.kind] = d
		}
	}

	return nil, errors.New("the facts keep changing: nothing was started")
}

// confirmationRequired is the error of a dry-run whose confirmations the
// flags do not give.
func confirmationRequired(unmet []need) error {
	var b strings.Builder

	b.WriteString("the action needs confirmations the flags do not give:")

	for _, n := range unmet {
		fmt.Fprintf(&b, "\n  %s", confirmationFlag(n.kind))

		for _, c := range n.checks {
			fmt.Fprintf(&b, "\n    %s: %s", c.GetId(), c.GetDetail())

			if facts, err := marshalJSON(c.GetFacts(), false); err == nil && c.GetFacts() != nil {
				fmt.Fprintf(&b, "\n      facts: %s", facts)
			}
		}
	}

	return errors.New(b.String())
}

// ask asks the operator for the confirmation n, with what the checks show.
func (s *session) ask(ctx context.Context, n need) (decision, error) {
	w := s.errOut

	_, _ = fmt.Fprintln(w)

	for _, c := range n.checks {
		_, _ = fmt.Fprintf(w, "%s %s: %s\n", c.GetId(), dash(shortName(c.GetDatacenter())), c.GetDetail())

		if c.GetFacts() == nil {
			continue
		}

		if b, err := marshalJSON(c.GetFacts(), false); err == nil {
			_, _ = fmt.Fprintf(w, "  facts: %s\n", b)
		}
	}

	var question string

	switch n.kind {
	case confIsolation:
		question = "Confirm that the old primary is isolated"
	case confNotMaxLSN:
		question = "Confirm the target although it does not have the largest received LSN"
	case confLostVoters:
		_, _ = fmt.Fprintln(w, "Voters you confirm as lost:")

		for _, v := range n.voters {
			_, _ = fmt.Fprintf(w, "  %s\n", voterLabel(v))
		}

		_, _ = fmt.Fprintln(w, lostVotersWarning)

		question = "Confirm these voters as lost"
	case confUnreadCopies:
		_, _ = fmt.Fprintf(w, "Copies of the operation not read: %s.\n%s\n", copyLabels(n.copies), unreadCopiesWarning)

		question = "Go on without these copies"
	case confDiscardedRecords, confReseedRecord:
		return decision{}, errors.New("the server asks to confirm state records, which this command does not read from the status")
	case confMaxDiscard:
		if n.amount < 0 {
			return decision{}, errors.New("the server asks to accept discarded data but does not say how much: " +
				"pass --" + flagMaxDiscard + " with the amount you accept")
		}

		question = fmt.Sprintf("Accept discarding up to %d bytes of data", n.amount)
	}

	_, _ = fmt.Fprintf(w, "%s? [y/N] ", question)

	line, err := s.readLine(ctx)
	if err != nil {
		return decision{}, err
	}

	if a := strings.ToLower(line); a != "y" && a != "yes" {
		return decision{}, errors.New("not confirmed: nothing was started")
	}

	return decision{}, nil
}

// typeName asks the operator to type the name of what the action is about.
func (s *session) typeName(ctx context.Context, p plan, preview *dcctlv1.Operation) error {
	word := p.guard
	if word == "" {
		word = shortName(preview.GetTarget())
	}

	if word == "" {
		word = p.fallbackGuard
	}

	_, _ = fmt.Fprintf(s.errOut, "\n%s.\nType %q to continue: ", p.describe, word)

	line, err := s.readLine(ctx)
	if err != nil {
		return err
	}

	if line != word {
		return errors.New("the typed name does not match: nothing was started")
	}

	return nil
}

// errNoInput is the failure to read an answer from the input.
var errNoInput = errors.New("no answer on the input: run the command in a terminal, or pass --" + flagYes)

// readLine reads one line from the input of the command. It returns when the
// command is canceled, though the read itself cannot be: the process ends
// right after, and the reader goes with it.
func (s *session) readLine(ctx context.Context) (string, error) {
	type read struct {
		line string
		err  error
	}

	done := make(chan read, 1)

	go func() {
		line, err := s.in.ReadString('\n')
		done <- read{line, err}
	}()

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-done:
		if r.err != nil && (!errors.Is(r.err, io.EOF) || r.line == "") {
			return "", errNoInput
		}

		return strings.TrimSpace(r.line), nil
	}
}

// planWriter is where the plan is shown: the output, or stderr when stdout
// carries JSON.
func (s *session) planWriter() io.Writer {
	if s.asJSON {
		return s.errOut
	}

	return s.out
}

func (s *session) showPlan(p plan, preview *dcctlv1.Operation, dec decisions) {
	w := s.planWriter()

	_, _ = fmt.Fprintln(w, "Nothing is changed yet. The plan:")

	printOperation(w, preview)

	if p.details != nil {
		_, _ = fmt.Fprintln(w)
		p.details(w)
	}

	if c := dec.confirmation(p.confirmation); c != nil {
		_, _ = fmt.Fprintf(w, "\nConfirmed: %s\n", confirmedText(c))
	}
}

func confirmedText(c *dcctlv1.Confirmation) string {
	var parts []string

	if c.GetIsolation() {
		parts = append(parts, "the old primary is isolated")
	}

	if c.GetNotMaxLsn() {
		parts = append(parts, "the target does not have the largest LSN")
	}

	if c.GetMaxDiscardBytes() > 0 {
		parts = append(parts, fmt.Sprintf("discarding up to %d bytes", c.GetMaxDiscardBytes()))
	}

	if vs := c.GetLostVoters(); len(vs) > 0 {
		parts = append(parts, "lost voters: "+voterLabels(vs))
	}

	if dcs := c.GetUnreadOperationCopies(); len(dcs) > 0 {
		parts = append(parts, "without the operation copies of: "+copyLabels(dcs))
	}

	if n := len(c.GetDiscardedRecords()); n > 0 {
		parts = append(parts, fmt.Sprintf("discarding %d other payload(s)", n))
	}

	if c.GetReseedRecord() != nil {
		parts = append(parts, "copying the record shown")
	}

	return strings.Join(parts, ", ")
}

// showDryRun prints the result of --dry-run and returns its error.
func (s *session) showDryRun(preview *dcctlv1.Operation, err error) error {
	if preview != nil {
		if s.asJSON {
			if jerr := s.printJSON(preview); jerr != nil {
				return jerr
			}
		} else {
			_, _ = fmt.Fprintln(s.out, "Dry run, nothing was changed. The plan:")
			printOperation(s.out, preview)
		}
	}

	return err
}

// start runs the action. A call that failed on the way is repeated with the
// same request ID, which makes a repeat return the operation that started
// instead of starting another.
func (s *session) start(ctx context.Context, p plan, conf *dcctlv1.Confirmation, reqID string) (*dcctlv1.Operation, error) {
	for attempt := 1; ; attempt++ {
		op, err := call(ctx, s, func(ctx context.Context) (*dcctlv1.Operation, error) {
			return p.invoke(ctx, false, conf, reqID)
		})
		if err == nil {
			return op, nil
		}

		// A call that was canceled or timed out may have reached the server.
		unknown := ctx.Err() != nil || retryable(err) || status.Code(err) == codes.Canceled
		if !unknown {
			return nil, err
		}

		if p.etag != "" {
			return nil, withHint(err, "the action may have been done: repeat the command with --%s %s; "+
				"it is refused if the action was done", flagEtag, p.etag)
		}

		if !p.idempotent {
			return nil, withHint(err, "the action may have been done: look at the operations with \"webitel-dcctl ops\" before you repeat it")
		}

		if ctx.Err() != nil || !retryable(err) || attempt >= maxStartAttempts {
			if p.fromStatus {
				// Another run builds its request from another status; its body may
				// differ, and the request ID then does not return this operation.
				return nil, withHint(err, "the action may have started: look at the operations with \"webitel-dcctl ops\" before you repeat it")
			}

			return nil, withHint(err, "the action may have started: repeat the command with --%s %s, "+
				"which returns the operation it started instead of starting another", flagRequestID, reqID)
		}

		if err := sleep(ctx, s.o.RetryDelay); err != nil {
			return nil, err
		}
	}
}

// finish follows the operation the server returned, or prints it for
// --detach.
func (s *session) finish(ctx context.Context, c *cli.Context, p plan, op *dcctlv1.Operation) error {
	if !c.Bool(flagDetach) {
		return s.follow(ctx, op, p.abandoning)
	}

	if err := s.printFinal(op); err != nil {
		return err
	}

	if !s.asJSON && op.GetState() == dcctlv1.Operation_RUNNING {
		_, _ = fmt.Fprintf(s.out, "\nFollow it with: webitel-dcctl watch %s\n", shortName(op.GetName()))
	}

	return s.report(op, p.abandoning)
}

// showIsolationFacts replaces the need for isolation that only the lost quorum
// asks for with the need the checks make once the isolation is given: those
// checks carry the facts the operator confirms it by. The dry-run that gets
// them changes nothing, and its confirmation is not kept.
func (s *session) showIsolationFacts(ctx context.Context, p plan, dec decisions, reqID string, unmet []need) []need {
	i := slices.IndexFunc(unmet, func(n need) bool {
		return n.kind == confIsolation && !slices.ContainsFunc(n.checks, func(c *dcctlv1.Check) bool {
			return c.GetEffect() == dcctlv1.Check_CONFIRM
		})
	})
	if i < 0 {
		return unmet
	}

	conf := &dcctlv1.Confirmation{Isolation: true}
	if c := dec.confirmation(nil); c != nil {
		conf.NotMaxLsn, conf.MaxDiscardBytes = c.GetNotMaxLsn(), c.GetMaxDiscardBytes()
	}

	// The unread copies go with it: without them the server refuses for those
	// first and does not show the isolation facts.
	if j := slices.IndexFunc(unmet, func(n need) bool { return n.kind == confUnreadCopies }); j >= 0 {
		conf.UnreadOperationCopies = slices.Clone(unmet[j].copies)
	} else if d, ok := dec[confUnreadCopies]; ok {
		conf.UnreadOperationCopies = slices.Clone(d.copies)
	}

	op, err := call(ctx, s, func(ctx context.Context) (*dcctlv1.Operation, error) {
		return p.invoke(ctx, true, conf, reqID)
	})
	if err != nil {
		if errinfo.ReasonOf(err) != errinfo.ReasonConfirmationRequired {
			return unmet
		}

		// A refusal carries the checks that show the facts.
		st, _ := statusOf(err)

		pf, _ := detailsOf(st)
		if pf == nil {
			return unmet
		}

		op = &dcctlv1.Operation{Checks: pf.GetChecks()}
	}

	needs, err := needsOf(op.GetChecks(), true)
	if err != nil {
		return unmet
	}

	if j := slices.IndexFunc(needs, func(n need) bool { return n.kind == confIsolation }); j >= 0 {
		unmet = slices.Clone(unmet)
		unmet[i] = needs[j]
	}

	return unmet
}
