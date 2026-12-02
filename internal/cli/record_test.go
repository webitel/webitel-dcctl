package cli

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/webitel/webitel-go-kit/pkg/errors"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
	"github.com/webitel/webitel-dcctl/internal/errinfo"
)

const methodGetStatus = "/webitel.dcctl.v1.StatusService/GetStatus"

func TestChooseRecordFlow(t *testing.T) {
	st := splitStatus()

	e := newEnv(t)
	e.stdin = "2\ndc_a\n"
	serveStatuses(e, st)
	started := watchRecordOperation(e, dcctlv1.Operation_CHOOSE_STATE_RECORD, "dc_a")
	e.script(
		failWith(recordRefusal("confirmation required", discardedCheck())),
		answer(choosePreview("dc_a")),
		answer(started),
	)

	res := e.run("choose-record")

	require.Equal(t, ExitOK, res.code, res.stderr)
	golden(t, "choose_record_flow", res.stdout)
	golden(t, "choose_record_prompt", res.stderr)

	reqs := requestsOf[*dcctlv1.ChooseStateRecordRequest](t, e, rpcChoose)
	require.Len(t, reqs, 3)

	for i, r := range reqs {
		assert.True(t, proto.Equal(st.GetPayloadSplitRecords()[1], r.GetRecord()), "the record is the entry of the status as it is")
		assert.Equal(t, i < 2, r.GetValidateOnly())
		assert.Equal(t, reqs[0].GetRequestId(), r.GetRequestId())
	}

	assert.Nil(t, reqs[0].GetConfirmation(), "the first dry-run asks what is needed")

	for _, r := range reqs[1:] {
		require.Len(t, r.GetConfirmation().GetDiscardedRecords(), 1)
		assert.True(t, proto.Equal(st.GetPayloadSplitRecords()[0], r.GetConfirmation().GetDiscardedRecords()[0]))
		assert.Nil(t, r.GetConfirmation().GetReseedRecord())
		assert.False(t, r.GetConfirmation().GetIsolation())
	}
}

func TestChooseRecordDiscardsTheOtherPayloadsOfTheRecordOnly(t *testing.T) {
	e := newEnv(t)
	serveStatuses(e, splitStatus())
	succeedingWatch(e)
	e.script(answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

	res := e.run("choose-record", "--keep", "dc_d", "--yes")

	require.Equal(t, ExitOK, res.code, res.stderr)
	assert.NotContains(t, res.stderr, "Type")

	reqs := requestsOf[*dcctlv1.ChooseStateRecordRequest](t, e, rpcChoose)
	require.Len(t, reqs, 1)
	assert.False(t, reqs[0].GetValidateOnly())
	assert.Equal(t, "operations/op3", reqs[0].GetRecord().GetOperation())
	require.Len(t, reqs[0].GetConfirmation().GetDiscardedRecords(), 1)
	assert.Equal(t, "datacenters/dc_c", reqs[0].GetConfirmation().GetDiscardedRecords()[0].GetVoters()[0].GetDatacenter())
	assert.Equal(t, []string{methodGetStatus, rpcChoose, methodWatch}, e.api.methods())
}

func TestChooseRecordTypesTheActiveDatacenterOfTheChosenRecord(t *testing.T) {
	for name, stdin := range map[string]string{
		"the datacenter of another record": "dc_a\n",
		"the voter":                        "dc_c\n",
		"empty line":                       "\n",
		"no answer":                        "",
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.stdin = stdin
			serveStatuses(e, splitStatus())
			e.script(
				failWith(recordRefusal("confirmation required", discardedCheck())),
				answer(choosePreview("dc_b")),
			)

			res := e.run("choose-record", "--keep", "dc_c")

			assert.Equal(t, ExitFailed, res.code)
			assert.Contains(t, res.stderr, `Type "dc_b" to continue`)
			assertNoStart(t, e, rpcChoose)
		})
	}
}

