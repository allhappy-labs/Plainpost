package clientapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

type viewPageVectorMessage struct {
	ID          string `json:"id"`
	ReceivedAt  string `json:"receivedAt"`
	Memberships []struct {
		Mailbox string             `json:"mailbox"`
		Flags   []mail.MessageFlag `json:"flags"`
	} `json:"memberships"`
	RFCMessageID string   `json:"rfcMessageID"`
	InReplyTo    []string `json:"inReplyTo"`
	References   []string `json:"references"`
	Tombstoned   bool     `json:"tombstoned"`
}

type viewPageVectorStep struct {
	Request *struct {
		Filter struct {
			Kind        ViewFilterKind `json:"kind"`
			MailboxPath string         `json:"mailboxPath"`
			Roots       []string       `json:"roots"`
		} `json:"filter"`
		Limit          uint16               `json:"limit"`
		Before         *MailboxPageBoundary `json:"before"`
		AfterStep      *int                 `json:"afterStep"`
		LogicalMailbox string               `json:"logicalMailbox"`
	} `json:"request"`
	UIDValidityChange *struct {
		Mailbox  string   `json:"mailbox"`
		Messages []string `json:"messages"`
	} `json:"uidValidityChange"`
	Deliver *viewPageVectorMessage `json:"deliver"`
}

// TestVectorLiveViewPage is the Node's reader of Protocol/node-sync-v1/fixtures/view-page-v1.json: each case commits
// its messages to a fresh live projection and runs its steps through POST /v1/mail/view-page.
func TestVectorLiveViewPage(t *testing.T) {
	result := contracttest.Run(t, "node-sync-v1", "view-page-v1.json", func(t *testing.T, c contracttest.Case) {
		var input struct {
			Messages []viewPageVectorMessage `json:"messages"`
			Steps    []viewPageVectorStep    `json:"steps"`
		}
		var expect struct {
			Steps []mailboxPageVectorAnswer `json:"steps"`
		}
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &expect)
		if len(expect.Steps) != len(input.Steps) {
			t.Fatalf("%d steps, %d answers", len(input.Steps), len(expect.Steps))
		}
		world := newMailboxPageWorld(t)
		for _, message := range input.Messages {
			commitViewPageMessage(world, message)
		}
		cursors := make([]string, len(input.Steps))
		for index, step := range input.Steps {
			want := expect.Steps[index]
			switch {
			case step.UIDValidityChange != nil:
				world.changeUIDValidity(step.UIDValidityChange.Mailbox, step.UIDValidityChange.Messages)
				continue
			case step.Deliver != nil:
				commitViewPageMessage(world, *step.Deliver)
				continue
			}
			filter := ViewFilter{Kind: step.Request.Filter.Kind, MailboxPath: step.Request.Filter.MailboxPath, Roots: step.Request.Filter.Roots}
			request := ViewPageRequest{Before: step.Request.Before, Filter: filter, Limit: step.Request.Limit, LogicalMailboxID: world.logical}
			if step.Request.AfterStep != nil {
				request.After = cursors[*step.Request.AfterStep]
			}
			if step.Request.LogicalMailbox == "foreign" {
				request.LogicalMailboxID = clientMailbox(t, 0x99)
			}
			body := mustEncodeClientAPIHTTP(t, EncodeViewPageRequestV1, request)
			httpRequest := httptest.NewRequest(http.MethodPost, "/v1/mail/view-page", bytes.NewReader(body))
			httpRequest.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			world.handler.ServeHTTP(response, httpRequest)
			if want.Problem != "" {
				if response.Code != want.Status {
					t.Fatalf("step %d = %d %s; want %d %s", index, response.Code, response.Body.String(), want.Status, want.Problem)
				}
				problem, err := DecodeProblemV1(response.Body.Bytes())
				if err != nil || problem.Category != want.Problem {
					t.Fatalf("step %d problem = %+v, %v; want %s", index, problem, err, want.Problem)
				}
				continue
			}
			if response.Code != http.StatusOK {
				t.Fatalf("step %d = %d %s", index, response.Code, response.Body.String())
			}
			page, err := DecodeSnapshotPageV1(response.Body.Bytes())
			if err != nil {
				t.Fatalf("step %d: %v", index, err)
			}
			ids := make([]string, 0, len(page.Messages))
			for _, message := range page.Messages {
				ids = append(ids, message.ID)
			}
			if !slices.Equal(ids, want.MessageIDs) || (page.NextCursor != "") != *want.Next {
				t.Fatalf("step %d = %v next %v; want %v next %v", index, ids, page.NextCursor != "", want.MessageIDs, *want.Next)
			}
			cursors[index] = page.NextCursor
		}
	})
	if result.Ran == 0 && result.Skipped == 0 {
		t.Fatal("no view-page case ran")
	}
}

// commitViewPageMessage commits each membership of message with its flags, and the message's headers with every one.
func commitViewPageMessage(w *mailboxPageWorld, message viewPageVectorMessage) {
	w.t.Helper()
	receivedAt, err := time.Parse(time.RFC3339, message.ReceivedAt)
	if err != nil {
		w.t.Fatal(err)
	}
	w.received[message.ID] = receivedAt
	for index, membership := range message.Memberships {
		w.memberWith(membership.Mailbox, message.ID, message.Tombstoned && index == len(message.Memberships)-1, func(delta *mail.ProviderDelta) {
			delta.Memberships[0].Flags = membership.Flags
			delta.Messages[0].RFCMessageID, delta.Messages[0].InReplyTo, delta.Messages[0].References = message.RFCMessageID, message.InReplyTo, message.References
		})
	}
}
