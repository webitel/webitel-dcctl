package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/webitel/webitel-go-kit/infra/health"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/apps"
	"github.com/webitel/webitel-dcctl/internal/auth"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/operation"
	"github.com/webitel/webitel-dcctl/internal/pgctl"
	"github.com/webitel/webitel-dcctl/internal/preflight"
	"github.com/webitel/webitel-dcctl/internal/runtime"
	"github.com/webitel/webitel-dcctl/internal/scenario"
	"github.com/webitel/webitel-dcctl/internal/testpki"
)

// interrupted returns an interrupted switch to target that node of dc led.
func interrupted(node, dc, target string) *dcctlv1.Operation {
	return &dcctlv1.Operation{
		Name: "operations/op7", Type: dcctlv1.Operation_SWITCH, State: dcctlv1.Operation_INTERRUPTED,
		Target: datacenterName(target), Leader: &dcctlv1.Instance{Node: node, Datacenter: datacenterName(dc)},
	}
}

func TestResumeValidateOnly(t *testing.T) {
	env := newActionEnv()
	op7 := interrupted("node-a", "dc_a", "dc_b")
	env.ops.put(op7)
	_, ops := env.servers(t)

	op, err := ops.ResumeOperation(aliceCtx(t), &dcctlv1.ResumeOperationRequest{
		Name: "operations/op7", ValidateOnly: true, Confirmation: &dcctlv1.Confirmation{Isolation: true},
		Etag: operation.Etag(op7),
	})
	require.NoError(t, err)
	assert.Empty(t, op.GetName())
	assert.Equal(t, dcctlv1.Operation_FORCED, op.GetMode())

	runs := env.preflight.requests()
	require.Len(t, runs, 1)
	assert.Equal(t, preflight.Request{
		Action: preflight.Resume, Params: preflight.Params{Operation: "op7", ToForced: true},
		Confirmations: check.Confirmations{Isolation: true},
	}, runs[0])
	assert.Empty(t, env.engine.resumes)
}

func TestResumeValidateOnlyRefused(t *testing.T) {
	env := newActionEnv()
	env.preflight.refuse(preflight.Resume, check.Check{
		ID: check.OpInterrupted, Result: check.Fail, Effect: check.Block, Detail: "operation op7 is not found",
		Facts: map[string]any{"operation": "operations/op7", "found": false},
	})
	_, ops := env.servers(t)

	_, err := ops.ResumeOperation(aliceCtx(t), &dcctlv1.ResumeOperationRequest{
		Name: "operations/op7", ValidateOnly: true, Etag: "Yt3mQ0bX9kLw2fRa",
	})
	st := assertCode(t, codes.NotFound, err)
	assert.Equal(t, errinfo.ReasonOperationNotFound, reasonOf(st))
	assert.Equal(t, map[string]string{"operation": "operations/op7"}, metadataOf(st))
}

func TestResumeStarts(t *testing.T) {
	env := newActionEnv()
	op7 := interrupted("node-a", "dc_a", "dc_b")
	env.ops.put(op7)
	_, ops := env.servers(t)

	op, err := ops.ResumeOperation(aliceCtx(t), &dcctlv1.ResumeOperationRequest{Name: "operations/op7", Etag: operation.Etag(op7)})
	require.NoError(t, err)
	assert.Equal(t, "operations/op7", op.GetName())
	assert.NotEmpty(t, op.GetEtag())
	assert.Equal(t, operation.Etag(op), op.GetEtag(), "the answer has its etag")

	require.Len(t, env.engine.resumes, 1)

	got := env.engine.resumes[0]
	assert.Equal(t, "op7", got.Operation)
	assert.Equal(t, operation.Etag(op7), got.Etag, "the engine checks the etag under the lock")
	assert.False(t, got.ToForced)
	assert.Equal(t, aliceUser, got.Initiator.GetUser())
	assert.Empty(t, env.preflight.requests(), "the engine runs the preflight")
	assert.Empty(t, env.forwarder.forwarded())
}

func TestAbandonValidateOnlyAndStart(t *testing.T) {
	env := newActionEnv()
	op7 := interrupted("node-b", "dc_b", "dc_b")
	env.ops.put(op7)
	_, ops := env.servers(t)

	etag := operation.Etag(op7)

	op, err := ops.AbandonOperation(aliceCtx(t), &dcctlv1.AbandonOperationRequest{Name: "operations/op7", ValidateOnly: true, Etag: etag})
	require.NoError(t, err)
	assert.Empty(t, op.GetName())
	assert.Empty(t, op.GetEtag(), "a validate_only answer is not stored")
	require.Len(t, env.preflight.requests(), 1)
	assert.Equal(t, preflight.Abandon, env.preflight.requests()[0].Action)
	assert.Empty(t, env.engine.abandons)

	op, err = ops.AbandonOperation(aliceCtx(t), &dcctlv1.AbandonOperationRequest{
		Name: "operations/op7", Confirmation: &dcctlv1.Confirmation{Isolation: true}, Etag: etag,
	})
	require.NoError(t, err)
	assert.Equal(t, dcctlv1.Operation_ABANDONED, op.GetState())
	assert.Equal(t, operation.Etag(op), op.GetEtag(), "the answer has its etag")

	require.Len(t, env.engine.abandons, 1)
	assert.Equal(t, operation.AbandonRequest{
		Operation: "op7", Etag: etag, Confirmations: check.Confirmations{Isolation: true}, Initiator: env.engine.abandons[0].Initiator,
	}, env.engine.abandons[0])
	assert.Equal(t, aliceUser, env.engine.abandons[0].Initiator.GetUser())
	assert.Empty(t, env.forwarder.forwarded(), "any instance abandons")
}

