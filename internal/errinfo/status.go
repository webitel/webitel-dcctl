package errinfo

import (
	"strconv"
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/protoadapt"

	"github.com/webitel/webitel-go-kit/pkg/errors"
)

// key is the type of the values this package attaches to an error, so they
// cannot collide with the values of other packages.
type key int

const (
	reasonKey key = iota
	messageKey
	metadataKey
	detailsKey
)

// String returns the name a logged error shows the value under.
func (k key) String() string {
	switch k {
	case reasonKey:
		return "reason"
	case messageKey:
		return "message"
	case metadataKey:
		return "metadata"
	case detailsKey:
		return "details"
	}

	return "key(" + strconv.Itoa(int(k)) + ")"
}

// WithReason makes an error a dcctl error with reason r: it attaches r, its
// gRPC code and HTTP id, and the text of the error it wraps as the message
// the client gets. Text wrapped around the error later never reaches the
// client.
func WithReason(r Reason) errors.Wrapper {
	return errors.WrapperFunc(func(err error) error {
		err = errors.Set(err, messageKey, err.Error())
		err = errors.Set(err, reasonKey, r)

		if id := r.ID(); id != "" {
			err = errors.WithID(id).Wrap(err)
		}

		return errors.WithCode(r.Code()).Wrap(err)
	})
}

// WithMetadata attaches the metadata of the ErrorInfo of a dcctl error.
func WithMetadata(md map[string]string) errors.Wrapper {
	return errors.WithValue(metadataKey, md)
}

// WithDetails attaches the details a dcctl error carries after its
// ErrorInfo, in order.
func WithDetails(details ...proto.Message) errors.Wrapper {
	return errors.WithValue(detailsKey, details)
}

// KVUnavailable returns the KV_UNAVAILABLE error with msg. datacenters are
// the datacenters whose Consul KV could not be read; the metadata lists them
// in `datacenters`, comma separated, and leaves the key out when there are
// none.
func KVUnavailable(msg string, datacenters []string) error {
	var md map[string]string
	if len(datacenters) > 0 {
		md = map[string]string{"datacenters": strings.Join(datacenters, ",")}
	}

	return errors.New(msg, WithReason(ReasonKVUnavailable), WithMetadata(md))
}

// Status returns the gRPC status err answers with, and false when it carries
// none. A dcctl error answers with the code of its reason, its message, an
// ErrorInfo with the reason and metadata, then its details; a gRPC status in
// the chain answers as it is. The text wrapped around either is left out.
//
// An error with a gRPC code but no reason of the contract, such as a go-kit
// error from another package, carries no status: its text was not written
// for the client.
func Status(err error) (*status.Status, bool) {
	if e, ok := lookup(value[Reason](err, reasonKey)); ok {
		return newStatus(e, err), true
	}

	var gs interface{ GRPCStatus() *status.Status }
	if errors.As(err, &gs) {
		return gs.GRPCStatus(), true
	}

	return nil, false
}

// Error returns the error of the gRPC status of [Status], or err when it
// carries none.
func Error(err error) error {
	if st, ok := Status(err); ok {
		return st.Err()
	}

	return err
}

func newStatus(e entry, err error) *status.Status {
	msg := value[string](err, messageKey)
	md := value[map[string]string](err, metadataKey)
	details := value[[]proto.Message](err, detailsKey)

	st := status.New(e.code, msg)

	withInfo, werr := st.WithDetails(&errdetails.ErrorInfo{Domain: Domain, Reason: string(e.reason), Metadata: md})
	if werr != nil {
		return st
	}

	v1 := make([]protoadapt.MessageV1, 0, len(details))
	for _, d := range details {
		v1 = append(v1, protoadapt.MessageV1Of(d))
	}

	withDetails, werr := withInfo.WithDetails(v1...)
	if werr != nil {
		// Only a detail that cannot be marshaled gets here; the reason still
		// reaches the client.
		return withInfo
	}

	return withDetails
}

// value returns the value of k on err, the zero T without one.
func value[T any](err error, k key) T {
	if v, ok := errors.Value(err, k).(T); ok {
		return v
	}

	var zero T

	return zero
}

// InfoOf returns the dcctl ErrorInfo of the status err answers with
// ([Status]), nil when there is none.
func InfoOf(err error) *errdetails.ErrorInfo {
	st, ok := Status(err)
	if !ok {
		return nil
	}

	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetDomain() == Domain {
			return info
		}
	}

	return nil
}

// ReasonOf returns the reason of [InfoOf], "" without one.
func ReasonOf(err error) Reason {
	return Reason(InfoOf(err).GetReason())
}
