package errinfo_test

import (
	"context"
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/webitel/webitel-go-kit/pkg/errors"

	"github.com/webitel/webitel-dcctl/internal/errinfo"
)

// failingService answers every call with err, from the handler itself.
func failingService(err error) *grpc.ServiceDesc {
	return &grpc.ServiceDesc{
		ServiceName: "test.Failing",
		HandlerType: (*any)(nil),
		Methods: []grpc.MethodDesc{{
			MethodName: "Call",
			Handler: func(_ any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
				in := &emptypb.Empty{}
				if derr := dec(in); derr != nil {
					return nil, derr
				}

				handler := func(context.Context, any) (any, error) { return nil, err }

				return interceptor(ctx, in, &grpc.UnaryServerInfo{FullMethod: "/test.Failing/Call"}, handler)
			},
		}},
		Streams: []grpc.StreamDesc{{
			StreamName:    "Watch",
			ServerStreams: true,
			Handler:       func(any, grpc.ServerStream) error { return err },
		}},
	}
}

func dial(t *testing.T, desc *grpc.ServiceDesc) *grpc.ClientConn {
	t.Helper()

	ln := bufconn.Listen(1 << 16)
	srv := grpc.NewServer(
		grpc.ChainUnaryInterceptor(errinfo.UnaryServerInterceptor()),
		grpc.ChainStreamInterceptor(errinfo.StreamServerInterceptor()),
	)
	srv.RegisterService(desc, struct{}{})

	go func() { _ = srv.Serve(ln) }()

	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return ln.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

// A handler that returns a dcctl go-kit error answers the client with the
// whole status of the error: code, message, ErrorInfo and details.
func TestServerInterceptorAnswersDcctlError(t *testing.T) {
	bad := &errdetails.BadRequest{FieldViolations: []*errdetails.BadRequest_FieldViolation{{Field: "name", Description: "must match"}}}
	dcctlErr := errors.New("operation is running", errinfo.WithReason(errinfo.ReasonOperationRunning),
		errinfo.WithMetadata(map[string]string{"operation": "operations/op7"}), errinfo.WithDetails(bad))

	want, ok := errinfo.Status(dcctlErr)
	require.True(t, ok)

	desc := failingService(fmt.Errorf("start at 10.1.0.1: %w", dcctlErr))
	conn := dial(t, desc)

	err := conn.Invoke(t.Context(), "/test.Failing/Call", &emptypb.Empty{}, &emptypb.Empty{})
	assert.True(t, proto.Equal(want.Proto(), status.Convert(err).Proto()), "unary: got %v; want %v", status.Convert(err).Proto(), want.Proto())

	stream, err := conn.NewStream(t.Context(), &desc.Streams[0], "/test.Failing/Watch")
	require.NoError(t, err)
	require.NoError(t, stream.SendMsg(&emptypb.Empty{}))
	require.NoError(t, stream.CloseSend())

	err = stream.RecvMsg(&emptypb.Empty{})
	assert.True(t, proto.Equal(want.Proto(), status.Convert(err).Proto()), "stream: got %v; want %v", status.Convert(err).Proto(), want.Proto())
}

func TestServerInterceptorPassesOtherErrors(t *testing.T) {
	plain := fmt.Errorf("plain")
	unary := errinfo.UnaryServerInterceptor()
	stream := errinfo.StreamServerInterceptor()

	_, err := unary(t.Context(), nil, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) { return nil, plain })
	assert.Same(t, plain, err)

	err = stream(nil, nil, &grpc.StreamServerInfo{}, func(any, grpc.ServerStream) error { return plain })
	assert.Same(t, plain, err)

	resp, err := unary(t.Context(), nil, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) { return "ok", nil })
	require.NoError(t, err)
	assert.Equal(t, "ok", resp)
}
