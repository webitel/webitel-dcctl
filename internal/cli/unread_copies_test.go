package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
)

func TestUnreadCopiesNeed(t *testing.T) {
	a := unreadCopiesCheck("datacenters/dc_a", "datacenters/dc_b")
	reordered := unreadCopiesCheck("datacenters/dc_b", "datacenters/dc_a")

	needs, err := needsOf([]*dcctlv1.Check{a, reordered}, false)
	require.NoError(t, err)
	require.Len(t, needs, 1)
	assert.Equal(t, confUnreadCopies, needs[0].kind)
	assert.Equal(t, []string{"datacenters/dc_a", "datacenters/dc_b"}, needs[0].copies)

	_, err = needsOf([]*dcctlv1.Check{a, unreadCopiesCheck("datacenters/dc_c")}, false)
	require.ErrorContains(t, err, "different sets of unread operation copies")

	_, err = needsOf([]*dcctlv1.Check{unreadCopiesCheck()}, false)
	require.ErrorContains(t, err, "names none")

	n := need{kind: confUnreadCopies, copies: []string{"datacenters/dc_a"}}
	assert.True(t, decisions{confUnreadCopies: {flag: true, copies: []string{"datacenters/dc_a"}}}.covers(n))
	assert.False(t, decisions{confUnreadCopies: {flag: true, copies: []string{"datacenters/dc_b"}}}.covers(n),
		"a set that changed is not confirmed")
}

