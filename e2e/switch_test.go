package e2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
)

// statusWait bounds how long the status takes to show a change.
const statusWait = time.Minute

// TestSwitchWarmStandby switches the active datacenter of warm_standby to the standby
// one and back through the API of a dcctl instance, on real Consul, Patroni and arbiter.
func TestSwitchWarmStandby(t *testing.T) {
	tp := newTopology(t, "dc_a", "dc_b")
	tp.up()

	a, b := tp.dcs[0], tp.dcs[1]
	api := tp.api(a)

	gen := tp.initialize(api, a)

	tp.switchTo(api, a, b, gen)
	tp.switchTo(api, b, a, gen+1)
}

func dcName(dc *datacenter) string { return "datacenters/" + dc.name }

// initialize creates the state with active as the active datacenter, gives it to the
// arbiter and returns its generation once every voter holds it.
func (tp *topology) initialize(api *dcctlAPI, active *datacenter) int64 {
	tp.t.Helper()

	init := &dcctlv1.InitializeDatacentersRequest{ActiveDatacenter: dcName(active), RequestId: uuid.NewString()}

	tp.waitOperation(api, tp.startOperation(func(ctx context.Context) (*dcctlv1.Operation, error) {
		return api.datacenters.InitializeDatacenters(ctx, init)
	}))

	arb := &dcctlv1.InitializeArbiterRequest{RequestId: uuid.NewString()}

	tp.waitOperation(api, tp.startOperation(func(ctx context.Context) (*dcctlv1.Operation, error) {
		return api.datacenters.InitializeArbiter(ctx, arb)
	}))

	var standby []*datacenter

	for _, dc := range tp.dcs {
		if dc != active {
			standby = append(standby, dc)
		}
	}

	return tp.waitRoles(api, active, standby...).GetGeneration()
}

// startOperation calls start until the operation starts. The first calls may fail the
// preflight while the instances still collect what they need, so start must carry a
// request_id that makes a repeated call return the operation it started.
func (tp *topology) startOperation(start func(context.Context) (*dcctlv1.Operation, error)) *dcctlv1.Operation {
	tp.t.Helper()

	var op *dcctlv1.Operation

	require.EventuallyWithT(tp.t, func(c *assert.CollectT) {
		ctx, cancel := context.WithTimeout(tp.t.Context(), 30*time.Second)
		defer cancel()

		got, err := start(ctx)
		if assert.NoError(c, err, "%s", violations(err)) {
			op = got
		}
	}, statusWait, time.Second)

	if op.GetName() != "" {
		tp.t.Logf("%s %s started", op.GetType(), op.GetName())
	}

	return op
}

// violations returns the failed preconditions err carries, as a refused preflight does.
func violations(err error) string {
	var out []string

	for _, d := range status.Convert(err).Details() {
		if pf, ok := d.(*errdetails.PreconditionFailure); ok {
			for _, v := range pf.GetViolations() {
				out = append(out, v.GetSubject()+": "+v.GetDescription())
			}
		}
	}

	return strings.Join(out, "; ")
}

// waitRoles waits until the status shows active as the active datacenter and standby as
// standby ones, every voter answering with the same valid record.
func (tp *topology) waitRoles(api *dcctlAPI, active *datacenter, standby ...*datacenter) *dcctlv1.Status {
	tp.t.Helper()

	return tp.waitStatus(api, statusWait, func(c *assert.CollectT, st *dcctlv1.Status) {
		assert.True(c, st.GetInitialized(), "initialized")
		assert.Equal(c, dcName(active), st.GetActiveDatacenter(), "active datacenter")

		states := make(map[string]dcctlv1.Datacenter_State, len(st.GetDatacenters()))
		for _, d := range st.GetDatacenters() {
			states[d.GetName()] = d.GetState()
		}

		assert.Equal(c, dcctlv1.Datacenter_ACTIVE.String(), states[dcName(active)].String(), "state of %s", active.name)

		for _, dc := range standby {
			assert.Equal(c, dcctlv1.Datacenter_STANDBY.String(), states[dcName(dc)].String(), "state of %s", dc.name)
		}

		assert.Len(c, st.GetVoters(), len(tp.dcs)+1, "a voter per datacenter and the arbiter")

		for _, v := range st.GetVoters() {
			assert.True(c, v.GetReachable() && v.GetValid(), "voter %s %s answers with a valid record", v.GetType(), v.GetDatacenter())
			assert.Equal(c, st.GetGeneration(), v.GetGeneration(), "generation of voter %s %s", v.GetType(), v.GetDatacenter())
			assert.Equal(c, dcName(active), v.GetActiveDatacenter(), "active datacenter of voter %s %s", v.GetType(), v.GetDatacenter())
		}
	})
}

