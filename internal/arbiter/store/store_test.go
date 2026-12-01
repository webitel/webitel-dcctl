package store

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

var (
	stateJSON = []byte(`{"generation":1,"active_datacenter":"dc1"}`)
	leaseJSON = []byte(`{"holder":"dc1","generation":1,"counter":7}`)
	newJSON   = []byte(`{"generation":2,"active_datacenter":"dc2"}`)

	t0 = time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
)

// at is the time the n-th call of a [tick] clock returns.
func at(n int) time.Time {
	return t0.Add(time.Duration(n) * time.Second)
}

// tick returns a clock that moves one second forward on every call.
func tick() func() time.Time {
	var (
		mu sync.Mutex
		n  int
	)

	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		n++

		return at(n)
	}
}

func newStore(t *testing.T, dir string) *Store {
	t.Helper()

	s, err := Open(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	s.now = tick()

	return s
}

// newInitialized returns a store whose state was created at at(1) and lease at at(2).
func newInitialized(t *testing.T) (s *Store, state, lease Record) {
	t.Helper()

	s = newStore(t, t.TempDir())

	state, err := s.CompareAndSwap(RecordState, 0, stateJSON)
	require.NoError(t, err)

	lease, err = s.CompareAndSwap(RecordLease, 0, leaseJSON)
	require.NoError(t, err)

	return s, state, lease
}

func TestOpen_Uninitialized(t *testing.T) {
	s := newStore(t, t.TempDir())

	ok, err := s.Initialized()
	require.NoError(t, err)
	assert.False(t, ok)

	for _, name := range []string{RecordState, RecordLease} {
		_, err = s.Get(name)
		assert.ErrorIs(t, err, ErrUninitialized, name)
	}
}

func TestOpen_MissingDir(t *testing.T) {
	_, err := Open(t.TempDir() + "/missing")
	assert.Error(t, err)
}

func TestOpen_Locked(t *testing.T) {
	dir := t.TempDir()
	newStore(t, dir)

	start := time.Now()
	_, err := Open(dir)

	require.ErrorIs(t, err, ErrLocked)
	assert.Contains(t, err.Error(), dir)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestGet(t *testing.T) {
	s, state, lease := newInitialized(t)

	ok, err := s.Initialized()
	require.NoError(t, err)
	assert.True(t, ok)

	got, err := s.Get(RecordState)
	require.NoError(t, err)
	assert.Equal(t, Record{Value: stateJSON, Index: uint64(at(1).UnixNano()), UpdateTime: at(1)}, got)
	assert.Equal(t, state, got)

	got, err = s.Get(RecordLease)
	require.NoError(t, err)
	assert.Equal(t, Record{Value: leaseJSON, Index: uint64(at(2).UnixNano()), UpdateTime: at(2)}, got)
	assert.Equal(t, lease, got)
}

func TestGet_NotFound(t *testing.T) {
	s := newStore(t, t.TempDir())
	_, err := s.CompareAndSwap(RecordState, 0, stateJSON)
	require.NoError(t, err)

	_, err = s.Get(RecordLease)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestGet_UnknownRecord(t *testing.T) {
	s, _, _ := newInitialized(t)

	_, err := s.Get("op")
	assert.ErrorIs(t, err, ErrUnknownRecord)
}

func TestGet_CorruptValue(t *testing.T) {
	valid := encode(Record{Value: leaseJSON, Index: 1, UpdateTime: t0})
	unknownVersion := append([]byte{formatVersion + 1}, valid[1:]...)

	tests := []struct {
		name  string
		value []byte
	}{
		{name: "short", value: valid[:headerSize-1]},
		{name: "unknown_version", value: unknownVersion},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _, _ := newInitialized(t)
			require.NoError(t, s.db.Update(func(tx *bolt.Tx) error {
				return tx.Bucket(bucket).Put([]byte(RecordLease), tt.value)
			}))

			_, err := s.Get(RecordLease)
			require.Error(t, err)
			assert.Contains(t, err.Error(), RecordLease)

			_, err = s.CompareAndSwap(RecordLease, 1, newJSON)
			require.Error(t, err)

			assert.Error(t, s.Check(t.Context()))
		})
	}
}

func TestReopen(t *testing.T) {
	dir := t.TempDir()

	s, err := Open(dir)
	require.NoError(t, err)
	want, err := s.CompareAndSwap(RecordState, 0, stateJSON)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	s = newStore(t, dir)

	ok, err := s.Initialized()
	require.NoError(t, err)
	assert.True(t, ok)

	got, err := s.Get(RecordState)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestClosed(t *testing.T) {
	s, state, _ := newInitialized(t)
	require.NoError(t, s.Close())
	require.NoError(t, s.Close())

	_, err := s.Get(RecordState)
	require.ErrorIs(t, err, ErrClosed)

	_, err = s.CompareAndSwap(RecordState, state.Index, newJSON)
	require.ErrorIs(t, err, ErrClosed)

	_, err = s.Initialized()
	require.ErrorIs(t, err, ErrClosed)

	assert.ErrorIs(t, s.Check(t.Context()), ErrClosed)
}

func TestCheck(t *testing.T) {
	s, _, _ := newInitialized(t)
	require.NoError(t, s.Check(t.Context()))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, s.Check(ctx), context.Canceled)
}

func TestCheck_Uninitialized(t *testing.T) {
	s := newStore(t, t.TempDir())

	assert.NoError(t, s.Check(t.Context()))
}

func TestCompareAndSwap_CreateState(t *testing.T) {
	s := newStore(t, t.TempDir())

	got, err := s.CompareAndSwap(RecordState, 0, stateJSON)
	require.NoError(t, err)
	assert.Equal(t, Record{Value: stateJSON, Index: uint64(at(1).UnixNano()), UpdateTime: at(1)}, got)

	ok, err := s.Initialized()
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestCompareAndSwap_CreateLease(t *testing.T) {
	s := newStore(t, t.TempDir())
	_, err := s.CompareAndSwap(RecordState, 0, stateJSON)
	require.NoError(t, err)

	got, err := s.CompareAndSwap(RecordLease, 0, leaseJSON)
	require.NoError(t, err)
	assert.Equal(t, Record{Value: leaseJSON, Index: uint64(at(2).UnixNano()), UpdateTime: at(2)}, got)

	stored, err := s.Get(RecordLease)
	require.NoError(t, err)
	assert.Equal(t, got, stored)
}

func TestCompareAndSwap_Update(t *testing.T) {
	for _, name := range []string{RecordState, RecordLease} {
		t.Run(name, func(t *testing.T) {
			s, state, lease := newInitialized(t)
			cur := map[string]Record{RecordState: state, RecordLease: lease}[name]

			got, err := s.CompareAndSwap(name, cur.Index, newJSON)
			require.NoError(t, err)
			assert.Equal(t, Record{Value: newJSON, Index: cur.Index + 1, UpdateTime: at(3)}, got)

			stored, err := s.Get(name)
			require.NoError(t, err)
			assert.Equal(t, got, stored)
		})
	}
}

func TestCompareAndSwap_Mismatch(t *testing.T) {
	tests := []struct {
		name   string
		record string
		index  func(state, lease Record) uint64
	}{
		{name: "stale_state", record: RecordState, index: func(s, _ Record) uint64 { return s.Index - 1 }},
		{name: "future_lease", record: RecordLease, index: func(_, l Record) uint64 { return l.Index + 1 }},
		{name: "create_existing_state", record: RecordState, index: func(_, _ Record) uint64 { return 0 }},
		{name: "create_existing_lease", record: RecordLease, index: func(_, _ Record) uint64 { return 0 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, state, lease := newInitialized(t)
			want, err := s.Get(tt.record)
			require.NoError(t, err)

			_, err = s.CompareAndSwap(tt.record, tt.index(state, lease), newJSON)
			require.ErrorIs(t, err, ErrIndexMismatch)

			var mismatch *MismatchError
			require.ErrorAs(t, err, &mismatch)
			assert.Equal(t, want, mismatch.Current)

			got, err := s.Get(tt.record)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestCompareAndSwap_Uninitialized(t *testing.T) {
	tests := []struct {
		name   string
		record string
		index  uint64
	}{
		{name: "create_lease", record: RecordLease, index: 0},
		{name: "update_lease", record: RecordLease, index: 1},
		{name: "update_state", record: RecordState, index: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStore(t, t.TempDir())

			_, err := s.CompareAndSwap(tt.record, tt.index, newJSON)
			require.ErrorIs(t, err, ErrUninitialized)

			ok, err := s.Initialized()
			require.NoError(t, err)
			assert.False(t, ok)

			_, err = s.Get(RecordLease)
			assert.ErrorIs(t, err, ErrUninitialized)
		})
	}
}

func TestCompareAndSwap_NotFound(t *testing.T) {
	s := newStore(t, t.TempDir())
	_, err := s.CompareAndSwap(RecordState, 0, stateJSON)
	require.NoError(t, err)

	_, err = s.CompareAndSwap(RecordLease, 1, leaseJSON)
	require.ErrorIs(t, err, ErrNotFound)

	_, err = s.Get(RecordLease)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestCompareAndSwap_UnknownRecord(t *testing.T) {
	s, _, _ := newInitialized(t)

	_, err := s.CompareAndSwap("op", 0, newJSON)
	assert.ErrorIs(t, err, ErrUnknownRecord)
}

func TestCompareAndSwap_Concurrent(t *testing.T) {
	const writers = 16

	s, _, lease := newInitialized(t)

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		won  []Record
		errs []error
	)

	for i := range writers {
		wg.Go(func() {
			rec, err := s.CompareAndSwap(RecordLease, lease.Index, []byte{byte(i)})

			mu.Lock()
			defer mu.Unlock()

			if err != nil {
				errs = append(errs, err)

				return
			}

			won = append(won, rec)
		})
	}

	wg.Wait()

	require.Len(t, won, 1)
	assert.Equal(t, lease.Index+1, won[0].Index)
	require.Len(t, errs, writers-1)

	for _, err := range errs {
		var mismatch *MismatchError
		require.ErrorAs(t, err, &mismatch)
		assert.Equal(t, won[0], mismatch.Current)
	}
}

func TestCompareAndSwap_Reopen(t *testing.T) {
	dir := t.TempDir()

	s, err := Open(dir)
	require.NoError(t, err)
	_, err = s.CompareAndSwap(RecordState, 0, stateJSON)
	require.NoError(t, err)
	created, err := s.CompareAndSwap(RecordLease, 0, leaseJSON)
	require.NoError(t, err)
	updated, err := s.CompareAndSwap(RecordLease, created.Index, newJSON)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	s = newStore(t, dir)

	stored, err := s.Get(RecordLease)
	require.NoError(t, err)
	assert.Equal(t, updated, stored)
	assert.False(t, stored.UpdateTime.Before(created.UpdateTime))

	got, err := s.CompareAndSwap(RecordLease, updated.Index, leaseJSON)
	require.NoError(t, err)
	assert.Equal(t, Record{Value: leaseJSON, Index: updated.Index + 1, UpdateTime: at(1)}, got)
}

func TestCompareAndSwap_RecreatedIndexGrows(t *testing.T) {
	old, err := Open(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = old.Close() })

	rec, err := old.CompareAndSwap(RecordState, 0, stateJSON)
	require.NoError(t, err)

	for range 3 {
		rec, err = old.CompareAndSwap(RecordState, rec.Index, newJSON)
		require.NoError(t, err)
	}

	replaced, err := Open(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = replaced.Close() })

	got, err := replaced.CompareAndSwap(RecordState, 0, stateJSON)
	require.NoError(t, err)
	assert.Greater(t, got.Index, rec.Index)
}

// writtenFile returns the contents of an initialized store file and its page size.
func writtenFile(t *testing.T) (data []byte, pageSize int) {
	t.Helper()

	dir := t.TempDir()

	s, err := Open(dir)
	require.NoError(t, err)
	state, err := s.CompareAndSwap(RecordState, 0, stateJSON)
	require.NoError(t, err)
	_, err = s.CompareAndSwap(RecordLease, 0, leaseJSON)
	require.NoError(t, err)
	_, err = s.CompareAndSwap(RecordState, state.Index, newJSON)
	require.NoError(t, err)

	pageSize = s.db.Info().PageSize
	require.NoError(t, s.Close())

	data, err = os.ReadFile(filepath.Join(dir, fileName))
	require.NoError(t, err)

	return data, pageSize
}

func TestOpen_Corrupt(t *testing.T) {
	data, pageSize := writtenFile(t)

	flipped := make([]byte, len(data))
	for i, b := range data {
		flipped[i] = b
		if i >= 2*pageSize {
			flipped[i] = ^b
		}
	}

	// The leaf holding the records gets a broken page header.
	leaf := bytes.LastIndex(data, newJSON) / pageSize * pageSize
	leafFlipped := bytes.Clone(data)

	for i := leaf; i < leaf+16; i++ {
		leafFlipped[i] = ^data[i]
	}

	tests := []struct {
		name string
		data []byte
	}{
		{name: "truncated", data: data[:len(data)/2]},
		{name: "pages_flipped", data: flipped},
		{name: "leaf_flipped", data: leafFlipped},
		{name: "garbage", data: []byte("not a bbolt file at all, just text")},
		{name: "zeros", data: make([]byte, 4*pageSize)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, fileName)
			require.NoError(t, os.WriteFile(path, tt.data, 0o600))

			s, err := Open(dir)
			if s != nil {
				_ = s.Close()
			}

			require.Error(t, err)
			assert.Contains(t, err.Error(), path)
		})
	}
}
