package runtime

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/net/http2"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/webitel/webitel-go-kit/infra/health"
	"github.com/webitel/webitel-go-kit/pkg/logging"
	"github.com/webitel/webitel-go-kit/pkg/logging/logtest"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/auth"
	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func testLogger() *logging.Logger {
	return logging.New(logging.WithProvider(logtest.NewRecorder()))
}

func testConfig(p testPKI) Config {
	return Config{
		HTTP:   "127.0.0.1:0",
		Peer:   "127.0.0.1:0",
		Health: "127.0.0.1:0",
		TLS:    p.files,
		HealthConfig: health.Config{
			Interval:   50 * time.Millisecond,
			Timeout:    40 * time.Millisecond,
			MinUnready: 50 * time.Millisecond,
			StaleAfter: time.Second,
			DrainHold:  10 * time.Millisecond,
		},
		StopTimeout: 2 * time.Second,
	}
}

// newTestRuntime builds a runtime with the fake StatusService and
// OperationService on gRPC and the gateway.
func newTestRuntime(t *testing.T, cfg Config, st *fakeStatus) *Runtime {
	t.Helper()

	rt, err := New(cfg, testLogger())
	require.NoError(t, err)

	rt.RegisterService(&dcctlv1.StatusService_ServiceDesc, st)
	rt.RegisterService(&dcctlv1.OperationService_ServiceDesc, fakeOperations{})
	require.NoError(t, rt.RegisterGateway(t.Context(), dcctlv1.RegisterStatusServiceHandler))
	require.NoError(t, rt.RegisterGateway(t.Context(), dcctlv1.RegisterOperationServiceHandler))

	return rt
}

// start runs rt until the returned stop is called or the test ends; stop
// returns the error of Run.
func start(t *testing.T, rt *Runtime) (stop func() error) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() { done <- rt.Run(ctx) }()

	select {
	case <-rt.started:
	case err := <-done:
		cancel()
		require.FailNow(t, "Run returned before start", "err: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		require.FailNow(t, "runtime did not start")
	}

	stop = sync.OnceValue(func() error {
		cancel()

		return <-done
	})

	t.Cleanup(func() { _ = stop() })

	return stop
}

func grpcClient(t *testing.T, addr string, creds credentials.TransportCredentials) *grpc.ClientConn {
	t.Helper()

	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(creds))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

// httpResult is a response read to the end.
type httpResult struct {
	code   int
	header http.Header
	body   []byte
}

func httpGet(t *testing.T, url string) httpResult {
	t.Helper()

	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)

	resp, err := client.Do(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return httpResult{code: resp.StatusCode, header: resp.Header, body: body}
}

func callCtx(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)

	return ctx
}

func TestListenHTTPServesGRPCAndGateway(t *testing.T) {
	rt := newTestRuntime(t, testConfig(newTestPKI(t)), &fakeStatus{})
	start(t, rt)

	conn := grpcClient(t, rt.httpLn.Addr().String(), insecure.NewCredentials())
	got, err := dcctlv1.NewStatusServiceClient(conn).GetStatus(callCtx(t), &dcctlv1.GetStatusRequest{})
	require.NoError(t, err)
	assert.Equal(t, "datacenters/dc_a", got.GetDetectedActiveDatacenter())

	resp := httpGet(t, "http://"+rt.httpLn.Addr().String()+"/api/v1/status")
	assert.Equal(t, http.StatusOK, resp.code)
	assert.JSONEq(t, `{"name":"status","detected_active_datacenter":"datacenters/dc_a"}`, string(resp.body))
}

func TestGatewayError(t *testing.T) {
	rt := newTestRuntime(t, testConfig(newTestPKI(t)), &fakeStatus{})
	start(t, rt)

	resp := httpGet(t, "http://"+rt.httpLn.Addr().String()+"/api/v1/status:verify")

	assert.Equal(t, http.StatusBadRequest, resp.code)
	assert.Empty(t, resp.header.Values("Www-Authenticate"))
	assert.JSONEq(t, `{
		"id": "dcctl.preflight.failed",
		"code": 400,
		"status": "Bad Request",
		"detail": "preflight failed",
		"violations": [{"type": "check", "subject": "coord.lock_free", "description": "dcctl/lock is held"}],
		"preflight": {"checks": [{"id": "coord.lock_free", "result": "FAIL"}]}
	}`, string(resp.body))
}