func TestAbandonUnreadCopies(t *testing.T) {
	copies := []string{"datacenters/dc_a", "datacenters/dc_c"}
	asks := func() *dcctlv1.Check { return unreadCopiesCheck(copies...) }
	done := testOperation("op7", dcctlv1.Operation_ABANDONED)
	refused := func(checks ...*dcctlv1.Check) step {
		return failWith(refusal(errinfo.ReasonConfirmationRequired, "confirmation required", checks...))
	}

	setup := func(t *testing.T, stdin string, steps ...step) *env {
		t.Helper()

		e := newEnv(t)
		e.stdin = stdin
		e.api.getOperation = func(*dcctlv1.GetOperationRequest) (*dcctlv1.Operation, error) { return interrupted(), nil }
		e.script(steps...)

		return e
	}

	t.Run("interactive_confirm_sends_the_exact_set", func(t *testing.T) {
		e := setup(t, "y\ndc_b\n", refused(asks()), answer(planOf(asks())), answer(done))

		res := e.run("abandon", "op7")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.Contains(t, res.stderr, "Copies of the operation not read: dc_a, dc_c.")
		assert.Contains(t, res.stderr, "A change only they hold is lost")
		assert.Contains(t, res.stderr, "Go on without these copies? [y/N]")

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		require.Len(t, reqs, 3)
		assert.Empty(t, reqs[0].GetConfirmation().GetUnreadOperationCopies())
		assert.True(t, reqs[1].GetValidateOnly())
		assert.False(t, reqs[2].GetValidateOnly())
		assert.Equal(t, copies, reqs[2].GetConfirmation().GetUnreadOperationCopies())
	})

	t.Run("interactive_decline_starts_nothing", func(t *testing.T) {
		e := setup(t, "n\n", refused(asks()), answer(planOf(asks())))

		res := e.run("abandon", "op7")

		assert.Equal(t, ExitFailed, res.code)
		assertNoStart(t, e, rpcAbandon)
	})

	t.Run("yes_retries_once_with_the_set_and_the_same_etag", func(t *testing.T) {
		e := setup(t, "", refused(asks()), answer(done))

		res := e.run("abandon", "op7", "--yes", "--confirm-unread-copies", "--etag", "reviewed")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.Contains(t, res.stderr, "Confirming copies of the operation as not read: dc_a, dc_c.")

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		require.Len(t, reqs, 2)
		assert.Empty(t, reqs[0].GetConfirmation().GetUnreadOperationCopies(), "the first call is without the set")
		assert.Equal(t, copies, reqs[1].GetConfirmation().GetUnreadOperationCopies())
		assert.Equal(t, "reviewed", reqs[0].GetEtag())
		assert.Equal(t, "reviewed", reqs[1].GetEtag())
	})

	t.Run("yes_without_the_flag_names_it_and_does_not_retry", func(t *testing.T) {
		e := setup(t, "", refused(asks()))

		res := e.run("abandon", "op7", "--yes")

		assert.Equal(t, ExitFailed, res.code)
		assert.Contains(t, res.stderr, "needs --confirm-unread-copies: op.copies_read")
		assert.Contains(t, res.stderr, "pass --confirm-unread-copies with --etag")
		assert.Len(t, e.api.requests(rpcAbandon), 1)
	})

	t.Run("yes_needs_the_etag", func(t *testing.T) {
		e := setup(t, "")

		res := e.run("abandon", "op7", "--yes", "--confirm-unread-copies")

		assert.Equal(t, ExitUsage, res.code)
		assert.Contains(t, res.stderr, "--etag")
		assert.Empty(t, e.api.requests(rpcAbandon))
	})

	t.Run("both_needs_want_both_flags", func(t *testing.T) {
		voters := []*dcctlv1.VoterRef{datacenterVoter("datacenters/dc_b")}
		both := func() []*dcctlv1.Check {
			return []*dcctlv1.Check{lostVotersCheck("op.generation_determined", voters...), asks()}
		}

		e := setup(t, "", refused(both()...))

		res := e.run("abandon", "op7", "--yes", "--confirm-unread-copies", "--etag", "r")

		assert.Equal(t, ExitFailed, res.code)
		assert.Contains(t, res.stderr, "pass --confirm-lost-voters")
		assert.Len(t, e.api.requests(rpcAbandon), 1)

		e = setup(t, "", refused(both()...), answer(done))

		res = e.run("abandon", "op7", "--yes", "--confirm-unread-copies", "--confirm-lost-voters", "--etag", "r")

		require.Equal(t, ExitOK, res.code, res.stderr)

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		require.Len(t, reqs, 2)
		assert.Equal(t, copies, reqs[1].GetConfirmation().GetUnreadOperationCopies())
		require.Len(t, reqs[1].GetConfirmation().GetLostVoters(), 1)
		assert.Equal(t, "datacenters/dc_b", reqs[1].GetConfirmation().GetLostVoters()[0].GetDatacenter())
	})

	t.Run("dry_run_with_the_flag_sends_the_set", func(t *testing.T) {
		e := setup(t, "", refused(asks()), answer(planOf(asks())))

		res := e.run("abandon", "op7", "--dry-run", "--confirm-unread-copies")

		require.Equal(t, ExitOK, res.code, res.stderr)

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		require.Len(t, reqs, 2)
		assert.True(t, reqs[1].GetValidateOnly())
		assert.Equal(t, copies, reqs[1].GetConfirmation().GetUnreadOperationCopies())
		assertNoStart(t, e, rpcAbandon)
	})

	t.Run("yes_with_differing_sets_does_not_retry", func(t *testing.T) {
		e := setup(t, "", refused(asks(), unreadCopiesCheck("datacenters/dc_b")))

		res := e.run("abandon", "op7", "--yes", "--confirm-unread-copies", "--etag", "r")

		assert.Equal(t, ExitFailed, res.code)
		assert.Contains(t, res.stderr, "different sets of unread operation copies")
		assert.Len(t, e.api.requests(rpcAbandon), 1)
	})

	t.Run("yes_with_the_flag_and_no_need_sends_none", func(t *testing.T) {
		e := setup(t, "", answer(done))

		res := e.run("abandon", "op7", "--yes", "--confirm-unread-copies", "--etag", "r")

		require.Equal(t, ExitOK, res.code, res.stderr)

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		require.Len(t, reqs, 1)
		assert.Empty(t, reqs[0].GetConfirmation().GetUnreadOperationCopies())
	})

	t.Run("yes_refused_again_with_a_changed_set_stops", func(t *testing.T) {
		e := setup(t, "", refused(asks()), refused(unreadCopiesCheck("datacenters/dc_b")))

		res := e.run("abandon", "op7", "--yes", "--confirm-unread-copies", "--etag", "r")

		assert.Equal(t, ExitFailed, res.code)
		assert.Len(t, e.api.requests(rpcAbandon), 2)
	})

	t.Run("changed_set_between_dry_runs_is_asked_again", func(t *testing.T) {
		changed := unreadCopiesCheck("datacenters/dc_b")
		e := setup(t, "y\ny\ndc_b\n", refused(asks()), answer(planOf(changed)), answer(planOf(changed)), answer(done))

		res := e.run("abandon", "op7")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.Equal(t, 2, strings.Count(res.stderr, "Go on without these copies?"))

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		assert.Equal(t, []string{"datacenters/dc_b"}, reqs[len(reqs)-1].GetConfirmation().GetUnreadOperationCopies())
	})

	t.Run("changed_set_after_a_refused_start_is_asked_again", func(t *testing.T) {
		changed := unreadCopiesCheck("datacenters/dc_b")
		e := setup(t, "y\ndc_b\ny\ndc_b\n",
			refused(asks()), answer(planOf(asks())), // first round
			refused(changed), answer(planOf(changed)), answer(planOf(changed)), answer(done)) // the start is refused, again

		res := e.run("abandon", "op7")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.Equal(t, 2, strings.Count(res.stderr, "Go on without these copies?"))

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		assert.Equal(t, []string{"datacenters/dc_b"}, reqs[len(reqs)-1].GetConfirmation().GetUnreadOperationCopies())
	})

	t.Run("json", func(t *testing.T) {
		e := setup(t, "", refused(asks()), answer(planOf(asks())))

		res := e.run("abandon", "op7", "--dry-run", "--confirm-unread-copies", "-o", "json")

		require.Equal(t, ExitOK, res.code, res.stderr)

		var out struct {
			Checks []struct {
				ID                    string   `json:"id"`
				UnreadOperationCopies []string `json:"unread_operation_copies"`
			} `json:"checks"`
		}

		require.NoError(t, json.Unmarshal([]byte(res.stdout), &out), res.stdout)

		var got []string

		for _, c := range out.Checks {
			if c.ID == "op.copies_read" {
				got = c.UnreadOperationCopies
			}
		}

		assert.Equal(t, copies, got, "the check carries the unread copies")

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		require.Len(t, reqs, 2)
		assert.Equal(t, copies, reqs[1].GetConfirmation().GetUnreadOperationCopies())
	})

	t.Run("dry_run_without_the_flag_lists_it", func(t *testing.T) {
		e := setup(t, "", refused(asks()))

		res := e.run("abandon", "op7", "--dry-run")

		assert.Equal(t, ExitFailed, res.code)
		assert.Contains(t, res.stderr, "--confirm-unread-copies")
		assertNoStart(t, e, rpcAbandon)
	})
}

