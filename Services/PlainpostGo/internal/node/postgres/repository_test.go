package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestNormalizeNodeErrorMapsPostgreSQLProgramLimit(t *testing.T) {
	err := normalizeNodeError(&pgconn.PgError{Code: "54000"})
	if !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("normalizeNodeError(SQLSTATE 54000) = %T %v, want mail.ErrConflict", err, err)
	}
}

func TestSyncProviderMailboxIncludedSharesDurableViewSelection(t *testing.T) {
	for _, test := range []struct {
		name    string
		kind    string
		profile []byte
		mailbox string
		want    bool
		wantErr bool
	}{
		{name: "gmail", kind: "gmail", mailbox: "any", want: true},
		{name: "generic explicit included", kind: "generic", profile: []byte(`{"SyncMailboxIDs":["INBOX"]}`), mailbox: "INBOX", want: true},
		{name: "generic mutation only", kind: "generic", profile: []byte(`{"SyncMailboxIDs":["INBOX"]}`), mailbox: "Drafts", want: false},
		{name: "generic legacy all", kind: "generic", profile: []byte(`{"SyncMailboxIDs":[]}`), mailbox: "Drafts", want: true},
		{name: "malformed generic", kind: "generic", profile: []byte("not-json"), mailbox: "INBOX", wantErr: true},
		{name: "unknown", kind: "other", mailbox: "INBOX", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := syncProviderMailboxIncluded(test.kind, test.profile, test.mailbox)
			if (err != nil) != test.wantErr || got != test.want {
				t.Fatalf("syncProviderMailboxIncluded() = %t, %v; want %t, err=%t", got, err, test.want, test.wantErr)
			}
		})
	}
}

func TestGenericSpecialUseLabelsAreCanonicalSortedAndUnique(t *testing.T) {
	got, err := genericSpecialUseLabels([]provider.SpecialUse{
		provider.SpecialUseTrash,
		provider.SpecialUseInbox,
		provider.SpecialUseAll,
		provider.SpecialUseInbox,
		provider.SpecialUseNone,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []mail.ProviderLabel{
		{ID: "ALL", DisplayName: "All"},
		{ID: "INBOX", DisplayName: "Inbox"},
		{ID: "TRASH", DisplayName: "Trash"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("generic special-use labels = %#v; want %#v", got, want)
	}
}

func TestGenericSpecialUseLabelsRejectInvalidRole(t *testing.T) {
	if _, err := genericSpecialUseLabels([]provider.SpecialUse{"invalid"}); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("invalid generic role error = %v; want ErrConflict", err)
	}
}

// The signed expected revision leaves headroom for every durable transition
// after provider I/O. These are deliberately pure transition owners: the
// migration constraint separately proves that direct PostgreSQL rows cannot
// bypass the same boundaries.
func TestFinalizeDraftChildTransitionConsumesReservedRevisionHeadroom(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x5a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	mailbox := mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}
	reference := &mail.DraftProviderReference{Mailbox: mailbox, RawID: "provider-draft"}
	for _, test := range []struct {
		name     string
		evidence mail.DraftChildEvidence
		current  mail.Draft
		outcome  provider.OperationOutcome
	}{
		{
			name:     "save",
			evidence: mail.DraftChildEvidence{DraftID: "save-boundary", Action: mail.DraftMutationSave, ExpectedRevision: mail.MaxCounter - 2, AppendDestination: mailbox},
			current:  mail.Draft{ID: "save-boundary", Revision: mail.MaxCounter - 1, UpdatedAt: now, LogicalMailbox: logical, To: []mail.Address{{Mailbox: "recipient@example.test"}}, SyncState: mail.DraftAppendPending},
			outcome:  provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, DestinationRawID: "provider-save", SentCopy: provider.SentCopyNotApplicable},
		},
		{
			name:     "delete",
			evidence: mail.DraftChildEvidence{DraftID: "delete-boundary", Action: mail.DraftMutationDelete, ExpectedRevision: mail.MaxCounter - 2},
			current: func() mail.Draft {
				deleted := now
				return mail.Draft{ID: "delete-boundary", Revision: mail.MaxCounter - 1, UpdatedAt: now, LogicalMailbox: logical, To: []mail.Address{{Mailbox: "recipient@example.test"}}, ProviderRef: reference, SyncState: mail.DraftDeletePending, DeletedAt: &deleted}
			}(),
			outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			next, changed, err := finalizeDraftChildTransition(test.current, test.evidence, test.outcome, now.Add(time.Second))
			if err != nil || !changed || next.Revision != mail.MaxCounter {
				t.Fatalf("FinalizeDraftChildTransition() = %#v, changed=%t, err=%v; want exact MaxUint64 final revision", next, changed, err)
			}
		})
	}

	t.Run("send uncertainty then observed applies at max", func(t *testing.T) {
		evidence := mail.DraftChildEvidence{DraftID: "send-boundary", Action: mail.DraftMutationSend, ExpectedRevision: mail.MaxCounter - 3}
		current := mail.Draft{ID: evidence.DraftID, Revision: mail.MaxCounter - 2, UpdatedAt: now, LogicalMailbox: logical, To: []mail.Address{{Mailbox: "recipient@example.test"}}, ProviderRef: reference, SyncState: mail.DraftSendPending}
		uncertain, changed, err := finalizeDraftChildTransition(current, evidence, provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown, SentCopy: provider.SentCopyUnknown}, now.Add(time.Second))
		if err != nil || !changed || uncertain.Revision != mail.MaxCounter-1 || uncertain.SyncState != mail.DraftSendUncertain {
			t.Fatalf("send uncertainty transition = %#v, changed=%t, err=%v", uncertain, changed, err)
		}
		final, changed, err := finalizeDraftChildTransition(uncertain, evidence, provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyObserved}, now.Add(2*time.Second))
		if err != nil || !changed || final.Revision != mail.MaxCounter || final.SyncState != mail.DraftDeletePending || final.DeletedAt == nil {
			t.Fatalf("send observed transition = %#v, changed=%t, err=%v; want exact MaxUint64 delete-pending", final, changed, err)
		}
	})

	for _, test := range []struct {
		name     string
		kind     vocabulary.OperationKind
		evidence mail.DraftChildEvidence
	}{
		{"save", vocabulary.OperationAppend, mail.DraftChildEvidence{DraftID: "draft", Action: mail.DraftMutationSave, ExpectedRevision: math.MaxUint64 - 1, AppendDestination: mailbox}},
		{"delete", vocabulary.OperationDelete, mail.DraftChildEvidence{DraftID: "draft", Action: mail.DraftMutationDelete, ExpectedRevision: math.MaxUint64 - 1}},
		{"send", vocabulary.OperationSubmit, mail.DraftChildEvidence{DraftID: "draft", Action: mail.DraftMutationSend, ExpectedRevision: math.MaxUint64 - 2}},
	} {
		t.Run("rejects_unfinalizable_"+test.name, func(t *testing.T) {
			if !errors.Is(test.evidence.ValidateForOperation(test.kind), mail.ErrConflict) {
				t.Fatalf("overflow evidence accepted: %#v", test.evidence)
			}
		})
	}
}

