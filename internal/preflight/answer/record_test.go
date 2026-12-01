package answer_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/preflight/answer"
)

// A payload goes to the API by resource names and back by IDs; what the status shows
// besides it, the update time and the voters, is not part of it.
func TestStateRecord(t *testing.T) {
	s := kv.State{Generation: 5, Revision: 1, ActiveDatacenter: "dc_a", OpID: "op5", Forced: true, PatroniTimeline: 6, NeedsRecovery: []string{"dc_b"}}
	want := &dcctlv1.StateRecord{
		Generation: 5, Revision: 1, ActiveDatacenter: "datacenters/dc_a", Operation: "operations/op5", Forced: true,
		PatroniTimeline: 6, NeedsRecoveryDatacenters: []string{"datacenters/dc_b"},
	}

	got := answer.StateRecord(s)
	assert.True(t, proto.Equal(want, got), "StateRecord() = %v; want %v", got, want)

	got.UpdateTime = timestamppb.Now()
	got.Voters = []*dcctlv1.VoterRef{{Type: dcctlv1.VoterRef_ARBITER}}
	assert.Equal(t, s, answer.StateOf(got))

	empty := answer.StateRecord(kv.State{Generation: 1})
	assert.Empty(t, empty.GetOperation())
	assert.Empty(t, empty.GetActiveDatacenter())
}
