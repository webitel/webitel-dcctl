package operation

import (
	"errors"
	"fmt"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	kiterrors "github.com/webitel/webitel-go-kit/pkg/errors"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
	"github.com/webitel/webitel-dcctl/internal/pgctl"
)

var (
	// ErrNotRunning means the engine is not running: [Engine.Run] has not
	// started or has returned. It is the gRPC status Unavailable, outside the
	// error contract.
	ErrNotRunning = status.Error(codes.Unavailable, "operation engine is not running")
	// ErrNoResumer means no scenario rebuilds the steps of the operation type.
	// It is the gRPC status Unimplemented, outside the error contract.
	ErrNoResumer = status.Error(codes.Unimplemented, "operation type cannot be resumed")
	// ErrOutcomeUnknown marks a step error after which it is not known what
	// the step changed, as a request that may have been applied: the
	// operation is interrupted instead of rolled back.
	ErrOutcomeUnknown = errors.New("outcome of the step is unknown")
	// ErrInterrupt marks a step error whose outcome is known but leaves the decision to
	// the operator, as a state the rollback would make worse: the operation is
	// interrupted instead of rolled back. [Interrupt] marks an error with it.
	ErrInterrupt = errors.New("the operator decides")
	// ErrUnknownStepType means the operation has a step of a type this dcctl
	// does not know, written by a newer version; it cannot be resumed here. It
	// comes with the refusal of op.steps_known.
	ErrUnknownStepType = errors.New("operation has a step of an unknown type")
	// ErrRolledBack means the operation was interrupted during or after its
	// rollback; it cannot be resumed. It comes with the refusal of
	// op.not_rolled_back.
	ErrRolledBack = errors.New("operation was rolled back")
	// ErrStateChanged means the voters no longer hold the record the plan
	// starts from: the state changed after the preflight. It comes with the
	// refusal of coord.base_unchanged; the action is planned again.
	ErrStateChanged = errors.New("state changed since the preflight")
	// ErrStopping means the instance stops: its operation is interrupted.
	ErrStopping = errors.New("instance is stopping")
	// errOrphaned interrupts an operation no live session of dcctl/lock holds.
	errOrphaned = errors.New("no live session holds dcctl/lock for the operation: its leader stopped or lost the lock")
	// errSuperseded means a copy holds a newer change of the operation than
	// this instance made, after it lost the lock.
	errSuperseded = errors.New("a copy holds a newer change of the operation")
	// errFinishedCopy stops a run whose save meets a copy that holds the operation
	// finished, as one not read when the operation was resumed may: a finished
	// operation never changes, so the run stops, under the lock too.
	errFinishedCopy = errors.New("a copy holds the operation finished")
	// errRestarted interrupts the operation of this instance found running after
	// a restart.
	errRestarted = errors.New("the leading instance restarted while the operation was running")
)

// NotRecordedError is returned by [Engine.Start] when the operation reached no
// copy of dcctl/op, so it did not start. It is the dcctl error KV_UNAVAILABLE
// with metadata datacenters, the KVs that did not take it, and operation.
type NotRecordedError struct {
	Name string
	// Datacenters are the KVs that did not take the operation.
	Datacenters []string
	Err         error
}

func (e *NotRecordedError) Error() string {
	return fmt.Sprintf("%s is not started: no copy of dcctl/op took it: %v", e.Name, e.Err)
}

func (e *NotRecordedError) Unwrap() error { return e.Err }

// As matches target against the dcctl error of e, like
// [coord.LockBusyError.As]. Its message is fixed: the errors of the writes
// stay in Err, for the log.
func (e *NotRecordedError) As(target any) bool {
	md := map[string]string{"operation": e.Name}
	if len(e.Datacenters) > 0 {
		md["datacenters"] = strings.Join(e.Datacenters, ",")
	}

	return errors.As(kiterrors.New(e.Name+" is not started: no copy of dcctl/op took it",
		errinfo.WithReason(errinfo.ReasonKVUnavailable), errinfo.WithMetadata(md)), target)
}

// NotInterruptedError is returned by [Engine.Resume] and [Engine.Abandon] for
// an operation that is not interrupted. It is the dcctl error
// OPERATION_NOT_INTERRUPTED with metadata operation and state.
type NotInterruptedError struct {
	Name  string
	State dcctlv1.Operation_State
}

