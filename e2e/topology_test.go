package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/consul/api"
	"github.com/moby/moby/api/types/container"
	dockernetwork "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"golang.org/x/sync/errgroup"

	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/testpki"
)

const (
	nomadImage = "hashicorp/nomad:1.10.5"

	// The images built from testdata keep their name between runs, so a run
	// rebuilds only the layers that changed.
	patroniRepo   = "dcctl-e2e-patroni"
	runtimeRepo   = "dcctl-e2e-runtime"
	builtImageTag = "e2e"

	nodeMetaKey = "webitel_datacenter"

	// logLines is how many last lines of each container a failed test prints.
	logLines = 80
)

// topology is the containers of one end-to-end run. They share a Docker network of
// their own with fixed addresses, which the configs and the certificates name before
// any container starts. Its methods take the test they act for.
type topology struct {
	provider *testcontainers.DockerProvider
	network  string
	ca       *testpki.CA
	// arch is the GOARCH of the Docker host.
	arch string
	// password is the password of the dcctl test user in this run.
	password string
	dcs      []*datacenter
	arbiter  *node
}

// datacenter is the nodes of one datacenter; each has its own Consul.
type datacenter struct {
	name    string
	consul  *node
	patroni *node
	nomad   *node
	dcctl   *node
}

// node is a container of the topology; c is nil until it starts.
type node struct {
	name string
	ip   netip.Addr
	// tls holds the host paths of the CA and of a certificate with ip as its SAN.
	tls config.TLS
	c   testcontainers.Container
}

// Host numbers in the subnet: the n-th datacenter takes 10*n plus the offset of the
// component.
const (
	hostConsul = 1 + iota
	hostPatroni
	hostNomad
	hostDcctl

	hostArbiter = 200
)

// newTopology plans the nodes of datacenters dcs and an arbiter on a new network.
// Nothing runs yet; see [topology.up]. The test is skipped with -short or without
// Docker.
func newTopology(t *testing.T, dcs ...string) *topology {
	t.Helper()

	skipWithoutDocker(t)

	provider, err := testcontainers.NewDockerProvider()
	require.NoError(t, err)
	t.Cleanup(func() { _ = provider.Close() })

	ver, err := provider.Client().ServerVersion(t.Context(), client.ServerVersionOptions{})
	require.NoError(t, err)

	tp := &topology{
		provider: provider,
		ca:       testpki.New(t, "dcctl-e2e"),
		arch:     ver.Arch,
		password: rand.Text(),
	}

	subnet := tp.newNetwork(t)

	newNode := func(name string, host byte) *node {
		a := subnet.Addr().As4()
		a[3] = host
		ip := netip.AddrFrom4(a)

		return &node{name: name, ip: ip, tls: tp.ca.Files(t, ip.String())}
	}

	var base byte

	for _, dc := range dcs {
		base += 10
		host := strings.ReplaceAll(dc, "_", "-")

		tp.dcs = append(tp.dcs, &datacenter{
			name:    dc,
			consul:  newNode("consul-"+host, base+hostConsul),
			patroni: newNode("pg-"+host, base+hostPatroni),
			nomad:   newNode("nomad-"+host, base+hostNomad),
			dcctl:   newNode("dcctl-"+host, base+hostDcctl),
		})
	}

	tp.arbiter = newNode("arbiter", hostArbiter)

	return tp
}

// newNetwork creates the network of the topology with a random /24 out of
// 10.200.0.0/13, so that the containers can have fixed addresses; a subnet taken by
// another network is retried. The network carries the labels Ryuk removes it by and
// the label of these tests.
func (tp *topology) newNetwork(t *testing.T) netip.Prefix {
	t.Helper()

	labels := testcontainers.GenericLabels()
	labels[label] = "1"

	var errs []error

	for range 5 {
		// #nosec G404 -- picks a test subnet, not a secret.
		subnet := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 200 + mrand.N[byte](8), mrand.N[byte](255), 0}), 24)
		name := namePrefix + strings.ToLower(rand.Text()[:8])

		res, err := tp.provider.Client().NetworkCreate(t.Context(), name, client.NetworkCreateOptions{
			Driver: "bridge",
			Labels: labels,
			IPAM:   &dockernetwork.IPAM{Config: []dockernetwork.IPAMConfig{{Subnet: subnet}}},
		})
		if err == nil {
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()

				_, err := tp.provider.Client().NetworkRemove(ctx, res.ID, client.NetworkRemoveOptions{})
				require.NoError(t, err, "remove network %s", name)
			})

			tp.network = name

			return subnet
		}

		errs = append(errs, err)
	}

	require.NoError(t, errors.Join(errs...), "create a network")

	return netip.Prefix{}
}

