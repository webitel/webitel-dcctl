package collect_test

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/webitel/webitel-go-kit/pkg/logging"
	"github.com/webitel/webitel-go-kit/pkg/logging/logtest"

	"github.com/webitel/webitel-dcctl/internal/collect"
	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/source/consul"
	"github.com/webitel/webitel-dcctl/internal/source/patroni"
)

func TestSnapshot_readersSeeWholeSnapshots(t *testing.T) {
	w := newWorld(config.ProfileWarmStandby)
	c := collect.New(collect.Config{
		Profile: w.profile,
		Status: config.Status{
			Interval:       time.Millisecond,
			RequestTimeout: time.Second,
			InfoServices:   []string{"engine"},
		},
		Scope: "pg",
	}, w.sources(), logging.New(logging.WithProvider(logtest.NewRecorder())))

	start(t, c)

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			var last uint64

			for last < 20 {
				s := waitSeq(c, last+1)
				assert.Greater(t, s.Seq, last)
				assert.Len(t, s.Datacenters, 2)
				assert.Len(t, s.Voters, 2)
				assert.Len(t, s.Clusters, 2)

				for _, d := range s.Datacenters {
					assert.Contains(t, d.Services.Data.Info, "engine")
				}

				last = s.Seq
			}
		})
	}

	wg.Wait()
}

// A published snapshot does not change when a later cycle keeps its last known data and
// places its members anew.
func TestSnapshot_publishedSnapshotNeverChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(config.ProfileStretch)
		w.catalogs[0].setScope([]consul.ServiceNode{scopeNode("10.1.0.5", "dc_a"), scopeNode("10.2.0.5", "dc_b")})
		w.patroni[0].members = []patroni.Member{
			member("pg-a", "10.1.0.5", patroni.ClusterRoleLeader),
			member("pg-b", "10.2.0.5", patroni.ClusterRoleReplica),
		}
		w.patroni[0].config = map[string]any{"loop_wait": float64(10), "standby_cluster": map[string]any{"host": "x"}}

		c := newCollector(t, w)
		start(t, c)

		s1 := waitSeq(c, 1)
		want := deepCopy(s1)

		w.patroni[0].membersCall.set(errRefused, false)
		w.catalogs[0].setScope([]consul.ServiceNode{scopeNode("10.1.0.5", "dc_b"), scopeNode("10.2.0.5", "dc_a")})

		s2 := waitSeq(c, 2)
		require.False(t, s2.Clusters[0].Patroni.Reachable)
		assert.Equal(t, map[string]string{"pg-a": "dc_b", "pg-b": "dc_a"}, datacentersOf(s2.Clusters[0].Patroni.Data.Members),
			"last known members are placed by the current scope")

		assert.Equal(t, want, s1)
	})
}