func TestGatewayStreamError(t *testing.T) {
	rt := newTestRuntime(t, testConfig(newTestPKI(t)), &fakeStatus{})
	start(t, rt)

	resp := httpGet(t, "http://"+rt.httpLn.Addr().String()+"/api/v1/operations/op1:watch")
	assert.Equal(t, http.StatusOK, resp.code)

	var lines []string
	for sc := bufio.NewScanner(strings.NewReader(string(resp.body))); sc.Scan(); {
		lines = append(lines, sc.Text())
	}

	require.Len(t, lines, 2)
	assert.JSONEq(t, `{"result":{"name":"operations/op1"}}`, lines[0])
	assert.JSONEq(t, `{"error":{
		"id": "dcctl.operation.not_found",
		"code": 404,
		"status": "Not Found",
		"detail": "operation not found",
		"metadata": {"operation": "operations/op1"}
	}}`, lines[1])
}

func TestGatewayStreamErrorBeforeFirstMessage(t *testing.T) {
	rt := newTestRuntime(t, testConfig(newTestPKI(t)), &fakeStatus{})
	start(t, rt)

	resp := httpGet(t, "http://"+rt.httpLn.Addr().String()+"/api/v1/"+missingOperation+":watch")

	assert.Equal(t, http.StatusNotFound, resp.code)
	assert.JSONEq(t, `{"error":{
		"id": "dcctl.operation.not_found",
		"code": 404,
		"status": "Not Found",
		"detail": "operation not found",
		"metadata": {"operation": "operations/missing"}
	}}`, string(resp.body))
}

func TestHTTPRouting(t *testing.T) {
	rt := newTestRuntime(t, testConfig(newTestPKI(t)), &fakeStatus{})
	rt.HandleUI(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ui")
	}))
	start(t, rt)

	base := "http://" + rt.httpLn.Addr().String()

	resp := httpGet(t, base+"/api/v1/nope")
	assert.Equal(t, http.StatusNotFound, resp.code)
	assert.JSONEq(t, `{"code":404,"status":"Not Found","detail":"Not Found"}`, string(resp.body))

	resp = httpGet(t, base+"/datacenters/dc_a")
	assert.Equal(t, http.StatusOK, resp.code)
	assert.Equal(t, "ui", string(resp.body))
}

func TestStartedHTTPAddr(t *testing.T) {
	rt := newTestRuntime(t, testConfig(newTestPKI(t)), &fakeStatus{})
	assert.Nil(t, rt.HTTPAddr(), "no address before Run")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- rt.Run(ctx) }()

	select {
	case <-rt.Started():
	case <-time.After(5 * time.Second):
		require.FailNow(t, "runtime did not start")
	}

	resp := httpGet(t, "http://"+rt.HTTPAddr().String()+"/api/v1/status")
	assert.Equal(t, http.StatusOK, resp.code)

	cancel()
	require.NoError(t, <-done)
}

func TestHTTPWithoutUI(t *testing.T) {
	rt := newTestRuntime(t, testConfig(newTestPKI(t)), &fakeStatus{})
	start(t, rt)

	resp := httpGet(t, "http://"+rt.httpLn.Addr().String()+"/")
	assert.Equal(t, http.StatusNotFound, resp.code)
}

func TestHTTPMaxHeaderBytes(t *testing.T) {
	rt := newTestRuntime(t, testConfig(newTestPKI(t)), &fakeStatus{})
	start(t, rt)

	url := "http://" + rt.httpLn.Addr().String() + "/api/v1/status"

	tests := []struct {
		name string
		size int
		code int
	}{
		{"under", maxHeaderBytes / 2, http.StatusOK},
		// The server reads 4 KiB past MaxHeaderBytes before it refuses.
		{"over", maxHeaderBytes + 8<<10, http.StatusRequestHeaderFieldsTooLarge},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			header := http.Header{}
			header.Set("X-Padding", strings.Repeat("x", tt.size))

			resp := httpDo(t, http.MethodGet, url, header, nil)
			assert.Equal(t, tt.code, resp.code, "%s", resp.body)
		})
	}
}

