package coord_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/kv"
)

func TestPayloads(t *testing.T) {
	g9 := kv.State{Generation: 9, Revision: 1, ActiveDatacenter: "dc_c", OpID: "op9"}
	recovering := g9
	recovering.NeedsRecovery = []string{"dc_a"}
	behind := g9
	behind.Revision = 0

	v := coord.Evaluate([]coord.VoterState{
		present(t, "dc_a", coord.KindKV, behind),
		present(t, "dc_b", coord.KindKV, g9),
		present(t, "dc_c", coord.KindKV, recovering),
		present(t, coord.ArbiterName, coord.KindArbiter, g9),
		kvAt(t, "dc_d", 8, "dc_a"),
	})
	require.NotNil(t, v.Effective)

	want := []coord.Payload{
		{State: g9, Voters: []string{"dc_b", coord.ArbiterName}, Members: []int{1, 3}},
		{State: recovering, Voters: []string{"dc_c"}, Members: []int{2}},
	}
	assert.Equal(t, want, coord.Payloads(v, *v.Effective), "a voter at another revision or of another record is left out")
}

func TestSplits(t *testing.T) {
	g9 := kv.State{Generation: 9, Revision: 1, ActiveDatacenter: "dc_c", OpID: "op9"}
	recovering := g9
	recovering.NeedsRecovery = []string{"dc_a"}

	forcedA := kv.State{Generation: 9, Revision: 1, ActiveDatacenter: "dc_a", OpID: "opA", Forced: true}
	forcedARecovering := forcedA
	forcedARecovering.NeedsRecovery = []string{"dc_b"}
	forcedB := kv.State{Generation: 9, ActiveDatacenter: "dc_b", OpID: "opB", Forced: true}

	tests := []struct {
		name   string
		voters []coord.VoterState
		want   []coord.Payload
	}{
		{
			name: "settled",
			voters: []coord.VoterState{
				present(t, "dc_a", coord.KindKV, g9),
				present(t, "dc_b", coord.KindKV, g9),
				present(t, "dc_c", coord.KindKV, recovering),
			},
		},
		{
			name: "effective",
			voters: []coord.VoterState{
				kvAt(t, "dc_a", 8, "dc_a"),
				present(t, "dc_b", coord.KindKV, g9),
				present(t, "dc_c", coord.KindKV, recovering),
			},
			want: []coord.Payload{
				{State: g9, Voters: []string{"dc_b"}, Members: []int{1}},
				{State: recovering, Voters: []string{"dc_c"}, Members: []int{2}},
			},
		},
		{
			name: "conflict_side",
			voters: []coord.VoterState{
				present(t, "dc_a", coord.KindKV, forcedA),
				present(t, coord.ArbiterName, coord.KindArbiter, forcedARecovering),
				present(t, "dc_b", coord.KindKV, forcedB),
			},
			want: []coord.Payload{
				{State: forcedA, Voters: []string{"dc_a"}, Members: []int{0}},
				{State: forcedARecovering, Voters: []string{coord.ArbiterName}, Members: []int{1}},
			},
		},
		{
			name: "undetermined",
			voters: []coord.VoterState{
				present(t, "dc_a", coord.KindKV, g9),
				present(t, "dc_b", coord.KindKV, recovering),
				down("dc_c", coord.KindKV),
				down("dc_d", coord.KindKV),
				kvAt(t, "dc_e", 8, "dc_a"),
			},
			want: []coord.Payload{
				{State: g9, Voters: []string{"dc_a"}, Members: []int{0}},
				{State: recovering, Voters: []string{"dc_b"}, Members: []int{1}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, coord.Splits(coord.Evaluate(tt.voters)))
		})
	}
}
