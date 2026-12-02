package cli

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
)

func TestPrintStateRecords(t *testing.T) {
	forced := stateRecord(8, 0, "dc_b", "dc_b")
	forced.Forced = true
	forced.Operation = "operations/op3"

	// The voter of stretch is the Consul of the cluster: it has no datacenter.
	stretch := stateRecord(7, 1, "dc_a")
	stretch.Voters = []*dcctlv1.VoterRef{{Type: dcctlv1.VoterRef_DATACENTER}}

	tests := []struct {
		name   string
		status *dcctlv1.Status
		want   string
	}{
		{
			name: "settled",
			status: &dcctlv1.Status{
				Generation: 7, ActiveDatacenter: "datacenters/dc_a",
				EffectiveRecord: stateRecord(7, 1, "dc_a", "dc_a", "dc_b"),
			},
			want: "",
		},
		{
			name: "uncommitted",
			status: &dcctlv1.Status{
				Generation: 7, ActiveDatacenter: "datacenters/dc_a",
				EffectiveRecord:    stateRecord(7, 1, "dc_a", "dc_a", "dc_b"),
				UncommittedRecords: []*dcctlv1.StateRecord{forced},
			},
			want: `
KIND         GENERATION/REVISION  ACTIVE  FORCED  OPERATION  VOTERS      UPDATED
effective    7/1                  dc_a    no      -          dc_a, dc_b  2026-11-23T09:15:00Z
uncommitted  8/0                  dc_b    yes     op3        dc_b        2026-11-23T09:15:00Z
`,
		},
		{
			name: "conflict",
			status: &dcctlv1.Status{
				ConflictRecords: []*dcctlv1.StateRecord{
					stateRecord(7, 0, "dc_a", "dc_a"),
					stateRecord(7, 0, "dc_b", "dc_b", "arbiter"),
				},
			},
			want: `
KIND      GENERATION/REVISION  ACTIVE  FORCED  OPERATION  VOTERS         UPDATED
conflict  7/0                  dc_a    no      -          dc_a           2026-11-23T09:15:00Z
conflict  7/0                  dc_b    no      -          dc_b, arbiter  2026-11-23T09:15:00Z
`,
		},
		{
			name: "payload_split",
			status: &dcctlv1.Status{
				Generation: 7, ActiveDatacenter: "datacenters/dc_a",
				PayloadSplitRecords: []*dcctlv1.StateRecord{
					stateRecord(7, 2, "dc_a", "dc_a"),
					stateRecord(7, 2, "dc_a", "dc_b", "arbiter"),
					stateRecord(6, 0, "dc_c", "dc_c"),
				},
			},
			want: `
KIND              GENERATION/REVISION  ACTIVE  FORCED  OPERATION  VOTERS         UPDATED
split, effective  7/2                  dc_a    no      -          dc_a           2026-11-23T09:15:00Z
split, effective  7/2                  dc_a    no      -          dc_b, arbiter  2026-11-23T09:15:00Z
split             6/0                  dc_c    no      -          dc_c           2026-11-23T09:15:00Z
`,
		},
		{
			name: "stretch",
			status: &dcctlv1.Status{
				Generation: 7, ActiveDatacenter: "datacenters/dc_a",
				UncommittedRecords: []*dcctlv1.StateRecord{stretch},
			},
			want: `
KIND         GENERATION/REVISION  ACTIVE  FORCED  OPERATION  VOTERS  UPDATED
uncommitted  7/1                  dc_a    no      -          consul  2026-11-23T09:15:00Z
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer

			printStateRecords(&buf, tt.status)

			assert.Equal(t, tt.want, buf.String())
		})
	}
}

func TestStatusStateRecords(t *testing.T) {
	e := newEnv(t)
	e.api.status = func(*dcctlv1.GetStatusRequest) (*dcctlv1.Status, error) { return splitStatus(), nil }

	res := e.run("status")
	require.Equal(t, ExitOK, res.code, res.stderr)
	golden(t, "status_records_table", res.stdout)
}
