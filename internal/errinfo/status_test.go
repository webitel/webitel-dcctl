package errinfo_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/webitel/webitel-go-kit/pkg/errors"

	"github.com/webitel/webitel-dcctl/internal/errinfo"
)

func TestStatus(t *testing.T) {
	t.Parallel()

	bad := &errdetails.BadRequest{FieldViolations: []*errdetails.BadRequest_FieldViolation{
		{Field: "name", Description: "must match"},
	}}

	err := errors.New("invalid request", errinfo.WithReason(errinfo.ReasonRequestInvalid), errinfo.WithDetails(bad))

	st, ok := errinfo.Status(err)
	require.True(t, ok)
	assert.Equal(t, codes.InvalidArgument, st.Code())
	assert.Equal(t, "invalid request", st.Message())

	details := st.Details()
	require.Len(t, details, 2)

	info, ok := details[0].(*errdetails.ErrorInfo)
	require.True(t, ok, "first detail is %T", details[0])
	assert.Equal(t, errinfo.Domain, info.GetDomain())
	assert.Equal(t, "REQUEST_INVALID", info.GetReason())
	assert.Empty(t, info.GetMetadata())

	got, ok := details[1].(*errdetails.BadRequest)
	require.True(t, ok, "second detail is %T", details[1])
	assert.Equal(t, "name", got.GetFieldViolations()[0].GetField())
}

func TestStatusMetadata(t *testing.T) {
	t.Parallel()

	err := errors.New("lock is busy", errinfo.WithReason(errinfo.ReasonLockBusy), errinfo.WithMetadata(map[string]string{"holder": "node-b"}))

	st, ok := errinfo.Status(err)
	require.True(t, ok)
	assert.Equal(t, codes.Aborted, st.Code())
	assert.Equal(t, "lock is busy", st.Message())

	details := st.Details()
	require.Len(t, details, 1)

	info, ok := details[0].(*errdetails.ErrorInfo)
	require.True(t, ok, "detail is %T", details[0])
	assert.Equal(t, "LOCK_BUSY", info.GetReason())
	assert.Equal(t, map[string]string{"holder": "node-b"}, info.GetMetadata())
}

func TestStatusLeavesOutWrappers(t *testing.T) {
	t.Parallel()

	inner := errors.New("operation is running", errinfo.WithReason(errinfo.ReasonOperationRunning))
	err := fmt.Errorf("start at 10.0.0.1: %w", errors.Prepend(inner, "kv /var/lib/consul"))

	st, ok := errinfo.Status(err)
	require.True(t, ok)
	assert.Equal(t, codes.FailedPrecondition, st.Code())
	assert.Equal(t, "operation is running", st.Message())
}

func TestStatusGRPC(t *testing.T) {
	t.Parallel()

	err := fmt.Errorf("call 10.0.0.1: %w", status.Error(codes.Unimplemented, "not implemented"))

	st, ok := errinfo.Status(err)
	require.True(t, ok)
	assert.Equal(t, codes.Unimplemented, st.Code())
	assert.Equal(t, "not implemented", st.Message())
	assert.Empty(t, st.Details())
}

func TestStatusOutsideContract(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
	}{
		{"go_kit_code", errors.NotFound("row in /var/lib/db not found")},
		{"go_kit_code_wrapped", fmt.Errorf("read: %w", errors.Unavailable("dial 10.0.0.1"))},
		{"go_kit_id", errors.New("boom", errors.WithID("other.service.id"))},
		{"string_key", errors.New("boom", errors.WithValue("reason", errinfo.ReasonLockBusy))},
		{"unknown_reason", errors.New("boom", errinfo.WithReason("SOMETHING_ELSE"))},
		{"plain", fmt.Errorf("plain")},
		{"context", context.Canceled},
		{"nil", nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			st, ok := errinfo.Status(tt.err)
			assert.False(t, ok, "status = %v", st)
			assert.Nil(t, errinfo.InfoOf(tt.err))
		})
	}
}

func TestWithReasonGoKitValues(t *testing.T) {
	t.Parallel()

	err := errors.New("lock is busy", errinfo.WithReason(errinfo.ReasonLockBusy))
	assert.Equal(t, codes.Aborted, errors.Code(err))
	assert.Equal(t, "dcctl.lock.busy", errors.ID(err))

	err = errors.New("record not found", errinfo.WithReason(errinfo.ReasonRecordNotFound))
	assert.Equal(t, codes.NotFound, errors.Code(err))
	assert.Empty(t, errors.ID(err), "an arbiter reason has no id")
}

func TestError(t *testing.T) {
	t.Parallel()

	err := errinfo.Error(errors.New("authentication required", errinfo.WithReason(errinfo.ReasonAuthenticationRequired)))
	assert.Equal(t, codes.Unauthenticated, status.Code(err))
	assert.Equal(t, errinfo.ReasonAuthenticationRequired, errinfo.ReasonOf(err))

	plain := fmt.Errorf("plain")
	assert.Same(t, plain, errinfo.Error(plain))
}

func TestKVUnavailable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		datacenters []string
		want        map[string]string
	}{
		{"datacenters", []string{"dc_a", "dc_b"}, map[string]string{"datacenters": "dc_a,dc_b"}},
		{"none", nil, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := errinfo.KVUnavailable("kv is not readable", tt.datacenters)

			st, ok := errinfo.Status(err)
			require.True(t, ok)
			assert.Equal(t, codes.Unavailable, st.Code())
			assert.Equal(t, "kv is not readable", st.Message())
			assert.Equal(t, tt.want, errinfo.InfoOf(err).GetMetadata())
		})
	}
}

func TestReasonOf(t *testing.T) {
	t.Parallel()

	foreign, err := status.New(codes.Aborted, "busy").WithDetails(&errdetails.ErrorInfo{Domain: "other.example", Reason: "LOCK_BUSY"})
	require.NoError(t, err)

	busy := errors.New("busy", errinfo.WithReason(errinfo.ReasonLockBusy))

	tests := []struct {
		name string
		err  error
		want errinfo.Reason
	}{
		{"dcctl_error", busy, errinfo.ReasonLockBusy},
		{"wrapped", fmt.Errorf("start: %w", errors.New("running", errinfo.WithReason(errinfo.ReasonOperationRunning))), errinfo.ReasonOperationRunning},
		{"status", errinfo.Error(busy), errinfo.ReasonLockBusy},
		{"wrapped_status", fmt.Errorf("call: %w", errinfo.Error(busy)), errinfo.ReasonLockBusy},
		{"other_domain", foreign.Err(), ""},
		{"no_info", status.Error(codes.Internal, "internal"), ""},
		{"not_a_status", fmt.Errorf("plain"), ""},
		{"nil", nil, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, errinfo.ReasonOf(tt.err))
		})
	}
}
