package kv_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/kv"
)

func TestStepRolledBack(t *testing.T) {
	tests := []struct {
		name string
		step *dcctlv1.Operation_Step
		want bool
	}{
		{name: "not_rolled_back", step: &dcctlv1.Operation_Step{State: dcctlv1.Operation_Step_SUCCEEDED}, want: false},
		{name: "detail_only", step: &dcctlv1.Operation_Step{Detail: "rolled back"}, want: false},
		{name: "done", step: &dcctlv1.Operation_Step{Rollback: dcctlv1.Operation_Step_ROLLBACK_DONE}, want: true},
		{name: "failed", step: &dcctlv1.Operation_Step{Rollback: dcctlv1.Operation_Step_ROLLBACK_FAILED}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, kv.StepRolledBack(tt.step))
		})
	}
}
