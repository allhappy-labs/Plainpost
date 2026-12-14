package clientapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type mailboxPageVectorMessage struct {
	ID         string   `json:"id"`
	ReceivedAt string   `json:"receivedAt"`
	Mailboxes  []string `json:"mailboxes"`
	Tombstoned bool     `json:"tombstoned"`
}

type mailboxPageVectorStep struct {
	Request *struct {
		Limit          uint16               `json:"limit"`
		MailboxPath    string               `json:"mailboxPath"`
		Before         *MailboxPageBoundary `json:"before"`
		AfterStep      *int                 `json:"afterStep"`
		LogicalMailbox string               `json:"logicalMailbox"`
	} `json:"request"`
	UIDValidityChange *struct {
		Mailbox  string   `json:"mailbox"`
		Messages []string `json:"messages"`
	} `json:"uidValidityChange"`
	Deliver *mailboxPageVectorMessage `json:"deliver"`
}

type mailboxPageVectorAnswer struct {
	MessageIDs []string        `json:"messageIDs"`
	Next       *bool           `json:"next"`
	Problem    NodeSyncProblem `json:"problem"`
	Status     int             `json:"status"`
}

// TestVectorLiveMailboxPage is the Node's reader of Protocol/node-sync-v1/fixtures/mailbox-page-v1.json: each case
// commits its messages to a fresh live projection and runs its steps through POST /v1/mail/mailbox-page.
func TestVectorLiveMailboxPage(t *testing.T) {
	result := contracttest.Run(t, "node-sync-v1", "mailbox-page-v1.json", func(t *testing.T, c contracttest.Case) {
		var input struct {
			Messages []mailboxPageVectorMessage `json:"messages"`
			Steps    []mailboxPageVectorStep    `json:"steps"`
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
			world.commit(message)
		}
		cursors := make([]string, len(input.Steps))
		for index, step := range input.Steps {
			want := expect.Steps[index]
			switch {
			case step.UIDValidityChange != nil:
				world.changeUIDValidity(step.UIDValidityChange.Mailbox, step.UIDValidityChange.Messages)
				continue
			case step.Deliver != nil:
				world.commit(*step.Deliver)
				continue
			}
			request := MailboxPageRequest{Before: step.Request.Before, Limit: step.Request.Limit, LogicalMailboxID: world.logical, MailboxPath: step.Request.MailboxPath}
			if step.Request.AfterStep != nil {
				request.After = cursors[*step.Request.AfterStep]
			}
			if step.Request.LogicalMailbox == "foreign" {
				request.LogicalMailboxID = clientMailbox(t, 0x99)
			}
			response := world.send(request)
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
		t.Fatal("no mailbox-page case ran")
	}
}

// mailboxPageWorld is one Plainpost account on a fresh live schema with one provider account (logical) whose
// folders the vector fills, served through the real HTTP route.
type mailboxPageWorld struct {
	t          *testing.T
	repository *postgres.Repository
	account    identity.AccountID
	logical    identity.LogicalMailboxID
	handler    http.Handler
	uids       map[string]uint32
	validity   map[string]uint32
	received   map[string]time.Time
}

func newMailboxPageWorld(t *testing.T) *mailboxPageWorld {
	t.Helper()
	repository, account, _ := liveClientMutationRepository(t)
	principal := mutationVerifierPrincipal(t)
	secretStore := &clientProjectionSecretStore{key: cursorKey(95)}
	service := newServiceWithSearches(postgresProjectionStore{repository: repository}, secretStore, &clientAttachmentIssuer{}, repositoryAccountSearchFactory{repository: repository, secrets: secretStore})
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		sessionauth.Middleware(clientAPIHTTPVerifier{principal: principal}, sessionauth.NewSequenceWindow())(newTestHTTPHandler(HTTPDependencies{Service: service, ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady})).ServeHTTP(writer, request)
	})
	return &mailboxPageWorld{t: t, repository: repository, account: account, logical: clientMailbox(t, 0x51), handler: handler,
		uids: map[string]uint32{}, validity: map[string]uint32{}, received: map[string]time.Time{}}
}