func TestChooseRecordKeep(t *testing.T) {
	tests := []struct {
		keep    string
		want    int
		wantErr string
	}{
		{keep: "dc_a", want: 0},
		{keep: "datacenters/dc_a", want: 0},
		{keep: "arbiter", want: 1},
		{keep: "dc_b", want: 1},
		{keep: "dc_c", want: 2},
		{keep: "dc_x", wantErr: `no voter "dc_x" holds a payload of the split records; the voters that do: dc_a, dc_b, arbiter, dc_c, dc_d`},
		{keep: "consul", wantErr: `no voter "consul"`},
	}
	for _, tt := range tests {
		t.Run(tt.keep, func(t *testing.T) {
			st := splitStatus()

			e := newEnv(t)
			serveStatuses(e, st)
			succeedingWatch(e)
			e.script(answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

			res := e.run("choose-record", "--keep", tt.keep, "--yes")

			if tt.wantErr != "" {
				assert.Equal(t, ExitFailed, res.code)
				assert.Contains(t, res.stderr, tt.wantErr)
				assert.Empty(t, e.api.requests(rpcChoose))

				return
			}

			require.Equal(t, ExitOK, res.code, res.stderr)

			reqs := requestsOf[*dcctlv1.ChooseStateRecordRequest](t, e, rpcChoose)
			require.Len(t, reqs, 1)
			assert.True(t, proto.Equal(st.GetPayloadSplitRecords()[tt.want], reqs[0].GetRecord()))
		})
	}
}

func TestChooseRecordKeepNamesOneVoterOnly(t *testing.T) {
	st := splitStatus()
	st.PayloadSplitRecords[0].Voters = append(st.PayloadSplitRecords[0].Voters, voterRef("dc_b"))

	e := newEnv(t)
	serveStatuses(e, st)

	res := e.run("choose-record", "--keep", "dc_b", "--yes")

	assert.Equal(t, ExitFailed, res.code)
	assert.Contains(t, res.stderr, "holds more than one payload")
	assert.Empty(t, e.api.requests(rpcChoose))
}

func TestChooseRecordRefusesWhatHasNothingToChoose(t *testing.T) {
	single := testStatus()
	single.PayloadSplitRecords = []*dcctlv1.StateRecord{stateRecord(7, 2, "dc_a", "dc_a")}

	for name, tt := range map[string]struct {
		st   *dcctlv1.Status
		want string
	}{
		"no split":    {testStatus(), "there is nothing to choose"},
		"one payload": {single, "there is nothing to discard"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			serveStatuses(e, tt.st)

			res := e.run("choose-record", "--keep", "dc_a", "--yes")

			assert.Equal(t, ExitFailed, res.code)
			assert.Contains(t, res.stderr, tt.want)
			assert.Empty(t, e.api.requests(rpcChoose))
		})
	}
}

func TestChooseRecordPromptRejectsANumberOutOfTheList(t *testing.T) {
	for _, stdin := range []string{"0\n", "5\n", "two\n", ""} {
		e := newEnv(t)
		e.stdin = stdin
		serveStatuses(e, splitStatus())

		res := e.run("choose-record")

		assert.Equal(t, ExitFailed, res.code, stdin)
		assert.Empty(t, e.api.requests(rpcChoose), stdin)
	}
}

func TestChooseRecordDryRun(t *testing.T) {
	e := newEnv(t)
	serveStatuses(e, splitStatus())
	e.script(
		failWith(recordRefusal("confirmation required", discardedCheck())),
		answer(choosePreview("dc_a")),
	)

	res := e.run("choose-record", "--keep", "dc_a", "--dry-run", "-o", "json")

	require.Equal(t, ExitOK, res.code, res.stderr)
	golden(t, "choose_record_dry_run_json", res.stdout)
	assertNoStart(t, e, rpcChoose)
}

