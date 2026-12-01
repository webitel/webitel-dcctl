package api

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	kiterrors "github.com/webitel/webitel-go-kit/pkg/errors"
	"github.com/webitel/webitel-go-kit/pkg/logging"

	"github.com/webitel/webitel-dcctl/internal/errinfo"
)

// errNoCycle is the answer of a read from the status before the first
// collection cycle finished: an empty status would look like an installation
// with nothing wrong.
var errNoCycle = kiterrors.New("no collection cycle has finished yet", errinfo.WithReason(errinfo.ReasonStatusNotReady))

// rpcError returns err as the API answers it. A dcctl error or a status error
// in the chain is answered with its status ([errinfo.Status]), without the
// text that wraps it; a context error with its code and a fixed message.
// Anything else, a go-kit error with a code but no dcctl reason too, is
// logged and answered with Internal and msg. The text around an error may
// name addresses of the installation, and the client sees the message.
func rpcError(ctx context.Context, log *logging.Logger, msg string, err error) error {
	if st, ok := errinfo.Status(err); ok {
		return st.Err()
	}

	switch {
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, "request canceled")
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, "request deadline exceeded")
	}

	log.ErrorCtx(ctx, msg, logging.Err(err))

	return status.Error(codes.Internal, msg)
}

func datacenterNotFound(dc string) error {
	return kiterrors.New(fmt.Sprintf("datacenter %s not found", dc), errinfo.WithReason(errinfo.ReasonDatacenterNotFound),
		errinfo.WithMetadata(map[string]string{"datacenter": datacenterName(dc)}))
}
