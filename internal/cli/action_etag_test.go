package cli

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	const want = "error: operation op7 changed since it was read: now RUNNING (revision 12); review it and run the command again\n"

	t.Run("yes", func(t *testing.T) {
		for _, cmd := range []string{"resume", "abandon"} {
			e := newEnv(t)
			shown(e)
			e.script(failWith(etagMismatch()))

			res := e.run(cmd, "op7", "--yes")

			assert.Equal(t, ExitFailed, res.code, cmd)
			assert.Equal(t, want, res.stderr, cmd)
			assert.Len(t, etagsOf(t, e, cmd), 1, "no retry with the new etag")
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
