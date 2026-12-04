package cli

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/webitel/webitel-go-kit/pkg/errors"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
)

func succeedingWatch(e *env) {
	e.api.watch = stream(false,
		opAt(dcctlv1.Operation_RUNNING, dcctlv1.Operation_Step_RUNNING),
		opAt(dcctlv1.Operation_SUCCEEDED, dcctlv1.Operation_Step_SUCCEEDED),
	)
}

func TestSwitchFlow(t *testing.T) {
	e := newEnv(t)
	e.stdin = "dc_b\n"
	succeedingWatch(e)
	e.script(answer(planOf()), answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

	res := e.run("switch", "dc_b")

	require.Equal(t, ExitOK, res.code, res.stderr)
	golden(t, "switch_flow", res.stdout)
	assert.Contains(t, res.stderr, `Type "dc_b" to continue`)
	assert.Equal(t, []string{rpcSwitch, rpcSwitch, methodWatch}, e.api.methods())

	reqs := requestsOf[*dcctlv1.SwitchDatacenterRequest](t, e, rpcSwitch)
	require.Len(t, reqs, 2)
	assert.True(t, reqs[0].GetValidateOnly())
	assert.False(t, reqs[1].GetValidateOnly())
	assert.Equal(t, "datacenters/dc_b", reqs[1].GetName())
	assert.Regexp(t, uuid4, reqs[1].GetRequestId())
	assert.Equal(t, reqs[0].GetRequestId(), reqs[1].GetRequestId(), "one request ID for the invocation")
	assert.Nil(t, reqs[1].GetConfirmation())
}

func TestTypedNameGuard(t *testing.T) {
	for name, stdin := range map[string]string{
		"another datacenter": "dc_a\n",
		"another case":       "DC_B\n",
		"empty line":         "\n",
		"no answer":          "",
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.stdin = stdin
			e.script(answer(planOf()))

			res := e.run("switch", "dc_b")

			assert.Equal(t, ExitFailed, res.code)
			assertNoStart(t, e, rpcSwitch)
			assert.Len(t, e.api.requests(rpcSwitch), 1, "only the dry-run")
		})
	}
}

