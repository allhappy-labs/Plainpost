package postgres

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// This is the Task 2 disposable-PostgreSQL owner. It deliberately uses the
// durable projection writer rather than hand-built client rows, so a passing
// test proves the read side observes committed ledger and membership state.
func TestLiveClientProjectionSnapshotUsesOneStableCommittedScope(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	when := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)
	first := testDelta(logical, 1, "same-time-a", "thread-a", "raw-a", "scope-needle", 0)
	first.BaselineComplete = true
	first.Messages[0].ReceivedAt = when
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, first); err != nil {
		t.Fatal(err)
	}
	second := testDelta(logical, 1, "same-time-b", "thread-b", "raw-b", "scope-needle", 1)
	second.Messages[0].ReceivedAt = when
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, second); err != nil {
		t.Fatal(err)
	}
	third := testDelta(logical, 1, "older", "thread-c", "raw-c", "scope-needle", 2)
	third.Messages[0].ReceivedAt = when.Add(-time.Second)
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, third); err != nil {
		t.Fatal(err)
	}

	page, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 3})
	if err != nil {
		t.Fatalf("ClientProjectionSnapshot() = %v", err)
	}
	if page.Head != 3 || len(page.Messages) != 3 || page.Messages[0].Message.ID != "same-time-a" || page.Messages[1].Message.ID != "same-time-b" || page.Messages[2].Message.ID != "older" {
		t.Fatalf("snapshot = %#v, want received_at DESC/id ASC deterministic order", page)
	}
	if len(page.Scope) != 1 || page.Scope[0].LogicalMailbox != logical || page.Scope[0].ProviderMailboxID != "inbox" || page.Scope[0].ProviderEpoch != 1 {
		t.Fatalf("snapshot scope = %#v, want active baseline-complete mailbox epoch", page.Scope)
	}

	firstPage, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 3})
	if err != nil || len(firstPage.Messages) != 3 {
		t.Fatalf("limit+1 snapshot query = %#v, %v", firstPage, err)
	}
	newest := testDelta(logical, 1, "newer", "thread-d", "raw-d", "scope-needle", 3)
	newest.Messages[0].ReceivedAt = when.Add(time.Second)
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, newest); err != nil {
		t.Fatal(err)
	}
	_, err = repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{
		Limit:         3,
		After:         &ClientProjectionSnapshotBoundary{ReceivedAt: firstPage.Messages[1].Message.ReceivedAt, MessageID: firstPage.Messages[1].Message.ID},
		ExpectedHead:  firstPage.Head,
		ExpectedScope: firstPage.Scope,
	})
	if !errors.Is(err, ErrProjectionStale) {
		t.Fatalf("snapshot continuation after concurrent commit = %v, want ErrProjectionStale", err)
	}
}

func TestLiveClientProjectionRejectsZeroHeadAndIncompleteBaseline(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 1}); !errors.Is(err, ErrProjectionUnavailable) {
		t.Fatalf("zero-head snapshot = %v, want ErrProjectionUnavailable", err)
	}
	incomplete := testDelta(logical, 1, "incomplete", "incomplete-thread", "incomplete-raw", "incomplete", 0)
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, incomplete); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 1}); !errors.Is(err, ErrProjectionUnavailable) {
		t.Fatalf("incomplete-baseline snapshot = %v, want ErrProjectionUnavailable", err)
	}
}

// Status needs the account's durable revision even while a provider baseline
// is incomplete. This deliberately exposes only the positive head: missing,
// zero, and foreign accounts remain unavailable and no scope/provider fields
// cross the status seam.
func TestLiveClientProjectionHeadIgnoresIncompleteBaselineButFailsClosed(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if _, err := repository.ClientProjectionHead(ctx, liveAccount); !errors.Is(err, ErrProjectionUnavailable) {
		t.Fatalf("zero projection head = %v, want unavailable", err)
	}
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	incomplete := testDelta(logical, 1, "status-head", "status-head-thread", "status-head-raw", "status head", 0)
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, incomplete); err != nil {
		t.Fatal(err)
	}
	if head, err := repository.ClientProjectionHead(ctx, liveAccount); err != nil || head != 1 {
		t.Fatalf("positive incomplete-baseline head = %d, %v; want 1, nil", head, err)
	}
	if _, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 1}); !errors.Is(err, ErrProjectionUnavailable) {
		t.Fatalf("incomplete-baseline snapshot = %v, want unavailable", err)
	}
	foreign := mustAccountID("00000000-0000-0000-0000-000000000099")
	if _, err := repository.ClientProjectionHead(ctx, foreign); !errors.Is(err, ErrProjectionUnavailable) {
		t.Fatalf("foreign projection head = %v, want unavailable", err)
	}
}