// While the copy of dcctl/op of dc_a is not read, a resume and an abandon, and their
// validate_only, need it confirmed: the refusal names the confirmation and shows the
// check with the datacenter to confirm, and the confirmation goes to the preflight and
// the engine without datacenters/.
func TestResumeAbandonUnreadOperationCopies(t *testing.T) {
	op7 := interrupted("node-a", "dc_a", "dc_b")
	unread := preflight.CopiesRead(coord.OpView{Copies: []coord.OpCopy{
		{Name: "dc_a", Status: coord.StatusUnreachable},
		{Name: "dc_b", Status: coord.StatusPresent, Operation: op7},
	}})

	env := newActionEnv()
	env.ops.put(op7)
	env.preflight.refuse(preflight.Resume, unread)
	env.preflight.refuse(preflight.Abandon, unread)
	_, ops := env.servers(t)

	etag := operation.Etag(op7)
	confirmed := &dcctlv1.Confirmation{UnreadOperationCopies: []string{"datacenters/dc_a"}}

	actions := map[string]func(conf *dcctlv1.Confirmation, validateOnly bool) (*dcctlv1.Operation, error){
		"resume": func(conf *dcctlv1.Confirmation, validateOnly bool) (*dcctlv1.Operation, error) {
			return ops.ResumeOperation(aliceCtx(t), &dcctlv1.ResumeOperationRequest{
				Name: "operations/op7", Confirmation: conf, ValidateOnly: validateOnly, Etag: etag,
			})
		},
		"abandon": func(conf *dcctlv1.Confirmation, validateOnly bool) (*dcctlv1.Operation, error) {
			return ops.AbandonOperation(aliceCtx(t), &dcctlv1.AbandonOperationRequest{
				Name: "operations/op7", Confirmation: conf, ValidateOnly: validateOnly, Etag: etag,
			})
		},
	}

	for name, act := range actions {
		t.Run(name, func(t *testing.T) {
			_, err := act(nil, true)
			st := assertCode(t, codes.FailedPrecondition, err)
			assert.Equal(t, errinfo.ReasonConfirmationRequired, reasonOf(st))

			var violations []*errdetails.PreconditionFailure_Violation

			for _, d := range st.Details() {
				if pf, ok := d.(*errdetails.PreconditionFailure); ok {
					violations = pf.GetViolations()
				}
			}

			require.Len(t, violations, 1)
			assert.Equal(t, "confirmation", violations[0].GetType())
			assert.Equal(t, "unread_operation_copies", violations[0].GetSubject())

			p := preflightOf(st)
			require.NotNil(t, p)
			require.Len(t, p.GetChecks(), 1)

			c := p.GetChecks()[0]
			assert.Equal(t, "op.copies_read", c.GetId())
			assert.Equal(t, dcctlv1.Check_CONFIRM, c.GetEffect())
			assert.Equal(t, "unread_operation_copies", c.GetConfirmation())
			assert.Equal(t, []string{"datacenters/dc_a"}, c.GetUnreadOperationCopies())
			assert.Equal(t, []any{"dc_a"}, c.GetFacts().AsMap()["unread"])

			dry, err := act(confirmed, true)
			require.NoError(t, err)
			require.Len(t, dry.GetChecks(), 1)
			assert.Equal(t, "op.copies_read", dry.GetChecks()[0].GetId())

			_, err = act(confirmed, false)
			require.NoError(t, err)
		})
	}

	for _, req := range env.preflight.requests() {
		assert.Contains(t, [][]string{nil, {"dc_a"}}, req.Confirmations.UnreadCopies)
	}

	require.Len(t, env.engine.resumes, 1)
	assert.Equal(t, []string{"dc_a"}, env.engine.resumes[0].Confirmations.UnreadCopies)
	require.Len(t, env.engine.abandons, 1)
	assert.Equal(t, []string{"dc_a"}, env.engine.abandons[0].Confirmations.UnreadCopies)
}

// A copy of dcctl/op that cannot be decoded may hold another operation: the resume and
// its validate_only answer OPERATION_RUNNING, and no confirmation is asked, as the
// preflight of a resume skips op.copies_read then.
func TestResumeWithInvalidCopy(t *testing.T) {
	op7 := interrupted("node-a", "dc_a", "dc_b")
	view := coord.OpView{Copies: []coord.OpCopy{
		{Name: "dc_a", Status: coord.StatusInvalid, Reason: "invalid"},
		{Name: "dc_b", Status: coord.StatusPresent, Operation: op7},
	}}

	env := newActionEnv()
	env.ops.put(op7)
	env.preflight.refuse(preflight.Resume, preflight.NoOtherOperation(view, op7.GetName()), check.Check{
		ID: check.OpCopiesRead, Result: check.Skip, Effect: check.Confirm, Confirmation: check.ConfirmUnreadOperationCopies,
	})
	env.engine.err = &coord.OperationRunningError{Name: "dc_a", Err: errors.New("decode dcctl/op: unexpected end")}
	_, ops := env.servers(t)

	for _, validateOnly := range []bool{true, false} {
		_, err := ops.ResumeOperation(aliceCtx(t), &dcctlv1.ResumeOperationRequest{
			Name: "operations/op7", ValidateOnly: validateOnly, Etag: operation.Etag(op7),
		})
		st := assertCode(t, codes.FailedPrecondition, err)
		assert.Equal(t, errinfo.ReasonOperationRunning, reasonOf(st), "validate_only=%v", validateOnly)
		assert.Empty(t, metadataOf(st))

		for _, d := range st.Details() {
			if pf, ok := d.(*errdetails.PreconditionFailure); ok {
				for _, v := range pf.GetViolations() {
					assert.NotEqual(t, "confirmation", v.GetType(), "no confirmation is asked")
				}
			}
		}
	}
}

