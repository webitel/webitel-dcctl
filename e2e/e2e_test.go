package e2e

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.uber.org/goleak"

	"github.com/webitel/webitel-go-kit/pkg/logging"
	"github.com/webitel/webitel-go-kit/pkg/logging/logtest"
)

// ryukDisabled is the variable that turns off Ryuk, the testcontainers reaper: it
// publishes its port on every interface of the host, and anyone who reaches it can
// have containers removed by label.
const ryukDisabled = "TESTCONTAINERS_RYUK_DISABLED"

func TestMain(m *testing.M) {
	// testcontainers reads it once, at its first use.
	if _, ok := os.LookupEnv(ryukDisabled); !ok {
		_ = os.Setenv(ryukDisabled, "true")
	}

	goleak.VerifyTestMain(run{m})
}

// run removes what the tests built once for the whole run.
type run struct{ m *testing.M }

func (r run) Run() int {
	defer removeDcctlBinary()

	return r.m.Run()
}

const (
	consulImage = "hashicorp/consul:1.21"
	consulPort  = 8500

	// label and namePrefix mark the containers and the networks of these tests; see the
	// package doc for removing what a killed run leaves.
	label      = "dcctl-e2e"
	namePrefix = label + "-"

	// cleanupMargin is the part of the test deadline kept for stopping the containers
	// and logging why the test failed.
	cleanupMargin = 30 * time.Second
)

var localhost = netip.MustParseAddr("127.0.0.1")

// skipWithoutDocker skips the test with -short or when Docker is not available.
func skipWithoutDocker(t *testing.T) {
	t.Helper()

	if testing.Short() {
		t.Skip("integration test needs Docker")
	}

	testcontainers.SkipIfProviderIsNotHealthy(t)
}

// within caps the wait d to what is left of the test deadline, less cleanupMargin, so
// that a hang fails the test before go test panics on its timeout.
func within(t *testing.T, d time.Duration) time.Duration {
	t.Helper()

	dl, ok := t.Deadline()
	if !ok {
		return d
	}

	return max(min(d, time.Until(dl)-cleanupMargin), time.Second)
}

// startContainer starts req as a container named name, with the label of these tests
// and every published port bound to 127.0.0.1 only, as nothing in the containers asks
// for credentials. The container is removed when the test ends.
func startContainer(t *testing.T, ctx context.Context, name string, req testcontainers.ContainerRequest) (testcontainers.Container, error) {
	t.Helper()

	bindings := make(network.PortMap, len(req.ExposedPorts))

	for _, s := range req.ExposedPorts {
		p, err := network.ParsePort(s)
		if err != nil {
			return nil, fmt.Errorf("port %q of %s: %w", s, name, err)
		}

		bindings[p] = []network.PortBinding{{HostIP: localhost}}
	}

	modify := req.HostConfigModifier
	req.HostConfigModifier = func(hc *container.HostConfig) {
		if modify != nil {
			modify(hc)
		}

		hc.PortBindings = bindings
	}

	req.Name = namePrefix + name + "-" + strings.ToLower(rand.Text()[:6])
	req.Labels = maps.Clone(req.Labels)

	if req.Labels == nil {
		req.Labels = make(map[string]string)
	}

	req.Labels[label] = "1"

	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{ContainerRequest: req, Started: true})
	// Nothing outlives the test, so nothing waits for a graceful stop.
	testcontainers.CleanupContainer(t, c, testcontainers.StopTimeout(time.Second))

	if err != nil {
		return c, fmt.Errorf("start %s: %w", name, err)
	}

	return c, loopbackOnly(ctx, name, c)
}

// loopbackOnly fails when Docker published a port of c beyond 127.0.0.1.
func loopbackOnly(ctx context.Context, name string, c testcontainers.Container) error {
	info, err := c.Inspect(ctx)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", name, err)
	}

	for p, bs := range info.NetworkSettings.Ports {
		for _, b := range bs {
			if !b.HostIP.IsLoopback() {
				return fmt.Errorf("port %s of %s is published on %s", p, name, b.HostIP)
			}
		}
	}

	return nil
}

// consulRequest runs `consul agent -dev` with args added.
func consulRequest(args ...string) testcontainers.ContainerRequest {
	return testcontainers.ContainerRequest{
		Image:        consulImage,
		ExposedPorts: []string{tcp(consulPort)},
		Cmd:          append([]string{"agent", "-dev", "-client", "0.0.0.0"}, args...),
		WaitingFor: wait.ForHTTP("/v1/status/leader").WithPort(tcp(consulPort)).
			WithResponseMatcher(func(body io.Reader) bool {
				var leader string

				return json.NewDecoder(body).Decode(&leader) == nil && leader != ""
			}),
	}
}

// startConsul runs a Consul dev agent on its own and returns its HTTP address. The test
// is skipped with -short or when Docker is not available.
func startConsul(t *testing.T) string {
	t.Helper()

	skipWithoutDocker(t)

	ctx := t.Context()

	c, err := startContainer(t, ctx, "consul", consulRequest())
	require.NoError(t, err)

	host, err := c.Host(ctx)
	require.NoError(t, err)

	port, err := c.MappedPort(ctx, tcp(consulPort))
	require.NoError(t, err)

	return host + ":" + port.Port()
}

// poll calls fn every second until it succeeds or timeout passes, and then returns its
// last error. It is for the goroutines that start the topology, which cannot fail the
// test themselves.
func poll(ctx context.Context, timeout time.Duration, fn func() error) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	for {
		err := fn()
		if err == nil {
			return nil
		}

		select {
		case <-ctx.Done():
			return err
		case <-tick.C:
		}
	}
}

func tcp(port uint16) string { return fmt.Sprintf("%d/tcp", port) }

func quietLog() *logging.Logger {
	return logging.New(logging.WithProvider(logtest.NewRecorder()))
}
