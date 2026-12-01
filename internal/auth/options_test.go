package auth_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/webitel/webitel-go-kit/pkg/logging"
	"github.com/webitel/webitel-go-kit/pkg/logging/logtest"

	"github.com/webitel/webitel-dcctl/internal/auth"
)

func TestArbiterServerOptions(t *testing.T) {
	log := logging.New(logging.WithProvider(logtest.NewRecorder()))

	opts, err := auth.ArbiterServerOptions([]string{"10.1.0.81", "fd00::81"}, log)
	require.NoError(t, err)
	assert.Len(t, opts, 2)

	_, err = auth.ArbiterServerOptions([]string{"10.1.0.81", "dc-a-dcctl"}, log)
	assert.ErrorContains(t, err, `clients[1]: "dc-a-dcctl"`)
}
