package api

import (
	"context"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/coord"
	dcstatus "github.com/webitel/webitel-dcctl/internal/status"
)

// memOperations is dcctl/op of one KV in memory.
type memOperations struct {
	mu  sync.Mutex
	ops []*dcctlv1.Operation
	err error
}

func (m *memOperations) Read(context.Context) (coord.OpView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.err != nil {
		return coord.OpView{}, m.err
	}

	view := coord.OpView{}
	for i, op := range m.ops {
		view.Copies = append(view.Copies, coord.OpCopy{
			Name: "kv" + string(rune('0'+i)), Status: coord.StatusPresent, Operation: proto.CloneOf(op),
		})
	}

	return view, nil
}

func (m *memOperations) put(op *dcctlv1.Operation) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.ops = append(m.ops, proto.CloneOf(op))
}

// fakeStatusSource gives st, or nothing before the first cycle when !ok.
type fakeStatusSource struct {
	st dcstatus.Status
	ok bool
}

func (f fakeStatusSource) Status(time.Time) (dcstatus.Status, bool) { return f.st, f.ok }

type fakeAlarms []*dcctlv1.Status_Alarm

func (f fakeAlarms) Alarms(context.Context) []*dcctlv1.Status_Alarm { return f }

type fakeLeases struct{ lease *dcctlv1.Status_Lease }

func (f fakeLeases) Lease(context.Context, time.Time) *dcctlv1.Status_Lease { return f.lease }

type fakeVerifier struct {
	checks []*dcctlv1.Check
	err    error
}

func (f fakeVerifier) Verify(context.Context) ([]*dcctlv1.Check, error) { return f.checks, f.err }

type fakeOperations struct {
	view coord.OpView
	err  error
}

func (f fakeOperations) Read(context.Context) (coord.OpView, error) { return f.view, f.err }

type fakeJournal struct {
	resp *dcctlv1.ListJournalEntriesResponse
	err  error
}

func (f fakeJournal) List(context.Context, *dcctlv1.ListJournalEntriesRequest) (*dcctlv1.ListJournalEntriesResponse, error) {
	return f.resp, f.err
}
