package e2e

import (
	"testing"
	"time"

	nomadapi "github.com/hashicorp/nomad/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
)

// TestFencingWarmStandby starts the managed job in the standby datacenter by hand and
// waits for the dcctl instance there to stop it on its own, as the effective state names
// the other datacenter active, and to journal the stop. The job of the active datacenter
// keeps running.
func TestFencingWarmStandby(t *testing.T) {
	tp := newTopology(t, "dc_a", "dc_b")
	tp.up(t)

	a, b := tp.dcs[0], tp.dcs[1]
	apis := []*dcctlAPI{tp.api(t, a), tp.api(t, b)}

	tp.initialize(t, apis, a)

	nc, err := nomadClient(t.Context(), b)
	require.NoError(t, err)

	defer nc.Close()

	// Registering the stopped job again starts it. Its allocation is not waited for:
	// dcctl may stop the job before it runs.
	_, _, err = nc.Jobs().Register(appJob(), (&nomadapi.WriteOptions{}).WithContext(t.Context()))
	require.NoError(t, err)
	t.Logf("%s started in %s", appJobID, b.name)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		st, err := jobStateOf(t.Context(), nc, appJobID)
		if assert.NoError(c, err) {
			assert.True(c, st.stop, "%s is stopped in %s", appJobID, b.name)
			assert.Zero(c, st.running, "running allocations of %s in %s", appJobID, b.name)
		}
	}, within(t, statusWait), time.Second)

	checkFenceJournal(t, apis[1], b)

	running, err := jobOf(t.Context(), a, appJobID)
	require.NoError(t, err)
	assert.False(t, running.stop, "%s is started in %s", appJobID, a.name)
	assert.Positive(t, running.running, "running allocations of %s in %s", appJobID, a.name)

	for _, api := range apis {
		waitStatus(t, api, statusWait, func(c *assert.CollectT, st *dcctlv1.Status) {
			for _, al := range st.GetAlarms() {
				assert.NotEqual(c, dcctlv1.Status_Alarm_SPLIT_BRAIN.String(), al.GetType().String(), "alarm of %s", al.GetDatacenter())
			}
		})
	}
}

// checkFenceJournal waits for the successful fencing stop of dc in the journal, written
// by the instance of dc.
func checkFenceJournal(t *testing.T, api *dcctlAPI, dc *datacenter) {
	t.Helper()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		resp, err := api.journal.ListJournalEntries(t.Context(), &dcctlv1.ListJournalEntriesRequest{
			PageSize: 500,
			Filter:   `type = "SYSTEM" AND datacenter = "` + dcName(dc) + `"`,
		})
		if !assert.NoError(c, err) {
			return
		}

		var fence *dcctlv1.JournalEntry

		for _, e := range resp.GetJournalEntries() {
			if e.GetSystemAction() == dcctlv1.JournalEntry_FENCE_APPS {
				fence = e
			}
		}

		if !assert.NotNil(c, fence, "journal: %s", protojson.Format(resp)) {
			return
		}

		assert.Equal(c, dcctlv1.JournalEntry_OK.String(), fence.GetResult().String(), "%s", fence.GetDetail())
		assert.True(c, fence.GetInitiator().GetSystem(), "initiator is system")
		assert.Equal(c, dcName(dc), fence.GetDatacenter(), "datacenter of the entry")
		assert.Equal(c, dcName(dc), fence.GetInitiator().GetInstance().GetDatacenter(), "datacenter of the instance")
	}, within(t, statusWait), time.Second)
}