func (e *NotInterruptedError) Error() string {
	return fmt.Sprintf("%s is %s, not interrupted", e.Name, e.State)
}

// As matches target against the dcctl error of e, like
// [coord.LockBusyError.As].
func (e *NotInterruptedError) As(target any) bool {
	return errors.As(kiterrors.New(e.Error(), errinfo.WithReason(errinfo.ReasonOperationNotInterrupted),
		errinfo.WithMetadata(map[string]string{"operation": e.Name, "state": e.State.String()})), target)
}

// EtagMismatchError is returned by [Engine.Resume] and [Engine.Abandon] when
// the operation changed since the caller read it: the etag of the request is
// not its etag. It is the dcctl error ETAG_MISMATCH with metadata operation
// and the current operation in the details.
type EtagMismatchError struct {
	// Current is the operation as it is now, with its etag.
	Current *dcctlv1.Operation
}

func (e *EtagMismatchError) Error() string {
	return e.Current.GetName() + " changed since it was read"
}

// As matches target against the dcctl error of e, like
// [coord.LockBusyError.As].
func (e *EtagMismatchError) As(target any) bool {
	return errors.As(kiterrors.New(e.Error(), errinfo.WithReason(errinfo.ReasonEtagMismatch),
		errinfo.WithMetadata(map[string]string{"operation": e.Current.GetName()}), errinfo.WithDetails(e.Current)), target)
}

// NotFoundError is returned by [Engine.Resume] and [Engine.Abandon] when no
// copy of dcctl/op holds the operation. It is the dcctl error
// OPERATION_NOT_FOUND when every copy was read, and KV_UNAVAILABLE otherwise,
// as the operation may be in a copy that did not answer.
type NotFoundError struct {
	Name string
	// Unreachable are the KVs whose copy was not read.
	Unreachable []string
}

func (e *NotFoundError) Error() string {
	if len(e.Unreachable) > 0 {
		return fmt.Sprintf("%s is not found in the copies of dcctl/op that answered", e.Name)
	}

	return e.Name + " is not found"
}

// As matches target against the dcctl error of e, like
// [coord.LockBusyError.As].
func (e *NotFoundError) As(target any) bool {
	if len(e.Unreachable) > 0 {
		return errors.As(errinfo.KVUnavailable(e.Error(), e.Unreachable), target)
	}

	return errors.As(kiterrors.New(e.Error(), errinfo.WithReason(errinfo.ReasonOperationNotFound),
		errinfo.WithMetadata(map[string]string{"operation": e.Name})), target)
}

// Interrupt returns err marked with [ErrInterrupt]; its text is that of err.
func Interrupt(err error) error { return &interruptError{err: err} }

type interruptError struct{ err error }

func (e *interruptError) Error() string { return e.err.Error() }

func (e *interruptError) Unwrap() []error { return []error{e.err, ErrInterrupt} }

// interrupting reports whether err leaves what the step changed unknown, or the
// decision to the operator, so the operation is interrupted instead of rolled back.
func interrupting(err error) bool {
	return errors.Is(err, ErrOutcomeUnknown) || errors.Is(err, ErrInterrupt) ||
		errors.Is(err, coord.ErrOutcomeUnknown) ||
		errors.Is(err, pgctl.ErrOutcomeUnknown) ||
		errors.Is(err, coord.ErrUndetermined) ||
		errors.Is(err, coord.ErrUncommitted) ||
		errors.Is(err, coord.ErrLockLost) ||
		errors.Is(err, errNotRecorded)
}

// operationError returns err as the error of an operation: the message, reason,
// id and metadata of the API error it carries, or its text when it carries
// none.
func operationError(err error) *dcctlv1.OperationError {
	st, ok := errinfo.Status(err)
	if !ok {
		return &dcctlv1.OperationError{Detail: truncate(err.Error())}
	}

	oe := &dcctlv1.OperationError{Detail: truncate(st.Message())}

	if info := errinfo.InfoOf(st.Err()); info != nil {
		oe.Reason, oe.Id, oe.Metadata = info.GetReason(), errinfo.Reason(info.GetReason()).ID(), info.GetMetadata()
	}

	return oe
}
