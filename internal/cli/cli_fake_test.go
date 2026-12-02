package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
)

type fakeCall struct {
	method string
	req    proto.Message
}

// fakeAPI is a dcctl API on a real loopback listener. A handler that is nil
// answers Unimplemented.
type fakeAPI struct {
	dcctlv1.UnimplementedStatusServiceServer
	dcctlv1.UnimplementedDatacenterServiceServer
	dcctlv1.UnimplementedOperationServiceServer
	dcctlv1.UnimplementedJournalServiceServer

	mu    sync.Mutex
	calls []fakeCall
	auth  []string

	status          func(*dcctlv1.GetStatusRequest) (*dcctlv1.Status, error)
	verify          func(*dcctlv1.VerifyStatusRequest) (*dcctlv1.VerifyStatusResponse, error)
	listDatacenters func(*dcctlv1.ListDatacentersRequest) (*dcctlv1.ListDatacentersResponse, error)
	getDatacenter   func(*dcctlv1.GetDatacenterRequest) (*dcctlv1.Datacenter, error)
	listOperations  func(*dcctlv1.ListOperationsRequest) (*dcctlv1.ListOperationsResponse, error)
	getOperation    func(*dcctlv1.GetOperationRequest) (*dcctlv1.Operation, error)
	journal         func(*dcctlv1.ListJournalEntriesRequest) (*dcctlv1.ListJournalEntriesResponse, error)
	watch           func(*dcctlv1.WatchOperationRequest, grpc.ServerStreamingServer[dcctlv1.Operation]) error
	// act answers every action, named by its RPC.
	act func(method string, req proto.Message) (*dcctlv1.Operation, error)
}

func (f *fakeAPI) record(ctx context.Context, method string, req proto.Message) {
	f.mu.Lock()
	defer f.mu.Unlock()

	md, _ := metadata.FromIncomingContext(ctx)
	f.auth = append(f.auth, md.Get("authorization")...)

	if req != nil {
		req = proto.Clone(req)
	}

	f.calls = append(f.calls, fakeCall{method: method, req: req})
}

// requests returns the requests of the RPC in the order they came.
func (f *fakeAPI) requests(method string) []proto.Message {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []proto.Message

	for _, c := range f.calls {
		if c.method == method {
			out = append(out, c.req)
		}
	}

	return out
}

func (f *fakeAPI) methods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = c.method
	}

	return slices.Clone(out)
}

func (f *fakeAPI) authorizations() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.auth)
}

func startFake(t *testing.T) (*fakeAPI, string) {
	t.Helper()

	f := &fakeAPI{}

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := grpc.NewServer(
		grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
			f.record(ctx, info.FullMethod, req.(proto.Message))

			return h(ctx, req)
		}),
		grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
			f.record(ss.Context(), info.FullMethod, nil)

			return h(srv, ss)
		}),
	)
	dcctlv1.RegisterStatusServiceServer(srv, f)
	dcctlv1.RegisterDatacenterServiceServer(srv, f)
	dcctlv1.RegisterOperationServiceServer(srv, f)
	dcctlv1.RegisterJournalServiceServer(srv, f)

	done := make(chan struct{})

	go func() {
		defer close(done)

		_ = srv.Serve(ln)
	}()

	t.Cleanup(func() {
		srv.Stop()
		<-done
	})

	return f, ln.Addr().String()
}

func (f *fakeAPI) GetStatus(_ context.Context, r *dcctlv1.GetStatusRequest) (*dcctlv1.Status, error) {
	if f.status == nil {
		return f.UnimplementedStatusServiceServer.GetStatus(context.Background(), r)
	}

	return f.status(r)
}

func (f *fakeAPI) VerifyStatus(_ context.Context, r *dcctlv1.VerifyStatusRequest) (*dcctlv1.VerifyStatusResponse, error) {
	if f.verify == nil {
		return f.UnimplementedStatusServiceServer.VerifyStatus(context.Background(), r)
	}

	return f.verify(r)
}

