package runtime

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
)

// jsonBody returns an empty JSON object padded with spaces to size bytes.
// jsonBody returns a body of size bytes that a resume takes as valid.
func jsonBody(size int) string {
	const body = `{"etag":"e"}`

	return body + strings.Repeat(" ", size-len(body))
}

// unsized hides the length of s, so the client sends it chunked.
func unsized(s string) io.Reader {
	return struct{ io.Reader }{strings.NewReader(s)}
}

func sized(s string) io.Reader {
	return strings.NewReader(s)
}

// jsonHeader returns the JSON content type and, unless empty, authorization.
func jsonHeader(authorization string) http.Header {
	h := authHeader(authorization)
	h.Set("Content-Type", "application/json")

	return h
}

func TestLimitBodyTooLarge(t *testing.T) {
	rt, _ := newAuthRuntime(t, newTestPKI(t), nil)
	url := "http://" + rt.httpLn.Addr().String() + "/api/v1/operations/op1:resume"

	tests := []struct {
		name          string
		authorization string
		body          func(string) io.Reader
	}{
		{"content_length", basicAuth("alice", alicePassword), sized},
		{"chunked", basicAuth("alice", alicePassword), unsized},
		{"unauthenticated", "", sized},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := httpDo(t, http.MethodPost, url, jsonHeader(tt.authorization), tt.body(jsonBody(maxRequestBody+1)))

			assert.Equal(t, http.StatusRequestEntityTooLarge, resp.code)
			assert.JSONEq(t, `{
				"id": "dcctl.request.invalid",
				"code": 413,
				"status": "Request Entity Too Large",
				"detail": "request body is larger than 1048576 bytes"
			}`, string(resp.body))
		})
	}
}

func TestLimitBodyAtLimit(t *testing.T) {
	rt, _ := newAuthRuntime(t, newTestPKI(t), nil)
	url := "http://" + rt.httpLn.Addr().String() + "/api/v1/operations/op1:resume"

	tests := []struct {
		name string
		body func(string) io.Reader
	}{
		{"content_length", sized},
		{"chunked", unsized},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			header := jsonHeader(basicAuth("alice", alicePassword))
			resp := httpDo(t, http.MethodPost, url, header, tt.body(jsonBody(maxRequestBody)))

			assert.Equal(t, http.StatusNotImplemented, resp.code, "the request reaches the service: %s", resp.body)
		})
	}
}

func TestLimitBodyContentTypeFirst(t *testing.T) {
	rt, _ := newAuthRuntime(t, newTestPKI(t), nil)
	url := "http://" + rt.httpLn.Addr().String() + "/api/v1/operations/op1:resume"

	header := http.Header{}
	header.Set("Content-Type", "text/plain")

	resp := httpDo(t, http.MethodPost, url, header, sized(jsonBody(maxRequestBody+1)))

	assert.Equal(t, http.StatusUnsupportedMediaType, resp.code, "%s", resp.body)
}

func TestLimitBodyStalled(t *testing.T) {
	rt := newTestRuntime(t, testConfig(newTestPKI(t)), &fakeStatus{})
	rt.bodyTimeout = 200 * time.Millisecond
	start(t, rt)

	url := "http://" + rt.httpLn.Addr().String() + "/api/v1/operations/op1:resume"

	http1 := new(http.Protocols)
	http1.SetHTTP1(true)

	h2c := new(http.Protocols)
	h2c.SetUnencryptedHTTP2(true)

	tests := []struct {
		name      string
		protocols *http.Protocols
		major     int
	}{
		{"http1", http1, 1},
		{"h2c", h2c, 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Protocols: tt.protocols}}
			defer client.CloseIdleConnections()

			body, stall := io.Pipe()
			defer stall.Close()

			go func() { _, _ = stall.Write([]byte(`{"name":`)) }()

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, body)
			require.NoError(t, err)

			req.Header.Set("Content-Type", "application/json")

			resp, err := client.Do(req)
			require.NoError(t, err)

			defer resp.Body.Close()

			data, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			assert.Equal(t, tt.major, resp.ProtoMajor)
			assert.Equal(t, http.StatusRequestTimeout, resp.StatusCode)
			assert.JSONEq(t, `{
				"id": "dcctl.request.invalid",
				"code": 408,
				"status": "Request Timeout",
				"detail": "request body was not received in time"
			}`, string(data))
		})
	}
}

func TestMaxRecvMsgSize(t *testing.T) {
	p := newTestPKI(t)
	rt := newTestRuntime(t, testConfig(p), &fakeStatus{})
	start(t, rt)

	tests := []struct {
		name  string
		addr  string
		creds credentials.TransportCredentials
	}{
		{"http", rt.httpLn.Addr().String(), insecure.NewCredentials()},
		{"peer", rt.peerLn.Addr().String(), credentials.NewTLS(p.clientTLS(t, certSigned))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := dcctlv1.NewOperationServiceClient(grpcClient(t, tt.addr, tt.creds))
			req := &dcctlv1.GetOperationRequest{Name: strings.Repeat("x", maxRequestBody)}

			_, err := client.GetOperation(callCtx(t), req)
			assert.Equal(t, codes.ResourceExhausted, status.Code(err), "GetOperation() error = %v", err)
		})
	}
}
