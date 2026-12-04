package cli

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/webitel/webitel-go-kit/pkg/errors"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
)

const shownEtag = "etag-shown"

// shown makes the API return the interrupted operation with the etag the
// operator is shown, and counts the reads.
func shown(e *env) *atomic.Int32 {
	reads := new(atomic.Int32)

	e.api.getOperation = func(*dcctlv1.GetOperationRequest) (*dcctlv1.Operation, error) {
		reads.Add(1)

		op := interrupted()
		op.Etag = shownEtag

		return op, nil
	}

	return reads
}

func etagMismatch() error {
	cur := testOperation("op7", dcctlv1.Operation_RUNNING)
	cur.Revision = 12
	cur.Etag = "etag-now"

	return errinfo.Error(errors.New("operation changed", errinfo.WithReason(errinfo.ReasonEtagMismatch), errinfo.WithDetails(cur)))
}

func etagsOf(t *testing.T, e *env, cmd string) []string {
	t.Helper()

	var out []string

	if cmd == "resume" {
		for _, r := range requestsOf[*dcctlv1.ResumeOperationRequest](t, e, rpcResume) {
			out = append(out, r.GetEtag())
		}

		return out
	}

	for _, r := range requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon) {
		out = append(out, r.GetEtag())
	}

	return out
}