func (f *fakeAPI) ListDatacenters(_ context.Context, r *dcctlv1.ListDatacentersRequest) (*dcctlv1.ListDatacentersResponse, error) {
	if f.listDatacenters == nil {
		return f.UnimplementedDatacenterServiceServer.ListDatacenters(context.Background(), r)
	}

	return f.listDatacenters(r)
}

func (f *fakeAPI) GetDatacenter(_ context.Context, r *dcctlv1.GetDatacenterRequest) (*dcctlv1.Datacenter, error) {
	if f.getDatacenter == nil {
		return f.UnimplementedDatacenterServiceServer.GetDatacenter(context.Background(), r)
	}

	return f.getDatacenter(r)
}

func (f *fakeAPI) ListOperations(_ context.Context, r *dcctlv1.ListOperationsRequest) (*dcctlv1.ListOperationsResponse, error) {
	if f.listOperations == nil {
		return f.UnimplementedOperationServiceServer.ListOperations(context.Background(), r)
	}

	return f.listOperations(r)
}

func (f *fakeAPI) GetOperation(_ context.Context, r *dcctlv1.GetOperationRequest) (*dcctlv1.Operation, error) {
	if f.getOperation == nil {
		return f.UnimplementedOperationServiceServer.GetOperation(context.Background(), r)
	}

	return f.getOperation(r)
}

func (f *fakeAPI) WatchOperation(r *dcctlv1.WatchOperationRequest, s grpc.ServerStreamingServer[dcctlv1.Operation]) error {
	if f.watch == nil {
		return f.UnimplementedOperationServiceServer.WatchOperation(r, s)
	}

	return f.watch(r, s)
}

func (f *fakeAPI) ListJournalEntries(_ context.Context, r *dcctlv1.ListJournalEntriesRequest) (*dcctlv1.ListJournalEntriesResponse, error) {
	if f.journal == nil {
		return f.UnimplementedJournalServiceServer.ListJournalEntries(context.Background(), r)
	}

	return f.journal(r)
}

func (f *fakeAPI) action(method string, req proto.Message) (*dcctlv1.Operation, error) {
	if f.act == nil {
		return nil, errUnimplemented(method)
	}

	return f.act(method, req)
}

func (f *fakeAPI) SwitchDatacenter(_ context.Context, r *dcctlv1.SwitchDatacenterRequest) (*dcctlv1.Operation, error) {
	return f.action("SwitchDatacenter", r)
}

func (f *fakeAPI) FailoverDatacenter(_ context.Context, r *dcctlv1.FailoverDatacenterRequest) (*dcctlv1.Operation, error) {
	return f.action("FailoverDatacenter", r)
}

func (f *fakeAPI) DemoteDatacenter(_ context.Context, r *dcctlv1.DemoteDatacenterRequest) (*dcctlv1.Operation, error) {
	return f.action("DemoteDatacenter", r)
}

func (f *fakeAPI) RepointDatacenter(_ context.Context, r *dcctlv1.RepointDatacenterRequest) (*dcctlv1.Operation, error) {
	return f.action("RepointDatacenter", r)
}

func (f *fakeAPI) MarkDatacenterRecovered(_ context.Context, r *dcctlv1.MarkDatacenterRecoveredRequest) (*dcctlv1.Operation, error) {
	return f.action("MarkDatacenterRecovered", r)
}

func (f *fakeAPI) ResolveConflict(_ context.Context, r *dcctlv1.ResolveConflictRequest) (*dcctlv1.Operation, error) {
	return f.action("ResolveConflict", r)
}

func (f *fakeAPI) InitializeDatacenters(_ context.Context, r *dcctlv1.InitializeDatacentersRequest) (*dcctlv1.Operation, error) {
	return f.action("InitializeDatacenters", r)
}