// The records change between the status and the request: the server asks for
// the confirmation again. With a terminal the status is read again and the
// operator picks again; without, nothing is chosen for them.
func TestChooseRecordRecordsChanged(t *testing.T) {
	changed := splitStatus()
	changed.PayloadSplitRecords[0].Forced = true

	changedRefusal := failWith(recordRefusal("the records changed", discardedCheck()))

	t.Run("asks again", func(t *testing.T) {
		e := newEnv(t)
		e.stdin = "2\ndc_a\n2\ndc_a\n"
		serveStatuses(e, splitStatus(), changed)
		succeedingWatch(e)
		e.script(
			failWith(recordRefusal("confirmation required", discardedCheck())), // dry-run 1
			answer(choosePreview("dc_a")),                                      // dry-run 2
			changedRefusal,                                                     // the start
			changedRefusal,                                                     // dry-run 3, the confirmation is not the same any more: the status is read again
			failWith(recordRefusal("confirmation required", discardedCheck())),
			answer(choosePreview("dc_a")),
			answer(testOperation("op7", dcctlv1.Operation_RUNNING)),
		)

		res := e.run("choose-record")

		require.Equal(t, ExitOK, res.code, res.stderr)
		assert.Contains(t, res.stderr, "reading the status again")
		assert.Equal(t, 2, countOf(e.api.methods(), methodGetStatus))

		reqs := requestsOf[*dcctlv1.ChooseStateRecordRequest](t, e, rpcChoose)
		last := reqs[len(reqs)-1]
		assert.False(t, last.GetValidateOnly())
		assert.True(t, proto.Equal(changed.GetPayloadSplitRecords()[0], last.GetConfirmation().GetDiscardedRecords()[0]),
			"the confirmation is of the records read again")
		assert.NotEqual(t, reqs[0].GetRequestId(), last.GetRequestId(), "another body is another request")
	})

	t.Run("gives up", func(t *testing.T) {
		e := newEnv(t)
		e.stdin = "2\n2\n2\n"
		serveStatuses(e, splitStatus())
		e.script(changedRefusal)

		res := e.run("choose-record")

		assert.Equal(t, ExitFailed, res.code)
		assert.Equal(t, maxStartAttempts, countOf(e.api.methods(), methodGetStatus))
		assert.Contains(t, res.stderr, "run the command again")
		assertNoStart(t, e, rpcChoose)
	})

	t.Run("without a terminal", func(t *testing.T) {
		e := newEnv(t)
		serveStatuses(e, splitStatus())
		e.script(changedRefusal)

		res := e.run("choose-record", "--keep", "dc_a", "--yes")

		assert.Equal(t, ExitFailed, res.code)
		assert.Equal(t, 1, countOf(e.api.methods(), methodGetStatus), "the status is not read again")
		assert.Len(t, e.api.requests(rpcChoose), 1)
		assert.Contains(t, res.stderr, "[CONFIRMATION_REQUIRED]")
		assert.Contains(t, res.stderr, "the state records changed since the status was read: nothing was started")
	})

	t.Run("a dry run", func(t *testing.T) {
		e := newEnv(t)
		serveStatuses(e, splitStatus())
		e.script(changedRefusal)

		res := e.run("choose-record", "--keep", "dc_a", "--dry-run")

		assert.Equal(t, ExitFailed, res.code)
		assert.Equal(t, 1, countOf(e.api.methods(), methodGetStatus))
		assert.Contains(t, res.stderr, "run the command again")
	})
}

