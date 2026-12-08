package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/webitel/webitel-go-kit/infra/health"
	"github.com/webitel/webitel-go-kit/pkg/logging"
	"github.com/webitel/webitel-go-kit/pkg/logging/logtest"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
	"github.com/webitel/webitel-dcctl/internal/runtime"
	"github.com/webitel/webitel-dcctl/internal/testpki"
	"github.com/webitel/webitel-dcctl/internal/validation"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// harness is the API served by a real runtime on loopback: gRPC over h2c and
// the gateway under /api/ on listen.http.
type harness struct {
	conn *grpc.ClientConn
	base string
	logs *logtest.Recorder
}

// testOptions are Options with the example status, a verifier without checks
// and nothing else.
func testOptions() Options {
	return Options{
		Address:    observerAddress,
		Status:     fakeStatusSource{st: exampleStatus(), ok: true},
		Operations: fakeOperations{},
		Journal:    fakeJournal{resp: &dcctlv1.ListJournalEntriesResponse{}},
		Verifier:   fakeVerifier{},
	}
}

func startAPI(t *testing.T, opts Options, extra ...grpc.StreamServerInterceptor) harness {
	t.Helper()

	logs := logtest.NewRecorder()
	log := logging.New(logging.WithProvider(logs))
	opts.Log = log

	v, err := protovalidate.New()
	require.NoError(t, err)

	rt, err := runtime.New(runtime.Config{
		HTTP:   "127.0.0.1:0",
		Peer:   "127.0.0.1:0",
		Health: "127.0.0.1:0",
		TLS:    testpki.New(t, "test ca").Files(t, "127.0.0.1"),
		HTTPOptions: []grpc.ServerOption{
			grpc.ChainUnaryInterceptor(errinfo.UnaryServerInterceptor(), validation.UnaryServerInterceptor(v)),
			grpc.ChainStreamInterceptor(append([]grpc.StreamServerInterceptor{errinfo.StreamServerInterceptor()},
				append(extra, validation.StreamServerInterceptor(v))...)...),
		},
		HealthConfig: health.Config{
			Interval: 50 * time.Millisecond, Timeout: 40 * time.Millisecond, MinUnready: 50 * time.Millisecond,
			StaleAfter: time.Second, DrainHold: 10 * time.Millisecond,
		},
		StopTimeout: 2 * time.Second,
	}, log)
	require.NoError(t, err)
	require.NoError(t, Register(t.Context(), rt, opts))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() { done <- rt.Run(ctx) }()

	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
	})

	select {
	case <-rt.Started():
	case err := <-done:
		require.FailNow(t, "runtime stopped", "err: %v", err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "runtime did not start")
	}

	addr := rt.HTTPAddr().String()

	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return harness{conn: conn, base: "http://" + addr, logs: logs}
}

func callCtx(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)

	return ctx
}

type httpResult struct {
	code   int
	header http.Header
	body   string
}

func (h harness) get(t *testing.T, path string, header ...string) httpResult {
	t.Helper()

	req, err := http.NewRequestWithContext(callCtx(t), http.MethodGet, h.base+path, nil)
	require.NoError(t, err)

	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}

	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()

	resp, err := client.Do(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return httpResult{code: resp.StatusCode, header: resp.Header, body: string(body)}
}

// logged reports whether some record of the harness holds text in its body
// or attributes.
func (h harness) logged(text string) bool {
	for _, r := range h.logs.Records() {
		if strings.Contains(r.Body().AsString(), text) {
			return true
		}

		for _, kv := range r.Attributes() {
			if strings.Contains(kv.Value.String(), text) {
				return true
			}
		}
	}

	return false
}

func assertCode(t *testing.T, want codes.Code, err error) *status.Status {
	t.Helper()

	st, ok := status.FromError(errinfo.Error(err))
	require.True(t, ok, "not a status error: %v", err)
	assert.Equal(t, want, st.Code(), st.Message())

	return st
}

// reasonOf returns the ErrorInfo reason of st, "" without one.
func reasonOf(st *status.Status) errinfo.Reason {
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetDomain() == errinfo.Domain {
			return errinfo.Reason(info.GetReason())
		}
	}

	return ""
}

func testLogger() *logging.Logger {
	return logging.New(logging.WithProvider(logtest.NewRecorder()))
}

const swaggerPath = "../../api/dcctl.swagger.json"

// swaggerExample returns the application/json example of the response code
// of the method on path, as raw JSON.
func swaggerExample(t *testing.T, path, method, code string) string {
	t.Helper()

	raw, err := os.ReadFile(swaggerPath)
	require.NoError(t, err)

	var doc struct {
		Paths map[string]map[string]struct {
			Responses map[string]struct {
				Examples map[string]json.RawMessage `json:"examples"`
			} `json:"responses"`
		} `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))

	ex, ok := doc.Paths[path][method].Responses[code].Examples["application/json"]
	require.True(t, ok, "no example for %s %s %s", method, path, code)

	return string(ex)
}

// unproducible are JSON paths of a swagger example the server cannot give,
// each with the reason; '*' matches every array element.
type unproducible map[string]string

// assertExample compares got with the example after dropping skip from both.
func assertExample(t *testing.T, example, got string, skip unproducible) {
	t.Helper()

	var want, have any
	require.NoError(t, json.Unmarshal([]byte(example), &want))
	require.NoError(t, json.Unmarshal([]byte(got), &have))

	for p := range skip {
		dropPath(want, strings.Split(p, "."))
		dropPath(have, strings.Split(p, "."))
	}

	wantJSON, err := json.Marshal(want)
	require.NoError(t, err)

	haveJSON, err := json.Marshal(have)
	require.NoError(t, err)

	assert.JSONEq(t, string(wantJSON), string(haveJSON))
}

func dropPath(v any, path []string) {
	if len(path) == 0 {
		return
	}

	switch node := v.(type) {
	case map[string]any:
		if len(path) == 1 {
			delete(node, path[0])

			return
		}

		dropPath(node[path[0]], path[1:])
	case []any:
		if path[0] == "*" {
			for _, e := range node {
				dropPath(e, path[1:])
			}

			return
		}

		if i, err := strconv.Atoi(path[0]); err == nil && i < len(node) {
			dropPath(node[i], path[1:])
		}
	}
}

// gatewayJSON marshals m as the gateway does.
func gatewayJSON(t *testing.T, m proto.Message) string {
	t.Helper()

	b, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(m)
	require.NoError(t, err)

	return string(b)
}