func (f *fakeAPI) InitializeArbiter(_ context.Context, r *dcctlv1.InitializeArbiterRequest) (*dcctlv1.Operation, error) {
	return f.action("InitializeArbiter", r)
}

func (f *fakeAPI) SyncApps(_ context.Context, r *dcctlv1.SyncAppsRequest) (*dcctlv1.Operation, error) {
	return f.action("SyncApps", r)
}

func (f *fakeAPI) ChooseStateRecord(_ context.Context, r *dcctlv1.ChooseStateRecordRequest) (*dcctlv1.Operation, error) {
	return f.action("ChooseStateRecord", r)
}

func (f *fakeAPI) ReseedVoter(_ context.Context, r *dcctlv1.ReseedVoterRequest) (*dcctlv1.Operation, error) {
	return f.action("ReseedVoter", r)
}

func (f *fakeAPI) ResumeOperation(_ context.Context, r *dcctlv1.ResumeOperationRequest) (*dcctlv1.Operation, error) {
	return f.action("ResumeOperation", r)
}

func (f *fakeAPI) AbandonOperation(_ context.Context, r *dcctlv1.AbandonOperationRequest) (*dcctlv1.Operation, error) {
	return f.action("AbandonOperation", r)
}

const (
	testUser     = "operator"
	testPassword = "s3cret-pass"
)

func errUnimplemented(method string) error {
	return status.Errorf(codes.Unimplemented, "method %s not implemented", method)
}

// env is a CLI against a fake API, with the credentials in the environment.
type env struct {
	t     *testing.T
	api   *fakeAPI
	addr  string
	stdin string
	opts  Options
}

type result struct {
	code   int
	stdout string
	stderr string
}

func newEnv(t *testing.T) *env {
	t.Helper()

	api, addr := startFake(t)

	t.Setenv("DCCTL_SERVER", addr)
	t.Setenv("DCCTL_USER", testUser)
	t.Setenv(passwordEnv, testPassword)

	return &env{t: t, api: api, addr: addr, opts: Options{
		ConfigPath:   filepath.Join(t.TempDir(), "none.yaml"),
		LookupIPAddr: fakeLookup,
		RetryDelay:   time.Millisecond,
		ReadPassword: func(string, io.Writer) (string, error) {
			return "", errors.New("the test has no terminal")
		},
	}}
}

func (e *env) app(out, errOut *bytes.Buffer) *cli.App {
	app := &cli.App{
		Name:      "webitel-dcctl",
		Reader:    strings.NewReader(e.stdin),
		Writer:    out,
		ErrWriter: errOut,
		Commands:  Commands(e.opts),
	}
	Setup(app)

	return app
}

func (e *env) run(args ...string) result {
	e.t.Helper()

	return e.runContext(context.Background(), args...)
}

func (e *env) runContext(ctx context.Context, args ...string) result {
	e.t.Helper()

	var out, errOut bytes.Buffer

	err := e.app(&out, &errOut).RunContext(ctx, append([]string{"webitel-dcctl"}, args...))
	code := Report(&errOut, err)

	return result{code: code, stdout: out.String(), stderr: errOut.String()}
}

var testTime = time.Date(2026, 11, 23, 10, 15, 0, 0, time.UTC)

func ts(offset time.Duration) *timestamppb.Timestamp {
	return timestamppb.New(testTime.Add(offset))
}

func int64p(v int64) *int64 { return &v }

