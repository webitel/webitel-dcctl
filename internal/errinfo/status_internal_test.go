package errinfo

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestKeyString(t *testing.T) {
	tests := []struct {
		k    key
		want string
	}{
		{reasonKey, "reason"},
		{messageKey, "message"},
		{metadataKey, "metadata"},
		{detailsKey, "details"},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.want, tt.k.String())
	}
}
