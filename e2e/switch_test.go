package e2e

import (
	"context"
	"fmt"
	"slices"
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

// statusWait bounds how long the status and the journal take to show a change.
const statusWait = time.Minute

// TestSwitchWarmStandby switches the active datacenter of warm_standby to the standby
// one and back through the API of a dcctl instance, on real Consul, Patroni, Nomad and
// arbiter.
func TestSwitchWarmStandby(t *testing.T) {
	tp := newTopology(t, "dc_a", "dc_b")
	tp.up(t)

	a, b := tp.dcs[0], tp.dcs[1]
	apis := []*dcctlAPI{tp.api(t, a), tp.api(t, b)}

	gen := tp.initialize(t, apis, a)

	tp.switchTo(t, apis, a, b, gen)
	tp.switchTo(t, apis, b, a, gen+1)
}

func dcName(dc *datacenter) string { return "datacenters/" + dc.name }

// initialize creates the state with active as the active datacenter and returns its
// generation once every voter, the arbiter included, holds it, as every instance of apis
// shows. The actions go to the first one, which then refuses to initialize the arbiter
// again.
func (tp *topology) initialize(t *testing.T, apis []*dcctlAPI, active *datacenter) int64 {
	t.Helper()

	api := apis[0]
	init := &dcctlv1.InitializeDatacentersRequest{ActiveDatacenter: dcName(active), RequestId: uuid.NewString()}

	waitOperation(t, api, startOperation(t, func(ctx context.Context) (*dcctlv1.Operation, error) {
		return api.datacenters.InitializeDatacenters(ctx, init)
	}))

	var standby []*datacenter

	for _, dc := range tp.dcs {
		if dc != active {
			standby = append(standby, dc)
		}
	}

	st := tp.waitRoles(t, apis, active, standby...)

	voters := int32(len(tp.dcs) + 1)
	assert.Equal(t, voters, st.GetQuorum().GetReachableCount(), "every voter votes")
	assert.Equal(t, voters, st.GetQuorum().GetTotalCount())

	for _, a := range st.GetAlarms() {
		assert.NotEqual(t, dcctlv1.Status_Alarm_ARBITER_UNINITIALIZED.String(), a.GetType().String(), "alarm: %s", a.GetDetail())
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	_, err := api.datacenters.InitializeArbiter(ctx, &dcctlv1.InitializeArbiterRequest{ValidateOnly: true})
	require.Error(t, err, "the arbiter holds the state already")
	assert.Contains(t, violations(err), "arbiter.empty")

	return st.GetGeneration()
}

// startOperation calls start until the operation starts. The first calls may fail the
// preflight while the instances still collect what they need, so start must send one
// request, with a request_id when it starts an operation, which a repeated call
// replays.
func startOperation(t *testing.T, start func(context.Context) (*dcctlv1.Operation, error)) *dcctlv1.Operation {
	t.Helper()

	var op *dcctlv1.Operation

	retry(t, func(ctx context.Context) error {
		got, err := start(ctx)
		if err != nil {
			return refused(err)
		}

		op = got

		return nil
	})

	if op.GetName() != "" {
		t.Logf("%s %s started", op.GetType(), op.GetName())
	}

	return op
}

// retry calls try, each time with a context of its own, every second until it succeeds
// or statusWait passes, and then fails the test with its last error. try runs in the
// test goroutine: it may fail the test at once.
func retry(t *testing.T, try func(ctx context.Context) error) {
	t.Helper()

	deadline := time.After(within(t, statusWait))

	for {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		err := try(ctx)

		cancel()

		if err == nil {
			return
		}

		select {
		case <-deadline:
			require.NoError(t, err)

			return
		case <-time.After(time.Second):
		}
	}
}

// refused adds to err the failed preconditions it carries.
func refused(err error) error {
	if v := violations(err); v != "" {
		return fmt.Errorf("%w: %s", err, v)
	}

	return err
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

// waitRoles waits until every instance of apis shows active as the active datacenter
// and standby as standby ones, every voter answering with the same valid record, and
// returns the status of the last instance.
func (tp *topology) waitRoles(t *testing.T, apis []*dcctlAPI, active *datacenter, standby ...*datacenter) *dcctlv1.Status {
	t.Helper()

	var last *dcctlv1.Status

	for _, api := range apis {
		last = waitStatus(t, api, statusWait, func(c *assert.CollectT, st *dcctlv1.Status) {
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

	return last
}

// switchTo switches from the active datacenter from, at generation gen, to the standby
// datacenter to, through the first instance of apis, and checks it as [checkSwitch]
// does.
func (tp *topology) switchTo(t *testing.T, apis []*dcctlAPI, from, to *datacenter, gen int64) {
	t.Helper()
	t.Logf("switch from %s to %s", from.name, to.name)

	api := apis[0]
	before := tp.waitRole(t, from, roleOf(patroniPrimary))
	marker := writeMarker(t, from)

	preview := startOperation(t, func(ctx context.Context) (*dcctlv1.Operation, error) {
		return api.datacenters.SwitchDatacenter(ctx, &dcctlv1.SwitchDatacenterRequest{Name: dcName(to), ValidateOnly: true})
	})
	require.Empty(t, preview.GetName(), "validate_only starts nothing")
	require.NotEmpty(t, preview.GetSteps(), "the preview has the plan")

	for _, c := range preview.GetChecks() {
		assert.NotEqual(t, dcctlv1.Check_FAIL.String(), c.GetResult().String(), "check %s: %s", c.GetId(), c.GetDetail())
	}

	req := &dcctlv1.SwitchDatacenterRequest{Name: dcName(to), RequestId: uuid.NewString()}
	op := waitOperation(t, api, startOperation(t, func(ctx context.Context) (*dcctlv1.Operation, error) {
		return api.datacenters.SwitchDatacenter(ctx, req)
	}))

	tp.checkSwitch(t, apis, from, to, gen, before, marker, op, dcctlv1.JournalEntry_OK)
}

// writeMarker writes a new row on the primary of dc and returns it.
func writeMarker(t *testing.T, dc *datacenter) string {
	t.Helper()

	marker := uuid.NewString()
	psql(t, dc, "CREATE TABLE IF NOT EXISTS e2e_marker (v text PRIMARY KEY); INSERT INTO e2e_marker VALUES ('"+marker+"')")

	return marker
}

// hasMarker reports whether the member of dc holds the row marker.
func hasMarker(t *testing.T, dc *datacenter, marker string) bool {
	t.Helper()

	return psql(t, dc, "SELECT count(*) FROM e2e_marker WHERE v = '"+marker+"'") == "1"
}

// checkSwitch checks the operation op that switched from the datacenter from, at
// generation gen and with its primary in the state before, to the datacenter to: it
// succeeded step by step, with no warning when want is OK, the row marker written on
// from is on to, and Patroni, Nomad, the status and the verify checks of every instance
// of apis and the journal, with the result want, show the switch.
func (tp *topology) checkSwitch(t *testing.T, apis []*dcctlAPI, from, to *datacenter, gen int64, before patroniState, marker string,
	op *dcctlv1.Operation, want dcctlv1.JournalEntry_Result,
) {
	t.Helper()

	assert.Equal(t, gen, op.GetPreviousGeneration())
	assert.Equal(t, gen+1, op.GetNewGeneration())

	if want == dcctlv1.JournalEntry_OK {
		assert.Empty(t, warningsOf(op), "warnings of %s", op.GetName())
	}

	for _, st := range op.GetSteps() {
		assert.Equal(t, dcctlv1.Operation_Step_SUCCEEDED.String(), st.GetState().String(),
			"step %d %s %s: %s", st.GetIndex(), st.GetType(), st.GetDatacenter(), st.GetDetail())
	}

	after := tp.waitRole(t, to, roleOf(patroniPrimary))
	assert.Equal(t, before.Timeline+1, after.Timeline, "the promotion starts a new timeline")
	tp.waitRole(t, from, standbyOf(to))
	assert.True(t, hasMarker(t, to, marker), "the row written on %s", from.name)

	checkApps(t, from, to)

	st := tp.waitRoles(t, apis, to, from)
	assert.Equal(t, gen+1, st.GetGeneration())
	assert.Equal(t, dcName(to), st.GetEffectiveRecord().GetActiveDatacenter())
	assert.Equal(t, gen+1, st.GetEffectiveRecord().GetGeneration())

	checkVerify(t, apis)
	checkJournal(t, apis[0], op, want)
}

// checkVerify waits for every verify check of every instance of apis to pass.
func checkVerify(t *testing.T, apis []*dcctlAPI) {
	t.Helper()

	for _, api := range apis {
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			resp, err := api.status.VerifyStatus(t.Context(), &dcctlv1.VerifyStatusRequest{})
			if !assert.NoError(c, err) || !assert.NotEmpty(c, resp.GetChecks()) {
				return
			}

			for _, ch := range resp.GetChecks() {
				assert.Equal(c, dcctlv1.Check_PASS.String(), ch.GetResult().String(),
					"%s: check %s %s: %s", api.name, ch.GetId(), ch.GetDatacenter(), ch.GetDetail())
			}
		}, within(t, statusWait), time.Second)
	}
}

// checkApps requires the managed job stopped in from and running in to.
func checkApps(t *testing.T, from, to *datacenter) {
	t.Helper()

	stopped, err := jobOf(t.Context(), from, appJobID)
	require.NoError(t, err)
	assert.True(t, stopped.stop, "%s is stopped in %s", appJobID, from.name)
	assert.Zero(t, stopped.running, "running allocations of %s in %s", appJobID, from.name)

	running, err := jobOf(t.Context(), to, appJobID)
	require.NoError(t, err)
	assert.False(t, running.stop, "%s is started in %s", appJobID, to.name)
	assert.Positive(t, running.running, "running allocations of %s in %s", appJobID, to.name)
}

// warningsOf returns the warnings of op and of its steps, each of a step after its
// type.
func warningsOf(op *dcctlv1.Operation) []string {
	out := slices.Clone(op.GetWarnings())

	for _, st := range op.GetSteps() {
		for _, w := range st.GetWarnings() {
			out = append(out, st.GetType().String()+": "+w)
		}
	}

	return out
}

// assertWarnings requires got to be the warnings that start with want, one each, in
// order: their ends name what failed, which varies.
func assertWarnings(t *testing.T, got []string, want ...string) {
	t.Helper()

	if !assert.Len(t, got, len(want), "warnings %q", got) {
		return
	}

	for i, w := range want {
		assert.True(t, strings.HasPrefix(got[i], w), "warning %d is %q, want %q...", i, got[i], w)
	}
}

// checkJournal waits for the start and the end of op in the journal, as the end is
// journaled after the operation is saved as ended, and requires the end with the
// result want.
func checkJournal(t *testing.T, api *dcctlAPI, op *dcctlv1.Operation, want dcctlv1.JournalEntry_Result) {
	t.Helper()

	end := journalEvents(t, api, op, "start", "end")["end"]
	assert.Equal(t, want.String(), end.GetResult().String(), "result of the end of %s", op.GetName())
	assert.Equal(t, op.GetType().String(), end.GetOperationType().String())
}

// journalEvents waits until the journal holds every event of events of op and returns
// the entries of op by event, the last of each.
func journalEvents(t *testing.T, api *dcctlAPI, op *dcctlv1.Operation, events ...string) map[string]*dcctlv1.JournalEntry {
	t.Helper()

	var out map[string]*dcctlv1.JournalEntry

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		resp, err := api.journal.ListJournalEntries(t.Context(), &dcctlv1.ListJournalEntriesRequest{
			PageSize: 500,
			Filter:   `type = "OPERATION" AND operation = "` + op.GetName() + `"`,
		})
		if !assert.NoError(c, err) {
			return
		}

		got := make(map[string]*dcctlv1.JournalEntry)

		// Newest first: the first entry of an event is its last.
		for _, e := range slices.Backward(resp.GetJournalEntries()) {
			got[e.GetParams().GetFields()["event"].GetStringValue()] = e
		}

		for _, ev := range events {
			assert.Contains(c, got, ev, "journal: %s", protojson.Format(resp))
		}

		out = got
	}, within(t, statusWait), time.Second)

	return out
}
