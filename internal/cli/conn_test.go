package cli

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeLookup resolves the names of the tests without the system resolver.
func fakeLookup(_ context.Context, host string) ([]net.IPAddr, error) {
	switch host {
	case "localhost":
		return []net.IPAddr{{IP: net.IPv6loopback}, {IP: net.IPv4(127, 0, 0, 1)}}, nil
	case "mixed.test":
		return []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}, {IP: net.IPv4(10, 0, 0, 1)}}, nil
	}

	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func TestLoopbackAddrs(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:1", "[::1]:1", "127.0.0.2:1", "[::ffff:127.0.0.1]:1", "localhost:1"} {
		got, ok := loopbackAddrs(t.Context(), fakeLookup, addr)

		require.True(t, ok, addr)

		for _, a := range got {
			assert.NotContains(t, a, "localhost", "the addresses that were checked are the ones dialed")
		}
	}

	for _, addr := range []string{"0.0.0.0:1", "[::]:1", "10.0.0.1:1", "[fe80::1%lo0]:1", "host.invalid:1", "mixed.test:1", "127.0.0.1", ""} {
		_, ok := loopbackAddrs(t.Context(), fakeLookup, addr)

		assert.False(t, ok, addr)
	}
}