func TestLiveEnsureAccountAndProviderEpoch(t *testing.T) {
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" && os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
		t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
	}
	if url == "" {
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	admin, err := Open(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("node_live_%d", time.Now().UnixNano())
	if _, err := admin.pool.Exec(context.Background(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); admin.Close() })
	repository, err := openSchema(context.Background(), url, schema)
	if err != nil {
		t.Fatal(err)
	}
	withLiveSealer(repository)
	t.Cleanup(repository.Close)
	if err := repository.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := repository.Migrate(context.Background()); err != nil {
		t.Fatalf("second Migrate() = %v", err)
	}
	if err := repository.EnsureAccount(context.Background(), liveAccount); err != nil {
		t.Fatal(err)
	}
	logical := logicalMailboxID(t, []byte("01234567890123456789012345678901"))
	if err := repository.EnsureProviderMailbox(context.Background(), liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailbox(context.Background(), liveAccount, logical, "inbox", 2); err != nil {
		t.Fatal(err)
	}
	delta := mail.ProviderDelta{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 2}, Revision: 1, Cursor: "next", Messages: []mail.Message{{ID: "message-1", ThreadID: "thread-1", Body: "private body", ReceivedAt: time.Now()}}}
	if err := repository.CommitProviderDelta(context.Background(), liveAccount, delta); err != nil {
		t.Fatal(err)
	}
	if err := repository.CommitProviderDelta(context.Background(), liveAccount, delta); !errors.Is(err, mail.ErrRevisionMismatch) {
		t.Fatalf("stale delta = %v, want ErrRevisionMismatch", err)
	}
	if err := repository.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestLiveGenericProviderSessionIsIdempotentAndRejectsDrift(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	config := provider.SessionConfig{
		Account: liveAccount, Logical: logical, Provider: provider.ProviderGeneric,
		IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test",
		Generic: &provider.GenericProfile{
			IMAP:           provider.Endpoint{Host: "imap-fixture", Port: 993, Security: provider.TransportImplicitTLS},
			SMTP:           provider.Endpoint{Host: "smtp-fixture", Port: 587, Security: provider.TransportSTARTTLS},
			Authentication: provider.AuthenticationPassword, SentPolicy: provider.SentAppendRequired,
			Overrides: provider.MailboxOverrides{SentID: "Sent", TrashID: "Trash"},
		},
	}
	if err := repository.EnsureGenericProviderSession(ctx, liveAccount, logical, "INBOX", 1, config); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureGenericProviderSession(ctx, liveAccount, logical, "INBOX", 1, config); err != nil {
		t.Fatalf("identical provider seed was not idempotent: %v", err)
	}
	drift := config
	drift.Generic = &provider.GenericProfile{
		IMAP: provider.Endpoint{Host: "other-fixture", Port: 993, Security: provider.TransportImplicitTLS},
		SMTP: config.Generic.SMTP, Authentication: config.Generic.Authentication,
		SentPolicy: config.Generic.SentPolicy, Overrides: config.Generic.Overrides,
	}
	if err := repository.EnsureGenericProviderSession(ctx, liveAccount, logical, "INBOX", 1, drift); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("drifted provider seed = %v, want provider conflict", err)
	}
	var count int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("provider session row count = %d, want one", count)
	}
}
