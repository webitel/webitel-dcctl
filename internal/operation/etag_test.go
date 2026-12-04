package operation_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/operation"
)

// storedOp is an interrupted switch with the fields a stored operation has:
// checks with facts, an empty confirmation, an error and the request.
func storedOp(t *testing.T) *dcctlv1.Operation {
	t.Helper()

	facts, err := structpb.NewStruct(map[string]any{"lag_bytes": 0, "limit_bytes": 1048576, "unreachable": []any{}})
	require.NoError(t, err)

	op := interruptedOp("op1", 7)
	op.CreateTime = timestamppb.New(time.Date(2026, 11, 23, 10, 15, 1, 123456789, time.UTC))
	op.UpdateTime = timestamppb.New(time.Date(2026, 11, 23, 10, 15, 4, 0, time.UTC))
	op.Confirmation = &dcctlv1.Confirmation{}
	op.Checks = []*dcctlv1.Check{{Id: "patroni.target_lag", Result: dcctlv1.Check_PASS, Facts: facts}}
	op.Error = &dcctlv1.OperationError{Reason: "LOCK_BUSY", Detail: "lock lost", Metadata: map[string]string{"b": "2", "a": "1"}}
	op.RequestId = "6f1c2b9e-8d4a-4f3b-9c2e-1a7d5e3f9b40"
	op.Request = &dcctlv1.Operation_SwitchDatacenter{SwitchDatacenter: &dcctlv1.SwitchDatacenterRequest{Name: "datacenters/dc_b"}}

	return op
}

func TestEtag(t *testing.T) {
	op := storedOp(t)
	etag := operation.Etag(op)

	assert.Regexp(t, `^[A-Za-z0-9_-]{16}$`, etag)
	assert.Equal(t, etag, operation.Etag(op), "the same operation")
	assert.Equal(t, etag, operation.Etag(proto.CloneOf(op)), "the same content")
}

// The operation an engine holds in memory has the etag of its copy read back
// from a KV.
func TestEtagOfReadBack(t *testing.T) {
	op := storedOp(t)

	stored, err := kv.EncodeProto(op)
	require.NoError(t, err)

	read := new(dcctlv1.Operation)
	require.NoError(t, kv.DecodeProto(stored, read))

	assert.Equal(t, operation.Etag(op), operation.Etag(read))
}

func TestEtagChangesWithEveryStoredChange(t *testing.T) {
	tests := []struct {
		name   string
		change func(op *dcctlv1.Operation)
	}{
		{"state", func(op *dcctlv1.Operation) { op.State = dcctlv1.Operation_RUNNING }},
		{"revision", func(op *dcctlv1.Operation) { op.Revision++ }},
		{"update_time", func(op *dcctlv1.Operation) {
			op.UpdateTime = timestamppb.New(op.GetUpdateTime().AsTime().Add(time.Nanosecond))
		}},
		{"end_time", func(op *dcctlv1.Operation) { op.EndTime = op.GetUpdateTime() }},
		{"leader", func(op *dcctlv1.Operation) { op.Leader.Node = "node-b" }},
		{"mode", func(op *dcctlv1.Operation) { op.Mode = dcctlv1.Operation_FORCED }},
		{"confirmation", func(op *dcctlv1.Operation) { op.Confirmation.Isolation = true }},
		{"error", func(op *dcctlv1.Operation) { op.Error = nil }},
		{"step_state", func(op *dcctlv1.Operation) { op.Steps[1].State = dcctlv1.Operation_Step_RUNNING }},
		{"step_detail", func(op *dcctlv1.Operation) { op.Steps[1].Detail = "demoting" }},
		{"step_warning", func(op *dcctlv1.Operation) { op.Steps[0].Warnings = append(op.Steps[0].Warnings, "slow") }},
		{"step_rollback", func(op *dcctlv1.Operation) { op.Steps[0].Rollback = dcctlv1.Operation_Step_ROLLBACK_DONE }},
		{"check_fact", func(op *dcctlv1.Operation) {
			op.Checks[0].Facts.Fields["lag_bytes"] = structpb.NewNumberValue(1)
		}},
		{"warning", func(op *dcctlv1.Operation) { op.Warnings = []string{"apps left without a redirect"} }},
	}

	base := storedOp(t)
	etag := operation.Etag(base)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			changed := proto.CloneOf(base)
			tt.change(changed)

			assert.NotEqual(t, etag, operation.Etag(changed))
		})
	}
}

