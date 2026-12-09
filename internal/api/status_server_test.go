package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/webitel/webitel-go-kit/pkg/logging"
	"github.com/webitel/webitel-go-kit/pkg/logging/logtest"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/check"
	"github.com/webitel/webitel-dcctl/internal/collect"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
	"github.com/webitel/webitel-dcctl/internal/preflight"
)

func exampleAlarm(t *testing.T) *dcctlv1.Status_Alarm {
	t.Helper()

	facts, err := structpb.NewStruct(map[string]any{"address": "10.9.0.10:10024", "error": "timeout"})
	require.NoError(t, err)

	return &dcctlv1.Status_Alarm{
		Type: dcctlv1.Status_Alarm_VOTER_UNREACHABLE, Severity: dcctlv1.Status_Alarm_WARNING,
		VoterType: dcctlv1.VoterRef_ARBITER,
		StartTime: timestamppb.New(time.Date(2026, 11, 23, 10, 12, 40, 0, time.UTC)),
		Detail:    "arbiter does not answer", Facts: facts,
	}
}

func TestGetStatus(t *testing.T) {
	opts := testOptions()
	opts.Alarms = fakeAlarms{exampleAlarm(t)}
	opts.Leases = fakeLeases{&dcctlv1.Status_Lease{
		Holder: "datacenters/dc_a", Generation: 7, Counter: 18342, Age: durationpb.New(4100 * time.Millisecond),
	}}
	h := startAPI(t, opts)

	example := swaggerExample(t, "/v1/status", "get", "200")
	skip := statusExampleSkips()
	delete(skip, "alarms")
	delete(skip, "lease")

	got, err := dcctlv1.NewStatusServiceClient(h.conn).GetStatus(callCtx(t), &dcctlv1.GetStatusRequest{})
	require.NoError(t, err)
	assertExample(t, example, gatewayJSON(t, got), skip)

	resp := h.get(t, "/api/v1/status")
	require.Equal(t, http.StatusOK, resp.code, resp.body)
	assertExample(t, example, resp.body, skip)
}

func TestGetStatusWithoutLease(t *testing.T) {
	h := startAPI(t, testOptions())

	got, err := dcctlv1.NewStatusServiceClient(h.conn).GetStatus(callCtx(t), &dcctlv1.GetStatusRequest{})
	require.NoError(t, err)
	assert.Nil(t, got.GetLease())
}

func TestGetStatusWithoutAlarms(t *testing.T) {
	h := startAPI(t, testOptions())

	got, err := dcctlv1.NewStatusServiceClient(h.conn).GetStatus(callCtx(t), &dcctlv1.GetStatusRequest{})
	require.NoError(t, err)
	assert.Empty(t, got.GetAlarms())
}

func TestGetStatusBeforeFirstCycle(t *testing.T) {
	opts := testOptions()
	opts.Status = fakeStatusSource{}
	h := startAPI(t, opts)

	_, err := dcctlv1.NewStatusServiceClient(h.conn).GetStatus(callCtx(t), &dcctlv1.GetStatusRequest{})
	assertCode(t, codes.Unavailable, err)

	resp := h.get(t, "/api/v1/status")
	assert.Equal(t, http.StatusServiceUnavailable, resp.code)
}

func TestGetStatusOverflow(t *testing.T) {
	st := exampleStatus()
	st.Quorum.TotalCount = math.MaxInt32 + 1

	opts := testOptions()
	opts.Status = fakeStatusSource{st: st, ok: true}
	h := startAPI(t, opts)

	_, err := dcctlv1.NewStatusServiceClient(h.conn).GetStatus(callCtx(t), &dcctlv1.GetStatusRequest{})
	got := assertCode(t, codes.Internal, err)
	assert.NotContains(t, got.Message(), "int32")
	assert.True(t, h.logged("quorum.total_count 2147483648 does not fit int32"))
}