func TestHTTPH2CSettings(t *testing.T) {
	rt := newTestRuntime(t, testConfig(newTestPKI(t)), &fakeStatus{})
	start(t, rt)

	var d net.Dialer

	conn, err := d.DialContext(t.Context(), "tcp", rt.httpLn.Addr().String())
	require.NoError(t, err)

	defer conn.Close()

	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

	_, err = io.WriteString(conn, http2.ClientPreface)
	require.NoError(t, err)

	fr := http2.NewFramer(conn, conn)
	require.NoError(t, fr.WriteSettings())

	f, err := fr.ReadFrame()
	require.NoError(t, err)

	settings, ok := f.(*http2.SettingsFrame)
	require.True(t, ok, "first server frame is %T, want SETTINGS", f)
	require.False(t, settings.IsAck())

	streams, ok := settings.Value(http2.SettingMaxConcurrentStreams)
	require.True(t, ok, "SETTINGS_MAX_CONCURRENT_STREAMS not sent")
	assert.EqualValues(t, maxConcurrentStreams, streams)

	headerList, ok := settings.Value(http2.SettingMaxHeaderListSize)
	require.True(t, ok, "SETTINGS_MAX_HEADER_LIST_SIZE not sent")
	assert.GreaterOrEqual(t, headerList, uint32(maxHeaderBytes))
	assert.Less(t, headerList, uint32(2*maxHeaderBytes))
}

// rawGet sends a GET of / on conn.
func rawGet(t *testing.T, conn net.Conn) {
	t.Helper()

	_, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: dcctl\r\n\r\n")
	require.NoError(t, err)
}

// readStatus reads a response from conn and returns its status code.
func readStatus(conn net.Conn) (int, error) {
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return 0, err
	}

	return resp.StatusCode, resp.Body.Close()
}

// saturateHTTP fills the connections of listen.http at addr: maxHTTPConns
// answered ones, held by keep-alive, and one past the limit with a request
// sent.
func saturateHTTP(t *testing.T, addr string) (conns []net.Conn, extra net.Conn) {
	t.Helper()

	dial := func() net.Conn {
		var d net.Dialer

		conn, err := d.DialContext(t.Context(), "tcp", addr)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })

		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

		return conn
	}

	// A response proves the server accepted the connection.
	conns = make([]net.Conn, maxHTTPConns)
	for i := range conns {
		conns[i] = dial()
		rawGet(t, conns[i])

		code, err := readStatus(conns[i])
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, code)
	}

	extra = dial()
	rawGet(t, extra)

	return conns, extra
}

func TestHTTPMaxConns(t *testing.T) {
	rt := newTestRuntime(t, testConfig(newTestPKI(t)), &fakeStatus{})
	start(t, rt)

	conns, extra := saturateHTTP(t, rt.httpLn.Addr().String())

	// The server never reads a connection past the limit, so the wait ends
	// only by the deadline.
	require.NoError(t, extra.SetReadDeadline(time.Now().Add(200*time.Millisecond)))

	_, err := readStatus(extra)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded, "a connection past the limit is served")

	require.NoError(t, conns[0].Close())
	require.NoError(t, extra.SetReadDeadline(time.Now().Add(5*time.Second)))

	code, err := readStatus(extra)
	require.NoError(t, err, "a closed connection frees its place")
	assert.Equal(t, http.StatusNotFound, code)
}

func TestHTTPSaturatedShutdown(t *testing.T) {
	cfg := testConfig(newTestPKI(t))
	cfg.StopTimeout = 20 * time.Second

	rt := newTestRuntime(t, cfg, &fakeStatus{})
	stop := start(t, rt)

	saturateHTTP(t, rt.httpLn.Addr().String())

	began := time.Now()

	require.NoError(t, stop())

	// Run cuts a stop that outlasts StopTimeout and still returns nil, so
	// only the time shows a blocked shutdown.
	assert.Less(t, time.Since(began), cfg.StopTimeout/2)
}

// freeAddr returns a loopback address with a port that was free a moment ago.
func freeAddr(t *testing.T) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	return addr
}

func TestRunHTTPPortBusy(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = busy.Close() })

	cfg := testConfig(newTestPKI(t))
	cfg.HTTP = busy.Addr().String()
	cfg.Peer = freeAddr(t)

	rt := newTestRuntime(t, cfg, &fakeStatus{})

	require.ErrorContains(t, rt.Run(t.Context()), "listen.http: ")

	peer, err := net.Listen("tcp", cfg.Peer)
	require.NoError(t, err, "listen.peer must be released")
	require.NoError(t, peer.Close())
}

