package patroni_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/webitel/webitel-dcctl/internal/source/patroni"
)

func TestVersionSupported(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{in: "4.1.0", want: true},
		{in: "4.1.3", want: true},
		{in: "4.1.5", want: true},
		{in: "4.2.0", want: true},
		{in: "5.0.0", want: true},
		{in: "10.0.1", want: true},
		{in: "4.1.0.dev1", want: true},
		{in: "4.1", want: true},
		{in: "4.0.6", want: false},
		{in: "3.9.9", want: false},
		{in: "", want: false},
		{in: "dev", want: false},
		{in: "4.x.0", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			assert.Equal(t, tt.want, patroni.VersionSupported(tt.in))
		})
	}
}
