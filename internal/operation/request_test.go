package operation_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
	"github.com/webitel/webitel-dcctl/internal/operation"
)

// shownRecord is a payload as the status shows it when seen is set, held by voters.
func shownRecord(timeline int64, seen time.Time, voters ...string) *dcctlv1.StateRecord {
	r := &dcctlv1.StateRecord{
		Generation: 5, Revision: 1, ActiveDatacenter: "datacenters/dc_a", Operation: "operations/op5",
		PatroniTimeline: timeline,
	}

	if !seen.IsZero() {
		r.UpdateTime = timestamppb.New(seen)
	}

	for _, dc := range voters {
		r.Voters = append(r.Voters, &dcctlv1.VoterRef{Type: dcctlv1.VoterRef_DATACENTER, Datacenter: "datacenters/" + dc})
	}

	return r
}

// The update time and the voters of a record are what the status showed, not the
// payload: the stored request leaves them out wherever a record is.
func TestStoredRequest_stateRecords(t *testing.T) {
	seen := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		req  proto.Message
		want proto.Message
	}{
		{
			name: "choose",
			req: &dcctlv1.ChooseStateRecordRequest{
				Record:       shownRecord(6, seen, "dc_a"),
				Confirmation: &dcctlv1.Confirmation{DiscardedRecords: []*dcctlv1.StateRecord{shownRecord(7, seen, "dc_b")}},
				ValidateOnly: true,
			},
			want: &dcctlv1.ChooseStateRecordRequest{
				Record:       shownRecord(6, time.Time{}),
				Confirmation: &dcctlv1.Confirmation{DiscardedRecords: []*dcctlv1.StateRecord{shownRecord(7, time.Time{})}},
			},
		},
		{
			name: "reseed",
			req: &dcctlv1.ReseedVoterRequest{
				Name: "datacenters/dc_b", Confirmation: &dcctlv1.Confirmation{ReseedRecord: shownRecord(6, seen, "dc_a")},
			},
			want: &dcctlv1.ReseedVoterRequest{
				Name: "datacenters/dc_b", Confirmation: &dcctlv1.Confirmation{ReseedRecord: shownRecord(6, time.Time{})},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := proto.Clone(tt.req)

			got := operation.StoredRequest(tt.req)
			assert.True(t, proto.Equal(tt.want, got), "got %v", got)
			assert.True(t, proto.Equal(before, tt.req), "the request itself is left as it is")
		})
	}
}

// A retry with the same request_id after the voters of the records changed in the
// status replays the operation; another payload is another request.
func TestReplay_ignoresShownFieldsOfRecords(t *testing.T) {
	const id = "4b7f2a3c-9d1e-4c58-8a6b-1f2e3d4c5b6a"

	first := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	req := &dcctlv1.ChooseStateRecordRequest{
		Record:       shownRecord(6, first, "dc_a"),
		Confirmation: &dcctlv1.Confirmation{DiscardedRecords: []*dcctlv1.StateRecord{shownRecord(7, first, "dc_b")}},
		RequestId:    id,
	}

	op := &dcctlv1.Operation{
		Name: "operations/op1", Type: dcctlv1.Operation_CHOOSE_STATE_RECORD, State: dcctlv1.Operation_RUNNING, RequestId: id,
		Request: &dcctlv1.Operation_ChooseStateRecord{
			ChooseStateRecord: operation.StoredRequest(req).(*dcctlv1.ChooseStateRecordRequest), //nolint:forcetypeassert // the stored request of req
		},
	}
	view := coord.OpView{Copies: []coord.OpCopy{{Name: "dc_a", Status: coord.StatusPresent, Operation: op}}}

	later := first.Add(time.Minute)
	retry := &dcctlv1.ChooseStateRecordRequest{
		Record:       shownRecord(6, later, "dc_a", "dc_c"),
		Confirmation: &dcctlv1.Confirmation{DiscardedRecords: []*dcctlv1.StateRecord{shownRecord(7, later)}},
		RequestId:    id,
	}

	got, err := operation.Replay(view, id, retry)
	require.NoError(t, err)
	assert.Equal(t, "operations/op1", got.GetName())

	other := proto.CloneOf(retry)
	other.Record.PatroniTimeline = 8

	_, err = operation.Replay(view, id, other)
	assert.Equal(t, errinfo.ReasonRequestIDMismatch, errinfo.ReasonOf(err))
}
