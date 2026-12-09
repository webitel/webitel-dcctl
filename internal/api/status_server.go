package api

import (
	"context"
	"time"

	"github.com/webitel/webitel-go-kit/pkg/logging"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	dcstatus "github.com/webitel/webitel-dcctl/internal/status"
)

// StatusServer implements StatusService.
type StatusServer struct {
	dcctlv1.UnimplementedStatusServiceServer

	src     StatusSource
	address string
	// alarms is nil when nothing provides them.
	alarms Alarms
	// leases is nil when nothing provides it.
	leases   Leases
	verifier Verifier
	log      *logging.Logger
	now      func() time.Time
}

// NewStatusServer returns the StatusService of src. address is listen.peer of
// this instance; alarms and leases may be nil.
func NewStatusServer(src StatusSource, address string, alarms Alarms, leases Leases, verifier Verifier, log *logging.Logger) *StatusServer {
	return &StatusServer{src: src, address: address, alarms: alarms, leases: leases, verifier: verifier, log: log, now: time.Now}
}

// GetStatus returns the status of the last collection cycle.
func (s *StatusServer) GetStatus(ctx context.Context, _ *dcctlv1.GetStatusRequest) (*dcctlv1.Status, error) {
	now := s.now()

	st, err := statusAt(s.src, now)
	if err != nil {
		return nil, err
	}

	m := newMapper(&st, s.address)

	out := m.status()
	if m.err != nil {
		return nil, rpcError(ctx, s.log, "status cannot be shown", m.err)
	}

	if s.alarms != nil {
		out.Alarms = s.alarms.Alarms(ctx)
	}

	if s.leases != nil {
		out.Lease = s.leases.Lease(ctx, now)
	}

	return out, nil
}

// VerifyStatus runs the verify checks on what the verifier reads anew. Before
// the first collection cycle it answers as GetStatus does.
func (s *StatusServer) VerifyStatus(ctx context.Context, _ *dcctlv1.VerifyStatusRequest) (*dcctlv1.VerifyStatusResponse, error) {
	if _, err := statusAt(s.src, s.now()); err != nil {
		return nil, err
	}

	checks, err := s.verifier.Verify(ctx)
	if err != nil {
		return nil, rpcError(ctx, s.log, "verify checks cannot run", err)
	}

	return &dcctlv1.VerifyStatusResponse{Checks: checks}, nil
}

// statusAt returns the model, or errNoCycle before the first cycle.
func statusAt(src StatusSource, now time.Time) (dcstatus.Status, error) {
	st, ok := src.Status(now)
	if !ok {
		return dcstatus.Status{}, errNoCycle
	}

	return st, nil
}
