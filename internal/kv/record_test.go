package kv_test

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/webitel/webitel-dcctl/internal/kv"
)

var update = flag.Bool("update", false, "rewrite golden files in testdata")

var (
	sampleState = kv.State{
		Generation:       8,
		Revision:         3,
		ActiveDatacenter: "dc_b",
		OpID:             "4f0c9a52-7d1e-4b8a-9f3c-2a6e5d7b1c08",
		Forced:           true,
		PatroniTimeline:  5,
		NeedsRecovery:    []string{"dc_a"},
		UpdatedAt:        time.Date(2026, 11, 23, 15, 30, 0, 0, time.UTC),
	}
	sampleLease = kv.Lease{
		Holder:     "dc_b",
		Generation: 8,
		Counter:    1042,
		Fencing:    false,
	}
)

func TestGolden(t *testing.T) {
	tests := []struct {
		name    string
		value   any
		decoded any
	}{
		{name: "state", value: &sampleState, decoded: &kv.State{}},
		{name: "state_minimal", value: &kv.State{
			Generation:       1,
			ActiveDatacenter: "dc_a",
			OpID:             "9e2b7c41-0a5d-4f6e-8b3a-1c4d2e5f6a70",
			PatroniTimeline:  1,
			UpdatedAt:        time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC),
		}, decoded: &kv.State{}},
		{name: "lease", value: &sampleLease, decoded: &kv.Lease{}},
		{name: "lock", value: &kv.Lock{
			Instance:   "dcctl-b1",
			Datacenter: "dc_b",
			Operation:  "4f0c9a52-7d1e-4b8a-9f3c-2a6e5d7b1c08",
		}, decoded: &kv.Lock{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join("testdata", tt.name+".json")

			got, err := json.MarshalIndent(tt.value, "", "  ")
			require.NoError(t, err)

			got = append(got, '\n')

			if *update {
				require.NoError(t, os.WriteFile(path, got, 0o600))
			}

			want, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, string(want), string(got))

			require.NoError(t, json.Unmarshal(want, tt.decoded))
			assert.Equal(t, tt.value, tt.decoded)
		})
	}
}

// A record written before revision existed reads as revision 0.
func TestDecodeWithoutRevision(t *testing.T) {
	var s kv.State

	require.NoError(t, json.Unmarshal([]byte(`{"generation":4,"active_datacenter":"dc_a","op_id":"op4"}`), &s))
	assert.Equal(t, kv.State{Generation: 4, ActiveDatacenter: "dc_a", OpID: "op4"}, s)
}

func TestDecodeIgnoresUnknownFields(t *testing.T) {
	tests := []struct {
		name    string
		want    any
		decoded any
	}{
		{name: "state_unknown_fields", want: &sampleState, decoded: &kv.State{}},
		{name: "lease_unknown_fields", want: &sampleLease, decoded: &kv.Lease{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("testdata", tt.name+".json"))
			require.NoError(t, err)

			require.NoError(t, json.Unmarshal(data, tt.decoded))
			assert.Equal(t, tt.want, tt.decoded)
		})
	}
}

func TestEncodeState(t *testing.T) {
	s := kv.State{
		Generation:       9,
		Revision:         2,
		ActiveDatacenter: "dc_b",
		OpID:             "op9",
		PatroniTimeline:  6,
		UpdatedAt:        time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC),
	}

	plain, err := json.Marshal(s)
	require.NoError(t, err)

	tests := []struct {
		name string
		prev string
		want string
	}{
		{name: "no_prev", want: string(plain)},
		{
			name: "keeps_unknown",
			prev: `{"generation":9,"revision":1,"active_datacenter":"dc_b","witness":"arbiter","quorum":{"voters":3}}`,
			want: string(plain[:len(plain)-1]) + `,"quorum":{"voters":3},"witness":"arbiter"}`,
		},
		{
			// encoding/json matches field names without case, so a kept
			// "Generation" would replace the generation of s when read.
			name: "known_field_in_other_case",
			prev: `{"Generation":12,"OP_ID":"op12","witness":"arbiter"}`,
			want: string(plain[:len(plain)-1]) + `,"witness":"arbiter"}`,
		},
		{
			name: "known_field_left_out_of_s",
			prev: `{"generation":9,"active_datacenter":"dc_b","needs_recovery":["dc_a"]}`,
			want: string(plain),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := kv.EncodeState(s, []byte(tt.prev))
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(got))
		})
	}
}

func TestEncodeStatePrevNotObject(t *testing.T) {
	for _, prev := range []string{`[1]`, `{`, `null`} {
		_, err := kv.EncodeState(kv.State{Generation: 1, ActiveDatacenter: "dc_a"}, []byte(prev))
		require.Error(t, err, prev)
	}
}

func TestSamePayload(t *testing.T) {
	tests := []struct {
		name   string
		change func(s *kv.State)
		want   bool
	}{
		{name: "updated_at_ignored", change: func(s *kv.State) { s.UpdatedAt = s.UpdatedAt.Add(time.Hour) }, want: true},
		{name: "revision", change: func(s *kv.State) { s.Revision++ }},
		{name: "op_id", change: func(s *kv.State) { s.OpID = "other" }},
		{name: "forced", change: func(s *kv.State) { s.Forced = false }},
		{name: "timeline", change: func(s *kv.State) { s.PatroniTimeline++ }},
		{name: "needs_recovery", change: func(s *kv.State) { s.NeedsRecovery = nil }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := sampleState
			tt.change(&s)
			assert.Equal(t, tt.want, kv.SamePayload(sampleState, s))
		})
	}
}

func TestSamePayloads(t *testing.T) {
	other := sampleState
	other.PatroniTimeline = 9

	tests := []struct {
		name string
		a, b []kv.State
		want bool
	}{
		{name: "empty", want: true},
		{name: "any_order", a: []kv.State{sampleState, other}, b: []kv.State{other, sampleState}, want: true},
		{name: "missing", a: []kv.State{sampleState, other}, b: []kv.State{other}},
		{name: "twice_against_once", a: []kv.State{sampleState, sampleState}, b: []kv.State{sampleState, other}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, kv.SamePayloads(tt.a, tt.b))
		})
	}
}
