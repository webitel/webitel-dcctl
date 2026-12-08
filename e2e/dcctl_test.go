package e2e

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"go.yaml.in/yaml/v3"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/encoding/protojson"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/config"
)

const (
	dcctlUser = "e2e"

	dcctlHTTPPort   = 10022
	dcctlPeerPort   = 10023
	dcctlHealthPort = 10025
	arbiterPort     = 10024
	// dcctlAPIPort is where socat publishes listen.http of serve in its container.
	dcctlAPIPort = 10080

	dcctlBinaryDir  = "/opt/webitel-dcctl"
	dcctlBinaryPath = dcctlBinaryDir + "/webitel-dcctl"
	dcctlConfigDir  = "/etc/webitel/dcctl"

	// operationWait bounds one operation from its start to its end.
	operationWait = 3 * time.Minute

	// sessionTTL and lockDelay are the shortest Consul and the config validation allow.
	sessionTTL = 10 * time.Second
	lockDelay  = 6 * time.Second
)

// dcctlBuild is the binary built once for the whole run, in dir.
var dcctlBuild struct {
	mu  sync.Mutex
	dir string
}

// buildDcctl builds webitel-dcctl once per run: static, for linux on arch, the
// architecture of the Docker host. A failed build is tried again by the next call.
func buildDcctl(ctx context.Context, arch string) error {
	dcctlBuild.mu.Lock()
	defer dcctlBuild.mu.Unlock()

	if dcctlBuild.dir != "" {
		return nil
	}

	dir, err := os.MkdirTemp("", "dcctl-e2e-")
	if err != nil {
		return err
	}

	// #nosec G204 -- builds the command of this module; arch comes from the Docker host.
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", filepath.Join(dir, filepath.Base(dcctlBinaryPath)),
		"github.com/webitel/webitel-dcctl/cmd/webitel-dcctl")

	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)

	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(dir)

		return fmt.Errorf("build webitel-dcctl: %w\n%s", err, out)
	}

	dcctlBuild.dir = dir

	return nil
}

// removeDcctlBinary removes what buildDcctl built.
func removeDcctlBinary() {
	dcctlBuild.mu.Lock()
	defer dcctlBuild.mu.Unlock()

	if dcctlBuild.dir != "" {
		_ = os.RemoveAll(dcctlBuild.dir)
	}
}

func loopback(port uint16) string {
	return netip.AddrPortFrom(localhost, port).String()
}

// dcctlTLS is where the TLS files of a dcctl container are.
var dcctlTLS = tlsIn(dcctlConfigDir + "/tls")

// dcctlFiles returns the TLS files of n and cfg as files of the container.
func dcctlFiles(n *node, file string, cfg any) ([]testcontainers.ContainerFile, error) {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, err
	}

	return append(tlsFiles(n, dcctlTLS), textFile(data, dcctlConfigDir+"/"+file)), nil
}

// mountDcctl mounts the binary into the container: copying it into each container
// takes longer than the rest of the start.
func mountDcctl(hc *container.HostConfig) {
	hc.Mounts = append(hc.Mounts, mount.Mount{Type: mount.TypeBind, Source: dcctlBuild.dir, Target: dcctlBinaryDir, ReadOnly: true})
}

// startArbiter runs "webitel-dcctl arbiter", which admits the dcctl instance of every
// datacenter.
func (tp *topology) startArbiter(t *testing.T, ctx context.Context, image string) error {
	t.Helper()

	cfg := &config.Arbiter{
		Listen: config.ArbiterListen{API: tp.arbiter.addr(arbiterPort), Health: loopback(dcctlHealthPort)},
		// The image creates it for its user.
		DataDir: "/var/lib/webitel/webitel-dcctl-arbiter",
		TLS:     dcctlTLS,
	}

	for _, dc := range tp.dcs {
		cfg.Clients = append(cfg.Clients, dc.dcctl.ip.String())
	}

	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("arbiter config: %w", err)
	}

	files, err := dcctlFiles(tp.arbiter, "arbiter.yaml", cfg)
	if err != nil {
		return err
	}

	return tp.run(t, ctx, tp.arbiter, testcontainers.ContainerRequest{
		Image:              image,
		Files:              files,
		HostConfigModifier: mountDcctl,
		Cmd:                []string{dcctlBinaryPath, "arbiter", "--config", dcctlConfigDir + "/arbiter.yaml"},
	})
}

