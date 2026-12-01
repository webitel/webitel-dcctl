package scenario_test

import (
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/preflight"
	"github.com/webitel/webitel-dcctl/internal/scenario"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// Each profile plans only its own scenarios.
func TestPlan_profiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStretchWorld(t)
		stretch := w.status()

		warm := stretch
		warm.Profile = config.ProfileWarmStandby

		_, err := w.ssw.Plan(switchTo(dcB), initiator, preflight.Result{Status: warm})
		require.ErrorIs(t, err, scenario.ErrCannotPlan)

		_, err = w.sfo.Plan(failoverTo(dcB, isolation), initiator, preflight.Result{Status: warm})
		require.ErrorIs(t, err, scenario.ErrCannotPlan)

		_, err = w.sw.Plan(switchTo(dcB), initiator, preflight.Result{Status: stretch})
		require.ErrorIs(t, err, scenario.ErrCannotPlan)

		_, err = w.fo.Plan(failoverTo(dcB, isolation), initiator, preflight.Result{Status: stretch})
		require.ErrorIs(t, err, scenario.ErrCannotPlan)
	})
}
