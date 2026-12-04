// Package check is the result of a dcctl check: what preflight evaluates before an
// action, what verify reports and what the informational checks of the status show.
// It maps one to one to webitel.dcctl.v1.Check.
package check

import "github.com/webitel/webitel-dcctl/internal/kv"

// ID is the stable identifier of a check.
type ID string

// Result is the result of a check.
type Result string

const (
	Pass Result = "pass"
	// Fail is a condition that does not hold, or that cannot be told because its source
	// does not answer.
	Fail Result = "fail"
	// Warn is a condition that does not hold without blocking the action: the result of
	// every failure of a check with [WarnOnly].
	Warn Result = "warn"
	// Skip is a check that does not apply to the situation.
	Skip Result = "skip"
)

// Effect is what a failed check does to the action.
type Effect string

const (
	// EffectNone is the effect of informational and verify checks.
	EffectNone Effect = ""
	// Block rejects the action.
	Block Effect = "block"
	// WarnOnly reports the failure as [Warn].
	WarnOnly Effect = "warn"
	// Confirm requires the confirmation named by [Check.Confirmation].
	Confirm Effect = "confirm"
)

// Confirmation is the field of the confirmation that accepts a failed check.
type Confirmation string

const (
	// ConfirmIsolation states that the old primary is isolated.
	ConfirmIsolation Confirmation = "isolation"
	// ConfirmNotMaxLSN accepts a failover target without the largest received LSN.
	ConfirmNotMaxLSN Confirmation = "not_max_lsn"
	// ConfirmMaxDiscardBytes bounds the WAL the operator agrees to discard; the amount a
	// check needs covered is its [Check.DiscardBytes].
	ConfirmMaxDiscardBytes Confirmation = "max_discard_bytes"
	// ConfirmDiscardedRecords lists the payloads a choice of one payload of a split
	// discards; they must be the [Check.Records] of the check, exactly.
	ConfirmDiscardedRecords Confirmation = "discarded_records"
	// ConfirmReseedRecord names the record a reseed copies; it must be the only one of
	// [Check.Records] of the check.
	ConfirmReseedRecord Confirmation = "reseed_record"
	// ConfirmLostVoters names the voters the operator confirms as lost; they must be
	// the [Check.LostVoters] of the check, exactly.
	ConfirmLostVoters Confirmation = "lost_voters"
	// ConfirmUnreadOperationCopies names the datacenters whose copy of dcctl/op the
	// operator confirms as not read; they must be the [Check.UnreadCopies] of the check,
	// exactly.
	ConfirmUnreadOperationCopies Confirmation = "unread_operation_copies"
)

// Voter is a voter as a confirmation names it: the arbiter, or the Consul KV of
// Datacenter, empty for the one Consul of stretch.
type Voter struct {
	Arbiter    bool
	Datacenter string
}

// Check is the result of one check. It maps one to one to the API message.
type Check struct {
	ID     ID
	Result Result
	Effect Effect
	// Confirmation is set when Effect is [Confirm].
	Confirmation Confirmation
	// Datacenter is the datacenter the check is about, when it is about one.
	Datacenter string
	Detail     string
	// Facts are the data the result is based on. They hold only what
	// google.protobuf.Struct takes: strings, booleans, ints, maps of them and []any.
	Facts map[string]any
	// DiscardBytes is the WAL a failed [ConfirmMaxDiscardBytes] check would discard; nil
	// when the amount is not known, which no bound covers. The facts show it too.
	DiscardBytes *int64
	// Records are the payloads a failed [ConfirmDiscardedRecords] or [ConfirmReseedRecord]
	// check needs confirmed, compared by [kv.SamePayload]; such a check without them
	// cannot be confirmed. The facts show them too.
	Records []kv.State
	// LostVoters are the voters a failed [ConfirmLostVoters] check needs confirmed as
	// lost; such a check without them cannot be confirmed. The facts show them too.
	LostVoters []Voter
	// UnreadCopies are the datacenters whose copy of dcctl/op a failed
	// [ConfirmUnreadOperationCopies] check needs confirmed as not read; such a check
	// without them cannot be confirmed. The facts show them too.
	UnreadCopies []string
}