// requireEtagMismatch checks that err refuses an action on an operation that
// changed since it was read, and returns the operation of its details.
func requireEtagMismatch(t *testing.T, err error) *dcctlv1.Operation {
	t.Helper()

	st := assertCode(t, codes.Aborted, err)
	require.Equal(t, errinfo.ReasonEtagMismatch, reasonOf(st))

	for _, d := range st.Details() {
		if op, ok := d.(*dcctlv1.Operation); ok {
			return op
		}
	}

	require.FailNow(t, "no operation in the details", "status %v", st)

	return nil
}

// A validate_only with the etag of an operation that changed since is refused
// as the action is: the dry run judges the operation the caller read.
func TestResumeAbandonValidateOnlyStaleEtag(t *testing.T) {
	read := interrupted("node-a", "dc_a", "dc_a")

	now := proto.CloneOf(read)
	now.Revision = 2

	env := newActionEnv()
	env.ops.put(now)
	_, ops := env.servers(t)

	_, err := ops.ResumeOperation(aliceCtx(t), &dcctlv1.ResumeOperationRequest{
		Name: "operations/op7", ValidateOnly: true, Etag: operation.Etag(read),
	})
	current := requireEtagMismatch(t, err)
	assert.Equal(t, int64(2), current.GetRevision())
	assert.Equal(t, operation.Etag(now), current.GetEtag())

	_, err = ops.AbandonOperation(aliceCtx(t), &dcctlv1.AbandonOperationRequest{
		Name: "operations/op7", ValidateOnly: true, Etag: operation.Etag(read),
	})
	current = requireEtagMismatch(t, err)
	assert.Equal(t, operation.Etag(now), current.GetEtag())

	assert.Len(t, env.preflight.requests(), 2)
	assert.Empty(t, env.engine.resumes)
	assert.Empty(t, env.engine.abandons)
}

// Get, the status and the dry run pick the same copy: the etag Get gives is
// the one the dry run checks, also when the KV of the leader's datacenter,
// kv0 here, missed the last changes.
func TestResumeValidateOnlyEtagOfGet(t *testing.T) {
	behind := interrupted("node-a", "kv0", "dc_b")
	behind.Revision = 6

	ahead := proto.CloneOf(behind)
	ahead.Revision = 8

	env := newActionEnv()
	env.ops.put(behind)
	env.ops.put(ahead)
	_, ops := env.servers(t)

	got, err := ops.GetOperation(aliceCtx(t), &dcctlv1.GetOperationRequest{Name: "operations/op7"})
	require.NoError(t, err)
	assert.Equal(t, int64(8), got.GetRevision())
	assert.Equal(t, operation.Etag(ahead), got.GetEtag())

	// As forwarded to it, this instance answers for the leader.
	leader := forwardedCtx(t, aliceFrom("node-b", "dc_b"))

	_, err = ops.ResumeOperation(leader, &dcctlv1.ResumeOperationRequest{
		Name: "operations/op7", ValidateOnly: true, Etag: got.GetEtag(),
	})
	require.NoError(t, err)

	_, err = ops.ResumeOperation(leader, &dcctlv1.ResumeOperationRequest{
		Name: "operations/op7", ValidateOnly: true, Etag: operation.Etag(behind),
	})
	requireEtagMismatch(t, err)
}

func TestResumeAbandonEngineErrors(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		code   codes.Code
		reason errinfo.Reason
	}{
		{
			"not_interrupted", &operation.NotInterruptedError{Name: "operations/op7", State: dcctlv1.Operation_SUCCEEDED},
			codes.FailedPrecondition, errinfo.ReasonOperationNotInterrupted,
		},
		{"not_found", &operation.NotFoundError{Name: "operations/op7"}, codes.NotFound, errinfo.ReasonOperationNotFound},
		{"not_found_unread", &operation.NotFoundError{Name: "operations/op7", Unreachable: []string{"dc_b"}}, codes.Unavailable, errinfo.ReasonKVUnavailable},
		{"no_resumer", operation.ErrNoResumer, codes.Unimplemented, ""},
		{"lock_busy", &coord.LockBusyError{Name: "dc_a", Holder: kv.Lock{Instance: "node-b"}}, codes.Aborted, errinfo.ReasonLockBusy},
		{"not_running", operation.ErrNotRunning, codes.Unavailable, ""},
		{"etag_mismatch", &operation.EtagMismatchError{Current: interrupted("node-a", "dc_a", "dc_b")}, codes.Aborted, errinfo.ReasonEtagMismatch},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newActionEnv()
			env.engine.err = tt.err
			_, ops := env.servers(t)

			_, err := ops.ResumeOperation(aliceCtx(t), &dcctlv1.ResumeOperationRequest{Name: "operations/op7"})
			st := assertCode(t, tt.code, err)
			assert.Equal(t, tt.reason, reasonOf(st))

			_, err = ops.AbandonOperation(aliceCtx(t), &dcctlv1.AbandonOperationRequest{Name: "operations/op7"})
			st = assertCode(t, tt.code, err)
			assert.Equal(t, tt.reason, reasonOf(st))
		})
	}
}

func TestResumeForwardsToItsLeader(t *testing.T) {
	env := newActionEnv()
	env.ops.put(interrupted("node-b", "dc_b", "dc_a"))
	env.catalog.set("dc_b", "node-b2", "10.1.0.2:10023")
	env.catalog.set("dc_b", "node-b", "10.1.0.1:10023")
	_, ops := env.servers(t)

	req := &dcctlv1.ResumeOperationRequest{
		Name: "operations/op7", Confirmation: &dcctlv1.Confirmation{Isolation: true}, Etag: "Yt3mQ0bX9kLw2fRa",
	}

	op, err := ops.ResumeOperation(aliceCtx(t), req)
	require.NoError(t, err)
	assert.Equal(t, "operations/remote", op.GetName())

	calls := env.forwarder.forwarded()
	require.Len(t, calls, 1)
	assert.Equal(t, "10.1.0.1:10023", calls[0].address, "the instance that led it")
	assert.Equal(t, dcctlv1.OperationService_ResumeOperation_FullMethodName, calls[0].method)
	assertProto(t, req, calls[0].req)
	assert.Empty(t, env.engine.resumes)
}