// A start that failed on the way is repeated with the same body, record and
// confirmation included, and the same request ID.
func TestChooseRecordRetryKeepsTheBody(t *testing.T) {
	unavailable := failWith(status.Error(codes.Unavailable, "gone"))

	e := newEnv(t)
	serveStatuses(e, splitStatus())
	succeedingWatch(e)
	e.script(unavailable, unavailable, answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

	res := e.run("choose-record", "--keep", "dc_a", "--yes", "--request-id", "6F1C2B9E-8D4A-4F3B-9C2E-1A7D5E3F9B40")

	require.Equal(t, ExitOK, res.code, res.stderr)

	reqs := requestsOf[*dcctlv1.ChooseStateRecordRequest](t, e, rpcChoose)
	require.Len(t, reqs, 3)

	for _, r := range reqs {
		assert.True(t, proto.Equal(reqs[0], r), "the same body")
		assert.Equal(t, "6f1c2b9e-8d4a-4f3b-9c2e-1a7d5e3f9b40", r.GetRequestId())
	}

	assert.Equal(t, 1, countOf(e.api.methods(), methodGetStatus), "the status is read once")
}

// When the retries end, the operator is sent to the operations: a repeat of
// the command reads the status again and may send another body.
func TestChooseRecordRetriesEndWithAHintToTheOperations(t *testing.T) {
	e := newEnv(t)
	serveStatuses(e, splitStatus())
	e.script(failWith(status.Error(codes.Unavailable, "gone")))

	res := e.run("choose-record", "--keep", "dc_a", "--yes")

	assert.Equal(t, ExitFailed, res.code)
	assert.Len(t, e.api.requests(rpcChoose), maxStartAttempts)
	assert.Contains(t, res.stderr, `look at the operations with "webitel-dcctl ops"`)
	assert.NotContains(t, res.stderr, "repeat the command with --request-id")
}

// A refusal that asks for confirmations the request did not carry, and shows
// no check, is not a change of the records.
func TestChooseRecordRefusalWithoutChecksIsNotAChange(t *testing.T) {
	e := newEnv(t)
	e.stdin = "2\n"
	serveStatuses(e, splitStatus())
	e.script(failWith(errinfo.Error(errors.New("confirmation required", errinfo.WithReason(errinfo.ReasonConfirmationRequired)))))

	res := e.run("choose-record")

	assert.Equal(t, ExitFailed, res.code)
	assert.Equal(t, 1, countOf(e.api.methods(), methodGetStatus), "the status is not read again")
	assert.Len(t, e.api.requests(rpcChoose), 1)
	assert.NotContains(t, res.stderr, "reading the status again")
	assert.NotContains(t, res.stderr, "the state records changed")
}

func TestChooseRecordWithoutInputNamesKeep(t *testing.T) {
	e := newEnv(t)
	serveStatuses(e, splitStatus())

	res := e.run("choose-record")

	assert.Equal(t, ExitFailed, res.code)
	assert.Contains(t, res.stderr, "--keep <voter> with --yes")
}

func TestVoterIs(t *testing.T) {
	tests := []struct {
		name  string
		voter *dcctlv1.VoterRef
		keep  string
		want  bool
	}{
		{"datacenter", voterRef("dc_a"), "dc_a", true},
		{"resource name", voterRef("dc_a"), "datacenters/dc_a", true},
		{"another datacenter", voterRef("dc_a"), "dc_b", false},
		{"arbiter", voterRef("arbiter"), "arbiter", true},
		{"stretch consul", &dcctlv1.VoterRef{Type: dcctlv1.VoterRef_DATACENTER}, "consul", true},
		{"a voter without a type is not the consul", &dcctlv1.VoterRef{}, "consul", false},
		{"the arbiter is not the consul", voterRef("arbiter"), "consul", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, voterIs(tt.voter, tt.keep))
		})
	}
}

func TestChooseRecordHelp(t *testing.T) {
	e := newEnv(t)

	res := e.run("choose-record", "--help")

	assert.Equal(t, ExitOK, res.code)
	assert.Contains(t, res.stdout, "--keep value")
	assert.Contains(t, res.stdout, "required with --yes")
	assert.Contains(t, res.stdout, `look at the operations with "webitel-dcctl ops"`)
}

func TestReseedFlow(t *testing.T) {
	st := reseedStatus()

	e := newEnv(t)
	e.stdin = "dc_b\n"
	serveStatuses(e, st)
	started := watchRecordOperation(e, dcctlv1.Operation_RESEED_VOTER, "dc_b")
	e.script(
		failWith(recordRefusal("confirmation required", reseedCheck())),
		answer(reseedPreview("dc_b")),
		answer(started),
	)

	res := e.run("reseed", "dc_b")

	require.Equal(t, ExitOK, res.code, res.stderr)
	golden(t, "reseed_flow", res.stdout)
	assert.Contains(t, res.stderr, `Type "dc_b" to continue`)

	reqs := requestsOf[*dcctlv1.ReseedVoterRequest](t, e, rpcReseed)
	require.Len(t, reqs, 3)

	for i, r := range reqs {
		assert.Equal(t, "datacenters/dc_b", r.GetName())
		assert.Equal(t, i < 2, r.GetValidateOnly())
		assert.Equal(t, reqs[0].GetRequestId(), r.GetRequestId())
	}

	assert.Nil(t, reqs[0].GetConfirmation())

	for _, r := range reqs[1:] {
		assert.True(t, proto.Equal(st.GetEffectiveRecord(), r.GetConfirmation().GetReseedRecord()))
		assert.Empty(t, r.GetConfirmation().GetDiscardedRecords())
	}
}