// serveConfig is the config of the dcctl instance of dc, with timings shortened to
// what Consul and the config validation allow.
func (tp *topology) serveConfig(dc *datacenter) (*config.Serve, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(tp.password), bcrypt.MinCost)
	if err != nil {
		return nil, err
	}

	cfg := &config.Serve{
		Profile:    config.ProfileWarmStandby,
		Datacenter: dc.name,
		Listen: config.ServeListen{
			HTTP:   loopback(dcctlHTTPPort),
			Peer:   dc.dcctl.addr(dcctlPeerPort),
			Health: loopback(dcctlHealthPort),
		},
		TLS:    dcctlTLS,
		Auth:   config.Auth{Users: []config.User{{Name: dcctlUser, PasswordHash: string(hash), Role: config.RoleOperator}}},
		Consul: config.Consul{NodeMetaKey: nodeMetaKey},
		Patroni: config.Patroni{
			Scope:              patroniScope,
			Username:           patroniUser,
			Password:           patroniPassword,
			PlannedMaxLagBytes: 1 << 20,
			Timeouts: config.PatroniTimeouts{
				Demote:  time.Minute,
				Catchup: 30 * time.Second,
				Promote: time.Minute,
				Repoint: time.Minute,
				Rewind:  time.Minute,
			},
		},
		Coordination: config.Coordination{
			SessionTTL:        sessionTTL,
			LockDelay:         lockDelay,
			LeasePeriod:       18 * time.Second,
			LeaseAcquireAfter: 18 * time.Second,
		},
		Apps: config.Apps{
			StopTimeout:         30 * time.Second,
			StageStartTimeout:   30 * time.Second,
			FailoverStopTimeout: 10 * time.Second,
			MinHealthyTime:      time.Second,
		},
		Status: config.Status{
			Interval:        time.Second,
			RequestTimeout:  2 * time.Second,
			DegradedAfter:   30 * time.Second,
			RabbitMQService: "rabbitmq",
		},
		Journal: config.Journal{MaxEntries: 1000, AlignInterval: time.Minute},
		Arbiter: config.ArbiterClient{Address: tp.arbiter.addr(arbiterPort)},
	}

	for _, d := range tp.dcs {
		cfg.Consul.Servers = append(cfg.Consul.Servers, config.ConsulServer{Address: d.consul.addr(consulPort), Datacenter: d.name})
	}

	return cfg, nil
}

// startDcctl runs "webitel-dcctl serve" in dc, with the Consul of dc as its local agent.
func (tp *topology) startDcctl(t *testing.T, ctx context.Context, dc *datacenter, image string) error {
	t.Helper()

	cfg, err := tp.serveConfig(dc)
	if err != nil {
		return err
	}

	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("serve config of %s: %w", dc.name, err)
	}

	files, err := dcctlFiles(dc.dcctl, "config.yaml", cfg)
	if err != nil {
		return err
	}

	return tp.run(t, ctx, dc.dcctl, testcontainers.ContainerRequest{
		Image:              image,
		ExposedPorts:       []string{tcp(dcctlAPIPort)},
		Env:                map[string]string{"CONSUL_HTTP_ADDR": dc.consul.addr(consulPort)},
		Files:              files,
		HostConfigModifier: func(hc *container.HostConfig) { mountDcctl(hc); filtering(hc) },
		Cmd: []string{"sh", "-c", fmt.Sprintf("socat TCP-LISTEN:%d,fork,reuseaddr TCP:%s & exec %s serve --config %s",
			dcctlAPIPort, loopback(dcctlHTTPPort), dcctlBinaryPath, dcctlConfigDir+"/config.yaml")},
	})
}

// basicAuth sends the test user with every call.
type basicAuth struct{ password string }

func (b basicAuth) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	token := base64.StdEncoding.EncodeToString([]byte(dcctlUser + ":" + b.password))

	return map[string]string{"authorization": "Basic " + token}, nil
}

// RequireTransportSecurity is false: the call goes in the clear to a loopback port of
// the Docker host.
func (basicAuth) RequireTransportSecurity() bool { return false }

// dcctlAPI is the gRPC API of a dcctl instance.
type dcctlAPI struct {
	// name is the datacenter of the instance.
	name        string
	datacenters dcctlv1.DatacenterServiceClient
	status      dcctlv1.StatusServiceClient
	operations  dcctlv1.OperationServiceClient
	journal     dcctlv1.JournalServiceClient
}

// api connects to the API of the dcctl instance of dc as the test user.
func (tp *topology) api(t *testing.T, dc *datacenter) *dcctlAPI {
	t.Helper()

	a, err := dc.dcctl.hostPort(t.Context(), dcctlAPIPort)
	require.NoError(t, err)

	conn, err := grpc.NewClient(a, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(basicAuth{password: tp.password}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return &dcctlAPI{
		name:        dc.name,
		datacenters: dcctlv1.NewDatacenterServiceClient(conn),
		status:      dcctlv1.NewStatusServiceClient(conn),
		operations:  dcctlv1.NewOperationServiceClient(conn),
		journal:     dcctlv1.NewJournalServiceClient(conn),
	}
}

// waitStatus waits until the status passes check and returns it.
func waitStatus(t *testing.T, api *dcctlAPI, timeout time.Duration, check func(*assert.CollectT, *dcctlv1.Status)) *dcctlv1.Status {
	t.Helper()

	var last *dcctlv1.Status

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		st, err := api.status.GetStatus(ctx, &dcctlv1.GetStatusRequest{})
		if !assert.NoError(c, err) {
			return
		}

		last = st

		check(c, st)
	}, within(t, timeout), time.Second, "status of the instance in %s", api.name)

	return last
}

// waitOperation waits until op ends and requires it to succeed.
func waitOperation(t *testing.T, api *dcctlAPI, op *dcctlv1.Operation) *dcctlv1.Operation {
	t.Helper()

	last := waitOperationEnd(t, api, op.GetName(), operationWait)
	require.Equal(t, dcctlv1.Operation_SUCCEEDED.String(), last.GetState().String(), "operation %s", protojson.Format(last))

	return last
}

// waitOperationEnd waits until the operation name is no longer RUNNING and returns it.
func waitOperationEnd(t *testing.T, api *dcctlAPI, name string, timeout time.Duration) *dcctlv1.Operation {
	t.Helper()

	var last *dcctlv1.Operation

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		got, err := api.operations.GetOperation(ctx, &dcctlv1.GetOperationRequest{Name: name})
		if !assert.NoError(c, err) {
			return
		}

		last = got

		assert.NotEqual(c, dcctlv1.Operation_RUNNING, got.GetState(), "%s is running", name)
	}, within(t, timeout), 500*time.Millisecond)

	return last
}