func TestPeerRequiresClientCert(t *testing.T) {
	p := newTestPKI(t)
	rt := newTestRuntime(t, testConfig(p), &fakeStatus{})
	start(t, rt)

	tests := []struct {
		name string
		cert clientCert
		want codes.Code
	}{
		{"no_certificate", certNone, codes.Unavailable},
		{"foreign_ca", certForeign, codes.Unavailable},
		{"signed_by_ca", certSigned, codes.OK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			creds := credentials.NewTLS(p.clientTLS(t, tt.cert))
			conn := grpcClient(t, rt.peerLn.Addr().String(), creds)

			_, err := dcctlv1.NewStatusServiceClient(conn).GetStatus(callCtx(t), &dcctlv1.GetStatusRequest{})
			assert.Equal(t, tt.want, status.Code(err), "GetStatus() error = %v", err)
		})
	}
}

func TestHealthEndpoints(t *testing.T) {
	rt := newTestRuntime(t, testConfig(newTestPKI(t)), &fakeStatus{})
	start(t, rt)

	base := "http://" + rt.healthSrv.Addr()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		resp := httpGet(t, base+"/readyz")
		assert.Equal(c, http.StatusOK, resp.code)
	}, 5*time.Second, 20*time.Millisecond)

	resp := httpGet(t, base+"/livez")
	assert.Equal(t, http.StatusOK, resp.code)

	resp = httpGet(t, base+"/healthz")
	assert.Equal(t, http.StatusOK, resp.code)

	var got struct {
		Status string `json:"status"`
		Checks []struct {
			System string `json:"system"`
			Name   string `json:"name"`
			Group  string `json:"group"`
			Status string `json:"status"`
		} `json:"checks"`
	}
	require.NoError(t, json.Unmarshal(resp.body, &got))

	assert.Equal(t, "ready", got.Status)

	keys := make(map[string]string, len(got.Checks))
	for _, c := range got.Checks {
		keys[c.System+"/"+c.Name] = c.Group + ":" + c.Status
	}

	assert.Equal(t, map[string]string{"http/api": "critical:ok", "http/peer": "critical:ok"}, keys)
}

// healthChecks returns group:status of every check by system/name, read
// from /healthz.
func healthChecks(t *testing.T, rt *Runtime) map[string]string {
	t.Helper()

	resp := httpGet(t, "http://"+rt.healthSrv.Addr()+"/healthz")

	var got struct {
		Checks []struct {
			System string `json:"system"`
			Name   string `json:"name"`
			Group  string `json:"group"`
			Status string `json:"status"`
		} `json:"checks"`
	}
	require.NoError(t, json.Unmarshal(resp.body, &got))

	keys := make(map[string]string, len(got.Checks))
	for _, c := range got.Checks {
		keys[c.System+"/"+c.Name] = c.Group + ":" + c.Status
	}

	return keys
}

func TestPeerCheckName(t *testing.T) {
	cfg := testConfig(newTestPKI(t))
	cfg.HTTP = ""
	cfg.PeerCheck = "arbiter"

	rt, err := New(cfg, testLogger())
	require.NoError(t, err)
	start(t, rt)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, map[string]string{"http/arbiter": "critical:ok"}, healthChecks(t, rt))
	}, 5*time.Second, 20*time.Millisecond)
}

func TestRunPeerPortBusyKey(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = busy.Close() })

	cfg := testConfig(newTestPKI(t))
	cfg.HTTP = ""
	cfg.Peer = busy.Addr().String()
	cfg.PeerKey = "listen.api"

	rt, err := New(cfg, testLogger())
	require.NoError(t, err)

	require.ErrorContains(t, rt.Run(t.Context()), "listen.api: ")
}

// notifySocket listens on a unixgram socket with a path short enough for the
// 104 bytes of sun_path on darwin, where t.TempDir() is already too long.
func notifySocket(t *testing.T) (string, *net.UnixConn) {
	t.Helper()

	base := os.TempDir()
	if len(base) > 40 {
		base = "/tmp"
	}

	dir, err := os.MkdirTemp(base, "sd") //nolint:usetesting // t.TempDir() is too long for sun_path on darwin
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	addr := filepath.Join(dir, "n.sock")

	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: addr, Net: "unixgram"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return addr, conn
}

// readNotify collects datagrams until want are all seen or the deadline passes.
func readNotify(t *testing.T, conn *net.UnixConn, want ...string) {
	t.Helper()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

	missing := make(map[string]bool, len(want))
	for _, w := range want {
		missing[w] = true
	}

	buf := make([]byte, 4096)
	for len(missing) > 0 {
		n, err := conn.Read(buf)
		require.NoError(t, err, "still waiting for %v", missing)

		for line := range strings.SplitSeq(string(buf[:n]), "\n") {
			delete(missing, line)
		}
	}
}