func TestEtagIgnoresWhatIsNotStored(t *testing.T) {
	op := storedOp(t)
	etag := operation.Etag(op)

	t.Run("etag", func(t *testing.T) {
		withEtag := proto.CloneOf(op)
		withEtag.Etag = "Yt3mQ0bX9kLw2fRa"

		assert.Equal(t, etag, operation.Etag(withEtag))
	})

	// A newer dcctl keeps fields this one does not know in the copy, and the
	// JSON of a copy may differ in spacing and order.
	t.Run("unknown_fields_and_layout", func(t *testing.T) {
		stored, err := kv.EncodeProto(op)
		require.NoError(t, err)

		var fields map[string]any
		require.NoError(t, json.Unmarshal(stored, &fields))

		fields["added_later"] = map[string]any{"value": 1}

		raw, err := json.MarshalIndent(fields, "", "\t")
		require.NoError(t, err)

		read := new(dcctlv1.Operation)
		require.NoError(t, kv.DecodeProto(raw, read))

		assert.Equal(t, etag, operation.Etag(read))
	})
}

// Copies of one change in KVs with different indexes have one etag.
func TestEtagOfCopies(t *testing.T) {
	w := newWorld(t)
	op := storedOp(t)

	w.consuls["dc_a"].setOp(t, runningOp("op1", 6))
	w.consuls["dc_a"].setOp(t, op)
	w.consuls["dc_b"].setOp(t, op)

	ops, err := coord.NewOpStore(w.kvs(), 3*time.Second, quietLog())
	require.NoError(t, err)

	view, err := ops.Read(t.Context())
	require.NoError(t, err)
	require.Len(t, view.Copies, 2)

	a, b := view.Copies[0], view.Copies[1]
	require.Equal(t, coord.StatusPresent, a.Status)
	require.Equal(t, coord.StatusPresent, b.Status)
	assert.NotEqual(t, a.Version, b.Version, "the KVs keep the copies at different indexes")
	assert.Equal(t, operation.Etag(a.Operation), operation.Etag(b.Operation))
	assert.Equal(t, operation.Etag(op), operation.Etag(a.Operation))
}

func TestCurrent(t *testing.T) {
	present := func(name string, op *dcctlv1.Operation) coord.OpCopy {
		return coord.OpCopy{Name: name, Status: coord.StatusPresent, Operation: op}
	}

	abandoned := interruptedOp("op1", 4)
	abandoned.State = dcctlv1.Operation_ABANDONED

	tests := []struct {
		name   string
		copies []coord.OpCopy
		want   *dcctlv1.Operation
	}{
		{
			name:   "highest_revision",
			copies: []coord.OpCopy{present("dc_a", interruptedOp("op1", 3)), present("dc_b", interruptedOp("op1", 9))},
			want:   interruptedOp("op1", 9),
		},
		{
			name:   "finished",
			copies: []coord.OpCopy{present("dc_a", interruptedOp("op1", 5)), present("dc_b", abandoned)},
			want:   abandoned,
		},
		{
			name:   "other_operation",
			copies: []coord.OpCopy{present("dc_a", interruptedOp("op2", 5)), {Name: "dc_b", Status: coord.StatusUnreachable}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := operation.Current(coord.OpView{Copies: tt.copies}, "operations/op1")

			if tt.want == nil {
				assert.Nil(t, got)

				return
			}

			require.NotNil(t, got)
			assert.Equal(t, tt.want.GetRevision(), got.GetRevision())
			assert.Equal(t, tt.want.GetState(), got.GetState())
		})
	}
}

func TestCheckEtag(t *testing.T) {
	op := storedOp(t)
	etag := operation.Etag(op)

	require.NoError(t, operation.CheckEtag(op, etag))

	for _, stale := range []string{"", "Yt3mQ0bX9kLw2fRa"} {
		err := operation.CheckEtag(op, stale)

		var mismatch *operation.EtagMismatchError
		require.ErrorAs(t, err, &mismatch, "etag %q", stale)
		assert.Equal(t, etag, mismatch.Current.GetEtag())
		assert.Empty(t, op.GetEtag(), "the operation checked is not changed")

		st := statusOf(err)
		assert.Equal(t, codes.Aborted, st.Code())
		assert.Equal(t, "ETAG_MISMATCH", reasonOf(err))
		assert.Equal(t, "operations/op1 changed since it was read", st.Message())

		details := st.Details()
		require.Len(t, details, 2, "ErrorInfo and the operation")

		current, ok := details[1].(*dcctlv1.Operation)
		require.True(t, ok, "detail %T", details[1])

		want := proto.CloneOf(op)
		want.Etag = etag
		assert.True(t, proto.Equal(want, current), "detail %v", current)
	}
}
