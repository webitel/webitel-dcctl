package e2e

import (
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/source/consul"
)

// integrationTTL is the shortest TTL Consul accepts; the lock delay is the
// shortest the locker accepts with it.
const (
	integrationTTL       = 10 * time.Second
	integrationLockDelay = 6 * time.Second
)

var integrationLock = coord.LockOptions{TTL: integrationTTL, LockDelay: integrationLockDelay, Timeout: 2 * time.Second}

func integrationKVs(t *testing.T, profile config.Profile, servers ...config.ConsulServer) ([]coord.KV, *consul.Clients) {
	t.Helper()

	clients, err := consul.New(consul.Options{
		Profile:     profile,
		NodeMetaKey: "webitel_datacenter",
		Servers:     servers,
		SessionTTL:  integrationTTL,
		LockDelay:   integrationLockDelay,
		Timeout:     5 * time.Second,
	})
	require.NoError(t, err)

	kvs, err := coord.NewKVs(profile, clients)
	require.NoError(t, err)

	return kvs, clients
}

func integrationLocker(t *testing.T, kvs []coord.KV) *coord.Locker {
	t.Helper()

	l, err := coord.NewLocker(kvs, integrationLock, quietLog())
	require.NoError(t, err)

	return l
}

func TestIntegrationLockWarmStandby(t *testing.T) {
	ctx := t.Context()
	kvs, clients := integrationKVs(t, config.ProfileWarmStandby,
		config.ConsulServer{Address: startConsul(t), Datacenter: "dc_a"},
		config.ConsulServer{Address: startConsul(t), Datacenter: "dc_b"},
	)

	var (
		wg      sync.WaitGroup
		lockers = [2]*coord.Locker{integrationLocker(t, kvs), integrationLocker(t, kvs)}
		locks   [2]*coord.Lock
		errs    [2]error
	)

	for i, l := range lockers {
		wg.Go(func() {
			locks[i], errs[i] = l.Acquire(ctx, lockHolder(fmt.Sprintf("node-%d", i), fmt.Sprintf("op-%d", i)))
		})
	}

	wg.Wait()

	winner := slices.IndexFunc(errs[:], func(err error) bool { return err == nil })
	require.NotEqual(t, -1, winner, "one instance gets the lock: %v", errs)

	var busy *coord.LockBusyError
	require.ErrorAs(t, errs[1-winner], &busy)
	assert.Equal(t, fmt.Sprintf("node-%d", winner), busy.Holder.Instance)
	assert.Equal(t, []string{"dc_a", "dc_b"}, locks[winner].Held())

	released := locks[winner].Release(ctx)
	assert.Equal(t, map[string]coord.ReleaseOutcome{"dc_a": coord.ReleaseDone, "dc_b": coord.ReleaseDone}, outcomes(released))

	// Another holder in dc_b only: the lock taken in dc_a is given back.
	b, err := clients.Client("dc_b")
	require.NoError(t, err)

	other, err := b.CreateSession(ctx, "other")
	require.NoError(t, err)

	value, err := json.Marshal(lockHolder("node-x", "op-x"))
	require.NoError(t, err)

	ok, err := b.Acquire(ctx, kv.LockKey, value, other)
	require.NoError(t, err)
	require.True(t, ok)

	_, err = integrationLocker(t, kvs).Acquire(ctx, lockHolder("node-0", "op-2"))
	require.ErrorAs(t, err, &busy)
	assert.Equal(t, "dc_b", busy.Name)
	assert.Equal(t, "node-x", busy.Holder.Instance)

	a, err := clients.Client("dc_a")
	require.NoError(t, err)

	e, _, err := a.KVGet(ctx, kv.LockKey)
	require.NoError(t, err)
	assert.Empty(t, e.Session, "the lock in dc_a is released")
}

func TestIntegrationLockStretchLost(t *testing.T) {
	ctx := t.Context()
	addr := startConsul(t)
	kvs, clients := integrationKVs(t, config.ProfileStretch,
		config.ConsulServer{Address: addr, Datacenter: "dc_a"},
		config.ConsulServer{Address: addr, Datacenter: "dc_b"},
	)

	lk, err := integrationLocker(t, kvs).Acquire(ctx, lockHolder("node-a", "op-a"))
	require.NoError(t, err)

	assert.Equal(t, []string{coord.StretchName}, lk.Held(), "one lock in the global consul")

	g := clients.Voters()[0]

	e, _, err := g.KVGet(ctx, kv.LockKey)
	require.NoError(t, err)
	require.NotEmpty(t, e.Session)

	// Past a TTL the renewal keeps the session alive.
	time.Sleep(integrationTTL + 2*time.Second)
	require.NoError(t, lk.Err())

	// An invalidated session is reported like an expired one.
	require.NoError(t, g.DestroySession(ctx, e.Session))

	select {
	case <-lk.Lost():
	case <-time.After(integrationTTL):
		require.Fail(t, "a lost session is reported")
	}

	require.ErrorIs(t, lk.Err(), coord.ErrLockLost)
	require.ErrorIs(t, lk.Err(), consul.ErrSessionNotFound)

	assert.Equal(t, map[string]coord.ReleaseOutcome{coord.StretchName: coord.ReleaseNotHeld}, outcomes(lk.Release(ctx)))
}

