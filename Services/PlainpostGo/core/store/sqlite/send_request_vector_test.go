package sqlite

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/sendrequest"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go reader of Protocol/send-request-v1's payload: a request the core writes has the members Swift's store
// writes (payloadKeys), and its draft hash is Draft.contentHash. The policy is read in core/policy/sendrequest;
// the Swift twin is Tests/PlainpostCoreTests/SendRequestVectorTests.swift.
func TestVectorSendRequestPayload(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	contracttest.Run(t, "send-request-v1", "request-send-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Draft DraftRecord `json:"draft"`
			Actor struct {
				ID          string `json:"id"`
				Kind        string `json:"kind"`
				RequestSend bool   `json:"requestSend"`
			} `json:"actor"`
			Reason *string `json:"reason"`
		}
		c.DecodeInput(t, &in)
		var raw map[string]any
		c.DecodeExpect(t, &raw)
		if _, refused := raw["refused"]; refused {
			return
		}
		var expect struct {
			RequestedDraftHash string
			PayloadKeys        []string
		}
		expect.RequestedDraftHash, _ = raw["requestedDraftHash"].(string)
		for _, k := range raw["payloadKeys"].([]any) {
			expect.PayloadKeys = append(expect.PayloadKeys, k.(string))
		}
		request, err := sendrequest.RequestSend(PolicyDraft(in.Draft), sendrequest.Actor{ID: in.Actor.ID, Kind: in.Actor.Kind, RequestSend: in.Actor.RequestSend}, in.Reason, now)
		if err != nil {
			t.Fatalf("[%s] %v", c.ID, err)
		}
		if request.RequestedDraftHash != expect.RequestedDraftHash {
			t.Fatalf("[%s] hash %s, want %s", c.ID, request.RequestedDraftHash, expect.RequestedDraftHash)
		}
		payload, err := SendRequestPayloadJSON(request)
		if err != nil {
			t.Fatal(err)
		}
		var members map[string]any
		if err := json.Unmarshal([]byte(payload), &members); err != nil {
			t.Fatal(err)
		}
		keys := make([]string, 0, len(members))
		for k := range members {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if !reflect.DeepEqual(keys, expect.PayloadKeys) {
			t.Fatalf("[%s] payload keys %v, want %v", c.ID, keys, expect.PayloadKeys)
		}
		if got := members["expiresAt"].(float64); got != now.Add(sendrequest.ApprovalLifetime).Sub(referenceDate).Seconds() {
			t.Fatalf("[%s] expiresAt %v", c.ID, got)
		}
	})
}
