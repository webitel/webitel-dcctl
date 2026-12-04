package operation_test

import (
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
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

func TestEtagChangesWithItsFields(t *testing.T) {
	tests := []struct {
		name   string
		change func(op *dcctlv1.Operation)
	}{
		{"name", func(op *dcctlv1.Operation) { op.Name = "operations/op2" }},
		{"revision", func(op *dcctlv1.Operation) { op.Revision++ }},
		{"update_time", func(op *dcctlv1.Operation) {
			op.UpdateTime = timestamppb.New(op.GetUpdateTime().AsTime().Add(time.Nanosecond))
		}},
		{"state", func(op *dcctlv1.Operation) { op.State = dcctlv1.Operation_RUNNING }},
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

// Every save gives the operation the next revision, so every change the
// engine writes has another etag, and the operation as written has the etag
// of its copies.
func TestEtagChangesWithEverySave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		e := w.engine(self)
		stop := start(t, e)

		defer stop()

		synctest.Wait()

		sub := e.Subscribe("")
		defer sub.Close()

		var tr trace

		first, err := e.Start(t.Context(), switchPlan(
			tr.step(dcctlv1.Operation_Step_APPS_STOP, "stop", nil),
			tr.step(dcctlv1.Operation_Step_PATRONI_DEMOTE, "demote", nil),
		))
		require.NoError(t, err)

		synctest.Wait()

		seen := map[string]int64{}

		var last *dcctlv1.Operation

		for len(sub.C()) > 0 {
			op := <-sub.C()
			etag := operation.Etag(op)

			rev, dup := seen[etag]
			assert.False(t, dup, "revision %d has the etag of revision %d", op.GetRevision(), rev)

			seen[etag], last = op.GetRevision(), op
		}

		require.NotNil(t, last)
		assert.Greater(t, len(seen), 3, "the start, the steps and the end")
		assert.Contains(t, seen, operation.Etag(first))
		assert.Equal(t, dcctlv1.Operation_SUCCEEDED, last.GetState())
		assert.Equal(t, w.etag(strings.TrimPrefix(first.GetName(), "operations/")), operation.Etag(last))
	})
}

func TestEtagIgnoresOtherFields(t *testing.T) {
	op := storedOp(t)
	etag := operation.Etag(op)

	tests := []struct {
		name   string
		change func(op *dcctlv1.Operation)
	}{
		{"etag", func(op *dcctlv1.Operation) { op.Etag = "Yt3mQ0bX9kLw2fRa" }},
		{"step", func(op *dcctlv1.Operation) { op.Steps[1].Detail = "demoting" }},
		{"check", func(op *dcctlv1.Operation) { op.Checks[0].Facts.Fields["lag_bytes"] = structpb.NewNumberValue(1) }},
		{"confirmation", func(op *dcctlv1.Operation) { op.Confirmation.Isolation = true }},
		{"leader", func(op *dcctlv1.Operation) { op.Leader.Node = "node-b" }},
		{"error", func(op *dcctlv1.Operation) { op.Error = nil }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			changed := proto.CloneOf(op)
			tt.change(changed)

			assert.Equal(t, etag, operation.Etag(changed))
		})
	}

	// A newer dcctl keeps fields this one does not know in the copy.
	t.Run("unknown_fields", func(t *testing.T) {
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

func TestCheckEtagIn(t *testing.T) {
	present := func(name string, op *dcctlv1.Operation) coord.OpCopy {
		return coord.OpCopy{Name: name, Status: coord.StatusPresent, Operation: op}
	}

	behind, ahead := interruptedOp("op1", 3), interruptedOp("op1", 9)
	view := coord.OpView{Copies: []coord.OpCopy{present("dc_a", behind), present("dc_b", ahead)}}

	require.NoError(t, operation.CheckEtagIn(view, "operations/op1", operation.Etag(ahead)))
	require.NoError(t, operation.CheckEtagIn(view, "operations/op2", "Yt3mQ0bX9kLw2fRa"), "no copy holds it")

	var mismatch *operation.EtagMismatchError
	require.ErrorAs(t, operation.CheckEtagIn(view, "operations/op1", operation.Etag(behind)), &mismatch)
	assert.Equal(t, int64(9), mismatch.Current.GetRevision())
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
