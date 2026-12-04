package api_test

import (
	"fmt"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"

	dcctlv1 "github.com/webitel/webitel-dcctl/gen/go/dcctl/v1"
)

func TestUpdateRecordRequestValidation(t *testing.T) {
	t.Parallel()

	record := func(etag string) *dcctlv1.Record {
		return &dcctlv1.Record{Name: "records/state", Value: []byte(`{"generation":1}`), Etag: etag}
	}

	tests := []struct {
		name    string
		req     *dcctlv1.UpdateRecordRequest
		wantErr bool
	}{
		{"update with etag", &dcctlv1.UpdateRecordRequest{Record: record("1763895300000000000")}, false},
		{"create with allow_missing", &dcctlv1.UpdateRecordRequest{Record: record(""), AllowMissing: true}, false},
		{"no record", &dcctlv1.UpdateRecordRequest{AllowMissing: true}, true},
		{"empty etag without allow_missing", &dcctlv1.UpdateRecordRequest{Record: record("")}, true},
		{"etag not a number", &dcctlv1.UpdateRecordRequest{Record: record("12a")}, true},
		{"etag longer than uint64", &dcctlv1.UpdateRecordRequest{Record: record("123456789012345678901")}, true},
		{"unknown record", &dcctlv1.UpdateRecordRequest{Record: &dcctlv1.Record{Name: "records/lock", Value: []byte("{}"), Etag: "1"}}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := protovalidate.Validate(tt.req)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestResumeAbandonEtagValidation(t *testing.T) {
	t.Parallel()

	const name = "operations/0b9f3c2e-5d1a-4c55-9a7e-2f4d8c1b6a10"

	tests := []struct {
		name    string
		etag    string
		wantErr bool
	}{
		{"etag", "Yt3mQ0bX9kLw2fRa", false},
		{"64 characters", strings.Repeat("a", 64), false},
		{"empty", "", true},
		{"65 characters", strings.Repeat("a", 65), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			for _, req := range []proto.Message{
				&dcctlv1.ResumeOperationRequest{Name: name, Etag: tt.etag},
				&dcctlv1.ResumeOperationRequest{Name: name, Etag: tt.etag, ValidateOnly: true},
				&dcctlv1.AbandonOperationRequest{Name: name, Etag: tt.etag},
				&dcctlv1.AbandonOperationRequest{Name: name, Etag: tt.etag, ValidateOnly: true},
			} {
				err := protovalidate.Validate(req)
				if tt.wantErr {
					assert.Error(t, err, "%T %v", req, req)
				} else {
					assert.NoError(t, err, "%T %v", req, req)
				}
			}
		})
	}
}

func TestConfirmationLostVotersValidation(t *testing.T) {
	t.Parallel()

	dc := func(name string) *dcctlv1.VoterRef {
		return &dcctlv1.VoterRef{Type: dcctlv1.VoterRef_DATACENTER, Datacenter: name}
	}
	arbiter := &dcctlv1.VoterRef{Type: dcctlv1.VoterRef_ARBITER}

	many := make([]*dcctlv1.VoterRef, 65)
	for i := range many {
		many[i] = dc(fmt.Sprintf("datacenters/dc_%d", i))
	}

	tests := []struct {
		name    string
		voters  []*dcctlv1.VoterRef
		wantErr bool
	}{
		{"datacenter and arbiter", []*dcctlv1.VoterRef{dc("datacenters/dc_b"), arbiter}, false},
		{"stretch consul", []*dcctlv1.VoterRef{dc("")}, false},
		{"repeated voter", []*dcctlv1.VoterRef{dc("datacenters/dc_b"), dc("datacenters/dc_b")}, true},
		{"repeated arbiter", []*dcctlv1.VoterRef{arbiter, arbiter}, true},
		{"no type", []*dcctlv1.VoterRef{{Datacenter: "datacenters/dc_b"}}, true},
		{"datacenter without prefix", []*dcctlv1.VoterRef{dc("dc_b")}, true},
		{"undefined type", []*dcctlv1.VoterRef{{Type: 99, Datacenter: "datacenters/dc_b"}}, true},
		{"arbiter with datacenter", []*dcctlv1.VoterRef{{Type: dcctlv1.VoterRef_ARBITER, Datacenter: "datacenters/dc_b"}}, true},
		{"64 voters", many[:64], false},
		{"65 voters", many, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := &dcctlv1.AbandonOperationRequest{
				Name:         "operations/0b9f3c2e-5d1a-4c55-9a7e-2f4d8c1b6a10",
				Confirmation: &dcctlv1.Confirmation{LostVoters: tt.voters},
				Etag:         "Yt3mQ0bX9kLw2fRa",
			}

			err := protovalidate.Validate(req)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestChooseStateRecordRequestIgnoresRecordVoters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		voters []*dcctlv1.VoterRef
	}{
		{"as Status returns them", []*dcctlv1.VoterRef{{Type: dcctlv1.VoterRef_DATACENTER}, {Type: dcctlv1.VoterRef_ARBITER}}},
		{"partial", []*dcctlv1.VoterRef{{}, {Type: dcctlv1.VoterRef_ARBITER, Datacenter: "dc_a"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := &dcctlv1.ChooseStateRecordRequest{Record: &dcctlv1.StateRecord{
				Generation: 3, Revision: 1, ActiveDatacenter: "datacenters/dc_a", Voters: tt.voters,
			}}

			assert.NoError(t, protovalidate.Validate(req))
		})
	}
}