func (w *mailboxPageWorld) send(request MailboxPageRequest) *httptest.ResponseRecorder {
	w.t.Helper()
	body := mustEncodeClientAPIHTTP(w.t, EncodeMailboxPageRequestV1, request)
	httpRequest := httptest.NewRequest(http.MethodPost, "/v1/mail/mailbox-page", bytes.NewReader(body))
	httpRequest.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	w.handler.ServeHTTP(response, httpRequest)
	return response
}

func (w *mailboxPageWorld) commit(message mailboxPageVectorMessage) {
	w.t.Helper()
	receivedAt, err := time.Parse(time.RFC3339, message.ReceivedAt)
	if err != nil {
		w.t.Fatal(err)
	}
	w.received[message.ID] = receivedAt
	for index, mailbox := range message.Mailboxes {
		// A tombstoned message's removal is provider-confirmed with its last membership's page.
		w.member(mailbox, message.ID, message.Tombstoned && index == len(message.Mailboxes)-1)
	}
}

// member commits one more membership of message id in mailbox (a new UID), as a baseline-complete provider page;
// tombstoned also records the provider-confirmed removal of the message.
func (w *mailboxPageWorld) member(mailbox, id string, tombstoned bool) {
	w.t.Helper()
	w.memberWith(mailbox, id, tombstoned, nil)
}

// memberWith is member with edit applied to the provider page before it is committed (a membership's flags, the
// message's headers).
func (w *mailboxPageWorld) memberWith(mailbox, id string, tombstoned bool, edit func(*mail.ProviderDelta)) {
	w.t.Helper()
	ctx := context.Background()
	checkpoint, err := w.repository.LoadMailboxCheckpoint(ctx, w.account, w.logical, mailbox)
	if errors.Is(err, mail.ErrNotFound) {
		if err := w.repository.EnsureProviderMailbox(ctx, w.account, w.logical, mailbox, 1); err != nil {
			w.t.Fatal(err)
		}
		checkpoint, err = w.repository.LoadMailboxCheckpoint(ctx, w.account, w.logical, mailbox)
	}
	if err != nil {
		w.t.Fatal(err)
	}
	if w.validity[mailbox] == 0 {
		w.validity[mailbox] = 7
	}
	w.uids[mailbox]++
	rawID := strconv.FormatUint(uint64(w.uids[mailbox]), 10)
	delta := liveClientProjectionDelta(w.logical, id, "thread-"+id, rawID, "mailbox page "+id, checkpoint.Revision)
	delta.Provider = checkpoint.Provider
	delta.Memberships[0].Provider = checkpoint.Provider
	delta.ExpectedCursor, delta.Cursor = checkpoint.Cursor, checkpoint.Cursor+"+"+rawID
	delta.BaselineComplete, delta.ObservedUIDValidity = true, w.validity[mailbox]
	delta.Messages[0].ReceivedAt = w.received[id]
	if tombstoned {
		delta.Tombstones = []mail.Tombstone{{MessageID: mail.MessageID(id), PurgeAt: time.Now().Add(time.Hour), ProviderConfirmed: true, RetainedUntil: time.Now().Add(2 * time.Hour)}}
	}
	if edit != nil {
		edit(&delta)
	}
	if _, err := w.repository.CommitProjectionDelta(ctx, w.account, delta); err != nil {
		w.t.Fatal(err)
	}
}

// changeUIDValidity retires mailbox's epoch; the new one lists only messages.
func (w *mailboxPageWorld) changeUIDValidity(mailbox string, messages []string) {
	w.t.Helper()
	ctx := context.Background()
	checkpoint, err := w.repository.LoadProviderSyncState(ctx, w.account, w.logical, mailbox)
	if err != nil {
		w.t.Fatal(err)
	}
	w.validity[mailbox]++
	if _, err := w.repository.ResetMailboxCheckpoint(ctx, w.account, checkpoint, w.validity[mailbox]); err != nil {
		w.t.Fatal(err)
	}
	w.uids[mailbox] = 0
	for _, id := range messages {
		w.member(mailbox, id, false)
	}
}
