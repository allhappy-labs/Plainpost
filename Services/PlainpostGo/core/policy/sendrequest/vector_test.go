package sendrequest_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/sendrequest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go reader of Protocol/send-request-v1 (the policy). The Swift twin is
// Tests/PlainpostCoreTests/SendRequestVectorTests.swift; the payload members the store writes are read in
// core/store/sqlite (send_request_vector_test.go).

type vectorInput struct {
	Draft sqlite.DraftRecord `json:"draft"`
	Actor struct {
		ID          string `json:"id"`
		Kind        string `json:"kind"`
		RequestSend bool   `json:"requestSend"`
	} `json:"actor"`
	Reason *string `json:"reason"`
}

type vectorExpect struct {
	Refused             string   `json:"refused"`
	ID                  string   `json:"id"`
	DraftID             string   `json:"draftID"`
	RequestedBy         string   `json:"requestedBy"`
	Status              string   `json:"status"`
	RequestedDraftHash  string   `json:"requestedDraftHash"`
	RiskScore           int      `json:"riskScore"`
	RiskFlags           []string `json:"riskFlags"`
	Reason              *string  `json:"reason"`
	ExpiresAfterSeconds int64    `json:"expiresAfterSeconds"`
	PayloadKeys         []string `json:"payloadKeys"` // read in core/store/sqlite
}

func TestVectorRequestSend(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	contracttest.Run(t, "send-request-v1", "request-send-v1.json", func(t *testing.T, c contracttest.Case) {
		var in vectorInput
		c.DecodeInput(t, &in)
		var expect vectorExpect
		c.DecodeExpect(t, &expect)
		request, err := sendrequest.RequestSend(sqlite.PolicyDraft(in.Draft),
			sendrequest.Actor{ID: in.Actor.ID, Kind: in.Actor.Kind, RequestSend: in.Actor.RequestSend}, in.Reason, now)
		if expect.Refused != "" {
			if !errors.Is(err, sendrequest.ErrPermissionDenied) {
				t.Fatalf("[%s] want permission_denied, got %v", c.ID, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("[%s] %v", c.ID, err)
		}
		if request.ID != expect.ID || request.DraftID != expect.DraftID || request.RequestedBy != expect.RequestedBy ||
			expect.Status != "pending" || request.RequestedDraftHash != expect.RequestedDraftHash || request.RiskScore != expect.RiskScore ||
			!reflect.DeepEqual(request.RiskFlags, expect.RiskFlags) || !reflect.DeepEqual(request.Reason, expect.Reason) ||
			request.ExpiresAt.Sub(now) != time.Duration(expect.ExpiresAfterSeconds)*time.Second {
			t.Fatalf("[%s] request %+v, want %+v", c.ID, request, expect)
		}
	})
}