func TestResumeLeaderGone(t *testing.T) {
	t.Run("other_instance_of_its_datacenter", func(t *testing.T) {
		env := newActionEnv()
		env.ops.put(interrupted("node-b", "dc_b", "dc_b"))
		env.catalog.set("dc_b", "node-b2", "10.1.0.2:10023")
		_, ops := env.servers(t)

		_, err := ops.ResumeOperation(aliceCtx(t), &dcctlv1.ResumeOperationRequest{Name: "operations/op7"})
		require.NoError(t, err)

		calls := env.forwarder.forwarded()
		require.Len(t, calls, 1)
		assert.Equal(t, "10.1.0.2:10023", calls[0].address, "an instance of the target")
	})

	t.Run("this_instance_of_its_datacenter", func(t *testing.T) {
		env := newActionEnv()
		env.ops.put(interrupted("node-a2", "dc_a", "dc_a"))
		_, ops := env.servers(t)

		_, err := ops.ResumeOperation(aliceCtx(t), &dcctlv1.ResumeOperationRequest{Name: "operations/op7"})
		require.NoError(t, err)
		assert.Len(t, env.engine.resumes, 1)
		assert.Empty(t, env.forwarder.forwarded())
	})

	t.Run("nobody_of_its_datacenter", func(t *testing.T) {
		env := newActionEnv()
		env.ops.put(interrupted("node-b", "dc_b", "dc_b"))
		_, ops := env.servers(t)

		_, err := ops.ResumeOperation(aliceCtx(t), &dcctlv1.ResumeOperationRequest{Name: "operations/op7"})
		st := assertCode(t, codes.Unavailable, err)
		assert.Equal(t, map[string]string{"datacenters": "dc_b"}, metadataOf(st))
	})

	t.Run("target_is_here", func(t *testing.T) {
		env := newActionEnv()
		env.ops.put(interrupted("node-b", "dc_b", "dc_a"))
		_, ops := env.servers(t)

		_, err := ops.ResumeOperation(aliceCtx(t), &dcctlv1.ResumeOperationRequest{Name: "operations/op7"})
		require.NoError(t, err)
		assert.Len(t, env.engine.resumes, 1)
		assert.Empty(t, env.forwarder.forwarded())
	})

	t.Run("target_elsewhere", func(t *testing.T) {
		env := newActionEnv()
		env.ops.put(interrupted("node-b", "dc_b", "dc_c"))
		env.catalog.set("dc_c", "node-c", "10.2.0.1:10023")
		_, ops := env.servers(t)

		_, err := ops.ResumeOperation(aliceCtx(t), &dcctlv1.ResumeOperationRequest{Name: "operations/op7"})
		require.NoError(t, err)

		calls := env.forwarder.forwarded()
		require.Len(t, calls, 1)
		assert.Equal(t, "10.2.0.1:10023", calls[0].address)
	})

	t.Run("nobody", func(t *testing.T) {
		env := newActionEnv()
		env.ops.put(interrupted("node-b", "dc_b", "dc_c"))
		_, ops := env.servers(t)

		_, err := ops.ResumeOperation(aliceCtx(t), &dcctlv1.ResumeOperationRequest{Name: "operations/op7"})
		st := assertCode(t, codes.Unavailable, err)
		assert.Equal(t, errinfo.ReasonLeaderUnavailable, reasonOf(st))
		assert.Equal(t, map[string]string{"datacenters": "dc_b,dc_c"}, metadataOf(st))
		assert.Empty(t, env.engine.resumes)
	})
}

func TestResumeForwardedRunsHere(t *testing.T) {
	env := newActionEnv()
	env.ops.put(interrupted("node-b", "dc_b", "dc_b"))
	env.catalog.set("dc_b", "node-b", "10.1.0.1:10023")
	_, ops := env.servers(t)

	ini := aliceFrom("node-c", "dc_c")

	_, err := ops.ResumeOperation(forwardedCtx(t, ini), &dcctlv1.ResumeOperationRequest{Name: "operations/op7"})
	require.NoError(t, err)
	assert.Empty(t, env.forwarder.forwarded(), "a forwarded call is not forwarded again")
	require.Len(t, env.engine.resumes, 1)
	assertProto(t, ini, env.engine.resumes[0].Initiator)
}

// Primitives the switch is built with; planning calls none of them.
type (
	nopApps        struct{ scenario.Apps }
	nopPatroni     struct{ scenario.Patroni }
	nopCoordinator struct{ scenario.Coordinator }
	nopVerifier    struct{ scenario.Verifier }
	nopNomad       struct{ apps.Nomad }
	nopCluster     struct{ pgctl.Patroni }
)

// switchEnv is node-a of dc_a with the switch of warm_standby, on a state
// whose active datacenter is active.
func switchEnv(t *testing.T, active string) *actionEnv {
	t.Helper()

	sw, err := scenario.NewSwitch(scenario.Deps{
		Apps: nopApps{}, Patroni: nopPatroni{}, Coordinator: nopCoordinator{}, Verifier: nopVerifier{},
		Datacenters: map[string]scenario.Datacenter{
			"dc_a": {Nomad: nopNomad{}, Patroni: nopCluster{}},
			"dc_b": {Nomad: nopNomad{}, Patroni: nopCluster{}},
		},
	})
	require.NoError(t, err)

	env := newActionEnv()
	env.planners = Planners{Switch: sw}

	st := exampleStatus()
	st.View = coord.View{
		Majority: 2,
		Effective: &coord.Record{
			State: kv.State{Generation: 7, ActiveDatacenter: active}, Voters: []string{"dc_a", "dc_b"},
		},
	}
	env.preflight.status = st

	return env
}