func TestSDNotify(t *testing.T) {
	addr, conn := notifySocket(t)
	t.Setenv("NOTIFY_SOCKET", addr)
	t.Setenv("WATCHDOG_USEC", "200000")
	t.Setenv("WATCHDOG_PID", "")

	rt := newTestRuntime(t, testConfig(newTestPKI(t)), &fakeStatus{})
	stop := start(t, rt)

	readNotify(t, conn, "READY=1", "STATUS=ready", "WATCHDOG=1")

	require.NoError(t, stop())

	readNotify(t, conn, "STOPPING=1")
}

func TestGracefulShutdown(t *testing.T) {
	st := &fakeStatus{entered: make(chan struct{}), release: make(chan struct{})}
	rt := newTestRuntime(t, testConfig(newTestPKI(t)), st)
	stop := start(t, rt)

	httpAddr := rt.httpLn.Addr().String()
	conn := grpcClient(t, httpAddr, insecure.NewCredentials())

	callErr := make(chan error, 1)

	go func() {
		_, err := dcctlv1.NewStatusServiceClient(conn).GetStatus(callCtx(t), &dcctlv1.GetStatusRequest{})
		callErr <- err
	}()

	<-st.entered

	stopErr := make(chan error, 1)

	go func() { stopErr <- stop() }()

	// The server is shutting down once it refuses new connections; the call
	// is still running.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		dialed, err := net.DialTimeout("tcp", httpAddr, time.Second)
		if err == nil {
			_ = dialed.Close()
		}

		assert.Error(c, err)
	}, 5*time.Second, 10*time.Millisecond)

	close(st.release)

	require.NoError(t, <-callErr)
	require.NoError(t, <-stopErr)
}

func TestStopTimeoutCutsLongCalls(t *testing.T) {
	st := &fakeStatus{entered: make(chan struct{}), release: make(chan struct{})}
	cfg := testConfig(newTestPKI(t))
	cfg.StopTimeout = 100 * time.Millisecond

	rt := newTestRuntime(t, cfg, st)
	stop := start(t, rt)

	conn := grpcClient(t, rt.httpLn.Addr().String(), insecure.NewCredentials())

	callErr := make(chan error, 1)

	go func() {
		_, err := dcctlv1.NewStatusServiceClient(conn).GetStatus(callCtx(t), &dcctlv1.GetStatusRequest{})
		callErr <- err
	}()

	<-st.entered

	began := time.Now()

	require.NoError(t, stop())
	assert.Less(t, time.Since(began), 2*time.Second)

	close(st.release)
	assert.Error(t, <-callErr)
}

const alicePassword = "s3cret-pa55"