func TestLiveClientProjectionSuppressesTombstonesAndInactiveOnlyMembership(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	initial := testDelta(logical, 1, "gone", "gone-thread", "gone-raw", "gone", 0)
	initial.BaselineComplete = true
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, initial); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)
	tombstone := mail.ProviderDelta{
		LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, ExpectedCursor: cursorFor(1), ExpectedRevision: 1, Cursor: cursorFor(2), Revision: 2,
		Tombstones: []mail.Tombstone{{MessageID: "gone", PurgeAt: now, ProviderConfirmed: true, RetainedUntil: now.Add(time.Hour)}},
	}
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, tombstone); err != nil {
		t.Fatal(err)
	}
	empty, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 2})
	if err != nil || empty.Head != 2 || len(empty.Messages) != 0 {
		t.Fatalf("positive-head tombstone snapshot = %#v, %v; want empty revision 2", empty, err)
	}

	inactive := logicalMailboxID(t, []byte("abcdefghijklmnopqrstuvwxyzABCDEF"))
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, inactive, "archive", 1); err != nil {
		t.Fatal(err)
	}
	old := testDelta(inactive, 1, "inactive-only", "inactive-thread", "inactive-raw", "scope-needle", 0)
	old.Provider.ID = "archive"
	old.Memberships[0].Provider.ID = "archive"
	old.BaselineComplete = true
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, old); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, inactive, "archive", 2); err != nil {
		t.Fatal(err)
	}
	active := testDelta(inactive, 2, "active-selected", "active-thread", "active-raw", "scope-needle", 0)
	active.Provider.ID = "archive"
	active.Memberships[0].Provider.ID = "archive"
	active.BaselineComplete = true
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, active); err != nil {
		t.Fatal(err)
	}
	page, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range page.Messages {
		if message.Message.ID == "inactive-only" || message.Message.ID == "gone" {
			t.Fatalf("snapshot exposed inactive/tombstoned message %q", message.Message.ID)
		}
	}
	if len(page.Messages) != 1 || page.Messages[0].Message.ID != "active-selected" {
		t.Fatalf("active snapshot = %#v, want only active-selected", page)
	}
	// Task 3 owns the public Search adapter; this reuses its existing SQL seam
	// solely to prove selected scope remains active-only rather than widening a
	// selected mailbox to inactive history.
	selected, err := repository.SearchPage(ctx, liveAccount, false, []identity.LogicalMailboxID{inactive}, "scope-needle", nil, 10)
	if err != nil || len(selected.Results) != 1 || selected.Results[0].MessageID != "active-selected" {
		t.Fatalf("selected active scope = %#v, %v; want active-selected only", selected, err)
	}
}

