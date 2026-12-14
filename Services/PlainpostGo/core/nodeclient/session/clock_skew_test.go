package session

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/transport"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// TestVectorNodeSessionClockSkew is the Go reader of node-session-v1's clock-skew-v1 (ENG-4): the channel's reading
// of a Node answer (dispositionOf, then AuthRejection for a refused signature) against the device clock.
func TestVectorNodeSessionClockSkew(t *testing.T) {
	result := contracttest.Run(t, "node-session-v1", "clock-skew-v1.json", func(t *testing.T, c contracttest.Case) {
		var input struct {
			Answer struct {
				Status int     `json:"status"`
				Type   *string `json:"type"`
				Date   *string `json:"date"`
			} `json:"answer"`
			DeviceNow string `json:"deviceNow"`
		}
		var expect struct {
			Disposition string `json:"disposition"`
		}
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &expect)
		now, err := time.Parse(time.RFC3339, input.DeviceNow)
		if err != nil {
			t.Fatal(err)
		}
		response := transport.Response{Status: input.Answer.Status, Header: http.Header{}, Body: []byte(`{}`)}
		if input.Answer.Type != nil {
			response.Body, _ = json.Marshal(map[string]any{"type": *input.Answer.Type, "status": input.Answer.Status})
		}
		if input.Answer.Date != nil {
			response.Header.Set("Date", *input.Answer.Date)
		}
		got := "other"
		if dispositionOf(response) == dispositionAuthRejected {
			err := nodeclient.AuthRejection(response.Header, now)
			if !errors.Is(err, nodeclient.ErrAuthenticationRejected) {
				t.Fatalf("a refused signature isn't ErrAuthenticationRejected: %v", err)
			}
			got = "authRejected"
			if errors.Is(err, nodeclient.ErrClockSkew) {
				got = "clockSkew"
			}
		}
		if got != expect.Disposition {
			t.Fatalf("disposition = %s, want %s", got, expect.Disposition)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no clock-skew-v1 case ran")
	}
}

// ENG-4 through the lane: a Node whose clock is 10 minutes off the device's refuses the signed request, and the
// session's error says the clock is wrong while it still reads as a refused signature (the lane drops the session).
func TestARefusedSignatureFromANodeWithAnotherClockIsClockSkew(t *testing.T) {
	h := newHarness(t, harnessOptions{verify: true, scripted: true})
	h.node.SetClockOffset(10 * time.Minute)
	_, err := h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"})
	if !errors.Is(err, nodeclient.ErrClockSkew) || !errors.Is(err, nodeclient.ErrAuthenticationRejected) {
		t.Fatalf("send: %v", err)
	}
	if _, err := h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"}); !errors.Is(err, nodeclient.ErrLaneInvalidated) {
		t.Fatalf("after: %v", err)
	}

	// The same clock on both sides: a refused signature is not the clock's.
	h = newHarness(t, harnessOptions{scripted: true})
	h.node.Script(nodetest.Answer{Status: 401, SessionProblem: "node-auth-rejected"})
	_, err = h.session.Send(h.ctx, nodeclient.Request{Method: "GET", Path: "/v1/status"})
	if !errors.Is(err, nodeclient.ErrAuthenticationRejected) || errors.Is(err, nodeclient.ErrClockSkew) {
		t.Fatalf("send with the clocks in step: %v", err)
	}
}
