package runtime

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"

	"github.com/webitel/webitel-go-kit/pkg/errors"
	"github.com/webitel/webitel-go-kit/pkg/logging"

	"github.com/webitel/webitel-dcctl/internal/errinfo"
)

// httpHandler routes gRPC to the gRPC server, /api/ to the gateway and the
// rest to the UI.
func (r *Runtime) httpHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/api/", r.guardAPI(r.limitBody(http.StripPrefix("/api", r.gateway))))

	if r.ui != nil {
		mux.Handle("/", r.ui)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.ProtoMajor == 2 && strings.HasPrefix(req.Header.Get("Content-Type"), "application/grpc") {
			r.httpGRPC.ServeHTTP(w, req)

			return
		}

		mux.ServeHTTP(w, req)
	})
}

// limitBody reads the request body before next within bodyTimeout. It fails
// with HTTP 413 when the body is larger than maxRequestBody and with HTTP 408
// when it does not arrive in time. The generated gateway turns a read error
// into InvalidArgument and drops the cause, so the body is read here.
func (r *Runtime) limitBody(next http.Handler) http.Handler {
	m := gatewayMarshaler()

	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rc := http.NewResponseController(w)

		// Without deadline support the body is still bounded by maxRequestBody.
		deadline := true
		if err := rc.SetReadDeadline(time.Now().Add(r.bodyTimeout)); err != nil {
			deadline = false

			if !errors.Is(err, http.ErrNotSupported) {
				r.log.WarnCtx(req.Context(), "set request body read deadline", logging.Err(err))
			}
		}

		body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxRequestBody))
		if err != nil {
			r.handleError(req.Context(), r.gateway, m, w, req, bodyError(err))

			return
		}

		if deadline {
			if err := rc.SetReadDeadline(time.Time{}); err != nil {
				r.log.WarnCtx(req.Context(), "reset request body read deadline", logging.Err(err))
			}
		}

		read := *req
		read.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, &read)
	})
}

// bodyError returns the REQUEST_INVALID error of a failed body read, with
// HTTP 413 for a body over the limit and HTTP 408 for one that timed out.
func bodyError(err error) error {
	var tooLarge *http.MaxBytesError

	switch {
	case errors.As(err, &tooLarge):
		return requestInvalid(http.StatusRequestEntityTooLarge, fmt.Sprintf("request body is larger than %d bytes", tooLarge.Limit))
	case errors.Is(err, os.ErrDeadlineExceeded):
		return requestInvalid(http.StatusRequestTimeout, "request body was not received in time")
	}

	return errinfo.Error(errors.New("read request body: "+err.Error(), errinfo.WithReason(errinfo.ReasonRequestInvalid)))
}

// requestInvalid returns the REQUEST_INVALID error with msg answered with
// httpStatus.
func requestInvalid(httpStatus int, msg string) error {
	return &runtime.HTTPStatusError{
		HTTPStatus: httpStatus,
		Err:        errinfo.Error(errors.New(msg, errinfo.WithReason(errinfo.ReasonRequestInvalid))),
	}
}

// guardAPI runs Config.APIGuard before next.
func (r *Runtime) guardAPI(next http.Handler) http.Handler {
	guard := r.cfg.APIGuard
	if guard == nil {
		return next
	}

	m := gatewayMarshaler()

	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if err := guard(req); err != nil {
			r.handleError(req.Context(), r.gateway, m, w, req, err)

			return
		}

		next.ServeHTTP(w, req)
	})
}