// up starts the stage of the topology every scenario needs: the Consul of each
// datacenter, the arbiter, a dcctl instance and a Nomad agent with the managed job in each
// datacenter, the primary Patroni cluster in the first datacenter and a standby cluster
// following it in every other one. The job runs in the first datacenter only. It returns
// when the primary leads and every standby leader streams.
func (tp *topology) up(t *testing.T) {
	t.Helper()

	ctx := t.Context()
	images := tp.buildImages(t)

	g, gctx := errgroup.WithContext(ctx)
	for _, dc := range tp.dcs {
		g.Go(func() error { return tp.startConsul(t, gctx, dc) })
	}

	g.Go(func() error { return tp.startArbiter(t, gctx, images.runtime) })
	require.NoError(t, g.Wait())

	primary := tp.dcs[0]

	g, gctx = errgroup.WithContext(ctx)
	for _, dc := range tp.dcs {
		g.Go(func() error {
			if err := tp.startNomad(t, gctx, dc); err != nil {
				return err
			}

			return tp.registerJob(t, gctx, dc, appJob(), dc != primary)
		})
		g.Go(func() error { return tp.startDcctl(t, gctx, dc, images.runtime) })
		g.Go(func() error { return registerRabbitMQ(gctx, dc) })
	}

	g.Go(func() error { return tp.startPatroni(t, gctx, primary, nil, images.patroni) })
	require.NoError(t, g.Wait())

	tp.waitRole(t, primary, roleOf(patroniPrimary))

	// A standby cluster bootstraps with a base backup of the primary, so it starts once
	// the primary runs.
	g, gctx = errgroup.WithContext(ctx)
	for _, dc := range tp.dcs[1:] {
		g.Go(func() error { return tp.startPatroni(t, gctx, dc, primary.patroni, images.patroni) })
	}

	require.NoError(t, g.Wait())

	for _, dc := range tp.dcs[1:] {
		tp.waitRole(t, dc, standbyOf(primary))
	}
}

type images struct{ patroni, runtime string }

// buildImages builds the images of testdata and the dcctl binary for the Docker host.
func (tp *topology) buildImages(t *testing.T) images {
	t.Helper()

	var (
		ctx = t.Context()
		out images
		g   errgroup.Group
	)

	g.Go(func() (err error) {
		out.patroni, err = tp.build(ctx, "patroni", patroniRepo)

		return err
	})
	g.Go(func() (err error) {
		out.runtime, err = tp.build(ctx, "dcctl", runtimeRepo)

		return err
	})
	g.Go(func() error { return buildDcctl(ctx, tp.arch) })
	require.NoError(t, g.Wait())

	return out
}

func (tp *topology) build(ctx context.Context, dir, repo string) (string, error) {
	tag, err := tp.provider.BuildImage(ctx, &testcontainers.ContainerRequest{
		FromDockerfile: testcontainers.FromDockerfile{
			Context:   filepath.Join("testdata", dir),
			Repo:      repo,
			Tag:       builtImageTag,
			KeepImage: true,
		},
	})
	if err != nil {
		return "", fmt.Errorf("build %s: %w", repo, err)
	}

	return tag, nil
}

// run starts req as n on the network of the topology, see [startContainer]. If the test
// fails, the last lines of the container are logged before it is removed.
func (tp *topology) run(t *testing.T, ctx context.Context, n *node, req testcontainers.ContainerRequest) error {
	t.Helper()

	req.Networks = []string{tp.network}
	req.EndpointSettingsModifier = func(m map[string]*dockernetwork.EndpointSettings) {
		m[tp.network].IPAMConfig = &dockernetwork.EndpointIPAMConfig{IPv4Address: n.ip}
	}
	req.ConfigModifier = func(c *container.Config) { c.Hostname = n.name }

	c, err := startContainer(t, ctx, n.name, req)
	t.Cleanup(func() { logTail(t, n.name, c) })

	if err != nil {
		return err
	}

	n.c = c

	return nil
}

