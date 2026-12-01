package cli

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoopbackAddrs(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:1", "[::1]:1", "127.0.0.2:1", "[::ffff:127.0.0.1]:1", "localhost:1"} {
		got, ok := loopbackAddrs(t.Context(), addr)

		require.True(t, ok, addr)

		for _, a := range got {
			assert.NotContains(t, a, "localhost", "the addresses that were checked are the ones dialed")
		}
	}

	for _, addr := range []string{"0.0.0.0:1", "[::]:1", "10.0.0.1:1", "[fe80::1%lo0]:1", "host.invalid:1", "127.0.0.1", ""} {
		_, ok := loopbackAddrs(t.Context(), addr)

		assert.False(t, ok, addr)
	}
}
