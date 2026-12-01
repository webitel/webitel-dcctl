package kv

import (
	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
)

// StepRolledBack reports whether the rollback of st ran, successfully or not.
func StepRolledBack(st *dcctlv1.Operation_Step) bool {
	return st.GetRollback() != dcctlv1.Operation_Step_ROLLBACK_UNSPECIFIED
}