func TestResumeAndAbandonSendTheEtagShown(t *testing.T) {
	for _, cmd := range []string{"resume", "abandon"} {
		t.Run(cmd, func(t *testing.T) {
			e := newEnv(t)
			e.stdin = "dc_b\n"
			succeedingWatch(e)
			reads := shown(e)
			e.script(answer(planOf()), answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

			res := e.run(cmd, "op7")

			require.Equal(t, ExitOK, res.code, res.stderr)
			assert.Equal(t, []string{shownEtag, shownEtag}, etagsOf(t, e, cmd), "the preview and the call")
			assert.EqualValues(t, 1, reads.Load(), "the operation is not read again after it was shown")
		})
	}
}

func TestYesKeepsTheEtagOnTheLostVotersRetry(t *testing.T) {
	asks := lostVotersCheck("op.generation_determined", datacenterVoter("datacenters/dc_a"), arbiterVoter())

	e := newEnv(t)
	reads := shown(e)
	e.script(
		failWith(refusal(errinfo.ReasonConfirmationRequired, "confirmation required", asks)),
		answer(testOperation("op7", dcctlv1.Operation_ABANDONED)),
	)

	res := e.run("abandon", "op7", "--yes", "--confirm-lost-voters")

	require.Equal(t, ExitOK, res.code, res.stderr)
	assert.Equal(t, []string{shownEtag, shownEtag}, etagsOf(t, e, "abandon"))
	assert.EqualValues(t, 1, reads.Load())
}

func TestEtagFlagSkipsTheRead(t *testing.T) {
	for _, cmd := range []string{"resume", "abandon"} {
		t.Run(cmd, func(t *testing.T) {
			e := newEnv(t)
			e.stdin = "dc_b\n"
			succeedingWatch(e)
			reads := shown(e)
			e.script(answer(planOf()), answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

			res := e.run(cmd, "op7", "--etag", "from-script")

			require.Equal(t, ExitOK, res.code, res.stderr)
			assert.Equal(t, []string{"from-script", "from-script"}, etagsOf(t, e, cmd))
			assert.Zero(t, reads.Load())
		})
	}

	t.Run("yes", func(t *testing.T) {
		e := newEnv(t)
		succeedingWatch(e)
		reads := shown(e)
		e.script(answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

		res := e.run("resume", "op7", "--yes", "--etag", "from-script")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.Equal(t, []string{"from-script"}, etagsOf(t, e, "resume"))
		assert.Zero(t, reads.Load())
	})
}

func TestEtagMismatch(t *testing.T) {
	const want = "error: operation op7 changed: now RUNNING (revision 12); review it and run the command again [ETAG_MISMATCH]\n"

	t.Run("yes", func(t *testing.T) {
		for _, cmd := range []string{"resume", "abandon"} {
			t.Run(cmd, func(t *testing.T) {
				e := newEnv(t)
				shown(e)
				e.script(failWith(etagMismatch()))

				res := e.run(cmd, "op7", "--yes")

				assert.Equal(t, ExitFailed, res.code)
				assert.Equal(t, want, res.stderr)
				assert.Len(t, etagsOf(t, e, cmd), 1, "no retry with the new etag")
			})
		}
	})

	t.Run("preview", func(t *testing.T) {
		e := newEnv(t)
		e.stdin = "dc_b\n"
		shown(e)
		e.script(failWith(etagMismatch()))

		res := e.run("resume", "op7")

		assert.Equal(t, ExitFailed, res.code)
		assert.Equal(t, want, res.stderr)
		assert.Len(t, etagsOf(t, e, "resume"), 1)
	})

	t.Run("after the lost voters retry", func(t *testing.T) {
		asks := lostVotersCheck("op.generation_determined", datacenterVoter("datacenters/dc_a"))

		e := newEnv(t)
		shown(e)
		e.script(failWith(refusal(errinfo.ReasonConfirmationRequired, "confirmation required", asks)), failWith(etagMismatch()))

		res := e.run("abandon", "op7", "--yes", "--confirm-lost-voters")

		assert.Equal(t, ExitFailed, res.code)
		assert.Contains(t, res.stderr, want)
		assert.Equal(t, []string{shownEtag, shownEtag}, etagsOf(t, e, "abandon"))
	})

	t.Run("json", func(t *testing.T) {
		e := newEnv(t)
		shown(e)
		e.script(failWith(etagMismatch()))

		res := e.run("resume", "op7", "--yes", "-o", "json")

		assert.Equal(t, ExitFailed, res.code)
		assert.Contains(t, res.stderr, `"reason":"ETAG_MISMATCH"`)
		assert.Contains(t, res.stderr, `"etag":"etag-now"`)
	})
}

func TestEtagFlagIsChecked(t *testing.T) {
	for _, cmd := range []string{"resume", "abandon"} {
		t.Run(cmd+" empty", func(t *testing.T) {
			e := newEnv(t)
			reads := shown(e)

			res := e.run(cmd, "op7", "--yes", "--etag", "")

			assert.Equal(t, ExitUsage, res.code)
			assert.Contains(t, res.stderr, "--etag is empty")
			assert.Zero(t, reads.Load())
			assert.Empty(t, etagsOf(t, e, cmd))
		})

		t.Run(cmd+" yes with isolation needs the etag", func(t *testing.T) {
			e := newEnv(t)
			reads := shown(e)

			res := e.run(cmd, "op7", "--yes", "--confirm-isolation")

			assert.Equal(t, ExitUsage, res.code)
			assert.Contains(t, res.stderr, "--yes with --confirm-isolation needs --etag of the operation you reviewed")
			assert.Zero(t, reads.Load())
			assert.Empty(t, etagsOf(t, e, cmd))
		})

		t.Run(cmd+" yes with isolation and the etag", func(t *testing.T) {
			e := newEnv(t)
			succeedingWatch(e)
			e.script(answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

			res := e.run(cmd, "op7", "--yes", "--confirm-isolation", "--etag", "reviewed")

			require.Equal(t, ExitOK, res.code, res.stderr)
			assert.Equal(t, []string{"reviewed"}, etagsOf(t, e, cmd))
		})
	}
}

func TestEtagOfTheShownOperationInEveryPath(t *testing.T) {
	noQuorum := testCheck(checkQuorum, dcctlv1.Check_WARN, dcctlv1.Check_WARN_ONLY, "1 of 3 voters answer")
	asks := func() *dcctlv1.Check {
		return lostVotersCheck("op.generation_determined", datacenterVoter("datacenters/dc_a"))
	}
	refused := func() step {
		return failWith(refusal(errinfo.ReasonConfirmationRequired, "confirmation required", asks()))
	}
	running := testOperation("op7", dcctlv1.Operation_RUNNING)
	done := testOperation("op7", dcctlv1.Operation_ABANDONED)
	noOperation := errinfo.Error(errors.New("operation changed", errinfo.WithReason(errinfo.ReasonEtagMismatch)))

	tests := []struct {
		name  string
		args  []string
		stdin string
		steps []step
		code  int
		// etag is the one every request carries.
		etag  string
		calls int
		reads int
		// stderr and stdout are texts the output has.
		stderr string
		stdout string
	}{
		{
			name: "confirmation round", args: []string{"abandon", "op7"}, stdin: "y\ndc_b\n",
			steps: []step{refused(), answer(planOf(asks())), answer(done)},
			etag:  shownEtag, calls: 3, reads: 1, stderr: "Confirm these voters as lost?",
		},
		{
			name: "facts changed after the check", args: []string{"abandon", "op7"}, stdin: "dc_b\ny\ndc_b\n",
			steps: []step{answer(planOf()), refused(), answer(planOf(asks())), answer(done)},
			etag:  shownEtag, calls: 5, reads: 1, stderr: "The facts changed after the check",
		},
		{
			name: "isolation facts dry run", args: []string{"resume", "op7"}, stdin: "y\ndc_b\n",
			steps: []step{
				answer(planOf(noQuorum)), answer(planOf(noQuorum, isolationCheck(nil))),
				answer(planOf(noQuorum, isolationCheck(nil))), answer(running),
			},
			etag: shownEtag, calls: 4, reads: 1, stderr: "Confirm that the old primary is isolated?",
		},
		{
			name: "mismatch on the call after the preview", args: []string{"resume", "op7"}, stdin: "dc_b\n",
			steps: []step{answer(planOf()), failWith(etagMismatch())}, code: ExitFailed,
			etag: shownEtag, calls: 2, reads: 1,
			stderr: "Type \"dc_b\" to continue: error: operation op7 changed: now RUNNING (revision 12); review it and run the command again [ETAG_MISMATCH]\n",
		},
		{
			name: "dry run", args: []string{"abandon", "op7", "--dry-run"},
			steps: []step{answer(planOf())}, etag: shownEtag, calls: 1, reads: 1, stdout: "Dry run, nothing was changed.",
		},
		{
			name: "dry run with --etag", args: []string{"abandon", "op7", "--dry-run", "--etag", "reviewed"},
			steps: []step{answer(planOf())}, etag: "reviewed", calls: 1, reads: 0, stdout: "Dry run, nothing was changed.",
		},
		{
			name: "mismatch without the operation", args: []string{"resume", "op7", "--yes"},
			steps: []step{failWith(noOperation)}, code: ExitFailed,
			etag: shownEtag, calls: 1, reads: 1,
			stderr: "error: operation changed; review the operation and run the command again [ETAG_MISMATCH]\n",
		},
		{
			name: "json mismatch without the operation", args: []string{"resume", "op7", "--yes", "-o", "json"},
			steps: []step{failWith(noOperation)}, code: ExitFailed,
			etag: shownEtag, calls: 1, reads: 1,
			stderr: `{"error":{"code":"Aborted","message":"operation changed","reason":"ETAG_MISMATCH"}}` + "\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.stdin = tt.stdin
			succeedingWatch(e)
			reads := shown(e)
			e.script(tt.steps...)

			res := e.run(tt.args...)

			assert.Equal(t, tt.code, res.code, res.stderr)

			cmd := tt.args[0]
			etags := etagsOf(t, e, cmd)
			assert.Len(t, etags, tt.calls)

			for _, got := range etags {
				assert.Equal(t, tt.etag, got)
			}

			assert.EqualValues(t, tt.reads, reads.Load())
			assert.Contains(t, res.stderr, tt.stderr)
			assert.Contains(t, res.stdout, tt.stdout)
		})
	}
}

func TestUnknownOutcomeHintHasTheEtag(t *testing.T) {
	for _, cmd := range []string{"resume", "abandon"} {
		t.Run(cmd, func(t *testing.T) {
			e := newEnv(t)
			shown(e)
			e.script(failWith(status.Error(codes.Unavailable, "gone")))

			res := e.run(cmd, "op7", "--yes")

			assert.Equal(t, ExitFailed, res.code)
			assert.Contains(t, res.stderr, "repeat the command with --etag "+shownEtag+"; it is refused if the action was done")
		})
	}
}