func logTail(t *testing.T, name string, c testcontainers.Container) {
	t.Helper()

	if !t.Failed() || c == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	r, err := c.Logs(ctx)
	if err != nil {
		t.Logf("logs of %s: %v", name, err)

		return
	}

	defer func() { _ = r.Close() }()

	var lines []string

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)

	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > logLines {
			lines = lines[1:]
		}
	}

	t.Logf("last lines of %s:\n%s", name, strings.Join(lines, "\n"))
}

// addr returns the address of port of n on the network of the topology.
func (n *node) addr(port uint16) string { return netip.AddrPortFrom(n.ip, port).String() }

// hostPort returns the address on the Docker host that port of n is published on.
func (n *node) hostPort(ctx context.Context, port uint16) (string, error) {
	host, err := n.c.Host(ctx)
	if err != nil {
		return "", err
	}

	p, err := n.c.MappedPort(ctx, tcp(port))
	if err != nil {
		return "", err
	}

	return host + ":" + p.Port(), nil
}

// tlsIn returns the paths of the TLS files in dir of a container.
func tlsIn(dir string) config.TLS {
	return config.TLS{CA: dir + "/ca.pem", Cert: dir + "/node.pem", Key: dir + "/node-key.pem"}
}

// tlsFiles copies the CA, the certificate and the key of n to the paths of in.
func tlsFiles(n *node, in config.TLS) []testcontainers.ContainerFile {
	return []testcontainers.ContainerFile{
		{HostFilePath: n.tls.CA, ContainerFilePath: in.CA, FileMode: 0o644},
		{HostFilePath: n.tls.Cert, ContainerFilePath: in.Cert, FileMode: 0o644},
		{HostFilePath: n.tls.Key, ContainerFilePath: in.Key, FileMode: 0o644},
	}
}

func textFile(data []byte, path string) testcontainers.ContainerFile {
	return testcontainers.ContainerFile{Reader: bytes.NewReader(data), ContainerFilePath: path, FileMode: 0o644}
}

// startConsul runs the single server of dc. Its node_meta names the datacenter, as
// serve checks on its local agent, and it trusts the CA in the HTTPS checks Patroni
// registers.
func (tp *topology) startConsul(t *testing.T, ctx context.Context, dc *datacenter) error {
	t.Helper()

	const ca = "/consul/tls/ca.pem"

	req := consulRequest(
		"-bind", dc.consul.ip.String(),
		"-node", dc.consul.name, "-node-meta", nodeMetaKey+":"+dc.name,
		"-hcl", "enable_agent_tls_for_checks = true",
		"-hcl", fmt.Sprintf("tls { defaults { ca_file = %q } }", ca),
	)
	req.Files = []testcontainers.ContainerFile{{HostFilePath: dc.consul.tls.CA, ContainerFilePath: ca, FileMode: 0o644}}

	return tp.run(t, ctx, dc.consul, req)
}

// consulClient returns a client of the Consul of dc through its published port.
func consulClient(ctx context.Context, dc *datacenter) (*api.Client, error) {
	a, err := dc.consul.hostPort(ctx, consulPort)
	if err != nil {
		return nil, err
	}

	return api.NewClient(&api.Config{Address: a, Scheme: "http"})
}

// registerRabbitMQ puts a passing RabbitMQ instance into the catalog of dc: the switch
// requires one in the target and nothing in this stage talks to it.
func registerRabbitMQ(ctx context.Context, dc *datacenter) error {
	c, err := consulClient(ctx, dc)
	if err != nil {
		return err
	}

	_, err = c.Catalog().Register(&api.CatalogRegistration{
		Node:     "rabbitmq-" + dc.consul.name,
		Address:  dc.consul.ip.String(),
		NodeMeta: map[string]string{nodeMetaKey: dc.name},
		Service:  &api.AgentService{ID: "rabbitmq", Service: "rabbitmq", Port: 5672},
	}, (&api.WriteOptions{}).WithContext(ctx))
	if err != nil {
		return fmt.Errorf("register rabbitmq in %s: %w", dc.name, err)
	}

	return nil
}
