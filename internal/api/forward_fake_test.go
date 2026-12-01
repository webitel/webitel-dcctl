package api

import (
	"context"
	"net"
	"strconv"
	"sync"

	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/source/consul"
)

// peerSet is the webitel-dcctl instances registered in Consul, as the peer
// listener admits them.
type peerSet struct {
	mu    sync.Mutex
	addrs []string
}

func (p *peerSet) Datacenters() []string { return []string{"dc_a"} }

func (p *peerSet) RegisteredAddrs(context.Context, string, string) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]string(nil), p.addrs...), nil
}

func (p *peerSet) add(addr string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.addrs = append(p.addrs, addr)
}

// countingForwarder counts the calls it forwards.
type countingForwarder struct {
	Forwarder

	mu    sync.Mutex
	calls int
}

func (f *countingForwarder) Forward(ctx context.Context, address, method string, req, resp proto.Message) error {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()

	return f.Forwarder.Forward(ctx, address, method, req, resp)
}

func (f *countingForwarder) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls
}

// fakeCatalog lists the passing instances of each datacenter.
type fakeCatalog struct {
	mu    sync.Mutex
	nodes map[string][]consul.ServiceNode
}

func (c *fakeCatalog) Instances(_ context.Context, dc string) ([]consul.ServiceNode, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.nodes[dc], nil
}

func (c *fakeCatalog) set(dc, node, hostPort string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.nodes == nil {
		c.nodes = make(map[string][]consul.ServiceNode)
	}

	host, port, _ := net.SplitHostPort(hostPort)
	p, _ := strconv.Atoi(port)

	c.nodes[dc] = append(c.nodes[dc], consul.ServiceNode{Node: node, Address: host, Port: p, Status: "passing"})
}

// fakeForwarder answers every forwarded call with resp or err and records
// them.
type fakeForwarder struct {
	mu    sync.Mutex
	calls []forwardedCall
	resp  *dcctlv1.Operation
	err   error
}

func (f *fakeForwarder) Forward(ctx context.Context, address, method string, req, resp proto.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	md, _ := metadata.FromOutgoingContext(ctx)
	f.calls = append(f.calls, forwardedCall{address: address, method: method, req: proto.Clone(req), md: md})

	if f.err != nil {
		return f.err
	}

	proto.Merge(resp, f.resp)

	return nil
}

func (f *fakeForwarder) forwarded() []forwardedCall {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]forwardedCall(nil), f.calls...)
}

type forwardedCall struct {
	address, method string
	req             proto.Message
	md              metadata.MD
}

// staticPeers lists the same dcctl addresses in dc_a and dc_b.
type staticPeers []string

func (staticPeers) Datacenters() []string { return []string{"dc_a", "dc_b"} }

func (p staticPeers) RegisteredAddrs(context.Context, string, string) ([]string, error) {
	return p, nil
}
