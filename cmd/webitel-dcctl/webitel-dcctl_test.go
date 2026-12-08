package main

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/webitel/webitel-go-kit/pkg/logging"
	"github.com/webitel/webitel-go-kit/pkg/logging/logtest"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/api"
	"github.com/webitel/webitel-dcctl/internal/buildinfo"
	dcctlcli "github.com/webitel/webitel-dcctl/internal/cli"
	"github.com/webitel/webitel-dcctl/internal/collect"
	"github.com/webitel/webitel-dcctl/internal/config"
	"github.com/webitel/webitel-dcctl/internal/coord"
	"github.com/webitel/webitel-dcctl/internal/fencing"
	"github.com/webitel/webitel-dcctl/internal/preflight"
	"github.com/webitel/webitel-dcctl/internal/scenario"
	"github.com/webitel/webitel-dcctl/internal/source/nomad"
	"github.com/webitel/webitel-dcctl/internal/status"
	"github.com/webitel/webitel-dcctl/internal/testpki"
)

func TestVersion(t *testing.T) {
	var out bytes.Buffer

	app := newApp()
	app.Writer = &out

	require.NoError(t, app.Run([]string{"webitel-dcctl", "version"}))
	assert.Equal(t, buildinfo.Version+"\n", out.String())
}

// The example config names the certificates of a real arbiter, so arbiter
// gets past the config and stops at the runtime.
func TestArbiterStartsRuntime(t *testing.T) {
	t.Setenv("OTEL_SDK_DISABLED", "true")

	err := newApp().Run([]string{"webitel-dcctl", "arbiter", "--config", "../../examples/arbiter.yaml"})
	assert.ErrorContains(t, err, "tls.cert, tls.key: open /etc/ssl/app/arbiter.pem")
}

// The example config names the certificates of a real node, so serve gets
// past the config and stops at the runtime.
func TestServeStartsRuntime(t *testing.T) {
	t.Setenv("OTEL_SDK_DISABLED", "true")

	err := newApp().Run([]string{"webitel-dcctl", "serve", "--config", "../../examples/config.yaml"})
	assert.ErrorContains(t, err, "tls.cert, tls.key: open /etc/ssl/app/dc_a_nginx.pem")
}

func TestDaemonCommands(t *testing.T) {
	tests := []struct {
		cmd         string
		example     string
		defaultPath string
	}{
		{"serve", "../../examples/config.yaml", config.DefaultServePath},
		{"arbiter", "../../examples/arbiter.yaml", config.DefaultArbiterPath},
	}
	for _, tt := range tests {
		t.Run(tt.cmd+"/missing_config", func(t *testing.T) {
			err := newApp().Run([]string{"webitel-dcctl", tt.cmd, "--config", t.TempDir() + "/missing.yaml"})
			assert.ErrorIs(t, err, fs.ErrNotExist)
		})
		t.Run(tt.cmd+"/invalid_config", func(t *testing.T) {
			err := newApp().Run([]string{"webitel-dcctl", tt.cmd, "--config", "../../go.mod"})
			assert.ErrorContains(t, err, "parse config")
		})
		t.Run(tt.cmd+"/default_path", func(t *testing.T) {
			err := newApp().Run([]string{"webitel-dcctl", tt.cmd})
			assert.ErrorContains(t, err, tt.defaultPath)
		})
	}
}

// urfave/cli exits with 3 on an unknown command, which is INTERRUPTED for
// the operation commands.
func TestUnknownCommandIsAUsageError(t *testing.T) {
	for _, args := range [][]string{{"nope"}, {"serve", "--nope"}, {"help", "nope"}, {"apps", "nope"}} {
		app := newApp()
		app.Writer = io.Discard
		app.ErrWriter = io.Discard

		err := app.Run(append([]string{"webitel-dcctl"}, args...))

		assert.Equal(t, dcctlcli.ExitUsage, dcctlcli.ExitCode(err), args)
	}
}

func TestCLICommandsAreRegistered(t *testing.T) {
	want := []string{
		"status", "datacenters", "verify", "ops", "watch", "switch", "failover", "demote", "repoint",
		"mark-recovered", "resolve", "choose-record", "reseed", "init", "init-arbiter", "apps", "resume", "abandon", "journal",
	}

	for _, name := range want {
		assert.NotNil(t, newApp().Command(name), name)
	}
}

// The API of serve answers verify with the checks of the preflight runner.
func TestReadAPIVerifies(t *testing.T) {
	cfg, err := config.LoadServe("../../examples/config.yaml")
	require.NoError(t, err)

	runner := &preflight.Runner{}

	opts := readAPI(cfg, nil, nil, nil, runner)
	assert.Equal(t, api.PreflightVerifier(runner), opts.Verifier)
}

func TestReadAPIReadsLease(t *testing.T) {
	cfg, err := config.LoadServe("../../examples/config.yaml")
	require.NoError(t, err)

	var tracker *status.Tracker

	opts := readAPI(cfg, nil, nil, tracker, &preflight.Runner{})
	assert.Equal(t, api.TrackerLease(tracker), opts.Leases)
}

