package e2e

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.uber.org/goleak"

	"github.com/webitel/webitel-go-kit/pkg/logging"
	"github.com/webitel/webitel-go-kit/pkg/logging/logtest"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(run{m})
}

// run removes what the tests built once for the whole run.
type run struct{ m *testing.M }

func (r run) Run() int {
	defer removeDcctlBinary()

	return r.m.Run()
}

// startConsul runs `consul agent -dev` in a container and returns its HTTP
// address. The test is skipped when Docker is not available.
func startConsul(t *testing.T) string {
	t.Helper()

	if testing.Short() {
		t.Skip("integration test needs Docker")
	}

	testcontainers.SkipIfProviderIsNotHealthy(t)

	ctx := context.Background()

	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "hashicorp/consul:1.15",
			ExposedPorts: []string{"8500/tcp"},
			WaitingFor:   wait.ForHTTP("/v1/status/leader").WithPort("8500/tcp"),
			Cmd:          []string{"agent", "-dev", "-client", "0.0.0.0"},
		},
		Started: true,
	})
	testcontainers.CleanupContainer(t, c)
	require.NoError(t, err)

	host, err := c.Host(ctx)
	require.NoError(t, err)

	port, err := c.MappedPort(ctx, "8500")
	require.NoError(t, err)

	return host + ":" + port.Port()
}

func quietLog() *logging.Logger {
	return logging.New(logging.WithProvider(logtest.NewRecorder()))
}