func TestYesSkipsTheDryRun(t *testing.T) {
	e := newEnv(t)
	succeedingWatch(e)
	e.script(answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

	res := e.run("switch", "dc_b", "--yes")

	require.Equal(t, ExitOK, res.code, res.stderr)

	reqs := requestsOf[*dcctlv1.SwitchDatacenterRequest](t, e, rpcSwitch)
	require.Len(t, reqs, 1)
	assert.False(t, reqs[0].GetValidateOnly())
	assert.NotContains(t, res.stderr, "Type")
}

func TestYesSendsOnlyTheFlags(t *testing.T) {
	e := newEnv(t)
	succeedingWatch(e)
	e.script(answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

	res := e.run("failover", "dc_b", "--yes", "--confirm-isolation", "--max-discard-bytes", "42")

	require.Equal(t, ExitOK, res.code, res.stderr)

	reqs := requestsOf[*dcctlv1.FailoverDatacenterRequest](t, e, rpcFailover)
	require.Len(t, reqs, 1)
	assert.True(t, reqs[0].GetConfirmation().GetIsolation())
	assert.False(t, reqs[0].GetConfirmation().GetNotMaxLsn())
	assert.EqualValues(t, 42, reqs[0].GetConfirmation().GetMaxDiscardBytes())
}

func TestYesFailsWithTheFactsOfARefusal(t *testing.T) {
	e := newEnv(t)
	e.script(failWith(refusal(errinfo.ReasonConfirmationRequired, "confirmation required",
		isolationCheck(map[string]any{"mode": "forced_only"}))))

	res := e.run("failover", "dc_b", "--yes")

	assert.Equal(t, ExitFailed, res.code)
	assert.Contains(t, res.stderr, "needs --confirm-isolation: coord.isolation")
	assert.Contains(t, res.stderr, `"mode":"forced_only"`)
	assert.Len(t, e.api.requests(rpcFailover), 1, "no second call")
}

func TestDryRun(t *testing.T) {
	e := newEnv(t)
	e.script(answer(planOf()))

	res := e.run("switch", "dc_b", "--dry-run")

	require.Equal(t, ExitOK, res.code, res.stderr)
	assert.Contains(t, res.stdout, "Dry run, nothing was changed")
	assert.Contains(t, res.stdout, "coord.lock_free")

	reqs := requestsOf[*dcctlv1.SwitchDatacenterRequest](t, e, rpcSwitch)
	require.Len(t, reqs, 1)
	assert.True(t, reqs[0].GetValidateOnly())

	e = newEnv(t)
	e.script(answer(planOf()))

	res = e.run("switch", "dc_b", "--dry-run", "-o", "json")
	require.Equal(t, ExitOK, res.code, res.stderr)
	golden(t, "switch_dry_run_json", res.stdout)
}

func TestDryRunRefused(t *testing.T) {
	e := newEnv(t)
	e.script(failWith(refusal(errinfo.ReasonPreflightFailed, "preflight failed: patroni.target_lag",
		testCheck("patroni.target_lag", dcctlv1.Check_FAIL, dcctlv1.Check_BLOCK, "dc_b lags 52428800 bytes"))))

	res := e.run("switch", "dc_b", "--dry-run")

	assert.Equal(t, ExitFailed, res.code)
	assert.Contains(t, res.stderr, "preflight failed [PREFLIGHT_FAILED]"[:16])
	assert.Contains(t, res.stderr, "patroni.target_lag")
}

func TestDryRunNeedsFlagsForConfirmations(t *testing.T) {
	e := newEnv(t)
	e.script(failWith(refusal(errinfo.ReasonConfirmationRequired, "confirmation required", isolationCheck(nil))))

	res := e.run("failover", "dc_b", "--dry-run")

	assert.Equal(t, ExitFailed, res.code)
	assert.Contains(t, res.stdout, "coord.isolation")
	assert.Contains(t, res.stderr, "--confirm-isolation")

	e = newEnv(t)
	e.script(
		failWith(refusal(errinfo.ReasonConfirmationRequired, "confirmation required", isolationCheck(nil))),
		answer(planOf(isolationCheck(nil))),
	)

	res = e.run("failover", "dc_b", "--dry-run", "--confirm-isolation")

	assert.Equal(t, ExitOK, res.code, res.stderr)

	reqs := requestsOf[*dcctlv1.FailoverDatacenterRequest](t, e, rpcFailover)
	require.Len(t, reqs, 2)
	assert.True(t, reqs[1].GetConfirmation().GetIsolation())
	assertNoStart(t, e, rpcFailover)
}

func TestDetach(t *testing.T) {
	e := newEnv(t)
	e.script(answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

	res := e.run("switch", "dc_b", "--yes", "--detach")

	require.Equal(t, ExitOK, res.code, res.stderr)
	assert.Contains(t, res.stdout, "operations/op7")
	assert.Contains(t, res.stdout, "webitel-dcctl watch op7")
	assert.Equal(t, []string{rpcSwitch}, e.api.methods(), "the operation is not watched")

	e = newEnv(t)
	e.script(answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

	res = e.run("switch", "dc_b", "--yes", "--detach", "-o", "json")
	require.Equal(t, ExitOK, res.code, res.stderr)
	golden(t, "switch_detach_json", res.stdout)
}

func TestFailoverAsksForConfirmations(t *testing.T) {
	asked := refusal(errinfo.ReasonConfirmationRequired, "confirmation required",
		isolationCheck(map[string]any{"mode": "forced_only"}),
		confirmCheck("patroni.target_max_lsn", confNotMaxLSN, nil))
	covered := planOf(isolationCheck(map[string]any{"mode": "forced_only"}), confirmCheck("patroni.target_max_lsn", confNotMaxLSN, nil))

	e := newEnv(t)
	e.stdin = "y\nyes\ndc_b\n"
	succeedingWatch(e)
	e.script(failWith(asked), answer(covered), answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

	res := e.run("failover", "dc_b")

	require.Equal(t, ExitOK, res.code, res.stderr)
	assert.Contains(t, res.stderr, "Confirm that the old primary is isolated? [y/N]")
	assert.Contains(t, res.stderr, `"mode":"forced_only"`)

	reqs := requestsOf[*dcctlv1.FailoverDatacenterRequest](t, e, rpcFailover)
	require.Len(t, reqs, 3)
	assert.Nil(t, reqs[0].GetConfirmation())

	for _, r := range reqs[1:] {
		assert.True(t, r.GetConfirmation().GetIsolation())
		assert.True(t, r.GetConfirmation().GetNotMaxLsn())
		assert.Zero(t, r.GetConfirmation().GetMaxDiscardBytes())
	}

	// A refused question starts nothing.
	e = newEnv(t)
	e.stdin = "n\n"
	e.script(failWith(asked))

	res = e.run("failover", "dc_b")

	assert.Equal(t, ExitFailed, res.code)
	assert.Contains(t, res.stderr, "not confirmed")
	assertNoStart(t, e, rpcFailover)
}

// An answer given to some facts does not stand for other facts.
func TestChangedFactsAreAskedAgain(t *testing.T) {
	first := refusal(errinfo.ReasonConfirmationRequired, "confirmation required", isolationCheck(map[string]any{"voters": "a"}))
	second := planOf(isolationCheck(map[string]any{"voters": "b"}))

	e := newEnv(t)
	e.stdin = "y\ny\ndc_b\n"
	succeedingWatch(e)
	e.script(failWith(first), answer(second), answer(second), answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

	res := e.run("failover", "dc_b")

	require.Equal(t, ExitOK, res.code, res.stderr)
	assert.Equal(t, 2, strings.Count(res.stderr, "Confirm that the old primary is isolated?"), "asked again for the new facts")
	assert.Contains(t, res.stderr, `"voters":"b"`)
}

// The facts change between the check and the start: the operator sees the
// new facts and types the name again.
func TestFactsChangedUnderTheTypedName(t *testing.T) {
	a := isolationCheck(map[string]any{"voters": "a"})
	b := isolationCheck(map[string]any{"voters": "b"})

	e := newEnv(t)
	e.stdin = "y\ndc_b\ny\ndc_b\n"
	succeedingWatch(e)
	e.script(
		failWith(refusal(errinfo.ReasonConfirmationRequired, "x", a)), // dry-run 1
		answer(planOf(a)), // dry-run 2, with the isolation
		failWith(refusal(errinfo.ReasonConfirmationRequired, "facts changed", b)), // the start
		answer(planOf(b)), // dry-run 3: the isolation of the operator is for facts a
		answer(planOf(b)), // dry-run 4
		answer(testOperation("op7", dcctlv1.Operation_RUNNING)),
	)

	res := e.run("failover", "dc_b")

	require.Equal(t, ExitOK, res.code, res.stderr)
	assert.Equal(t, 2, strings.Count(res.stderr, `Type "dc_b" to continue`))
	assert.Contains(t, res.stderr, "checking again")
}

func TestDiscardBytes(t *testing.T) {
	divergence := func(n float64) *dcctlv1.Check {
		return confirmCheck("patroni.divergence", confMaxDiscard, map[string]any{"divergence_bytes": n})
	}

	t.Run("the amount the operator saw", func(t *testing.T) {
		e := newEnv(t)
		e.stdin = "y\ndc_a\n"
		succeedingWatch(e)
		e.script(
			failWith(refusal(errinfo.ReasonConfirmationRequired, "x", divergence(4096))),
			answer(planOf(divergence(4096))),
			answer(testOperation("op7", dcctlv1.Operation_RUNNING)),
		)

		res := e.run("demote", "dc_a")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.Contains(t, res.stderr, "Accept discarding up to 4096 bytes of data? [y/N]")

		reqs := requestsOf[*dcctlv1.DemoteDatacenterRequest](t, e, rpcDemote)
		assert.EqualValues(t, 4096, reqs[len(reqs)-1].GetConfirmation().GetMaxDiscardBytes())
	})

	// The flag answers the question; the amount that was shown is what is
	// confirmed, however large the bound is.
	t.Run("a flag above the amount is not sent", func(t *testing.T) {
		e := newEnv(t)
		e.stdin = "dc_a\n"
		succeedingWatch(e)
		e.script(
			failWith(refusal(errinfo.ReasonConfirmationRequired, "x", divergence(4096))),
			answer(planOf(divergence(4096))),
			answer(testOperation("op7", dcctlv1.Operation_RUNNING)),
		)

		res := e.run("demote", "dc_a", "--max-discard-bytes", "1000000000")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.NotContains(t, res.stderr, "Accept discarding")
		assert.Contains(t, res.stdout, `"divergence_bytes":4096`, "the facts are shown to the operator who gave the flag")

		for _, r := range requestsOf[*dcctlv1.DemoteDatacenterRequest](t, e, rpcDemote) {
			assert.LessOrEqual(t, r.GetConfirmation().GetMaxDiscardBytes(), int64(4096))
		}
	})

	t.Run("a flag below the amount is an error", func(t *testing.T) {
		e := newEnv(t)
		e.script(failWith(refusal(errinfo.ReasonConfirmationRequired, "x", divergence(4096))))

		res := e.run("demote", "dc_a", "--max-discard-bytes", "10")

		assert.Equal(t, ExitFailed, res.code)
		assert.Contains(t, res.stderr, "needs --max-discard-bytes >= 4096")
		assert.NotContains(t, res.stderr, "[y/N]", "the operator is not asked")
		assertNoStart(t, e, rpcDemote)
	})

	t.Run("with --yes the flag is sent as it is", func(t *testing.T) {
		e := newEnv(t)
		succeedingWatch(e)
		e.script(answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

		res := e.run("demote", "dc_a", "--yes", "--max-discard-bytes", "1000000000")

		require.Equal(t, ExitOK, res.code, res.stderr)

		reqs := requestsOf[*dcctlv1.DemoteDatacenterRequest](t, e, rpcDemote)
		require.Len(t, reqs, 1)
		assert.EqualValues(t, 1000000000, reqs[0].GetConfirmation().GetMaxDiscardBytes())
	})

	t.Run("more than the flag covers", func(t *testing.T) {
		e := newEnv(t)
		e.stdin = "dc_a\n"
		succeedingWatch(e)
		e.script(
			failWith(refusal(errinfo.ReasonConfirmationRequired, "x", divergence(4096))),
			answer(planOf(divergence(4096))),
			failWith(refusal(errinfo.ReasonConfirmationRequired, "x", divergence(20000))),
			failWith(refusal(errinfo.ReasonConfirmationRequired, "x", divergence(20000))),
		)

		res := e.run("demote", "dc_a", "--max-discard-bytes", "5000")

		assert.Equal(t, ExitFailed, res.code)
		assert.Contains(t, res.stderr, "needs --max-discard-bytes >= 20000")
	})

	t.Run("an amount the server does not tell", func(t *testing.T) {
		e := newEnv(t)
		e.script(failWith(refusal(errinfo.ReasonConfirmationRequired, "x",
			confirmCheck("patroni.divergence", confMaxDiscard, nil))))

		res := e.run("demote", "dc_a")

		assert.Equal(t, ExitFailed, res.code)
		assert.Contains(t, res.stderr, "does not say how much")
		assertNoStart(t, e, rpcDemote)
	})
}

func TestUnknownConfirmationBlocksTheAction(t *testing.T) {
	e := newEnv(t)
	e.stdin = "y\ndc_b\n"
	e.script(failWith(refusal(errinfo.ReasonConfirmationRequired, "x", confirmCheck("x.new", "teleport", nil))))

	res := e.run("failover", "dc_b", "--confirm-isolation")

	assert.Equal(t, ExitFailed, res.code)
	assert.Contains(t, res.stderr, "does not know")
	assertNoStart(t, e, rpcFailover)
}

func interrupted() *dcctlv1.Operation {
	op := testOperation("op7", dcctlv1.Operation_INTERRUPTED)
	op.Target = "datacenters/dc_b"

	return op
}

func TestResumeSendsIsolationOnlyWithoutQuorum(t *testing.T) {
	noQuorum := testCheck(checkQuorum, dcctlv1.Check_WARN, dcctlv1.Check_WARN_ONLY, "1 of 3 voters answer")
	quorum := testCheck(checkQuorum, dcctlv1.Check_PASS, dcctlv1.Check_WARN_ONLY, "3 of 3 voters answer")

	t.Run("quorum: a flag is not sent", func(t *testing.T) {
		e := newEnv(t)
		e.stdin = "dc_b\n"
		succeedingWatch(e)
		e.api.getOperation = func(*dcctlv1.GetOperationRequest) (*dcctlv1.Operation, error) { return interrupted(), nil }
		e.script(answer(planOf(quorum)), answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

		res := e.run("resume", "op7", "--confirm-isolation")

		require.Equal(t, ExitOK, res.code, res.stderr)

		for _, r := range requestsOf[*dcctlv1.ResumeOperationRequest](t, e, rpcResume) {
			assert.Nil(t, r.GetConfirmation(), "isolation would put the resume in forced mode")
		}
	})

	t.Run("no quorum: the operator is asked", func(t *testing.T) {
		e := newEnv(t)
		e.stdin = "y\ndc_b\n"
		succeedingWatch(e)
		e.api.getOperation = func(*dcctlv1.GetOperationRequest) (*dcctlv1.Operation, error) { return interrupted(), nil }
		e.script(
			answer(planOf(noQuorum)),
			answer(planOf(noQuorum, isolationCheck(map[string]any{"mode": "forced_only"}))),
			answer(planOf(noQuorum, isolationCheck(map[string]any{"mode": "forced_only"}))),
			answer(testOperation("op7", dcctlv1.Operation_RUNNING)),
		)

		res := e.run("resume", "op7")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.Contains(t, res.stderr, "Confirm that the old primary is isolated?")

		reqs := requestsOf[*dcctlv1.ResumeOperationRequest](t, e, rpcResume)
		assert.Nil(t, reqs[0].GetConfirmation(), "the first check is without isolation")
		assert.True(t, reqs[len(reqs)-1].GetConfirmation().GetIsolation())
		assert.False(t, reqs[len(reqs)-1].GetValidateOnly())
	})

	t.Run("no quorum: the flag answers", func(t *testing.T) {
		e := newEnv(t)
		e.stdin = "dc_b\n"
		succeedingWatch(e)
		e.api.getOperation = func(*dcctlv1.GetOperationRequest) (*dcctlv1.Operation, error) { return interrupted(), nil }
		e.script(
			answer(planOf(noQuorum)),
			answer(planOf(noQuorum, isolationCheck(nil))),
			answer(planOf(noQuorum, isolationCheck(nil))),
			answer(testOperation("op7", dcctlv1.Operation_RUNNING)),
		)

		res := e.run("resume", "op7", "--confirm-isolation")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.NotContains(t, res.stderr, "Confirm that")
	})
}

func TestResumeEnds(t *testing.T) {
	tests := []struct {
		name string
		last *dcctlv1.Operation
		code int
	}{
		{"interrupted again", opAt(dcctlv1.Operation_INTERRUPTED), ExitInterrupted},
		{"failed", opAt(dcctlv1.Operation_FAILED), ExitFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.api.watch = stream(tt.code == ExitInterrupted, opAt(dcctlv1.Operation_RUNNING), tt.last)
			e.api.getOperation = func(*dcctlv1.GetOperationRequest) (*dcctlv1.Operation, error) { return interrupted(), nil }
			e.script(answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

			assert.Equal(t, tt.code, e.run("resume", "op7", "--yes").code)
		})
	}
}

func TestAbandon(t *testing.T) {
	e := newEnv(t)
	e.stdin = "dc_b\n"
	e.api.getOperation = func(*dcctlv1.GetOperationRequest) (*dcctlv1.Operation, error) { return interrupted(), nil }
	e.script(answer(planOf()), answer(testOperation("op7", dcctlv1.Operation_ABANDONED)))

	res := e.run("abandon", "operations/op7")

	require.Equal(t, ExitOK, res.code, res.stderr)
	assert.NotContains(t, e.api.methods(), methodWatch)

	reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
	require.Len(t, reqs, 2)
	assert.Equal(t, "operations/op7", reqs[1].GetName())
}

func TestAbandonLostVoters(t *testing.T) {
	voters := []*dcctlv1.VoterRef{datacenterVoter("datacenters/dc_a"), arbiterVoter(), datacenterVoter("")}
	asks := func() *dcctlv1.Check { return lostVotersCheck("op.generation_determined", voters...) }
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

	assertSet := func(t *testing.T, want, got []*dcctlv1.VoterRef) {
		t.Helper()

		require.Len(t, got, len(want))

		for i, v := range want {
			assert.True(t, proto.Equal(v, got[i]), "%v", got[i])
		}
	}

	t.Run("consent_sends_the_set_of_the_check", func(t *testing.T) {
		e := setup(t, "y\ndc_b\n", refused(asks()), answer(planOf(asks())), answer(done))

		res := e.run("abandon", "op7")

		require.Equal(t, ExitOK, res.code, res.stderr)

		for _, want := range []string{"  dc_a\n", "  arbiter\n", "  Consul (stretch)\n", "may bring the abandoned write back"} {
			assert.Contains(t, res.stderr, want)
		}

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		require.Len(t, reqs, 3)
		assert.Empty(t, reqs[0].GetConfirmation().GetLostVoters())
		assert.True(t, reqs[1].GetValidateOnly())
		assert.False(t, reqs[2].GetValidateOnly())
		assertSet(t, voters, reqs[2].GetConfirmation().GetLostVoters())
	})

	t.Run("flag_answers_without_asking", func(t *testing.T) {
		e := setup(t, "dc_b\n", refused(asks()), answer(planOf(asks())), answer(done))

		res := e.run("abandon", "op7", "--confirm-lost-voters")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.NotContains(t, res.stderr, "Confirm these voters")

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		require.Len(t, reqs, 3)
		assertSet(t, voters, reqs[2].GetConfirmation().GetLostVoters())
	})

	for _, tt := range []struct {
		name  string
		stdin string
	}{
		{"decline", "n\n"},
		{"no_input", ""},
	} {
		t.Run(tt.name+"_sends_nothing", func(t *testing.T) {
			e := setup(t, tt.stdin, refused(asks()))

			res := e.run("abandon", "op7")

			assert.Equal(t, ExitFailed, res.code)
			assertNoStart(t, e, rpcAbandon)

			for _, r := range requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon) {
				assert.Empty(t, r.GetConfirmation().GetLostVoters())
			}
		})
	}

	t.Run("yes_without_the_flag_names_it", func(t *testing.T) {
		e := setup(t, "", refused(asks()))

		res := e.run("abandon", "op7", "--yes")

		assert.Equal(t, ExitFailed, res.code)
		assert.Contains(t, res.stderr, "needs --confirm-lost-voters: op.generation_determined")
		assert.Contains(t, res.stderr, "pass --confirm-lost-voters")
		assert.Len(t, e.api.requests(rpcAbandon), 1)
	})

	t.Run("yes_with_the_flag_sends_the_set", func(t *testing.T) {
		e := setup(t, "", refused(asks()), answer(done))

		res := e.run("abandon", "op7", "--yes", "--confirm-lost-voters")

		require.Equal(t, ExitOK, res.code, res.stderr)

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		require.Len(t, reqs, 2)
		assert.Empty(t, reqs[0].GetConfirmation().GetLostVoters(), "the first call is without voters")
		assert.False(t, reqs[1].GetValidateOnly())
		assertSet(t, voters, reqs[1].GetConfirmation().GetLostVoters())
	})

	t.Run("yes_with_the_flag_and_no_need_sends_none", func(t *testing.T) {
		e := setup(t, "", answer(done))

		res := e.run("abandon", "op7", "--yes", "--confirm-lost-voters")

		require.Equal(t, ExitOK, res.code, res.stderr)

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		require.Len(t, reqs, 1)
		assert.Empty(t, reqs[0].GetConfirmation().GetLostVoters())
	})

	t.Run("different_sets_are_an_error", func(t *testing.T) {
		other := lostVotersCheck("op.other", datacenterVoter("datacenters/dc_b"))
		e := setup(t, "y\ndc_b\n", refused(asks(), other))

		res := e.run("abandon", "op7", "--confirm-lost-voters")

		assert.Equal(t, ExitFailed, res.code)
		assert.Contains(t, res.stderr, "different sets of lost voters")
		assertNoStart(t, e, rpcAbandon)
	})

	t.Run("yes_with_different_sets_does_not_retry", func(t *testing.T) {
		other := lostVotersCheck("op.other", datacenterVoter("datacenters/dc_b"))
		e := setup(t, "", refused(asks(), other))

		res := e.run("abandon", "op7", "--yes", "--confirm-lost-voters")

		assert.Equal(t, ExitFailed, res.code)
		assert.Contains(t, res.stderr, "different sets of lost voters")
		assert.NotContains(t, res.stderr, "needs --confirm-lost-voters")
		assert.Len(t, e.api.requests(rpcAbandon), 1)
	})

	t.Run("yes_warns_before_the_retry", func(t *testing.T) {
		e := setup(t, "", refused(asks()), answer(done))

		res := e.run("abandon", "op7", "--yes", "--confirm-lost-voters")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.Contains(t, res.stderr, "Confirming as lost: dc_a, arbiter, Consul (stretch)")
		assert.Contains(t, res.stderr, "may bring the abandoned write back")
	})

	t.Run("yes_refused_again_with_a_changed_set_stops", func(t *testing.T) {
		changed := lostVotersCheck("op.generation_determined", datacenterVoter("datacenters/dc_b"))
		e := setup(t, "", refused(asks()), refused(changed))

		res := e.run("abandon", "op7", "--yes", "--confirm-lost-voters")

		assert.Equal(t, ExitFailed, res.code)
		assert.Len(t, e.api.requests(rpcAbandon), 2)
	})

	t.Run("yes_sends_both_with_isolation", func(t *testing.T) {
		iso := isolationCheck(nil)
		e := setup(t, "", refused(asks(), iso), answer(done))

		res := e.run("abandon", "op7", "--yes", "--confirm-isolation", "--confirm-lost-voters", "--etag", "reviewed")

		require.Equal(t, ExitOK, res.code, res.stderr)

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		require.Len(t, reqs, 2)
		assert.True(t, reqs[1].GetConfirmation().GetIsolation())
		assertSet(t, voters, reqs[1].GetConfirmation().GetLostVoters())
	})

	t.Run("yes_does_not_retry_without_a_flag_for_the_rest", func(t *testing.T) {
		e := setup(t, "", refused(asks(), isolationCheck(nil)))

		res := e.run("abandon", "op7", "--yes", "--confirm-lost-voters")

		assert.Equal(t, ExitFailed, res.code)
		assert.Contains(t, res.stderr, "pass --confirm-isolation")
		assert.Len(t, e.api.requests(rpcAbandon), 1)
	})

	t.Run("dry_run_without_the_flag_lists_it", func(t *testing.T) {
		e := setup(t, "", refused(asks()))

		res := e.run("abandon", "op7", "--dry-run")

		assert.Equal(t, ExitFailed, res.code)
		assert.Contains(t, res.stderr, "--confirm-lost-voters")
		assertNoStart(t, e, rpcAbandon)
	})

	t.Run("dry_run_with_the_flag_sends_the_set", func(t *testing.T) {
		e := setup(t, "", refused(asks()), answer(planOf(asks())))

		res := e.run("abandon", "op7", "--dry-run", "--confirm-lost-voters")

		require.Equal(t, ExitOK, res.code, res.stderr)

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		require.Len(t, reqs, 2)
		assert.True(t, reqs[1].GetValidateOnly())
		assertSet(t, voters, reqs[1].GetConfirmation().GetLostVoters())
		assertNoStart(t, e, rpcAbandon)
	})

	t.Run("unknown_type_is_sent_as_it_is", func(t *testing.T) {
		weird := &dcctlv1.VoterRef{Type: 9, Datacenter: "datacenters/dc_x"}
		e := setup(t, "", refused(lostVotersCheck("op.generation_determined", weird)), answer(done))

		res := e.run("abandon", "op7", "--yes", "--confirm-lost-voters")

		require.Equal(t, ExitOK, res.code, res.stderr)

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		require.Len(t, reqs, 2)
		assertSet(t, []*dcctlv1.VoterRef{weird}, reqs[1].GetConfirmation().GetLostVoters())
	})

	t.Run("changed_set_is_asked_again", func(t *testing.T) {
		changed := lostVotersCheck("op.generation_determined", datacenterVoter("datacenters/dc_b"))
		e := setup(t, "y\ny\ndc_b\n", refused(asks()), answer(planOf(changed)), answer(planOf(changed)), answer(done))

		res := e.run("abandon", "op7")

		require.Equal(t, ExitOK, res.code, res.stderr)

		reqs := requestsOf[*dcctlv1.AbandonOperationRequest](t, e, rpcAbandon)
		assertSet(t, []*dcctlv1.VoterRef{datacenterVoter("datacenters/dc_b")}, reqs[len(reqs)-1].GetConfirmation().GetLostVoters())
	})
}

func TestStartIsRepeatedWithTheSameRequestID(t *testing.T) {
	unavailable := failWith(errinfo.Error(errors.New("the leading instance did not answer in time", errinfo.WithReason(errinfo.ReasonLeaderUnavailable))))

	t.Run("it works the second time", func(t *testing.T) {
		e := newEnv(t)
		succeedingWatch(e)
		e.script(unavailable, answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

		res := e.run("switch", "dc_b", "--yes")

		require.Equal(t, ExitOK, res.code, res.stderr)

		reqs := requestsOf[*dcctlv1.SwitchDatacenterRequest](t, e, rpcSwitch)
		require.Len(t, reqs, 2)
		assert.Equal(t, reqs[0].GetRequestId(), reqs[1].GetRequestId())
	})

	t.Run("it does not", func(t *testing.T) {
		e := newEnv(t)
		e.script(unavailable)

		res := e.run("switch", "dc_b", "--yes", "--request-id", "6F1C2B9E-8D4A-4F3B-9C2E-1A7D5E3F9B40")

		assert.Equal(t, ExitFailed, res.code)
		assert.Len(t, e.api.requests(rpcSwitch), maxStartAttempts)
		assert.Contains(t, res.stderr, "--request-id 6f1c2b9e-8d4a-4f3b-9c2e-1a7d5e3f9b40")
	})

	t.Run("an action without a request ID is not repeated", func(t *testing.T) {
		e := newEnv(t)
		e.api.getOperation = func(*dcctlv1.GetOperationRequest) (*dcctlv1.Operation, error) { return interrupted(), nil }
		e.script(failWith(status.Error(codes.Unavailable, "gone")))

		res := e.run("resume", "op7", "--yes")

		assert.Equal(t, ExitFailed, res.code)
		assert.Len(t, e.api.requests(rpcResume), 1)
		assert.Contains(t, res.stderr, "webitel-dcctl ops")
	})

	t.Run("a refusal is not repeated", func(t *testing.T) {
		e := newEnv(t)
		e.script(failWith(errinfo.Error(errors.New("busy", errinfo.WithReason(errinfo.ReasonLockBusy)))))

		assert.Equal(t, ExitFailed, e.run("switch", "dc_b", "--yes").code)
		assert.Len(t, e.api.requests(rpcSwitch), 1)
	})
}

func TestRequestIDFlag(t *testing.T) {
	e := newEnv(t)

	res := e.run("switch", "dc_b", "--yes", "--request-id", "not-a-uuid")

	assert.Equal(t, ExitUsage, res.code)
	assert.Empty(t, e.api.methods())
}

func TestFinalStatesOfAnAction(t *testing.T) {
	withWarning := opAt(dcctlv1.Operation_SUCCEEDED, dcctlv1.Operation_Step_SUCCEEDED)
	withWarning.Warnings = []string{"dc_c was not repointed"}

	failed := opAt(dcctlv1.Operation_FAILED, dcctlv1.Operation_Step_FAILED)
	failed.Error = &dcctlv1.OperationError{Reason: "STEP_FAILED", Detail: "no answer"}

	tests := []struct {
		name string
		last *dcctlv1.Operation
		code int
	}{
		{"succeeded", opAt(dcctlv1.Operation_SUCCEEDED), ExitOK},
		{"warnings", withWarning, ExitWarnings},
		{"failed", failed, ExitFailed},
		{"interrupted", opAt(dcctlv1.Operation_INTERRUPTED), ExitInterrupted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.api.watch = stream(tt.code == ExitInterrupted, opAt(dcctlv1.Operation_RUNNING), tt.last)
			e.script(answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

			assert.Equal(t, tt.code, e.run("switch", "dc_b", "--yes").code)
		})
	}

	// A repeated request ID returns an operation that is final already.
	e := newEnv(t)
	e.script(answer(testOperation("op7", dcctlv1.Operation_SUCCEEDED)))

	res := e.run("switch", "dc_b", "--yes")
	assert.Equal(t, ExitOK, res.code, res.stderr)
	assert.NotContains(t, e.api.methods(), methodWatch)
}

// Every refusal of the API ends the command with the same code; the message
// tells which one it is by the reason.
func TestRefusalsOfActions(t *testing.T) {
	for _, r := range errinfo.Reasons() {
		t.Run(string(r), func(t *testing.T) {
			e := newEnv(t)
			e.script(failWith(errinfo.Error(errors.New("refused", errinfo.WithReason(r),
				errinfo.WithMetadata(map[string]string{"operation": "operations/op9"})))))

			res := e.run("switch", "dc_b", "--yes")

			assert.Equal(t, ExitFailed, res.code)
			assert.NotEqual(t, ExitInterrupted, res.code)

			if r != errinfo.ReasonAuthenticationRequired {
				assert.Contains(t, res.stderr, "["+string(r)+"]")
			}
		})
	}

	e := newEnv(t)
	e.script(failWith(errinfo.Error(errors.New("an operation is running", errinfo.WithReason(errinfo.ReasonOperationRunning),
		errinfo.WithMetadata(map[string]string{"operation": "operations/op9"})))))

	res := e.run("switch", "dc_b", "--yes")
	assert.Contains(t, res.stderr, "webitel-dcctl watch op9")
}

func TestOtherActions(t *testing.T) {
	tests := []struct {
		args   []string
		method string
		stdin  string
		check  func(t *testing.T, e *env)
	}{
		{[]string{"repoint", "dc_a"}, "/webitel.dcctl.v1.DatacenterService/RepointDatacenter", "dc_a\n", func(t *testing.T, e *env) {
			t.Helper()

			r := requestsOf[*dcctlv1.RepointDatacenterRequest](t, e, "/webitel.dcctl.v1.DatacenterService/RepointDatacenter")
			assert.Equal(t, "datacenters/dc_a", r[len(r)-1].GetName())
		}},
		{[]string{"mark-recovered", "dc_a"}, "/webitel.dcctl.v1.DatacenterService/MarkDatacenterRecovered", "dc_a\n", func(t *testing.T, e *env) {
			t.Helper()

			r := requestsOf[*dcctlv1.MarkDatacenterRecoveredRequest](t, e, "/webitel.dcctl.v1.DatacenterService/MarkDatacenterRecovered")
			assert.Equal(t, "datacenters/dc_a", r[len(r)-1].GetName())
		}},
		{[]string{"resolve", "dc_a"}, "/webitel.dcctl.v1.DatacenterService/ResolveConflict", "dc_a\n", func(t *testing.T, e *env) {
			t.Helper()

			r := requestsOf[*dcctlv1.ResolveConflictRequest](t, e, "/webitel.dcctl.v1.DatacenterService/ResolveConflict")
			assert.Equal(t, "datacenters/dc_a", r[len(r)-1].GetWinner())
		}},
		{[]string{"init", "--active", "dc_a"}, "/webitel.dcctl.v1.DatacenterService/InitializeDatacenters", "dc_a\n", func(t *testing.T, e *env) {
			t.Helper()

			r := requestsOf[*dcctlv1.InitializeDatacentersRequest](t, e, "/webitel.dcctl.v1.DatacenterService/InitializeDatacenters")
			assert.Equal(t, "datacenters/dc_a", r[len(r)-1].GetActiveDatacenter())
		}},
		{[]string{"init-arbiter"}, "/webitel.dcctl.v1.DatacenterService/InitializeArbiter", "arbiter\n", func(t *testing.T, e *env) {
			t.Helper()

			r := requestsOf[*dcctlv1.InitializeArbiterRequest](t, e, "/webitel.dcctl.v1.DatacenterService/InitializeArbiter")
			assert.Regexp(t, uuid4, r[len(r)-1].GetRequestId())
		}},
		{[]string{"apps", "sync"}, "/webitel.dcctl.v1.DatacenterService/SyncApps", "dc_b\n", func(t *testing.T, e *env) {
			t.Helper()

			r := requestsOf[*dcctlv1.SyncAppsRequest](t, e, "/webitel.dcctl.v1.DatacenterService/SyncApps")
			assert.False(t, r[len(r)-1].GetValidateOnly())
		}},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			e := newEnv(t)
			e.stdin = tt.stdin
			succeedingWatch(e)
			e.script(answer(planOf()), answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

			res := e.run(tt.args...)

			require.Equal(t, ExitOK, res.code, res.stderr)
			assert.Len(t, e.api.requests(tt.method), 2, "a dry-run and the start")
			tt.check(t, e)

			// --dry-run changes nothing.
			e = newEnv(t)
			e.script(answer(planOf()))

			res = e.run(append(tt.args, "--dry-run")...)
			require.Equal(t, ExitOK, res.code, res.stderr)
			assertNoStart(t, e, tt.method)
		})
	}
}

func TestActionUsage(t *testing.T) {
	e := newEnv(t)

	for _, args := range [][]string{
		{"switch"},
		{"switch", "a", "b"},
		{"switch", "bad name"},
		{"switch", "dc_b", "--confirm-isolation"},
		{"switch", "dc_b", "--nope"},
		{"failover", "dc_b", "--max-discard-bytes", "-1"},
		{"failover", "dc_b", "--max-discard-bytes", "many"},
		{"demote", "dc_a", "--confirm-not-max-lsn"},
		{"resume"},
		{"resume", "a b"},
		{"abandon", "a", "b"},
		{"resolve"},
		{"init"},
		{"init", "--active", "bad name"},
		{"init", "dc_a"},
		{"init-arbiter", "x"},
		{"reseed"},
		{"reseed", "a", "b"},
		{"reseed", "bad name"},
		{"choose-record", "dc_a"},
		{"choose-record", "--yes"},
		{"choose-record", "--keep", ""},
		{"apps"},
		{"apps", "nope"},
		{"apps", "sync", "x"},
	} {
		res := e.run(args...)

		assert.Equal(t, ExitUsage, res.code, "%v: %s", args, res.stderr)
	}

	assert.Empty(t, e.api.methods())
}

// syncBuffer is a buffer a command writes to while the test reads it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.b.String()
}

// The operator who gives the confirmation with a flag sees the facts it rests
// on all the same, before the name is typed.
func TestFlagAnswerShowsTheFacts(t *testing.T) {
	iso := isolationCheck(map[string]any{"mode": "forced_only", "last_seen": "A-was-primary-at-10:14"})
	asked := failWith(refusal(errinfo.ReasonConfirmationRequired, "x", iso))

	t.Run("before the typed name", func(t *testing.T) {
		e := newEnv(t)
		e.stdin = "dc_b\n"
		succeedingWatch(e)
		e.script(asked, answer(planOf(iso)), answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

		res := e.run("failover", "dc_b", "--confirm-isolation")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.NotContains(t, res.stderr, "[y/N]", "the flag answered")
		assert.Contains(t, res.stdout, "facts of coord.isolation")
		assert.Contains(t, res.stdout, "A-was-primary-at-10:14")
	})

	t.Run("with -o json on stderr", func(t *testing.T) {
		e := newEnv(t)
		e.stdin = "dc_b\n"
		succeedingWatch(e)
		e.script(asked, answer(planOf(iso)), answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

		res := e.run("failover", "dc_b", "--confirm-isolation", "-o", "json")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.Contains(t, res.stderr, "A-was-primary-at-10:14")
		assert.NotContains(t, res.stdout, "facts of", "stdout carries JSON only")
	})

	t.Run("in the table of --dry-run", func(t *testing.T) {
		e := newEnv(t)
		e.script(asked, answer(planOf(iso)))

		res := e.run("failover", "dc_b", "--dry-run", "--confirm-isolation")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.Contains(t, res.stdout, "facts of coord.isolation")
		assert.Contains(t, res.stdout, "A-was-primary-at-10:14")
	})

	t.Run("in the refusal of --dry-run without the flag", func(t *testing.T) {
		e := newEnv(t)
		e.script(asked)

		res := e.run("failover", "dc_b", "--dry-run")

		assert.Equal(t, ExitFailed, res.code)
		assert.Contains(t, res.stderr, "A-was-primary-at-10:14")
	})
}

// A state the client does not know is not a success, whichever way it gets
// the operation.
func TestUnspecifiedStartIsNotSuccess(t *testing.T) {
	e := newEnv(t)
	e.script(answer(&dcctlv1.Operation{Name: "operations/op7"}))

	res := e.run("switch", "dc_b", "--yes")

	assert.Equal(t, ExitFailed, res.code)
	assert.Contains(t, res.stderr, "does not know")

	e = newEnv(t)
	e.script(answer(&dcctlv1.Operation{Name: "operations/op7", State: dcctlv1.Operation_State(42)}))

	assert.Equal(t, ExitFailed, e.run("switch", "dc_b", "--yes", "--detach").code)
}

func TestCtrlCAtThePrompt(t *testing.T) {
	for name, args := range map[string][]string{
		"typed name": {"switch", "dc_b"},
		"question":   {"failover", "dc_b"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)

			if name == "typed name" {
				e.script(answer(planOf()))
			} else {
				e.script(failWith(refusal(errinfo.ReasonConfirmationRequired, "x", isolationCheck(nil))))
			}

			pr, pw := io.Pipe()

			t.Cleanup(func() { _ = pw.Close() })

			errOut := &syncBuffer{}

			var out bytes.Buffer

			app := e.app(&out, &bytes.Buffer{})
			app.Reader = pr
			app.ErrWriter = errOut

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan int, 1)

			go func() {
				err := app.RunContext(ctx, append([]string{"webitel-dcctl"}, args...))
				done <- Report(errOut, err)
			}()

			require.Eventually(t, func() bool {
				return strings.Contains(errOut.String(), "to continue") || strings.Contains(errOut.String(), "[y/N]")
			}, 5*time.Second, time.Millisecond)

			cancel()

			select {
			case code := <-done:
				assert.Equal(t, ExitCanceled, code)
			case <-time.After(5 * time.Second):
				t.Fatal("Ctrl-C did not end the command at the prompt")
			}

			assertNoStart(t, e, rpcSwitch)
			assertNoStart(t, e, rpcFailover)
		})
	}
}

// Ctrl-C while the call runs: the action may have started, and the operator
// is told how to find out.
func TestCtrlCOnTheCall(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"switch", []string{"switch", "dc_b", "--yes"}, "repeat the command with --request-id"},
		{"resume", []string{"resume", "op7", "--yes"}, `"webitel-dcctl ops"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.api.getOperation = func(*dcctlv1.GetOperationRequest) (*dcctlv1.Operation, error) { return interrupted(), nil }

			started := make(chan struct{})
			release := make(chan struct{})

			t.Cleanup(func() { close(release) })

			e.api.act = func(string, proto.Message) (*dcctlv1.Operation, error) {
				close(started)
				<-release

				return nil, errinfo.Error(errors.New("late", errinfo.WithReason(errinfo.ReasonLockBusy)))
			}

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan result, 1)

			go func() { done <- e.runContext(ctx, tt.args...) }()

			<-started
			cancel()

			res := <-done

			assert.Equal(t, ExitCanceled, res.code, res.stderr)
			assert.Contains(t, res.stderr, tt.want)
		})
	}
}

func TestRequestIDIsNotForResumeAndAbandon(t *testing.T) {
	e := newEnv(t)

	for _, cmd := range []string{"resume", "abandon"} {
		res := e.run(cmd, "op7", "--request-id", "0b9a3e1c-1111-4222-8333-444455556666")

		assert.Equal(t, ExitUsage, res.code, cmd)
		assert.Contains(t, res.stderr, "flag provided but not defined: -request-id", cmd)

		help := e.run(cmd, "--help")
		assert.Contains(t, help.stdout, "--dry-run", cmd)
		assert.NotContains(t, help.stdout, "--request-id", cmd)
	}

	assert.Empty(t, e.api.methods())
}

func TestResumeHelpWarnsAboutYes(t *testing.T) {
	e := newEnv(t)

	res := e.run("resume", "--help")

	assert.Equal(t, ExitOK, res.code, res.stderr)
	assert.Contains(t, res.stdout, "FORCED")
}

// The first message of the stream after a resume may be an older copy than the
// operation the resume returned.
func TestStaleFirstMessageAfterResume(t *testing.T) {
	e := newEnv(t)

	stale := testOperation("op7", dcctlv1.Operation_INTERRUPTED)
	stale.Revision = 5
	e.api.getOperation = func(*dcctlv1.GetOperationRequest) (*dcctlv1.Operation, error) { return stale, nil }

	resumed := testOperation("op7", dcctlv1.Operation_RUNNING)
	resumed.Revision = 6

	done := testOperation("op7", dcctlv1.Operation_SUCCEEDED)
	done.Revision = 7

	e.script(answer(resumed))
	e.api.watch = stream(false, stale, done)

	res := e.run("resume", "op7", "--yes")

	assert.Equal(t, ExitOK, res.code, res.stderr)
	assert.NotContains(t, res.stdout, "INTERRUPTED")
}