func testStatus() *dcctlv1.Status {
	return &dcctlv1.Status{
		Name:                     "status",
		Observer:                 &dcctlv1.Instance{Node: "dcctl-a1", Datacenter: "datacenters/dc_a", Address: "10.1.0.81:10023"},
		ObserveTime:              ts(0),
		Profile:                  dcctlv1.Status_WARM_STANDBY,
		Initialized:              true,
		DetectedActiveDatacenter: "datacenters/dc_a",
		ActiveDatacenter:         "datacenters/dc_a",
		Generation:               7,
		Quorum:                   &dcctlv1.Status_Quorum{Available: true, Mode: dcctlv1.Status_Quorum_QUORUM, ReachableCount: 3, RequiredCount: 2, TotalCount: 3},
		Lease:                    &dcctlv1.Status_Lease{Holder: "dc_a", Generation: 7},
		Alarms: []*dcctlv1.Status_Alarm{
			{Type: dcctlv1.Status_Alarm_STALE, Severity: dcctlv1.Status_Alarm_WARNING, Datacenter: "datacenters/dc_b", Detail: "dc_b is stale"},
		},
		Datacenters: []*dcctlv1.Datacenter{testDatacenter("dc_a", dcctlv1.Datacenter_ACTIVE), testDatacenter("dc_b", dcctlv1.Datacenter_STANDBY)},
	}
}

func testDatacenter(name string, state dcctlv1.Datacenter_State) *dcctlv1.Datacenter {
	role := dcctlv1.Datacenter_Patroni_PRIMARY
	if state == dcctlv1.Datacenter_STANDBY {
		role = dcctlv1.Datacenter_Patroni_STANDBY_LEADER
	}

	return &dcctlv1.Datacenter{
		Name:        "datacenters/" + name,
		State:       state,
		Health:      dcctlv1.Datacenter_OK,
		ObserveTime: ts(0),
		Observer:    &dcctlv1.Instance{Node: "dcctl-a1", Datacenter: "datacenters/dc_a"},
		Sources: []*dcctlv1.Source{
			{System: dcctlv1.Source_CONSUL, Endpoint: "10.1.0.89:8500", Reachable: true, ObserveTime: ts(0)},
		},
		Patroni: &dcctlv1.Datacenter_Patroni{
			Leader: "pg-" + name, Role: role, Timeline: int64p(5), LagBytes: int64p(0),
			Members: []*dcctlv1.Datacenter_Patroni_Member{
				{Member: "pg-" + name, Host: "10.1.0.95", Reachable: true, Role: role, PatroniState: "running", Usable: true},
			},
		},
		Nomad: &dcctlv1.Datacenter_Nomad{Leader: "10.1.0.91:4647", ReadyNodeCount: 3},
	}
}

func testOperation(id string, state dcctlv1.Operation_State) *dcctlv1.Operation {
	op := &dcctlv1.Operation{
		Name:               "operations/" + id,
		Type:               dcctlv1.Operation_SWITCH,
		State:              state,
		Target:             "datacenters/dc_b",
		Initiator:          &dcctlv1.Initiator{User: "operator", Address: "10.1.0.15"},
		Leader:             &dcctlv1.Instance{Node: "dcctl-b1", Datacenter: "datacenters/dc_b"},
		Mode:               dcctlv1.Operation_QUORUM,
		PreviousGeneration: 7,
		NewGeneration:      8,
		CreateTime:         ts(0),
		UpdateTime:         ts(time.Minute),
		Steps: []*dcctlv1.Operation_Step{
			{Index: 1, Type: dcctlv1.Operation_Step_APPS_STOP, Stage: 3, State: dcctlv1.Operation_Step_SUCCEEDED, Datacenter: "datacenters/dc_a"},
			{Index: 2, Type: dcctlv1.Operation_Step_GENERATION, State: dcctlv1.Operation_Step_PENDING, PointOfNoReturn: true},
		},
	}
	if state != dcctlv1.Operation_RUNNING {
		op.EndTime = ts(2 * time.Minute)
	}

	return op
}

func testCheck(id string, result dcctlv1.Check_Result, effect dcctlv1.Check_Effect, detail string) *dcctlv1.Check {
	return &dcctlv1.Check{Id: id, Result: result, Effect: effect, Detail: detail}
}

func mustStruct(m map[string]any) *structpb.Struct {
	s, err := structpb.NewStruct(m)
	if err != nil {
		panic(err)
	}

	return s
}