func TestLiveClientProjectionReplacesUIDValidityEpochWithoutRetainingOldMemberships(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	config := provider.SessionConfig{
		Account: liveAccount, Logical: logical, Provider: provider.ProviderGeneric,
		IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test",
		Generic: &provider.GenericProfile{
			Authentication: provider.AuthenticationAppPassword,
			IMAP:           provider.Endpoint{Host: "imap.example.test", Port: 993, Security: provider.TransportImplicitTLS},
			SMTP:           provider.Endpoint{Host: "smtp.example.test", Port: 587, Security: provider.TransportSTARTTLS},
			SentPolicy:     provider.SentDisabled,
			SyncMailboxIDs: []string{"inbox"},
		},
	}
	if err := repository.EnsureGenericProviderSession(ctx, liveAccount, logical, "inbox", 1, config); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailboxRole(ctx, liveAccount, logical, "inbox", 1, provider.SpecialUseInbox); err != nil {
		t.Fatal(err)
	}
	first := testDelta(logical, 1, "epoch-one-message", "epoch-one-thread", "1", "epoch one", 0)
	first.BaselineComplete = true
	second := testDelta(logical, 1, "epoch-one-second", "epoch-one-second-thread", "2", "epoch one second", 0)
	second.BaselineComplete = true
	first.Messages = append(first.Messages, second.Messages...)
	first.Memberships = append(first.Memberships, second.Memberships...)
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, first); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := repository.LoadProviderSyncState(ctx, liveAccount, logical, "inbox")
	if err != nil {
		t.Fatal(err)
	}
	successor, err := repository.ResetMailboxCheckpoint(ctx, liveAccount, checkpoint, 23)
	if err != nil {
		t.Fatal(err)
	}
	var successorRole string
	if err := repository.pool.QueryRow(ctx, `SELECT special_use FROM node_provider_mailbox_roles
		WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND provider_epoch=$4`,
		liveAccount.String(), logical.Bytes(), "inbox", successor.Provider.Epoch).Scan(&successorRole); err != nil {
		t.Fatalf("successor mailbox role lookup = %v", err)
	}
	if successorRole != string(provider.SpecialUseInbox) {
		t.Fatalf("successor mailbox role = %q; want %q", successorRole, provider.SpecialUseInbox)
	}
	replacement := testDelta(logical, successor.Provider.Epoch, "epoch-two-message", "epoch-two-thread", "1", "epoch two", 0)
	replacement.BaselineComplete = true
	secondReplacement := testDelta(logical, successor.Provider.Epoch, "epoch-two-second", "epoch-two-second-thread", "2", "epoch two second", 0)
	replacement.Messages = append(replacement.Messages, secondReplacement.Messages...)
	replacement.Memberships = append(replacement.Memberships, secondReplacement.Memberships...)
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, replacement); err != nil {
		t.Fatal(err)
	}
	page, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 2 || page.Messages[0].Message.ID == "epoch-one-message" || page.Messages[1].Message.ID == "epoch-one-second" {
		t.Fatalf("post-UIDVALIDITY snapshot = %#v; want only epoch-two memberships", page)
	}
	for _, item := range page.Messages {
		if !reflect.DeepEqual(item.Labels, []string{"INBOX"}) {
			t.Fatalf("post-UIDVALIDITY labels = %#v; want role-derived INBOX label on every successor message", item.Labels)
		}
	}
	var activeOld, totalMemberships int
	if err := repository.pool.QueryRow(ctx, `SELECT count(*) FROM node_memberships AS membership
		JOIN node_provider_mailboxes AS provider ON provider.account_id=membership.account_id
			AND provider.logical_mailbox=membership.logical_mailbox AND provider.provider_mailbox_id=membership.provider_mailbox_id
			AND provider.epoch=membership.epoch AND provider.active
		WHERE membership.account_id=$1 AND membership.logical_mailbox=$2 AND membership.provider_mailbox_id='inbox'
			AND membership.epoch=1`, liveAccount.String(), logical.Bytes()).Scan(&activeOld); err != nil {
		t.Fatal(err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_memberships WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='inbox'", liveAccount.String(), logical.Bytes()).Scan(&totalMemberships); err != nil {
		t.Fatal(err)
	}
	if activeOld != 0 || totalMemberships != 4 {
		t.Fatalf("UIDVALIDITY memberships active-old/total = %d/%d; want 0/4 historical rows", activeOld, totalMemberships)
	}
}