func TestResumeUnreadCopies(t *testing.T) {
	copies := []string{"datacenters/dc_a"}

	t.Run("flag_sends_the_set", func(t *testing.T) {
		e := newEnv(t)
		e.stdin = "dc_b\n"
		succeedingWatch(e)
		e.api.getOperation = func(*dcctlv1.GetOperationRequest) (*dcctlv1.Operation, error) { return interrupted(), nil }
		e.script(
			failWith(refusal(errinfo.ReasonConfirmationRequired, "confirmation required", unreadCopiesCheck(copies...))),
			answer(planOf(unreadCopiesCheck(copies...))),
			answer(testOperation("op7", dcctlv1.Operation_RUNNING)),
		)

		res := e.run("resume", "op7", "--confirm-unread-copies")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.NotContains(t, res.stderr, "[y/N]")

		reqs := requestsOf[*dcctlv1.ResumeOperationRequest](t, e, rpcResume)
		assert.Equal(t, copies, reqs[len(reqs)-1].GetConfirmation().GetUnreadOperationCopies())
	})

	t.Run("operation_running_is_a_plain_error_without_a_prompt", func(t *testing.T) {
		e := newEnv(t)
		e.stdin = "y\ndc_b\n"
		e.api.getOperation = func(*dcctlv1.GetOperationRequest) (*dcctlv1.Operation, error) { return interrupted(), nil }

		running := testCheck("coord.no_other_operation", dcctlv1.Check_FAIL, dcctlv1.Check_BLOCK, "a copy cannot be decoded")
		e.script(failWith(refusal(errinfo.ReasonOperationRunning, "an operation may be running", running)))

		res := e.run("resume", "op7")

		assert.Equal(t, ExitFailed, res.code)
		assert.NotContains(t, res.stderr, "[y/N]")
		assertNoStart(t, e, rpcResume)
	})
}

func TestResumeUnreadCopiesWithIsolation(t *testing.T) {
	copies := []string{"datacenters/dc_a"}
	noQuorum := testCheck(checkQuorum, dcctlv1.Check_WARN, dcctlv1.Check_WARN_ONLY, "1 of 3 voters answer")
	iso := isolationCheck(map[string]any{"mode": "forced_only"})
	cp := func() *dcctlv1.Check { return unreadCopiesCheck(copies...) }
	refused := func(checks ...*dcctlv1.Check) step {
		return failWith(refusal(errinfo.ReasonConfirmationRequired, "confirmation required", checks...))
	}

	t.Run("one_isolation_prompt_with_the_facts", func(t *testing.T) {
		e := newEnv(t)
		e.stdin = "y\ny\ndc_b\n"
		succeedingWatch(e)
		e.api.getOperation = func(*dcctlv1.GetOperationRequest) (*dcctlv1.Operation, error) { return interrupted(), nil }
		e.script(
			refused(noQuorum, cp()),      // the first dry-run
			refused(noQuorum, cp(), iso), // the dry-run that fetches the isolation facts, with the copies
			answer(planOf(noQuorum, iso, cp())),
			answer(testOperation("op7", dcctlv1.Operation_RUNNING)),
		)

		res := e.run("resume", "op7")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.Equal(t, 1, strings.Count(res.stderr, "Confirm that the old primary is isolated?"))
		assert.Contains(t, res.stderr, "forced_only")

		reqs := requestsOf[*dcctlv1.ResumeOperationRequest](t, e, rpcResume)
		assert.Equal(t, copies, reqs[1].GetConfirmation().GetUnreadOperationCopies(), "the facts dry-run carries the copies")
	})

	t.Run("yes_with_both_flags_and_etag", func(t *testing.T) {
		e := newEnv(t)
		succeedingWatch(e)
		e.script(refused(cp(), iso), answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

		res := e.run("resume", "op7", "--yes", "--confirm-isolation", "--confirm-unread-copies", "--etag", "r")

		require.Equal(t, ExitOK, res.code, res.stderr)

		reqs := requestsOf[*dcctlv1.ResumeOperationRequest](t, e, rpcResume)
		require.Len(t, reqs, 2)
		assert.True(t, reqs[1].GetConfirmation().GetIsolation())
		assert.Equal(t, copies, reqs[1].GetConfirmation().GetUnreadOperationCopies())
		assert.Equal(t, "r", reqs[1].GetEtag())
	})
}