func TestSwitchThroughAPI(t *testing.T) {
	env := switchEnv(t, "dc_b")
	dcs, _ := env.servers(t)

	dry, err := dcs.SwitchDatacenter(aliceCtx(t), &dcctlv1.SwitchDatacenterRequest{Name: "datacenters/dc_a", ValidateOnly: true})
	require.NoError(t, err)
	assert.Empty(t, dry.GetName())
	assert.Equal(t, dcctlv1.Operation_SWITCH, dry.GetType())
	assert.Equal(t, "datacenters/dc_a", dry.GetTarget())
	assert.Equal(t, int64(8), dry.GetNewGeneration())
	require.NotEmpty(t, dry.GetSteps())

	op, err := dcs.SwitchDatacenter(aliceCtx(t), &dcctlv1.SwitchDatacenterRequest{Name: "datacenters/dc_a", RequestId: requestA})
	require.NoError(t, err)
	assert.Equal(t, "operations/op1", op.GetName())

	plans := env.engine.started()
	require.Len(t, plans, 1)

	p := plans[0]
	assert.Equal(t, dcctlv1.Operation_SWITCH, p.Type)
	assert.Equal(t, "dc_b", p.PreviousActive)
	assert.Equal(t, int64(7), p.PreviousGeneration)
	assert.Equal(t, preflight.Switch, p.Preflight.Action)
	assert.Equal(t, requestA, p.RequestID)
	assert.Equal(t, aliceUser, p.Initiator.GetUser())
	assert.Len(t, p.Steps, len(dry.GetSteps()))
}

// TestSwitchCannotPlan checks a switch the checks allow on a state that gives
// no plan.
func TestSwitchCannotPlan(t *testing.T) {
	env := switchEnv(t, "dc_a")
	dcs, _ := env.servers(t)

	_, err := dcs.SwitchDatacenter(aliceCtx(t), &dcctlv1.SwitchDatacenterRequest{Name: "datacenters/dc_a"})
	st := assertCode(t, codes.FailedPrecondition, err)
	assert.Equal(t, errinfo.ReasonPreflightFailed, reasonOf(st))
	assert.Contains(t, st.Message(), "active already")
	assert.NotNil(t, preflightOf(st))
	assert.Empty(t, env.engine.started())
}

// gatewayError is the error body of the gateway.
type gatewayError struct {
	ID        string            `json:"id"`
	Metadata  map[string]string `json:"metadata"`
	Preflight *struct {
		Steps []json.RawMessage `json:"steps"`
	} `json:"preflight"`
}

func decodeError(t *testing.T, res httpResult) gatewayError {
	t.Helper()

	var body gatewayError

	require.NoError(t, json.Unmarshal([]byte(res.body), &body), res.body)

	return body
}

func TestActionGateway(t *testing.T) {
	env := newActionEnv()
	op7 := interrupted("node-a", "dc_a", "dc_b")
	env.ops.put(op7)
	a := startInstance(t, testpki.New(t, "test ca"), nodeA, env, &peerSet{})

	tests := []struct {
		name, path, body string
		want             dcctlv1.Operation_Type
	}{
		{"datacenter_verb", "/api/v1/datacenters/dc_a:markRecovered", `{"validate_only": true}`, dcctlv1.Operation_MARK_RECOVERED},
		{
			"collection_verb", "/api/v1/datacenters:resolveConflict",
			`{"winner": "datacenters/dc_a", "validate_only": true}`, dcctlv1.Operation_RESOLVE_CONFLICT,
		},
		{"arbiter_verb", "/api/v1/arbiter:initialize", `{"validate_only": true}`, dcctlv1.Operation_INITIALIZE_ARBITER},
		{
			"choose_verb", "/api/v1/datacenters:chooseStateRecord",
			`{"record": {"generation": "5", "revision": "1", "active_datacenter": "datacenters/dc_a"}, "validate_only": true}`,
			dcctlv1.Operation_CHOOSE_STATE_RECORD,
		},
		{"reseed_verb", "/api/v1/datacenters/dc_b:reseedVoter", `{"validate_only": true}`, dcctlv1.Operation_RESEED_VOTER},
		{
			"operation_verb", "/api/v1/operations/op7:resume",
			`{"validate_only": true, "etag": "` + operation.Etag(op7) + `"}`, dcctlv1.Operation_TYPE_UNSPECIFIED,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := a.post(t, tt.path, tt.body)
			require.Equal(t, http.StatusOK, res.code, res.body)

			var op struct {
				Name string `json:"name"`
				Type string `json:"type"`
			}

			require.NoError(t, json.Unmarshal([]byte(res.body), &op))
			assert.Empty(t, op.Name)

			if tt.want != dcctlv1.Operation_TYPE_UNSPECIFIED {
				assert.Equal(t, tt.want.String(), op.Type)
			}
		})
	}

	assert.Empty(t, env.engine.started())
}

func TestActionGatewayStartsAndReplays(t *testing.T) {
	env := newActionEnv()
	a := startInstance(t, testpki.New(t, "test ca"), nodeA, env, &peerSet{})

	res := a.post(t, "/api/v1/datacenters:syncApps", `{"request_id": "`+requestA+`"}`)
	require.Equal(t, http.StatusOK, res.code, res.body)

	var op struct {
		Name      string `json:"name"`
		RequestID string `json:"request_id"`
		Initiator struct {
			User string `json:"user"`
		} `json:"initiator"`
	}

	require.NoError(t, json.Unmarshal([]byte(res.body), &op))
	assert.Equal(t, "operations/op1", op.Name)
	assert.Equal(t, requestA, op.RequestID)
	assert.Equal(t, aliceUser, op.Initiator.User)

	res = a.post(t, "/api/v1/datacenters:syncApps", `{"request_id": "`+requestA+`", "confirmation": {"isolation": true}}`)
	assert.Equal(t, http.StatusConflict, res.code, res.body)

	body := decodeError(t, res)
	assert.Equal(t, "dcctl.request_id.mismatch", body.ID)
	assert.Equal(t, map[string]string{"operation": "operations/op1"}, body.Metadata)
}

