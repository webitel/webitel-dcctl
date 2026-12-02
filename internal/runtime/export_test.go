package runtime

import (
	"net/http"
	"os"
)

// WriteError writes err as the gateway error handler does.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	testErrorHandler().handleError(r.Context(), nil, gatewayMarshaler(), w, r, err)
}

// TooLargeError returns the error of a request body over the limit.
func TooLargeError() error {
	return bodyError(&http.MaxBytesError{Limit: maxRequestBody})
}

// BodyTimeoutError returns the error of a request body that timed out.
func BodyTimeoutError() error {
	return bodyError(os.ErrDeadlineExceeded)
}