func TestLiveClientProjectionUnionsMembershipAndSelectsByteSmallestAttachmentOwner(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	message := testDelta(logical, 1, "shared", "shared-thread", "shared-raw", "shared", 0)
	message.BaselineComplete = true
	message.Messages[0].Attachments = []mail.Attachment{{PartID: "provider-part", Filename: "shared.pdf", MIME: "application/pdf", Size: 42, Disposition: mail.DispositionAttachment}}
	message.Memberships[0].Flags = []mail.MessageFlag{mail.FlagSeen}
	message.Memberships[0].Labels = []mail.ProviderLabel{{ID: "label-z", DisplayName: "Z"}}
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, message); err != nil {
		t.Fatal(err)
	}
	smallerRaw := make([]byte, 32)
	for index := range smallerRaw {
		smallerRaw[index] = 1
	}
	smaller := logicalMailboxID(t, smallerRaw)
	if bytes.Compare(smaller.Bytes(), logical.Bytes()) >= 0 {
		t.Fatalf("fixture mailbox order is invalid: %x is not byte-smaller than %x", smaller.Bytes(), logical.Bytes())
	}
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, smaller, "archive", 1); err != nil {
		t.Fatal(err)
	}
	secondMembership := mail.ProviderDelta{
		LogicalMailbox: smaller, Provider: mail.ProviderMailbox{ID: "archive", Epoch: 1}, Cursor: "archive-1", Revision: 1, BaselineComplete: true,
		Memberships: []mail.Membership{{
			LogicalMailbox: smaller, Provider: mail.ProviderMailbox{ID: "archive", Epoch: 1}, RawID: "archive-raw", MessageID: "shared",
			Flags: []mail.MessageFlag{mail.FlagAnswered}, Labels: []mail.ProviderLabel{{ID: "label-a", DisplayName: "A"}},
		}},
	}
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, secondMembership); err != nil {
		t.Fatal(err)
	}
	page, err := repository.ClientProjectionSnapshot(ctx, liveAccount, ClientProjectionSnapshotRequest{Limit: 2})
	if err != nil || len(page.Messages) != 1 {
		t.Fatalf("shared-membership snapshot = %#v, %v", page, err)
	}
	got := page.Messages[0]
	if got.AttachmentOwner != smaller || len(got.Flags) != 2 || got.Flags[0] != mail.FlagAnswered || got.Flags[1] != mail.FlagSeen || len(got.Labels) != 2 || got.Labels[0] != "label-a" || got.Labels[1] != "label-z" {
		t.Fatalf("projection membership union/owner = %#v, want byte-smallest owner and sorted unions", got)
	}
}

func TestLiveGenericProjectionAddsCanonicalSpecialUseLabelsWithoutRawMailboxIDs(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	config := provider.SessionConfig{
		Account: liveAccount, Logical: logical, Provider: provider.ProviderGeneric,
		IMAPUsername: "acceptance@example.test", SMTPUsername: "acceptance@example.test",
		Generic: &provider.GenericProfile{
			Authentication: provider.AuthenticationAppPassword,
			IMAP:           provider.Endpoint{Host: "imap.example.test", Port: 993, Security: provider.TransportImplicitTLS},
			SMTP:           provider.Endpoint{Host: "smtp.example.test", Port: 587, Security: provider.TransportSTARTTLS},
			SentPolicy:     provider.SentDisabled,
			SyncMailboxIDs: []string{"INBOX", "Archive", "Drafts"},
		},
	}
	if err := repository.EnsureGenericProviderSession(ctx, liveAccount, logical, "INBOX", 1, config); err != nil {
		t.Fatal(err)
	}
	for _, mailbox := range []string{"Archive", "Drafts"} {
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, mailbox, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := repository.EnsureProviderMailboxRole(ctx, liveAccount, logical, "INBOX", 1, provider.SpecialUseInbox); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailboxRole(ctx, liveAccount, logical, "Archive", 1, provider.SpecialUseArchive); err != nil {
		t.Fatal(err)
	}

	first := testDelta(logical, 1, "generic-label-union", "generic-label-thread", "generic-label-inbox", "generic labels", 0)
	first.BaselineComplete = true
	first.Provider.ID = "INBOX"
	first.Memberships[0].Provider.ID = "INBOX"
	first.Memberships[0].Flags = []mail.MessageFlag{mail.FlagFlagged}
	first.Memberships[0].Labels = []mail.ProviderLabel{{ID: "provider-z", DisplayName: "Provider Z"}}
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, first); err != nil {
		t.Fatal(err)
	}
	second := testDelta(logical, 1, "generic-label-union", "generic-label-thread", "generic-label-archive", "generic labels", 0)
	second.BaselineComplete = true
	second.Provider.ID = "Archive"
	second.Memberships[0].Provider.ID = "Archive"
	second.Memberships[0].Labels = []mail.ProviderLabel{{ID: "provider-a", DisplayName: "Provider A"}}
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, second); err != nil {
		t.Fatal(err)
	}
	third := testDelta(logical, 1, "generic-label-union", "generic-label-thread", "generic-label-drafts", "generic labels", 0)
	third.BaselineComplete = true
	third.Provider.ID = "Drafts"
	third.Memberships[0].Provider.ID = "Drafts"
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, third); err != nil {
		t.Fatal(err)
	}

	message, err := repository.ReadClientProjectionMessage(ctx, liveAccount, "generic-label-union")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"ARCHIVE", "FLAGGED", "INBOX", "provider-a", "provider-z"}
	if !reflect.DeepEqual(message.Labels, want) {
		t.Fatalf("generic projection labels = %#v; want sorted role union without missing-role/raw IDs %#v", message.Labels, want)
	}
}