func TestIntegrationLockDelay(t *testing.T) {
	ctx := t.Context()
	addr := startConsul(t)
	kvs, clients := integrationKVs(t, config.ProfileStretch,
		config.ConsulServer{Address: addr, Datacenter: "dc_a"},
	)

	lk, err := integrationLocker(t, kvs).Acquire(ctx, lockHolder("node-a", "op-a"))
	require.NoError(t, err)

	g := clients.Voters()[0]

	e, _, err := g.KVGet(ctx, kv.LockKey)
	require.NoError(t, err)
	require.NoError(t, g.DestroySession(ctx, e.Session))

	other := integrationLocker(t, kvs)

	_, err = other.Acquire(ctx, lockHolder("node-b", "op-b"))

	var busy *coord.LockBusyError
	require.ErrorAs(t, err, &busy)
	assert.True(t, busy.LockDelay)
	assert.Equal(t, kv.Lock{}, busy.Holder, "the holder whose session ended is not named")

	// A deadline loop, not assert.Eventually: it runs in this goroutine, so no late
	// Acquire can outlive the test with a lock nobody releases.
	var got *coord.Lock

	for deadline := time.Now().Add(2 * integrationLockDelay); got == nil && time.Now().Before(deadline); {
		if got, err = other.Acquire(ctx, lockHolder("node-b", "op-b")); err != nil {
			got = nil

			time.Sleep(500 * time.Millisecond)
		}
	}

	require.NotNil(t, got, "the lock is free after the lock delay: %v", err)
	got.Release(ctx)

	lk.Release(ctx)
}

func TestIntegrationOpRecord(t *testing.T) {
	ctx := t.Context()
	addr := startConsul(t)
	kvs, clients := integrationKVs(t, config.ProfileWarmStandby,
		config.ConsulServer{Address: addr, Datacenter: "dc_a"},
	)

	a := clients.Voters()[0]

	var prev map[string]any
	require.NoError(t, json.Unmarshal(opJSON(t, operation("1", dcctlv1.Operation_RUNNING, "dc_a")), &prev))
	prev["future"] = "kept"

	raw, err := json.Marshal(prev)
	require.NoError(t, err)

	ok, err := a.KVCAS(ctx, kv.OpKey, raw, 0)
	require.NoError(t, err)
	require.True(t, ok)

	store, err := coord.NewOpStore(kvs, 5*time.Second, quietLog())
	require.NoError(t, err)

	got, err := store.Write(ctx, operation("1", dcctlv1.Operation_INTERRUPTED, "dc_a"))
	require.NoError(t, err)
	assert.Equal(t, []coord.OpWrite{{Name: "dc_a", Primary: true, Outcome: coord.OpWritten}}, got)

	v, err := store.Read(ctx)
	require.NoError(t, err)
	require.NotNil(t, v.Primary())
	assert.Equal(t, dcctlv1.Operation_INTERRUPTED, v.Primary().Operation.GetState())
	assert.Contains(t, string(v.Primary().Raw), `"future":"kept"`)

	var running *coord.OperationRunningError
	require.ErrorAs(t, v.CheckIdle(), &running)
}

func lockHolder(instance, op string) kv.Lock {
	return kv.Lock{Instance: instance, Datacenter: "dc_a", Operation: op}
}

func outcomes(rs []coord.Released) map[string]coord.ReleaseOutcome {
	out := map[string]coord.ReleaseOutcome{}
	for _, r := range rs {
		out[r.Name] = r.Outcome
	}

	return out
}

var opTime = time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)

func operation(id string, state dcctlv1.Operation_State, leader string) *dcctlv1.Operation {
	return &dcctlv1.Operation{
		Name:       "operations/" + id,
		Type:       dcctlv1.Operation_SWITCH,
		State:      state,
		Leader:     &dcctlv1.Instance{Node: "node-" + leader, Datacenter: "datacenters/" + leader},
		CreateTime: timestamppb.New(opTime),
		UpdateTime: timestamppb.New(opTime),
	}
}

func opJSON(t *testing.T, op *dcctlv1.Operation) []byte {
	t.Helper()

	b, err := kv.EncodeProto(op)
	require.NoError(t, err)

	return b
}
