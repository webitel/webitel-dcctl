package e2e

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/hashicorp/consul/api"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/kv"
)

// refusal is what a refused call carries in its status.
type refusal struct {
	code      codes.Code
	reason    string
	preflight *dcctlv1.Preflight
	operation *dcctlv1.Operation
}

func refusalOf(err error) refusal {
	st := status.Convert(err)
	r := refusal{code: st.Code()}

	for _, d := range st.Details() {
		switch d := d.(type) {
		case *errdetails.ErrorInfo:
			r.reason = d.GetReason()
		case *dcctlv1.Preflight:
			r.preflight = d
		case *dcctlv1.Operation:
			r.operation = d
		}
	}

	return r
}

// checkOf returns the check id of the refusal, or nil.
func (r refusal) checkOf(id string) *dcctlv1.Check {
	for _, c := range r.preflight.GetChecks() {
		if c.GetId() == id {
			return c
		}
	}

	return nil
}

// discardHeadroom is what a max_discard_bytes confirmation adds to the WAL the check
// counted: the step counts again, and a primary that keeps running writes some WAL in
// between, one segment at most here.
const discardHeadroom = 16 << 20

// confirm adds to c what the failed checks of effect CONFIRM ask for, as the CLI
// takes it from a refusal, and returns the confirmations they ask for. A confirmation
// this test does not know fails it.
func confirm(t *testing.T, c *dcctlv1.Confirmation, checks []*dcctlv1.Check) []string {
	t.Helper()

	var asked []string

	for _, ch := range checks {
		if ch.GetEffect() != dcctlv1.Check_CONFIRM || ch.GetResult() != dcctlv1.Check_FAIL {
			continue
		}

		switch ch.GetConfirmation() {
		case "isolation":
			c.Isolation = true
		case "not_max_lsn":
			c.NotMaxLsn = true
		case "max_discard_bytes":
			c.MaxDiscardBytes = max(c.GetMaxDiscardBytes(), ch.GetDiscardBytes()+discardHeadroom)
		case "lost_voters":
			c.LostVoters = ch.GetLostVoters()
		case "unread_operation_copies":
			c.UnreadOperationCopies = ch.GetUnreadOperationCopies()
		default:
			require.FailNow(t, "unknown confirmation", "%s asks for %q", ch.GetId(), ch.GetConfirmation())
		}

		asked = append(asked, ch.GetConfirmation())
	}

	return asked
}

// actionCall sends an action with the confirmation c; validateOnly previews it, and
// requestID is empty then.
type actionCall func(ctx context.Context, c *dcctlv1.Confirmation, validateOnly bool, requestID string) (*dcctlv1.Operation, error)

// startConfirmed previews the action of call, then starts it, every time with the
// confirmations the refusals before asked for, and returns the preview, the operation
// and the confirmations asked for. A refusal for another reason is tried again, as
// the preflight of a change that just happened may not see it yet; a start is
// repeated with the same request_id until a confirmation changes the request.
func startConfirmed(t *testing.T, call actionCall) (preview, op *dcctlv1.Operation, asked []string) {
	t.Helper()

	var (
		conf      = &dcctlv1.Confirmation{}
		seen      = make(map[string]bool)
		requestID = uuid.NewString()
	)

	retry(t, func(ctx context.Context) error {
		var (
			got *dcctlv1.Operation
			err error
		)

		if preview == nil {
			if got, err = call(ctx, conf, true, ""); err == nil {
				preview = got
			}
		}

		if err == nil {
			if got, err = call(ctx, conf, false, requestID); err == nil {
				op = got

				return nil
			}
		}

		if r := refusalOf(err); r.reason == "CONFIRMATION_REQUIRED" {
			for _, k := range confirm(t, conf, r.preflight.GetChecks()) {
				seen[k] = true
			}

			requestID = uuid.NewString()
		}

		return refused(err)
	})

	asked = slices.Sorted(maps.Keys(seen))
	t.Logf("%s %s started with confirmations %v", op.GetType(), op.GetName(), asked)

	return preview, op, asked
}

// alarmed reports whether st raises an alarm of typ for dc.
func alarmed(st *dcctlv1.Status, typ dcctlv1.Status_Alarm_Type, dc *datacenter) bool {
	return slices.ContainsFunc(st.GetAlarms(), func(a *dcctlv1.Status_Alarm) bool {
		return a.GetType() == typ && a.GetDatacenter() == dcName(dc)
	})
}

// dcState returns the state of dc in st.
func dcState(st *dcctlv1.Status, dc *datacenter) dcctlv1.Datacenter_State {
	for _, d := range st.GetDatacenters() {
		if d.GetName() == dcName(dc) {
			return d.GetState()
		}
	}

	return dcctlv1.Datacenter_STATE_UNSPECIFIED
}

// opCopy reads the copy of dcctl/op a Consul KV holds through c.
func opCopy(ctx context.Context, c *api.Client) (*dcctlv1.Operation, error) {
	e, _, err := c.KV().Get(kv.OpKey, (&api.QueryOptions{}).WithContext(ctx))
	if err != nil || e == nil {
		return nil, err
	}

	op := &dcctlv1.Operation{}

	return op, kv.DecodeProto(e.Value, op)
}