func basicAuth(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

// authHeader returns the Authorization header with v, or none when v is empty.
func authHeader(v string) http.Header {
	if v == "" {
		return http.Header{}
	}

	return http.Header{"Authorization": {v}}
}

// newAuthRuntime runs a runtime with the interceptors and the API check of
// serve; peers lists the registered dcctl instances.
func newAuthRuntime(t *testing.T, p testPKI, peers staticCatalog) (*Runtime, *seenStatus) {
	t.Helper()

	hash, err := bcrypt.GenerateFromPassword([]byte(alicePassword), bcrypt.MinCost)
	require.NoError(t, err)

	users := []config.User{{Name: "alice", PasswordHash: string(hash), Role: config.RoleOperator}}

	cfg := testConfig(p)
	cfg.HTTPOptions, cfg.PeerOptions, err = auth.ServerOptions(t.Context(), users, peers, testLogger())
	require.NoError(t, err)

	cfg.APIGuard = auth.CheckAPIRequest

	rt, err := New(cfg, testLogger())
	require.NoError(t, err)

	st := &seenStatus{}
	rt.RegisterService(&dcctlv1.StatusService_ServiceDesc, st)
	rt.RegisterService(&dcctlv1.OperationService_ServiceDesc, fakeOperations{})
	require.NoError(t, rt.RegisterGateway(t.Context(), dcctlv1.RegisterStatusServiceHandler))
	require.NoError(t, rt.RegisterGateway(t.Context(), dcctlv1.RegisterOperationServiceHandler))

	start(t, rt)

	return rt, st
}

func httpDo(t *testing.T, method, url string, header http.Header, body io.Reader) httpResult {
	t.Helper()

	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()

	req, err := http.NewRequestWithContext(t.Context(), method, url, body)
	require.NoError(t, err)

	maps.Copy(req.Header, header)

	resp, err := client.Do(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return httpResult{code: resp.StatusCode, header: resp.Header, body: data}
}

// withAuth adds the authorization metadata unless header is empty.
func withAuth(t *testing.T, ctx context.Context, header string) context.Context {
	t.Helper()

	if header == "" {
		return ctx
	}

	return metadata.AppendToOutgoingContext(ctx, "authorization", header)
}

var authCases = []struct {
	name     string
	header   string
	grpcCode codes.Code
	httpCode int
}{
	{"no_header", "", codes.Unauthenticated, http.StatusUnauthorized},
	{"wrong_password", basicAuth("alice", "wrong"), codes.Unauthenticated, http.StatusUnauthorized},
	{"unknown_user", basicAuth("mallory", alicePassword), codes.Unauthenticated, http.StatusUnauthorized},
	{"valid_user", basicAuth("alice", alicePassword), codes.OK, http.StatusOK},
}

func TestAuthGRPC(t *testing.T) {
	rt, _ := newAuthRuntime(t, newTestPKI(t), nil)
	conn := grpcClient(t, rt.httpLn.Addr().String(), insecure.NewCredentials())
	statusClient := dcctlv1.NewStatusServiceClient(conn)
	operations := dcctlv1.NewOperationServiceClient(conn)

	for _, tt := range authCases {
		t.Run(tt.name+"/unary", func(t *testing.T) {
			_, err := statusClient.GetStatus(withAuth(t, callCtx(t), tt.header), &dcctlv1.GetStatusRequest{})
			assert.Equal(t, tt.grpcCode, status.Code(err), "GetStatus() error = %v", err)
		})

		t.Run(tt.name+"/stream", func(t *testing.T) {
			stream, err := operations.WatchOperation(withAuth(t, callCtx(t), tt.header), &dcctlv1.WatchOperationRequest{Name: "operations/op1"})
			require.NoError(t, err)

			_, err = stream.Recv()
			assert.Equal(t, tt.grpcCode, status.Code(err), "WatchOperation() error = %v", err)
		})
	}
}

func TestAuthGRPCReason(t *testing.T) {
	rt, _ := newAuthRuntime(t, newTestPKI(t), nil)
	client := dcctlv1.NewStatusServiceClient(grpcClient(t, rt.httpLn.Addr().String(), insecure.NewCredentials()))

	_, err := client.GetStatus(withAuth(t, callCtx(t), basicAuth("alice", "wrong")), &dcctlv1.GetStatusRequest{})

	st := status.Convert(err)
	require.NotEmpty(t, st.Details())
	info, ok := st.Details()[0].(*errdetails.ErrorInfo)
	require.True(t, ok)
	assert.Equal(t, string(errinfo.ReasonAuthenticationRequired), info.GetReason())
}

func TestAuthGateway(t *testing.T) {
	rt, _ := newAuthRuntime(t, newTestPKI(t), nil)
	base := "http://" + rt.httpLn.Addr().String() + "/api/v1/"

	for _, tt := range authCases {
		for _, path := range []string{"status", "operations/op1:watch"} {
			t.Run(tt.name+"/"+path, func(t *testing.T) {
				resp := httpDo(t, http.MethodGet, base+path, authHeader(tt.header), nil)

				assert.Equal(t, tt.httpCode, resp.code, "%s", resp.body)
				assert.Empty(t, resp.header.Values("Www-Authenticate"))
			})
		}
	}
}

func TestAuthGatewayBody(t *testing.T) {
	rt, _ := newAuthRuntime(t, newTestPKI(t), nil)
	base := "http://" + rt.httpLn.Addr().String() + "/api/v1/"
	body := `{
		"id": "dcctl.auth.required",
		"code": 401,
		"status": "Unauthorized",
		"detail": "authentication required"
	}`

	t.Run("unary", func(t *testing.T) {
		resp := httpDo(t, http.MethodGet, base+"status", authHeader(basicAuth("alice", "wrong")), nil)

		assert.Equal(t, http.StatusUnauthorized, resp.code)
		assert.Empty(t, resp.header.Values("Www-Authenticate"))
		assert.JSONEq(t, body, string(resp.body))
	})

	t.Run("stream", func(t *testing.T) {
		resp := httpDo(t, http.MethodGet, base+"operations/op1:watch", authHeader(basicAuth("alice", "wrong")), nil)

		assert.Equal(t, http.StatusUnauthorized, resp.code)
		assert.Empty(t, resp.header.Values("Www-Authenticate"))
		assert.JSONEq(t, `{"error":`+body+`}`, string(resp.body))
	})
}

func TestAuthCredentialsNotInHandlerMetadata(t *testing.T) {
	rt, st := newAuthRuntime(t, newTestPKI(t), nil)

	header := authHeader(basicAuth("alice", alicePassword))
	header.Set("Cookie", "session=secret")

	resp := httpDo(t, http.MethodGet, "http://"+rt.httpLn.Addr().String()+"/api/v1/status", header, nil)
	require.Equal(t, http.StatusOK, resp.code, "%s", resp.body)

	st.mu.Lock()
	defer st.mu.Unlock()

	assert.Equal(t, "alice", st.user)

	for _, key := range []string{"authorization", "grpcgateway-authorization", "grpcgateway-cookie"} {
		assert.Empty(t, st.md.Get(key), "handler metadata has %s", key)
	}
}

func TestAuthCredentialsInQueryIgnored(t *testing.T) {
	rt, _ := newAuthRuntime(t, newTestPKI(t), nil)
	creds := basicAuth("alice", alicePassword)

	for _, query := range []url.Values{
		{"authorization": {creds}},
		{"access_token": {strings.TrimPrefix(creds, "Basic ")}},
	} {
		resp := httpDo(t, http.MethodGet, "http://"+rt.httpLn.Addr().String()+"/api/v1/status?"+query.Encode(), nil, nil)
		assert.Equal(t, http.StatusUnauthorized, resp.code, "query %s: %s", query, resp.body)
	}
}

func TestAuthPostRequiresJSON(t *testing.T) {
	rt, _ := newAuthRuntime(t, newTestPKI(t), nil)
	url := "http://" + rt.httpLn.Addr().String() + "/api/v1/operations/op1:resume"

	header := http.Header{}
	header.Set("Authorization", basicAuth("alice", alicePassword))
	header.Set("Content-Type", "text/plain")

	resp := httpDo(t, http.MethodPost, url, header, strings.NewReader(`{}`))

	assert.Equal(t, http.StatusUnsupportedMediaType, resp.code)
	assert.JSONEq(t, `{
		"id": "dcctl.request.invalid",
		"code": 415,
		"status": "Unsupported Media Type",
		"detail": "content type must be application/json"
	}`, string(resp.body))

	header.Set("Content-Type", "application/json")

	resp = httpDo(t, http.MethodPost, url, header, strings.NewReader(`{"etag":"e"}`))
	assert.Equal(t, http.StatusNotImplemented, resp.code, "the JSON request reaches the service: %s", resp.body)
}

func TestAuthNoCORS(t *testing.T) {
	rt, _ := newAuthRuntime(t, newTestPKI(t), nil)
	url := "http://" + rt.httpLn.Addr().String() + "/api/v1/status"

	header := http.Header{}
	header.Set("Origin", "https://evil.example")
	header.Set("Access-Control-Request-Method", "GET")
	header.Set("Authorization", basicAuth("alice", alicePassword))

	for _, method := range []string{http.MethodOptions, http.MethodGet} {
		resp := httpDo(t, method, url, header, nil)

		for k := range resp.header {
			assert.False(t, strings.HasPrefix(k, "Access-Control-"), "%s %s sets %s", method, url, k)
		}
	}
}

func TestAuthValidationGateway(t *testing.T) {
	rt, _ := newAuthRuntime(t, newTestPKI(t), nil)

	header := http.Header{}
	header.Set("Authorization", basicAuth("alice", alicePassword))

	resp := httpDo(t, http.MethodGet, "http://"+rt.httpLn.Addr().String()+"/api/v1/operations/bad%21name", header, nil)
	require.Equal(t, http.StatusBadRequest, resp.code, "%s", resp.body)

	var body struct {
		ID         string `json:"id"`
		Violations []struct {
			Type        string `json:"type"`
			Subject     string `json:"subject"`
			Description string `json:"description"`
		} `json:"violations"`
	}
	require.NoError(t, json.Unmarshal(resp.body, &body))

	assert.Equal(t, "dcctl.request.invalid", body.ID)
	require.Len(t, body.Violations, 1)
	assert.Equal(t, "field", body.Violations[0].Type)
	assert.Equal(t, "name", body.Violations[0].Subject)
	assert.NotEmpty(t, body.Violations[0].Description)
}

func TestAuthBeforeValidation(t *testing.T) {
	rt, _ := newAuthRuntime(t, newTestPKI(t), nil)
	client := dcctlv1.NewOperationServiceClient(grpcClient(t, rt.httpLn.Addr().String(), insecure.NewCredentials()))

	_, err := client.GetOperation(callCtx(t), &dcctlv1.GetOperationRequest{Name: "x"})
	assert.Equal(t, codes.Unauthenticated, status.Code(err), "error = %v", err)

	_, err = client.GetOperation(withAuth(t, callCtx(t), basicAuth("alice", alicePassword)), &dcctlv1.GetOperationRequest{Name: "x"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "error = %v", err)
}

func TestAuthInitiatorIgnoredOnHTTP(t *testing.T) {
	rt, st := newAuthRuntime(t, newTestPKI(t), nil)

	t.Run("gateway", func(t *testing.T) {
		header := http.Header{}
		header.Set("Authorization", basicAuth("alice", alicePassword))
		header.Set("Grpc-Metadata-X-Dcctl-Initiator", "user=mallory")

		resp := httpDo(t, http.MethodGet, "http://"+rt.httpLn.Addr().String()+"/api/v1/status", header, nil)
		require.Equal(t, http.StatusOK, resp.code)

		st.mu.Lock()
		defer st.mu.Unlock()

		assert.Equal(t, "alice", st.user)
		assert.False(t, st.hasInitiator)
		assert.Empty(t, st.md.Get(auth.InitiatorKey))
	})

	t.Run("grpc", func(t *testing.T) {
		client := dcctlv1.NewStatusServiceClient(grpcClient(t, rt.httpLn.Addr().String(), insecure.NewCredentials()))
		ctx := metadata.AppendToOutgoingContext(callCtx(t), auth.InitiatorKey, "user=mallory")

		_, err := client.GetStatus(withAuth(t, ctx, basicAuth("alice", alicePassword)), &dcctlv1.GetStatusRequest{})
		require.NoError(t, err)

		st.mu.Lock()
		defer st.mu.Unlock()

		assert.False(t, st.hasInitiator)
		assert.Empty(t, st.md.Get(auth.InitiatorKey))
	})
}

func TestAuthPeer(t *testing.T) {
	p := newTestPKI(t)

	t.Run("registered", func(t *testing.T) {
		rt, st := newAuthRuntime(t, p, staticCatalog{"127.0.0.1:8443"})
		conn := grpcClient(t, rt.peerLn.Addr().String(), credentials.NewTLS(p.clientTLS(t, certSigned)))
		ctx := metadata.AppendToOutgoingContext(callCtx(t), auth.InitiatorKey, "user=alice")

		_, err := dcctlv1.NewStatusServiceClient(conn).GetStatus(ctx, &dcctlv1.GetStatusRequest{})
		require.NoError(t, err)

		st.mu.Lock()
		defer st.mu.Unlock()

		assert.True(t, st.hasInitiator)
		assert.Equal(t, "user=alice", st.initiator)
	})

	t.Run("not_registered", func(t *testing.T) {
		rt, _ := newAuthRuntime(t, p, staticCatalog{"10.0.0.1:8443"})
		conn := grpcClient(t, rt.peerLn.Addr().String(), credentials.NewTLS(p.clientTLS(t, certSigned)))

		_, err := dcctlv1.NewStatusServiceClient(conn).GetStatus(callCtx(t), &dcctlv1.GetStatusRequest{})
		assert.Equal(t, codes.PermissionDenied, status.Code(err), "error = %v", err)
	})

	t.Run("validated", func(t *testing.T) {
		rt, _ := newAuthRuntime(t, p, staticCatalog{"127.0.0.1:8443"})
		conn := grpcClient(t, rt.peerLn.Addr().String(), credentials.NewTLS(p.clientTLS(t, certSigned)))

		_, err := dcctlv1.NewOperationServiceClient(conn).GetOperation(callCtx(t), &dcctlv1.GetOperationRequest{Name: "x"})
		assert.Equal(t, codes.InvalidArgument, status.Code(err), "error = %v", err)
	})
}
