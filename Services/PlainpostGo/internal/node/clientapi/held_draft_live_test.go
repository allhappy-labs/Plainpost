package clientapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type scheduledSendStub struct{}

func (scheduledSendStub) Kind() string { return scheduler.KindScheduledSend }
func (scheduledSendStub) Run(context.Context, scheduler.Job, scheduler.Outcome) error {
	return nil
}

func seedLiveAppendedDraft(t *testing.T, repository *postgres.Repository, account identity.AccountID, logical identity.LogicalMailboxID, id, markdown string) mail.Draft {
	t.Helper()
	rfc := []byte("Message-ID: <" + id + "@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nexact")
	digest := mail.Digest(rfc)
	ref := mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "42"}
	draft := mail.Draft{ID: mail.DraftID(id), Revision: 1, UpdatedAt: time.Now().UTC().Truncate(time.Second), LogicalMailbox: logical,
		From: []mail.Address{{Mailbox: "sender@example.test"}}, To: []mail.Address{{Mailbox: "recipient@example.test"}}, MarkdownBody: markdown,
		RFCMessageID: "<" + id + "@example.test>", RFC5322: rfc, ContentDigest: digest[:], ProviderRef: &ref, SyncState: mail.DraftAppended}
	if err := repository.SaveDraft(context.Background(), account, draft, 0); err != nil {
		t.Fatal(err)
	}
	return draft
}

func scheduleLiveSend(t *testing.T, repository *postgres.Repository, account identity.AccountID, logical identity.LogicalMailboxID, jobID, draftID string) {
	t.Helper()
	registry := scheduler.NewRegistry()
	registry.Register(scheduledSendStub{})
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	due := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	op := scheduler.SignedOperation{IdempotencyKey: "op-" + jobID, Digest: sha256.Sum256([]byte(jobID)), Device: device, LogicalMailbox: logical, AuthorityEpoch: 1,
		Operation: scheduler.OperationSchedule, JobID: jobID, JobKind: scheduler.KindScheduledSend, DueAt: &due, Payload: []byte(`{"draft_id":"` + draftID + `"}`)}
	if result, err := repository.ApplyScheduledJobOperation(context.Background(), account, op, registry); err != nil || result.State != scheduler.ResultApplied {
		t.Fatalf("schedule %s = %#v, %v", jobID, result, err)
	}
}

// A draft an active scheduled_send job holds is reported as send_scheduled and is the only
// kind of draft the held-draft read serves, with its Markdown source.
func TestLiveDraftStateReportsSendScheduledAndHeldDraftReadServesIt(t *testing.T) {
	repository, account, logical := liveClientMutationRepository(t)
	ctx := context.Background()
	held := seedLiveAppendedDraft(t, repository, account, logical, "drf_held", "**Hi**")
	seedLiveAppendedDraft(t, repository, account, logical, "drf_plain", "")
	scheduleLiveSend(t, repository, account, logical, "job-1", "drf_held")

	reader := postgresDraftStateReader{repository: repository}
	if state, err := reader.ReadDraftState(ctx, account, "drf_held"); err != nil || state.State != "send_scheduled" || state.Revision != "1" {
		t.Fatalf("held state = %#v, %v", state, err)
	}
	if state, err := reader.ReadDraftState(ctx, account, "drf_plain"); err != nil || state.State != "appended" {
		t.Fatalf("a draft with no job = %#v, %v", state, err)
	}

	heldReader := heldDraftReader{store: repository}
	got, err := heldReader.readHeldDraft(ctx, account, HeldDraftReadRequest{LogicalMailboxID: logical, DraftID: "drf_held"})
	if err != nil || got.Revision != "1" || string(got.BodyMarkdown) != "**Hi**" || string(got.RFC5322) != string(held.RFC5322) {
		t.Fatalf("held read = %#v, %v", got, err)
	}
	if _, err := heldReader.readHeldDraft(ctx, account, HeldDraftReadRequest{LogicalMailboxID: logical, DraftID: "drf_plain"}); !errors.Is(err, errDraftNotFound) {
		t.Fatalf("a draft no job holds must not be served: %v", err)
	}

	// Once the job is cancelled the draft is an ordinary appended draft again.
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	cancel := scheduler.SignedOperation{IdempotencyKey: "op-cancel", Digest: sha256.Sum256([]byte("cancel")), Device: device, LogicalMailbox: logical, AuthorityEpoch: 1, Operation: scheduler.OperationCancel, JobID: "job-1"}
	registry := scheduler.NewRegistry()
	registry.Register(scheduledSendStub{})
	if result, err := repository.ApplyScheduledJobOperation(ctx, account, cancel, registry); err != nil || result.State != scheduler.ResultApplied {
		t.Fatalf("cancel = %#v, %v", result, err)
	}
	if state, err := reader.ReadDraftState(ctx, account, "drf_held"); err != nil || state.State != "appended" {
		t.Fatalf("after cancel = %#v, %v", state, err)
	}
}