func TestReseedCopiesTheOnlyUncommittedRecord(t *testing.T) {
	st := reseedStatus()
	st.EffectiveRecord = nil
	st.UncommittedRecords = []*dcctlv1.StateRecord{stateRecord(8, 0, "dc_b", "dc_a")}

	e := newEnv(t)
	serveStatuses(e, st)
	succeedingWatch(e)
	e.script(answer(testOperation("op7", dcctlv1.Operation_RUNNING)))

	res := e.run("reseed", "dc_b", "--yes", "--request-id", "6F1C2B9E-8D4A-4F3B-9C2E-1A7D5E3F9B40")

	require.Equal(t, ExitOK, res.code, res.stderr)

	reqs := requestsOf[*dcctlv1.ReseedVoterRequest](t, e, rpcReseed)
	require.Len(t, reqs, 1)
	assert.True(t, proto.Equal(st.GetUncommittedRecords()[0], reqs[0].GetConfirmation().GetReseedRecord()))
	assert.Equal(t, "6f1c2b9e-8d4a-4f3b-9c2e-1a7d5e3f9b40", reqs[0].GetRequestId())
}

func TestReseedRefusals(t *testing.T) {
	stretch := reseedStatus()
	stretch.Profile = dcctlv1.Status_STRETCH

	holds := reseedStatus()
	holds.Voters[1].Generation = 6

	silent := reseedStatus()
	silent.Voters[1].Reachable = false

	failing := reseedStatus()
	failing.Voters[1].Error = dcctlv1.Source_TIMEOUT

	none := reseedStatus()
	none.EffectiveRecord = nil

	several := reseedStatus()
	several.EffectiveRecord = nil
	several.UncommittedRecords = []*dcctlv1.StateRecord{stateRecord(8, 0, "dc_a", "dc_a"), stateRecord(8, 0, "dc_b", "dc_c")}

	tests := []struct {
		name string
		st   *dcctlv1.Status
		dc   string
		want string
	}{
		{"stretch", stretch, "dc_b", "reseed is for warm_standby"},
		{"the KV holds a record", holds, "dc_b", "holds a record (generation 6)"},
		{"the KV does not answer", silent, "dc_b", "does not answer"},
		{"the KV fails", failing, "dc_b", "does not answer"},
		{"no such voter", reseedStatus(), "dc_x", "no Consul KV voter of dc_x"},
		{"nothing to copy", none, "dc_b", "no state record to copy"},
		{"several uncommitted records", several, "dc_b", "2 uncommitted records and no effective one"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			serveStatuses(e, tt.st)

			res := e.run("reseed", tt.dc, "--yes")

			assert.Equal(t, ExitFailed, res.code)
			assert.Contains(t, res.stderr, tt.want)
			assert.Empty(t, e.api.requests(rpcReseed))
		})
	}
}

func TestReseedRecordsChanged(t *testing.T) {
	e := newEnv(t)
	serveStatuses(e, reseedStatus())
	e.script(failWith(recordRefusal("the record changed", reseedCheck())))

	res := e.run("reseed", "dc_b", "--yes")

	assert.Equal(t, ExitFailed, res.code)
	assert.Contains(t, res.stderr, "the state records changed since the status was read: nothing was started")
	assert.Len(t, e.api.requests(rpcReseed), 1)
}

func TestReseedRetryKeepsTheBody(t *testing.T) {
	e := newEnv(t)
	serveStatuses(e, reseedStatus())
	succeedingWatch(e)
	e.script(
		failWith(errinfo.Error(errors.New("no answer", errinfo.WithReason(errinfo.ReasonLeaderUnavailable)))),
		answer(testOperation("op7", dcctlv1.Operation_RUNNING)),
	)

	res := e.run("reseed", "dc_b", "--yes")

	require.Equal(t, ExitOK, res.code, res.stderr)

	reqs := requestsOf[*dcctlv1.ReseedVoterRequest](t, e, rpcReseed)
	require.Len(t, reqs, 2)
	assert.True(t, proto.Equal(reqs[0], reqs[1]), "the same body and request ID")
	assert.Regexp(t, uuid4, reqs[0].GetRequestId())
}
