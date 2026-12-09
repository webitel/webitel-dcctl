package api

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/kv"
	"github.com/webitel/webitel-dcctl/internal/status"
)

func TestLeaseOf(t *testing.T) {
	now := time.Date(2026, 11, 23, 10, 15, 0, 0, time.UTC)
	held := kv.Lease{Holder: "dc_a", Generation: 7, Counter: 18342, Fencing: true}

	tests := []struct {
		name string
		in   coord.LeaseStatus
		want *dcctlv1.Status_Lease
	}{
		{
			name: "held",
			in:   coord.LeaseStatus{State: coord.LeaseHeld, Reason: coord.LeaseReasonRenewed, Lease: held, Since: now.Add(-4100 * time.Millisecond)},
			want: &dcctlv1.Status_Lease{
				Holder: "datacenters/dc_a", Generation: 7, Counter: 18342, Fencing: true, Age: durationpb.New(4100 * time.Millisecond),
			},
		},
		{
			name: "lost",
			in:   coord.LeaseStatus{State: coord.LeaseLost, Reason: coord.LeaseReasonCounterStale, Lease: held, Since: now.Add(-time.Minute)},
			want: &dcctlv1.Status_Lease{
				Holder: "datacenters/dc_a", Generation: 7, Counter: 18342, Fencing: true, Lost: true, Age: durationpb.New(time.Minute),
			},
		},
		{
			name: "undetermined without an effective state is not lost",
			in:   coord.LeaseStatus{State: coord.LeaseUnknown, Reason: coord.LeaseReasonStateUndetermined, Lease: held, Since: now},
			want: &dcctlv1.Status_Lease{
				Holder: "datacenters/dc_a", Generation: 7, Counter: 18342, Fencing: true, Age: durationpb.New(0),
			},
		},
		{
			name: "age of a lease seen after now is zero",
			in:   coord.LeaseStatus{State: coord.LeaseUnknown, Reason: coord.LeaseReasonUnconfirmed, Lease: held, Since: now.Add(time.Second)},
			want: &dcctlv1.Status_Lease{
				Holder: "datacenters/dc_a", Generation: 7, Counter: 18342, Fencing: true, Age: durationpb.New(0),
			},
		},
		{
			name: "no age before the lease is seen",
			in:   coord.LeaseStatus{State: coord.LeaseUnknown, Reason: coord.LeaseReasonUnconfirmed, Lease: held},
			want: &dcctlv1.Status_Lease{Holder: "datacenters/dc_a", Generation: 7, Counter: 18342, Fencing: true},
		},
		{
			name: "uninitialized: no voter holds a lease",
			in:   coord.LeaseStatus{State: coord.LeaseUnknown, Reason: coord.LeaseReasonStateUndetermined},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := leaseOf(tt.in, now)
			if tt.want == nil {
				assert.Nil(t, got)

				return
			}

			assert.True(t, proto.Equal(tt.want, got), "want %v, got %v", tt.want, got)
		})
	}
}

func TestTrackerLease(t *testing.T) {
	now := time.Date(2026, 11, 23, 10, 15, 0, 0, time.UTC)
	src := fakeObservations{obs: &status.Observed{Lease: coord.LeaseStatus{
		State: coord.LeaseHeld, Lease: kv.Lease{Holder: "dc_b", Generation: 3, Counter: 9}, Since: now.Add(-2 * time.Second),
	}}}

	want := &dcctlv1.Status_Lease{Holder: "datacenters/dc_b", Generation: 3, Counter: 9, Age: durationpb.New(2 * time.Second)}
	assert.True(t, proto.Equal(want, TrackerLease(src).Lease(t.Context(), now)))
}

func TestTrackerLease_noCycle(t *testing.T) {
	assert.Nil(t, TrackerLease(fakeObservations{}).Lease(t.Context(), time.Now()))
}