func TestLiveClientProjectionDeltasReadCommittedLedgerInOrderAndRespectRetention(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	baseline := testDelta(logical, 1, "baseline-message", "baseline-thread", "baseline-raw", "baseline", 0)
	baseline.BaselineComplete = true
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, baseline); err != nil {
		t.Fatal(err)
	}
	visible := testDelta(logical, 1, "visible-message", "visible-thread", "visible-raw", "visible", 1)
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, visible); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: 1, Target: 3, AfterRevision: 1, AfterOrdinal: -1, Limit: 1}); !errors.Is(err, ErrProjectionStale) {
		t.Fatalf("future frozen target = %v, want ErrProjectionStale", err)
	}

	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx)
	if _, err := transaction.Exec(ctx, `INSERT INTO node_projection_changes(
		account_id,revision,ordinal,logical_mailbox,provider_mailbox_id,provider_epoch,change_kind,message_id,thread_id,baseline_suppressed
	) VALUES($1,3,0,$2,'inbox',1,'upsert','uncommitted-message','uncommitted-thread',false)`, liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	beforeCommit, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: 2, AfterRevision: 2, AfterOrdinal: -1, Limit: 2})
	if err != nil || beforeCommit.Head != 2 || len(beforeCommit.Changes) != 0 {
		t.Fatalf("uncommitted delta visibility = %#v, %v; want committed head 2 and no changes", beforeCommit, err)
	}
	if err := transaction.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	removal := mail.ProviderDelta{
		LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, ExpectedCursor: cursorFor(2), ExpectedRevision: 2, Cursor: cursorFor(3), Revision: 3,
		MembershipRemovals: []mail.MembershipRemoval{{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "visible-raw"}},
	}
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, removal); err != nil {
		t.Fatal(err)
	}
	page, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: 0, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.Head != 3 || len(page.Changes) != 2 || page.Changes[0].Revision != 2 || page.Changes[0].Ordinal != 0 || page.Changes[0].Change.Kind != mail.ProjectionUpsert || page.Changes[0].Change.MessageID != "visible-message" || page.Changes[1].Revision != 3 || page.Changes[1].Ordinal != 0 || page.Changes[1].Change.Kind != mail.ProjectionMembershipRemoved || page.Changes[1].Change.MessageID != "visible-message" || page.Changes[1].Change.ThreadID != "" {
		t.Fatalf("committed delta page = %#v, want baseline-suppressed exclusion and revision/ordinal order", page)
	}
	tail, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: 1, Target: 3, AfterRevision: 2, AfterOrdinal: 0, Limit: 2})
	if err != nil || len(tail.Changes) != 1 || tail.Changes[0].Revision != 3 || tail.Changes[0].Ordinal != 0 || tail.Changes[0].Change.Kind != mail.ProjectionMembershipRemoved {
		t.Fatalf("revision/ordinal delta tail = %#v, %v; want only revision 3 ordinal 0", tail, err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_projection_heads SET earliest_retained_revision=3 WHERE account_id=$1", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: 1, AfterRevision: 1, AfterOrdinal: -1, Limit: 1}); !errors.Is(err, ErrProjectionStale) {
		t.Fatalf("retained-away delta = %v, want ErrProjectionStale", err)
	}

	foreign := mustAccountID("00000000-0000-0000-0000-000000000099")
	if _, err := repository.ReadClientProjectionMessage(ctx, foreign, "visible-message"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("foreign projection message = %v, want indistinguishable not found", err)
	}
}