// exampleVerifyChecks are the verify checks of the example status: dc_a active,
// dc_b its standby and generation 7 on every voter.
func exampleVerifyChecks() []check.Check {
	voter := func(name string) map[string]any {
		return map[string]any{"name": name, "reachable": true, "generation": int64(7), "active_datacenter": "dc_a"}
	}

	return []check.Check{
		{
			ID: check.VerifyPatroni, Result: check.Pass, Datacenter: "dc_a", Detail: "the leader of dc_a is the primary",
			Facts: map[string]any{"leader": map[string]any{
				"name": "pg-a1", "host": "10.1.0.95", "datacenter": "dc_a", "reachable": true, "role": "primary",
				"state": "running", "version": "4.0.4", "timeline": int64(5),
			}},
		},
		{
			ID: check.VerifyPatroni, Result: check.Pass, Datacenter: "dc_b", Detail: "dc_b streams from dc_a on its timeline",
			Facts: map[string]any{
				"source": "dc_a", "replication_state": "streaming", "host": "10.1.0.95", "port": 5432,
				"upstream_datacenter": "dc_a", "timeline": int64(5), "source_timeline": int64(5),
				"source_clients": []any{"10.2.0.95"},
			},
		},
		{ID: check.VerifyJobs, Result: check.Pass, Datacenter: "dc_a", Detail: "every managed job of dc_a is healthy"},
		{ID: check.VerifyJobs, Result: check.Pass, Datacenter: "dc_b", Detail: "every managed job of dc_b is stopped"},
		{
			ID: check.VerifyState, Result: check.Pass, Detail: "generation 7 with dc_a active is on every voter that answers",
			Facts: map[string]any{"voters": []any{voter("dc_a"), voter("dc_b"), voter("arbiter")}},
		},
	}
}

func TestVerifyStatus(t *testing.T) {
	example := swaggerExample(t, "/v1/status:verify", "get", "200")

	p := &fakePreflight{}
	p.refuse(preflight.Verify, exampleVerifyChecks()...)

	opts := testOptions()
	opts.Verifier = PreflightVerifier(p)
	h := startAPI(t, opts)

	got, err := dcctlv1.NewStatusServiceClient(h.conn).VerifyStatus(callCtx(t), &dcctlv1.VerifyStatusRequest{})
	require.NoError(t, err)
	assertExample(t, example, gatewayJSON(t, got), nil)

	resp := h.get(t, "/api/v1/status:verify")
	require.Equal(t, http.StatusOK, resp.code, resp.body)
	assertExample(t, example, resp.body, nil)
}

func TestVerifyStatusBeforeFirstCycle(t *testing.T) {
	opts := testOptions()
	opts.Status = fakeStatusSource{}
	opts.Verifier = fakeVerifier{err: errors.New("verifier is not called before the first cycle")}
	h := startAPI(t, opts)

	_, err := dcctlv1.NewStatusServiceClient(h.conn).VerifyStatus(callCtx(t), &dcctlv1.VerifyStatusRequest{})
	got := assertCode(t, codes.Unavailable, err)
	assert.Equal(t, errinfo.ReasonStatusNotReady, reasonOf(got))

	resp := h.get(t, "/api/v1/status:verify")
	assert.Equal(t, http.StatusServiceUnavailable, resp.code)
}

func TestVerifyStatusError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		code codes.Code
		http int
	}{
		{"deadline", fmt.Errorf("collect: %w", context.DeadlineExceeded), codes.DeadlineExceeded, http.StatusGatewayTimeout},
		{"canceled", fmt.Errorf("collect: %w", context.Canceled), codes.Canceled, 499},
		{"other", errors.New("dial tcp 10.1.0.89:8500: connection refused"), codes.Internal, http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := testOptions()
			opts.Verifier = fakeVerifier{err: tt.err}
			h := startAPI(t, opts)

			_, err := dcctlv1.NewStatusServiceClient(h.conn).VerifyStatus(callCtx(t), &dcctlv1.VerifyStatusRequest{})
			got := assertCode(t, tt.code, err)
			assert.NotContains(t, got.Message(), "collect")

			resp := h.get(t, "/api/v1/status:verify")
			assert.Equal(t, tt.http, resp.code)
			assert.NotContains(t, resp.body, "10.1.0.89")
		})
	}
}

func TestVerifyStatusErrorIsLogged(t *testing.T) {
	opts := testOptions()
	opts.Verifier = fakeVerifier{err: errors.New("dial tcp 10.1.0.89:8500: connection refused")}
	h := startAPI(t, opts)

	_, err := dcctlv1.NewStatusServiceClient(h.conn).VerifyStatus(callCtx(t), &dcctlv1.VerifyStatusRequest{})
	got := assertCode(t, codes.Internal, err)
	assert.Equal(t, "verify checks cannot run", got.Message())
	assert.True(t, h.logged("dial tcp 10.1.0.89:8500: connection refused"))
}

func TestRegisterNeedsVerifier(t *testing.T) {
	opts := testOptions()
	opts.Verifier = nil
	opts.Log = logging.New(logging.WithProvider(logtest.NewRecorder()))

	assert.EqualError(t, Register(t.Context(), nil, opts), "api: no verifier")
}

type fakeSnapshots struct{ snap *collect.Snapshot }

func (f fakeSnapshots) Snapshot() *collect.Snapshot { return f.snap }
