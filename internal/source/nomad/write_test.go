package nomad_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/webitel/webitel-dcctl/internal/source"
	"github.com/webitel/webitel-dcctl/internal/source/nomad"
)

func TestStopDoesNotPurge(t *testing.T) {
	c, f := setup(t)
	f.addJob("engine", 5, map[string]string{"dcctl_stage": "3"}, false)

	require.NoError(t, c.Stop(t.Context(), "engine"))

	assert.Equal(t, []string{"engine?purge=false"}, f.deletes)
	assert.Contains(t, f.jobs, "engine", "the job stays registered")
	assert.Equal(t, true, f.jobs["engine"]["Stop"])
}

func TestStartRegistersCurrentVersionWithEnforceIndex(t *testing.T) {
	c, f := setup(t)
	f.addJob("engine", 5, map[string]string{"dcctl_stage": "3"}, true)

	require.NoError(t, c.Start(t.Context(), "engine", nil))

	require.Len(t, f.registers, 1)
	req := f.registers[0]
	assert.True(t, req.EnforceIndex)
	assert.Equal(t, uint64(5), req.JobModifyIndex)
	assert.Equal(t, false, req.Job["Stop"])
	groups, _ := req.Job["TaskGroups"].([]any)
	require.Len(t, groups, 1)
	assert.Equal(t, "g", groups[0].(map[string]any)["Name"], "the job is registered as read")
}

func TestStartRetriesOnIndexConflict(t *testing.T) {
	c, f := setup(t)
	f.addJob("engine", 5, map[string]string{"dcctl_stage": "3"}, true)
	f.beforeRegister = func(f *fakeNomad) { f.bumpIndex("engine") }

	require.NoError(t, c.Start(t.Context(), "engine", nil))

	require.Len(t, f.registers, 1, "the rejected attempt is not registered")
	assert.Equal(t, uint64(6), f.registers[0].JobModifyIndex, "retry carries the re-read index")
	assert.Equal(t, 2, f.gets, "job is re-read after the conflict")
	assert.Equal(t, false, f.jobs["engine"]["Stop"])
}

func TestStartChecksBeforeEveryAttempt(t *testing.T) {
	c, f := setup(t)
	f.addJob("engine", 5, map[string]string{"dcctl_stage": "3"}, true)
	f.beforeRegister = func(f *fakeNomad) { f.bumpIndex("engine") }

	var checks int

	require.NoError(t, c.Start(t.Context(), "engine", func(context.Context) error {
		checks++

		return nil
	}))

	assert.Equal(t, 2, checks, "the retry after the conflict is checked too")
	assert.Len(t, f.registers, 1)
}

func TestStartFailedCheckRegistersNothing(t *testing.T) {
	ca := newTestCA(t, "dc_a CA")
	first, second := newFakeNomad(), newFakeNomad()
	first.addJob("engine", 5, map[string]string{"dcctl_stage": "3"}, true)
	second.addJob("engine", 5, map[string]string{"dcctl_stage": "3"}, true)
	c := newClient(t, ca, startTLS(t, ca, first.handler()), startTLS(t, ca, second.handler()))

	errLost := errors.New("lease lost")

	err := c.Start(t.Context(), "engine", func(context.Context) error { return errLost })
	require.ErrorIs(t, err, errLost)

	_, classified := source.ReasonOf(err)
	assert.False(t, classified, "the caller's refusal is not an unreachable endpoint")
	assert.Empty(t, first.registers)
	assert.Zero(t, first.gets, "the job is not even read")
	assert.Zero(t, second.gets, "the refusal is not retried on another endpoint")
}

func TestStartStopsRetryingWhenTheJobIsGone(t *testing.T) {
	c, f := setup(t)
	f.addJob("engine", 5, map[string]string{"dcctl_stage": "3"}, true)
	f.beforeRegister = func(f *fakeNomad) { delete(f.jobs, "engine") }

	err := c.Start(t.Context(), "engine", nil)
	require.Error(t, err)
	assert.NotErrorIs(t, err, nomad.ErrIndexConflict)

	se, ok := errors.AsType[*source.StatusError](err)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, se.Code)
	assert.Equal(t, 2, f.gets, "one read before the conflict, one after")
}

func TestStartGivesUpAfterBoundedAttempts(t *testing.T) {
	ca := newTestCA(t, "dc_a CA")
	f := newFakeNomad()
	f.conflictAlways = true
	f.addJob("engine", 5, map[string]string{"dcctl_stage": "3"}, true)

	c, err := nomad.New(nomad.Options{
		Datacenter: dc, Service: service, CAFile: ca.writeFile(t),
		Resolver:        &fakeResolver{addrs: map[string][]string{dc + "/" + service: {startTLS(t, ca, f.handler())}}},
		EnforceAttempts: 3,
	})
	require.NoError(t, err)

	err = c.Start(t.Context(), "engine", nil)
	require.ErrorIs(t, err, nomad.ErrIndexConflict)

	_, classified := source.ReasonOf(err)
	assert.False(t, classified, "a busy job is not an unreachable endpoint")
	assert.Equal(t, 3, f.gets)
	assert.Empty(t, f.registers)
}

func TestStartUnknownJob(t *testing.T) {
	c, _ := setup(t)

	err := c.Start(t.Context(), "missing", nil)
	require.Error(t, err)
	assert.Equal(t, source.ReasonHTTP, reasonOf(t, err))
}

func TestStopMissingJobSucceedsLikeNomad(t *testing.T) {
	c, f := setup(t)

	require.NoError(t, c.Stop(t.Context(), "missing"))
	assert.Equal(t, []string{"missing?purge=false"}, f.deletes)
}

func TestJobIDIsOnePathSegment(t *testing.T) {
	c, f := setup(t)
	f.addJob("a/../b?x=1", 1, nil, false)

	require.NoError(t, c.Stop(t.Context(), "a/../b?x=1"))
	assert.Equal(t, []string{"a/../b?x=1?purge=false"}, f.deletes)
}
