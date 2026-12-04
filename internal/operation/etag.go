package operation

import (
	"crypto/sha256"
	"encoding/base64"
	"strconv"

	"google.golang.org/protobuf/proto"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/coord"
)

// etagBytes is how much of the SHA-256 an etag keeps: 16 characters of
// base64url.
const etagBytes = 12

// Etag returns the etag of op: the SHA-256 of its name, revision, update_time
// and state, cut to 12 bytes and encoded as base64url without padding. Every
// save of an operation gives it the next revision and a new update_time, so
// the etag changes with every change, and the copies of one change have one
// etag. The fields it hashes are in every version of the schema: instances
// that know different fields of the operation compute the same etag.
func Etag(op *dcctlv1.Operation) string {
	ut := op.GetUpdateTime()

	b := make([]byte, 0, 96)
	b = append(b, op.GetName()...)
	b = append(b, 0)
	b = strconv.AppendInt(b, op.GetRevision(), 10)
	b = append(b, 0)
	b = strconv.AppendInt(b, ut.GetSeconds(), 10)
	b = append(b, '.')
	b = strconv.AppendInt(b, int64(ut.GetNanos()), 10)
	b = append(b, 0)
	b = strconv.AppendInt(b, int64(op.GetState()), 10)

	sum := sha256.Sum256(b)

	return base64.RawURLEncoding.EncodeToString(sum[:etagBytes])
}

// CheckEtag returns [*EtagMismatchError] when etag is not the etag of op.
func CheckEtag(op *dcctlv1.Operation, etag string) error {
	cur := Etag(op)
	if cur == etag {
		return nil
	}

	current := proto.CloneOf(op)
	current.Etag = cur

	return &EtagMismatchError{Current: current}
}

// CheckEtagIn is [CheckEtag] on the operation name as [coord.OpView.Of] picks
// it from view. It returns nil when no copy holds the operation: the action
// answers then why it is not found.
func CheckEtagIn(view coord.OpView, name, etag string) error {
	c := view.Of(name)
	if c == nil {
		return nil
	}

	return CheckEtag(c.Operation, etag)
}
