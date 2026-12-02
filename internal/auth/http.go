package auth

import (
	"mime"
	"net/http"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"

	kiterrors "github.com/webitel/webitel-go-kit/pkg/errors"

	"github.com/webitel/webitel-dcctl/internal/errinfo"
)

// CheckAPIRequest applies the HTTP rules of the gateway that the gRPC
// interceptors cannot see: a request with a body must be application/json,
// so that a cross-site form or text/plain request cannot reach an action.
// It returns a REQUEST_INVALID *runtime.HTTPStatusError with 415 otherwise.
//
// The gateway reads credentials only from the Authorization header and sets
// no CORS headers, so neither needs a check here.
func CheckAPIRequest(r *http.Request) error {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
	default:
		return nil
	}

	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil && mt == "application/json" {
		return nil
	}

	return &runtime.HTTPStatusError{
		HTTPStatus: http.StatusUnsupportedMediaType,
		Err:        errinfo.Error(kiterrors.New("content type must be application/json", errinfo.WithReason(errinfo.ReasonRequestInvalid))),
	}
}
