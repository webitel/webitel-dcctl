package api

import (
	"context"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/coord"
)

// TrackerLease returns the lease of the last cycle of src.
func TrackerLease(src Observations) Leases {
	return trackerLease{src: src}
}

type trackerLease struct {
	src Observations
}

func (t trackerLease) Lease(_ context.Context, now time.Time) *dcctlv1.Status_Lease {
	obs := t.src.Current()
	if obs == nil {
		return nil
	}

	return leaseOf(obs.Lease, now)
}

// leaseOf maps the lease the voters hold, nil when none holds one. Only a
// lease proven lost is lost: an unknown one, such as before the first
// renewal is seen or without an effective state, is not.
func leaseOf(l coord.LeaseStatus, now time.Time) *dcctlv1.Status_Lease {
	if l.Lease.Holder == "" {
		return nil
	}

	out := &dcctlv1.Status_Lease{
		Holder:     datacenterName(l.Lease.Holder),
		Generation: l.Lease.Generation,
		Counter:    l.Lease.Counter,
		Lost:       l.State == coord.LeaseLost,
		Fencing:    l.Lease.Fencing,
	}

	if !l.Since.IsZero() {
		out.Age = durationpb.New(max(now.Sub(l.Since), 0))
	}

	return out
}
