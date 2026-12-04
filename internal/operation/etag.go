package operation

import (
	"crypto/sha256"
	"encoding/base64"

	"google.golang.org/protobuf/proto"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/kv"
)

// etagBytes is how much of the SHA-256 an etag keeps: 16 characters of
// base64url.
const etagBytes = 12

// Etag returns the etag of op: the SHA-256 of op as dcctl/op stores it,
// without its etag, cut to 12 bytes and encoded as base64url without padding.
// It changes with every change of op, and every instance computes the same
// etag for the same change, whichever copy of dcctl/op it read.
//
// It is empty for an operation that cannot be encoded, which dcctl/op cannot
// store either; an empty etag matches no request.
func Etag(op *dcctlv1.Operation) string {
	// The protojson dcctl/op stores is read back first, so the operation an
	// engine holds in memory and its copy read from a KV give the same bytes.
	stored, err := kv.EncodeProto(op)
	if err != nil {
		return ""
	}

	read := new(dcctlv1.Operation)
	if err := kv.DecodeProto(stored, read); err != nil {
		return ""
	}

	read.Etag = ""

	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(read)
	if err != nil {
		return ""
	}

	sum := sha256.Sum256(b)

	return base64.RawURLEncoding.EncodeToString(sum[:etagBytes])
}

// Current returns the operation name as resume and abandon decide on it from
// view: the copy that holds it finished, see [coord.OpView.Of], else the copy
// an instance that takes it over continues from, see [latest]. It returns nil
// when no copy holds the operation.
func Current(view coord.OpView, name string) *dcctlv1.Operation {
	if c := view.Of(name); c != nil && coord.Finished(c.Operation.GetState()) {
		return proto.CloneOf(c.Operation)
	}

	op, _ := latest(view, name)

	return op
}

// CheckEtag returns [*EtagMismatchError] when etag is not the etag of op.
func CheckEtag(op *dcctlv1.Operation, etag string) error {
	cur := Etag(op)
	if cur != "" && cur == etag {
		return nil
	}

	current := proto.CloneOf(op)
	current.Etag = cur

	return &EtagMismatchError{Current: current}
}
