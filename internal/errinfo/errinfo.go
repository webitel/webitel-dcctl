// Package errinfo holds the error contract of the dcctl API: the
// google.rpc.ErrorInfo domain, the reasons gRPC clients match on, the ids
// HTTP clients match on and the gRPC code of each reason.
//
// A dcctl error is a webitel-go-kit error with a reason attached by
// [WithReason], and optionally metadata and details. [Status] turns it into
// the gRPC status the API answers with, and [UnaryServerInterceptor] and
// [StreamServerInterceptor] do so for every call of a server; [InfoOf] and
// [ReasonOf] read the ErrorInfo back on both sides of a call.
package errinfo

import "google.golang.org/grpc/codes"

// Domain is the google.rpc.ErrorInfo domain of every dcctl error.
const Domain = "dcctl.webitel.com"

// Reason is the google.rpc.ErrorInfo reason of a dcctl error.
type Reason string

// Reasons of dcctl errors. ARBITER_UNINITIALIZED and RECORD_NOT_FOUND have no
// HTTP id because only the arbiter API, which is gRPC only, answers them.
const (
	ReasonRequestInvalid          Reason = "REQUEST_INVALID"
	ReasonAuthenticationRequired  Reason = "AUTHENTICATION_REQUIRED"
	ReasonDatacenterNotFound      Reason = "DATACENTER_NOT_FOUND"
	ReasonOperationNotFound       Reason = "OPERATION_NOT_FOUND"
	ReasonPreflightFailed         Reason = "PREFLIGHT_FAILED"
	ReasonConfirmationRequired    Reason = "CONFIRMATION_REQUIRED"
	ReasonOperationRunning        Reason = "OPERATION_RUNNING"
	ReasonOperationNotInterrupted Reason = "OPERATION_NOT_INTERRUPTED"
	ReasonLockBusy                Reason = "LOCK_BUSY"
	ReasonRequestIDMismatch       Reason = "REQUEST_ID_MISMATCH"
	ReasonLeaderUnavailable       Reason = "LEADER_UNAVAILABLE"
	ReasonLockUnavailable         Reason = "LOCK_UNAVAILABLE"
	ReasonStatusNotReady          Reason = "STATUS_NOT_READY"
	ReasonKVUnavailable           Reason = "KV_UNAVAILABLE"
	ReasonEtagMismatch            Reason = "ETAG_MISMATCH"
	ReasonArbiterUninitialized    Reason = "ARBITER_UNINITIALIZED"
	ReasonRecordNotFound          Reason = "RECORD_NOT_FOUND"
)

type entry struct {
	reason Reason
	id     string
	code   codes.Code
}

// contract is the error table in its documented order.
var contract = []entry{
	{ReasonRequestInvalid, "dcctl.request.invalid", codes.InvalidArgument},
	{ReasonAuthenticationRequired, "dcctl.auth.required", codes.Unauthenticated},
	{ReasonDatacenterNotFound, "dcctl.datacenter.not_found", codes.NotFound},
	{ReasonOperationNotFound, "dcctl.operation.not_found", codes.NotFound},
	{ReasonPreflightFailed, "dcctl.preflight.failed", codes.FailedPrecondition},
	{ReasonConfirmationRequired, "dcctl.confirmation.required", codes.FailedPrecondition},
	{ReasonOperationRunning, "dcctl.operation.running", codes.FailedPrecondition},
	{ReasonOperationNotInterrupted, "dcctl.operation.not_interrupted", codes.FailedPrecondition},
	{ReasonLockBusy, "dcctl.lock.busy", codes.Aborted},
	{ReasonRequestIDMismatch, "dcctl.request_id.mismatch", codes.AlreadyExists},
	{ReasonLeaderUnavailable, "dcctl.leader.unavailable", codes.Unavailable},
	{ReasonLockUnavailable, "dcctl.lock.unavailable", codes.Unavailable},
	{ReasonStatusNotReady, "dcctl.status.not_ready", codes.Unavailable},
	{ReasonKVUnavailable, "dcctl.kv.unavailable", codes.Unavailable},
	{ReasonEtagMismatch, "dcctl.etag.mismatch", codes.Aborted},
	{ReasonArbiterUninitialized, "", codes.FailedPrecondition},
	{ReasonRecordNotFound, "", codes.NotFound},
}

// Reasons returns every reason in the order of the contract table.
func Reasons() []Reason {
	out := make([]Reason, len(contract))
	for i, e := range contract {
		out[i] = e.reason
	}

	return out
}

func lookup(r Reason) (entry, bool) {
	for _, e := range contract {
		if e.reason == r {
			return e, true
		}
	}

	return entry{}, false
}

// ID returns the id HTTP clients get in the error body, or "" for a reason
// without one.
func (r Reason) ID() string {
	e, _ := lookup(r)

	return e.id
}

// Code returns the gRPC code of the reason, or codes.Unknown for a reason
// outside the contract.
func (r Reason) Code() codes.Code {
	e, ok := lookup(r)
	if !ok {
		return codes.Unknown
	}

	return e.code
}