func TestActionGatewayRefusal(t *testing.T) {
	env := newActionEnv()
	env.preflight.refuse(preflight.Switch, blockedCheck())
	a := startInstance(t, testpki.New(t, "test ca"), nodeA, env, &peerSet{})

	res := a.post(t, "/api/v1/datacenters/dc_a:switch", `{"validate_only": true}`)
	require.Equal(t, http.StatusBadRequest, res.code, res.body)

	body := decodeError(t, res)
	assert.Equal(t, "dcctl.preflight.failed", body.ID)
	require.NotNil(t, body.Preflight)
	assert.Len(t, body.Preflight.Steps, 1)
}

func TestActionGatewayUnimplemented(t *testing.T) {
	env := newActionEnv()
	env.planners.Switch, env.planners.ChooseStateRecord, env.planners.ReseedVoter = nil, nil, nil
	a := startInstance(t, testpki.New(t, "test ca"), nodeA, env, &peerSet{})

	tests := []struct {
		name, path, body string
	}{
		{"no_planner", "/api/v1/datacenters/dc_a:switch", `{}`},
		{
			"choose_state_record", "/api/v1/datacenters:chooseStateRecord",
			`{"record": {"generation": "9", "active_datacenter": "datacenters/dc_a"}}`,
		},
		{"reseed_voter", "/api/v1/datacenters/dc_b:reseedVoter", `{}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := a.post(t, tt.path, tt.body)
			assert.Equal(t, http.StatusNotImplemented, res.code, res.body)
			assert.Empty(t, decodeError(t, res).ID)
		})
	}

	assert.Empty(t, env.engine.started())
}

var (
	nodeA = operation.Instance{Node: "node-a", Datacenter: "dc_a", Address: "127.0.0.1:10023"}
	nodeB = operation.Instance{Node: "node-b", Datacenter: "dc_b", Address: "127.0.0.1:10023"}
)

// pair runs node-a of dc_a and node-b of dc_b over the same copies of
// dcctl/op; each finds the other in its catalog.
func pair(t *testing.T) (a, b *instance) {
	t.Helper()

	ca := testpki.New(t, "test ca")
	peers := &peerSet{}

	envA, envB := newActionEnv(), newActionEnv()
	envB.ops = envA.ops
	envB.engine.ops = envA.ops
	envB.preflight.ops = envA.ops

	a = startInstance(t, ca, nodeA, envA, peers)
	b = startInstance(t, ca, nodeB, envB, peers)

	envA.catalog.set("dc_b", "node-b", b.peerAddr)
	envB.catalog.set("dc_a", "node-a", a.peerAddr)

	return a, b
}

func TestForwardBetweenInstances(t *testing.T) {
	a, b := pair(t)

	req := &dcctlv1.SwitchDatacenterRequest{Name: "datacenters/dc_b", RequestId: requestA}

	op, err := a.datacenters().SwitchDatacenter(aliceCall(t), req)
	require.NoError(t, err)
	assert.Equal(t, "operations/op1", op.GetName())

	assert.Empty(t, a.env.engine.started(), "node-a does not lead a switch to dc_b")

	plans := b.env.engine.started()
	require.Len(t, plans, 1)

	ini := plans[0].Initiator
	assert.Equal(t, aliceUser, ini.GetUser())
	assert.Equal(t, "127.0.0.1", ini.GetAddress())
	assert.Equal(t, "node-a", ini.GetInstance().GetNode())
	assert.Equal(t, "datacenters/dc_a", ini.GetInstance().GetDatacenter())
	assert.Equal(t, requestA, plans[0].RequestID)

	again, err := a.datacenters().SwitchDatacenter(aliceCall(t), req)
	require.NoError(t, err)
	assert.Equal(t, op.GetName(), again.GetName())
	assert.Equal(t, 1, a.forwards.count(), "a replay is answered from dcctl/op")
	assert.Len(t, b.env.engine.started(), 1)
}

// The instance that led the operation gets the resume with its etag and
// checks it: an operation that changed since it was read is not resumed there.
func TestForwardResumeKeepsEtag(t *testing.T) {
	a, b := pair(t)
	op7 := interrupted("node-b", "dc_b", "dc_b")
	a.env.ops.put(op7)

	etag := operation.Etag(op7)

	op, err := a.operations().ResumeOperation(aliceCall(t), &dcctlv1.ResumeOperationRequest{Name: "operations/op7", Etag: etag})
	require.NoError(t, err)
	assert.Equal(t, operation.Etag(op), op.GetEtag(), "the answer has its etag")
	assert.Equal(t, 1, a.forwards.count())
	assert.Empty(t, a.env.engine.resumes)
	require.Len(t, b.env.engine.resumes, 1)
	assert.Equal(t, etag, b.env.engine.resumes[0].Etag)

	now := proto.CloneOf(op7)
	now.Revision = 2

	b.env.engine.mu.Lock()
	b.env.engine.err = &operation.EtagMismatchError{Current: withEtag(now)}
	b.env.engine.mu.Unlock()

	_, err = a.operations().ResumeOperation(aliceCall(t), &dcctlv1.ResumeOperationRequest{Name: "operations/op7", Etag: etag})
	current := requireEtagMismatch(t, err)
	assert.Equal(t, operation.Etag(now), current.GetEtag())

	res := a.post(t, "/api/v1/operations/op7:resume", `{"etag": "`+etag+`"}`)
	assert.Equal(t, http.StatusConflict, res.code, res.body)

	var body struct {
		ID        string `json:"id"`
		Operation struct {
			Revision string `json:"revision"`
			Etag     string `json:"etag"`
		} `json:"operation"`
	}

	require.NoError(t, json.Unmarshal([]byte(res.body), &body))
	assert.Equal(t, "dcctl.etag.mismatch", body.ID)
	assert.Equal(t, "2", body.Operation.Revision)
	assert.Equal(t, operation.Etag(now), body.Operation.Etag)

	require.Len(t, b.env.engine.resumes, 3)

	for _, r := range b.env.engine.resumes {
		assert.Equal(t, etag, r.Etag)
	}
}

func TestForwardValidateOnly(t *testing.T) {
	a, b := pair(t)

	op, err := a.datacenters().DemoteDatacenter(aliceCall(t), &dcctlv1.DemoteDatacenterRequest{
		Name: "datacenters/dc_b", ValidateOnly: true,
	})
	require.NoError(t, err)
	assert.Empty(t, op.GetName())
	assert.Equal(t, dcctlv1.Operation_DEMOTE, op.GetType())
	assert.Len(t, b.env.preflight.requests(), 1)
	assert.Empty(t, a.env.preflight.requests())
}

func TestForwardLeaderRefusal(t *testing.T) {
	a, b := pair(t)
	b.env.preflight.refuse(preflight.Switch, blockedCheck())

	_, err := a.datacenters().SwitchDatacenter(aliceCall(t), &dcctlv1.SwitchDatacenterRequest{Name: "datacenters/dc_b"})
	st := assertCode(t, codes.FailedPrecondition, err)
	assert.Equal(t, errinfo.ReasonPreflightFailed, reasonOf(st))
	require.NotNil(t, preflightOf(st), "the Preflight detail of the leading instance")
	assert.Len(t, preflightOf(st).GetSteps(), 1)
}

// TestForwardLoopPrevented makes node-a believe node-b leads dc_c: node-b
// does not forward the call again.
func TestForwardLoopPrevented(t *testing.T) {
	a, b := pair(t)
	a.env.catalog.set("dc_c", "node-c", b.peerAddr)
	b.env.catalog.set("dc_c", "node-c", a.peerAddr)

	_, err := a.datacenters().SwitchDatacenter(aliceCall(t), &dcctlv1.SwitchDatacenterRequest{Name: "datacenters/dc_c"})
	require.NoError(t, err)

	assert.Equal(t, 1, a.forwards.count())
	assert.Equal(t, 0, b.forwards.count(), "a forwarded call is not forwarded again")
	assert.Len(t, b.env.preflight.requests(), 1)
}

func TestForwardLeaderUnreachable(t *testing.T) {
	ca := testpki.New(t, "test ca")
	env := newActionEnv()
	a := startInstance(t, ca, nodeA, env, &peerSet{})

	dead := closedAddr(t)
	env.catalog.set("dc_b", "node-b", dead)

	_, err := a.datacenters().SwitchDatacenter(aliceCall(t), &dcctlv1.SwitchDatacenterRequest{Name: "datacenters/dc_b"})
	st := assertCode(t, codes.Unavailable, err)
	assert.Equal(t, errinfo.ReasonLeaderUnavailable, reasonOf(st))
	assert.Equal(t, map[string]string{"datacenters": "dc_b"}, metadataOf(st))
	assert.NotContains(t, st.Message(), "127.0.0.1")

	res := a.post(t, "/api/v1/datacenters/dc_b:switch", `{}`)
	assert.Equal(t, http.StatusServiceUnavailable, res.code, res.body)
	assert.NotContains(t, res.body, "127.0.0.1")

	var body struct {
		ID       string            `json:"id"`
		Metadata map[string]string `json:"metadata"`
	}

	require.NoError(t, json.Unmarshal([]byte(res.body), &body))
	assert.Equal(t, "dcctl.leader.unavailable", body.ID)
	assert.Equal(t, map[string]string{"datacenters": "dc_b"}, body.Metadata)
}

// TestForwardPeerUntrusted checks a leading instance whose certificate is not
// of the installation CA.
func TestForwardPeerUntrusted(t *testing.T) {
	ca := testpki.New(t, "test ca")
	envA, envB := newActionEnv(), newActionEnv()

	a := startInstance(t, ca, nodeA, envA, &peerSet{})
	b := startInstance(t, testpki.New(t, "other ca"), nodeB, envB, &peerSet{})
	envA.catalog.set("dc_b", "node-b", b.peerAddr)

	_, err := a.datacenters().SwitchDatacenter(aliceCall(t), &dcctlv1.SwitchDatacenterRequest{Name: "datacenters/dc_b"})
	st := assertCode(t, codes.Unavailable, err)
	assert.Equal(t, errinfo.ReasonLeaderUnavailable, reasonOf(st))
	assert.Empty(t, envB.engine.started())
}

// otherInitiator returns the InitiatorKey value of mallory, as if forwarded.
func otherInitiator(t *testing.T) string {
	t.Helper()

	ini := aliceFrom("node-x", "dc_c")
	ini.User = "mallory"

	raw, err := proto.Marshal(ini)
	require.NoError(t, err)

	return base64.RawURLEncoding.EncodeToString(raw)
}

// TestHTTPCallIsNotForwarded checks that x-dcctl-initiator a client sends to
// listen.http does not make its call forwarded: the action runs on behalf of
// the authenticated user and is still forwarded to its leader.
func TestHTTPCallIsNotForwarded(t *testing.T) {
	a, b := pair(t)

	ctx := metadata.AppendToOutgoingContext(aliceCall(t), auth.InitiatorKey, otherInitiator(t))
	_, err := a.datacenters().SwitchDatacenter(ctx, &dcctlv1.SwitchDatacenterRequest{Name: "datacenters/dc_b"})
	require.NoError(t, err)
	assert.Equal(t, 1, a.forwards.count())

	plans := b.env.engine.started()
	require.Len(t, plans, 1)
	assert.Equal(t, aliceUser, plans[0].Initiator.GetUser())
	assert.Equal(t, "node-a", plans[0].Initiator.GetInstance().GetNode())

	ctx = metadata.AppendToOutgoingContext(callCtx(t), auth.InitiatorKey, otherInitiator(t))
	_, err = a.datacenters().SwitchDatacenter(ctx, &dcctlv1.SwitchDatacenterRequest{Name: "datacenters/dc_a"})
	assert.Equal(t, codes.Unauthenticated, status.Code(err), "error = %v", err)
}

func TestGatewayCallIsNotForwarded(t *testing.T) {
	a, b := pair(t)

	for _, header := range []string{"Grpc-Metadata-X-Dcctl-Initiator", "X-Dcctl-Initiator"} {
		res := a.post(t, "/api/v1/datacenters/dc_b:switch", `{}`, header, otherInitiator(t))
		assert.Equal(t, http.StatusOK, res.code, res.body)
	}

	plans := b.env.engine.started()
	require.Len(t, plans, 2)

	for _, p := range plans {
		assert.Equal(t, aliceUser, p.Initiator.GetUser())
	}

	assert.Equal(t, 2, a.forwards.count())
}

// TestClientAddressNotValid checks that a client address that cannot be
// forwarded fails neither the action here nor the forwarded one.
func TestClientAddressNotValid(t *testing.T) {
	a, b := pair(t)
	long := strings.Repeat("x", 300)

	for _, path := range []string{"/api/v1/datacenters/dc_a:switch", "/api/v1/datacenters/dc_b:switch"} {
		res := a.post(t, path, `{}`, "X-Forwarded-For", long)
		assert.Equal(t, http.StatusOK, res.code, "%s: %s", path, res.body)
	}

	require.Len(t, a.env.engine.started(), 1)
	require.Len(t, b.env.engine.started(), 1)
	assert.NotEqual(t, long, a.env.engine.started()[0].Initiator.GetAddress())
	assert.NotEqual(t, long, b.env.engine.started()[0].Initiator.GetAddress())
}

// instance is a dcctl instance with the interceptors of serve: basic auth on
// listen.http, the instance check on listen.peer.
type instance struct {
	env      *actionEnv
	conn     *grpc.ClientConn
	base     string
	peerAddr string
	forwards *countingForwarder
}

// startInstance runs self over env. peers are the instances its peer
// listener admits; it adds itself.
func startInstance(t *testing.T, ca *testpki.CA, self operation.Instance, env *actionEnv, peers *peerSet) *instance {
	t.Helper()

	hash, err := bcrypt.GenerateFromPassword([]byte(alicePassword), bcrypt.MinCost)
	require.NoError(t, err)

	users := []config.User{{Name: aliceUser, PasswordHash: string(hash), Role: config.RoleOperator}}

	httpOpts, peerOpts, err := auth.ServerOptions(t.Context(), users, peers, testLogger())
	require.NoError(t, err)

	files := ca.Files(t, "127.0.0.1")

	rt, err := runtime.New(runtime.Config{
		HTTP: "127.0.0.1:0", Peer: "127.0.0.1:0", Health: "127.0.0.1:0", TLS: files,
		HTTPOptions: httpOpts, PeerOptions: peerOpts, APIGuard: auth.CheckAPIRequest,
		HealthConfig: health.Config{
			Interval: 50 * time.Millisecond, Timeout: 40 * time.Millisecond, MinUnready: 50 * time.Millisecond,
			StaleAfter: time.Second, DrainHold: 10 * time.Millisecond,
		},
		StopTimeout: 2 * time.Second,
	}, testLogger())
	require.NoError(t, err)

	client, err := NewPeerClient(files, 5*time.Second, time.Second)
	require.NoError(t, err)

	forwards := &countingForwarder{Forwarder: client}

	acts := env.actions()
	acts.Self, acts.Forwarder = self, forwards
	acts.Datacenters = []string{"dc_a", "dc_b", "dc_c"}

	opts := testOptions()
	opts.Status, opts.Operations, opts.Actions, opts.Log = env.status, env.ops, acts, testLogger()
	require.NoError(t, Register(t.Context(), rt, opts))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() { done <- rt.Run(ctx) }()

	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
		assert.NoError(t, client.Close())
	})

	select {
	case <-rt.Started():
	case err := <-done:
		require.FailNow(t, "runtime stopped", "err: %v", err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "runtime did not start")
	}

	peers.add(rt.PeerAddr().String())

	conn, err := grpc.NewClient("passthrough:///"+rt.HTTPAddr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return &instance{
		env: env, conn: conn, base: "http://" + rt.HTTPAddr().String(), peerAddr: rt.PeerAddr().String(), forwards: forwards,
	}
}

func (i *instance) datacenters() dcctlv1.DatacenterServiceClient {
	return dcctlv1.NewDatacenterServiceClient(i.conn)
}

func (i *instance) operations() dcctlv1.OperationServiceClient {
	return dcctlv1.NewOperationServiceClient(i.conn)
}

// aliceCall returns the context of a gRPC call of alice.
func aliceCall(t *testing.T) context.Context {
	t.Helper()

	return metadata.AppendToOutgoingContext(callCtx(t), "authorization", basicHeader())
}

// post sends body to path of the gateway as alice, with the header pairs.
func (i *instance) post(t *testing.T, path, body string, header ...string) httpResult {
	t.Helper()

	req, err := http.NewRequestWithContext(callCtx(t), http.MethodPost, i.base+path, strings.NewReader(body))
	require.NoError(t, err)

	req.Header.Set("Authorization", basicHeader())
	req.Header.Set("Content-Type", "application/json")

	for j := 0; j+1 < len(header); j += 2 {
		req.Header.Set(header[j], header[j+1])
	}

	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()

	resp, err := client.Do(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return httpResult{code: resp.StatusCode, header: resp.Header, body: string(raw)}
}

// closedAddr returns a loopback address nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	return addr
}
