package errinfo_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"

	"github.com/webitel/webitel-dcctl/internal/errinfo"
)

func TestReason(t *testing.T) {
	t.Parallel()

	tests := []struct {
		reason errinfo.Reason
		value  string
		id     string
		code   codes.Code
	}{
		{errinfo.ReasonRequestInvalid, "REQUEST_INVALID", "dcctl.request.invalid", codes.InvalidArgument},
		{errinfo.ReasonAuthenticationRequired, "AUTHENTICATION_REQUIRED", "dcctl.auth.required", codes.Unauthenticated},
		{errinfo.ReasonDatacenterNotFound, "DATACENTER_NOT_FOUND", "dcctl.datacenter.not_found", codes.NotFound},
		{errinfo.ReasonOperationNotFound, "OPERATION_NOT_FOUND", "dcctl.operation.not_found", codes.NotFound},
		{errinfo.ReasonPreflightFailed, "PREFLIGHT_FAILED", "dcctl.preflight.failed", codes.FailedPrecondition},
		{errinfo.ReasonConfirmationRequired, "CONFIRMATION_REQUIRED", "dcctl.confirmation.required", codes.FailedPrecondition},
		{errinfo.ReasonOperationRunning, "OPERATION_RUNNING", "dcctl.operation.running", codes.FailedPrecondition},
		{errinfo.ReasonOperationNotInterrupted, "OPERATION_NOT_INTERRUPTED", "dcctl.operation.not_interrupted", codes.FailedPrecondition},
		{errinfo.ReasonLockBusy, "LOCK_BUSY", "dcctl.lock.busy", codes.Aborted},
		{errinfo.ReasonRequestIDMismatch, "REQUEST_ID_MISMATCH", "dcctl.request_id.mismatch", codes.AlreadyExists},
		{errinfo.ReasonLeaderUnavailable, "LEADER_UNAVAILABLE", "dcctl.leader.unavailable", codes.Unavailable},
		{errinfo.ReasonLockUnavailable, "LOCK_UNAVAILABLE", "dcctl.lock.unavailable", codes.Unavailable},
		{errinfo.ReasonStatusNotReady, "STATUS_NOT_READY", "dcctl.status.not_ready", codes.Unavailable},
		{errinfo.ReasonKVUnavailable, "KV_UNAVAILABLE", "dcctl.kv.unavailable", codes.Unavailable},
		{errinfo.ReasonEtagMismatch, "ETAG_MISMATCH", "dcctl.etag.mismatch", codes.Aborted},
		{errinfo.ReasonArbiterUninitialized, "ARBITER_UNINITIALIZED", "", codes.FailedPrecondition},
		{errinfo.ReasonRecordNotFound, "RECORD_NOT_FOUND", "", codes.NotFound},
	}

	assert.Len(t, errinfo.Reasons(), len(tests), "every reason of the contract is listed")

	for i, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.value, string(tt.reason))
			assert.Equal(t, tt.id, tt.reason.ID())
			assert.Equal(t, tt.code, tt.reason.Code())
			assert.Equal(t, tt.reason, errinfo.Reasons()[i])
		})
	}
}

func TestReasonUnknown(t *testing.T) {
	t.Parallel()

	r := errinfo.Reason("SOMETHING_ELSE")

	assert.Empty(t, r.ID())
	assert.Equal(t, codes.Unknown, r.Code())
}

func TestReasonsUnique(t *testing.T) {
	t.Parallel()

	reasons := map[errinfo.Reason]bool{}
	ids := map[string]bool{}

	for _, r := range errinfo.Reasons() {
		assert.False(t, reasons[r], "duplicate reason %s", r)
		reasons[r] = true

		if r.ID() == "" {
			continue
		}

		assert.False(t, ids[r.ID()], "duplicate id %s", r.ID())
		ids[r.ID()] = true
	}
}

func TestDomain(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "dcctl.webitel.com", errinfo.Domain)
}