// switchTo switches from the active datacenter from, at generation gen, to the standby
// datacenter to, and checks Patroni, the status and the journal after it.
func (tp *topology) switchTo(api *dcctlAPI, from, to *datacenter, gen int64) {
	t := tp.t
	t.Helper()
	t.Logf("switch from %s to %s", from.name, to.name)

	before := tp.waitRole(from, roleOf(patroniPrimary))

	preview := tp.startOperation(func(ctx context.Context) (*dcctlv1.Operation, error) {
		return api.datacenters.SwitchDatacenter(ctx, &dcctlv1.SwitchDatacenterRequest{Name: dcName(to), ValidateOnly: true})
	})
	require.Empty(t, preview.GetName(), "validate_only starts nothing")
	require.NotEmpty(t, preview.GetSteps(), "the preview has the plan")

	for _, c := range preview.GetChecks() {
		assert.NotEqual(t, dcctlv1.Check_FAIL.String(), c.GetResult().String(), "check %s: %s", c.GetId(), c.GetDetail())
	}

	op := tp.startOperation(func(ctx context.Context) (*dcctlv1.Operation, error) {
		return api.datacenters.SwitchDatacenter(ctx, &dcctlv1.SwitchDatacenterRequest{
			Name:      dcName(to),
			RequestId: uuid.NewString(),
		})
	})
	op = tp.waitOperation(api, op)
	assert.Equal(t, gen, op.GetPreviousGeneration())
	assert.Equal(t, gen+1, op.GetNewGeneration())

	after := tp.waitRole(to, roleOf(patroniPrimary))
	assert.Equal(t, before.Timeline+1, after.Timeline, "the promotion starts a new timeline")
	tp.waitRole(from, standbyOf(to))

	st := tp.waitRoles(api, to, from)
	assert.Equal(t, gen+1, st.GetGeneration())
	assert.Equal(t, dcName(to), st.GetEffectiveRecord().GetActiveDatacenter())
	assert.Equal(t, gen+1, st.GetEffectiveRecord().GetGeneration())

	tp.checkJournal(api, op)
}

// checkJournal requires the start and the successful end of op in the journal.
func (tp *topology) checkJournal(api *dcctlAPI, op *dcctlv1.Operation) {
	t := tp.t
	t.Helper()

	resp, err := api.journal.ListJournalEntries(t.Context(), &dcctlv1.ListJournalEntriesRequest{
		PageSize: 500,
		Filter:   `type = "OPERATION" AND operation = "` + op.GetName() + `"`,
	})
	require.NoError(t, err)

	events := make(map[string]*dcctlv1.JournalEntry)
	for _, e := range resp.GetJournalEntries() {
		events[e.GetParams().GetFields()["event"].GetStringValue()] = e
	}

	require.Contains(t, events, "start", "journal: %s", protojson.Format(resp))
	require.Contains(t, events, "end", "journal: %s", protojson.Format(resp))
	assert.Equal(t, dcctlv1.JournalEntry_OK.String(), events["end"].GetResult().String())
	assert.Equal(t, dcctlv1.Operation_SWITCH.String(), events["end"].GetOperationType().String())
}