// Serve plans and resumes the switch, the failover and the initialization of its
// profile, and apps sync in both. Demote, repoint, mark-recovered, resolve, the arbiter
// initialization, the choice of a payload and the reseed are planned in both, for their
// preflight or plan to refuse them in stretch, and resumed in warm_standby only.
func TestNewScenariosByProfile(t *testing.T) {
	tests := []struct {
		profile  config.Profile
		switchOf any
		failOf   any
		resumed  []dcctlv1.Operation_Type
	}{
		{
			profile: config.ProfileWarmStandby, switchOf: &scenario.Switch{}, failOf: &scenario.Failover{},
			resumed: []dcctlv1.Operation_Type{
				dcctlv1.Operation_SWITCH, dcctlv1.Operation_FAILOVER, dcctlv1.Operation_DEMOTE, dcctlv1.Operation_REPOINT,
				dcctlv1.Operation_MARK_RECOVERED, dcctlv1.Operation_SYNC_APPS, dcctlv1.Operation_RESOLVE_CONFLICT,
				dcctlv1.Operation_INITIALIZE, dcctlv1.Operation_INITIALIZE_ARBITER, dcctlv1.Operation_CHOOSE_STATE_RECORD,
				dcctlv1.Operation_RESEED_VOTER,
			},
		},
		{
			profile: config.ProfileStretch, switchOf: &scenario.StretchSwitch{}, failOf: &scenario.StretchFailover{},
			resumed: []dcctlv1.Operation_Type{
				dcctlv1.Operation_SWITCH, dcctlv1.Operation_FAILOVER, dcctlv1.Operation_SYNC_APPS, dcctlv1.Operation_INITIALIZE,
			},
		},
	}

	for _, tt := range tests {
		t.Run(string(tt.profile), func(t *testing.T) {
			cfg, err := config.LoadServe("../../examples/config.yaml")
			require.NoError(t, err)

			cfg.TLS = testpki.New(t, "dcctl").Files(t)

			clients, err := consulClients(cfg)
			require.NoError(t, err)

			cfg.Profile = tt.profile

			c, err := coord.New([]coord.Voter{silentVoter{}}, time.Second, logging.New(logging.WithProvider(logtest.NewRecorder())))
			require.NoError(t, err)

			nomads := map[string]*nomad.Client{}

			for _, dc := range clients.Datacenters() {
				nc, err := nomad.New(nomad.Options{
					Datacenter: dc, Service: nomad.ServiceName(cfg.Profile, dc), CAFile: cfg.TLS.CA, Resolver: clients,
					RequestTimeout: time.Second, ConsistentReads: true,
				})
				require.NoError(t, err)

				nomads[dc] = nc
			}

			planners, resumers, err := newScenarios(cfg, operationDeps{clients: clients, coordinator: c}, &preflight.Runner{}, nomads)
			require.NoError(t, err)
			assert.IsType(t, tt.switchOf, planners.Switch)
			assert.IsType(t, tt.failOf, planners.Failover)
			assert.IsType(t, &scenario.Demote{}, planners.Demote)
			assert.IsType(t, &scenario.Repoint{}, planners.Repoint)
			assert.IsType(t, &scenario.MarkRecovered{}, planners.MarkRecovered)
			assert.IsType(t, &scenario.SyncApps{}, planners.SyncApps)
			assert.IsType(t, &scenario.Resolve{}, planners.ResolveConflict)
			assert.IsType(t, &scenario.Initialize{}, planners.Initialize)
			assert.IsType(t, &scenario.InitializeArbiter{}, planners.InitializeArbiter)
			assert.IsType(t, &scenario.ChooseStateRecord{}, planners.ChooseStateRecord)
			assert.IsType(t, &scenario.ReseedVoter{}, planners.ReseedVoter)
			assert.ElementsMatch(t, tt.resumed, slices.Collect(maps.Keys(resumers)))
			assert.Same(t, planners.Switch, resumers[dcctlv1.Operation_SWITCH])
		})
	}
}

// Serve fences its own datacenter from the snapshots it collects: the fencer evaluates
// every new snapshot, here one that does not show the datacenter, so it stops nothing,
// and its Run ends with the context of serve without leaving a goroutine behind.
func TestNewFencerRunsUntilShutdown(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	cfg, err := config.LoadServe("../../examples/config.yaml")
	require.NoError(t, err)

	cfg.TLS = testpki.New(t, "dcctl").Files(t)

	clients, err := consulClients(cfg)
	require.NoError(t, err)

	log := logging.New(logging.WithProvider(logtest.NewRecorder()))

	state, err := coord.New([]coord.Voter{silentVoter{}}, time.Second, log)
	require.NoError(t, err)

	kvs, err := coord.NewKVs(cfg.Profile, clients)
	require.NoError(t, err)

	ops, err := coord.NewOpStore(kvs, time.Second, log)
	require.NoError(t, err)

	j, err := newJournal(cfg, clients)
	require.NoError(t, err)

	snaps := &fakeSnapshots{snap: &collect.Snapshot{Seq: 1, ObserveTime: time.Now()}, watched: make(chan struct{}, 2)}

	nomads, err := consistentNomads(cfg, clients)
	require.NoError(t, err)

	f, err := newFencer(cfg, nomads[cfg.Datacenter], fencing.Deps{Snapshots: snaps, State: state, Ops: ops, Journal: j})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan struct{})

	go func() {
		defer close(done)

		f.Run(ctx)
	}()

	// The second call comes once the first snapshot is evaluated.
	for range 2 {
		select {
		case <-snaps.watched:
		case <-time.After(5 * time.Second):
			t.Fatal("the fencer does not watch the snapshots")
		}
	}

	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the fencer does not stop with its context")
	}
}
