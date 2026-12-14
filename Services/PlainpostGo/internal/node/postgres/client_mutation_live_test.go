package postgres

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// TestLiveClientMutationResolutionSeparatesWriterAuthorityFromProviderEpoch
// exercises the durable lookup used after signature verification. A signed
// writer epoch must fence the logical mailbox, while the returned provider
// reference keeps its independent active provider epoch and never comes from
// the client wire.
func TestLiveClientMutationResolutionSeparatesWriterAuthorityFromProviderEpoch(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "z-provider", 11); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "a-provider", 29); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET observed_uid_validity=17 WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id IN ('z-provider','a-provider')", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_logical_mailboxes SET authority_epoch=7 WHERE account_id=$1 AND id=$2", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		provider string
		epoch    uint64
		raw      string
	}{
		{"z-provider", 11, "z-raw"},
		{"a-provider", 29, "a-raw"},
	} {
		delta := testDelta(logical, item.epoch, "signed-message", "signed-thread", item.raw, "signed body", 0)
		delta.Provider.ID = item.provider
		delta.Memberships[0].Provider.ID = item.provider
		if err := repository.CommitProviderDelta(ctx, liveAccount, delta); err != nil {
			t.Fatalf("CommitProviderDelta(%s) = %v", item.provider, err)
		}
	}

	got, err := repository.ResolveClientMutationMessage(ctx, liveAccount, logical, 7, "signed-message")
	want := provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "a-provider", Epoch: 29}, ExpectedUIDValidity: 17}, RawID: "a-raw"}
	if err != nil || got != want {
		t.Fatalf("ResolveClientMutationMessage() = %#v, %v; want %#v, nil", got, err, want)
	}
	if _, err := repository.ResolveClientMutationMessage(ctx, liveAccount, logical, 6, "signed-message"); !errors.Is(err, mail.ErrStaleEpoch) {
		t.Fatalf("stale logical writer epoch = %v; want ErrStaleEpoch", err)
	}
	if _, err := repository.ResolveClientMutationMessage(ctx, liveAccount, logical, 7, "missing-signed-message"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("missing active message resolution = %v; want ErrNotFound", err)
	}
	foreign := mustAccountID("00000000-0000-0000-0000-000000000099")
	if _, err := repository.ResolveClientMutationMessage(ctx, foreign, logical, 7, "signed-message"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("foreign account resolution = %v; want ErrNotFound", err)
	}
}

func TestLiveProviderMailboxRoleSeedIsIdempotentAndRejectsDrift(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	const providerMailbox = "acceptance-role-seed"
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, providerMailbox, 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailboxRole(ctx, liveAccount, logical, providerMailbox, 1, provider.SpecialUseInbox); err != nil {
		t.Fatalf("first role seed = %v", err)
	}
	if err := repository.EnsureProviderMailboxRole(ctx, liveAccount, logical, providerMailbox, 1, provider.SpecialUseInbox); err != nil {
		t.Fatalf("idempotent role seed = %v", err)
	}
	var count int
	if err := repository.pool.QueryRow(ctx, `SELECT count(*) FROM node_provider_mailbox_roles
		WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND provider_epoch=1`, liveAccount.String(), logical.Bytes(), providerMailbox).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("role count = %d; want one", count)
	}
	if err := repository.EnsureProviderMailboxRole(ctx, liveAccount, logical, providerMailbox, 1, provider.SpecialUseSent); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("role drift = %v; want ErrConflict", err)
	}
	const otherMailbox = "acceptance-role-seed-other"
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, otherMailbox, 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailboxRole(ctx, liveAccount, logical, otherMailbox, 1, provider.SpecialUseInbox); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("duplicate special-use role = %v; want ErrConflict", err)
	}
}

func TestLiveClientMutationDraftResolutionFencesLogicalWriterAuthority(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "draft-authority-provider", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET observed_uid_validity=17 WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='draft-authority-provider' AND epoch=1", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_logical_mailboxes SET authority_epoch=7 WHERE account_id=$1 AND id=$2", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	draft := mail.Draft{ID: "authority-fenced-draft", Revision: 1, Body: "local", UpdatedAt: time.Now().UTC(), LogicalMailbox: logical, To: []mail.Address{{Mailbox: "recipient@example.test"}}, ProviderRef: &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "draft-authority-provider", Epoch: 1}, RawID: "42"}, SyncState: mail.DraftAppended}
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveClientMutationDraft(ctx, liveAccount, logical, 7, draft.ID); err != nil {
		t.Fatalf("current draft authority resolution = %v", err)
	}
	if err := repository.ResolveClientMutationDraftForSubmit(ctx, liveAccount, logical, 7, draft.ID); err != nil {
		t.Fatalf("current draft submit authority resolution = %v", err)
	}
	if _, err := repository.ResolveClientMutationDraft(ctx, liveAccount, logical, 6, draft.ID); !errors.Is(err, mail.ErrStaleEpoch) {
		t.Fatalf("stale draft authority = %v; want ErrStaleEpoch", err)
	}
	if err := repository.ResolveClientMutationDraftForSubmit(ctx, liveAccount, logical, 6, draft.ID); !errors.Is(err, mail.ErrStaleEpoch) {
		t.Fatalf("stale draft submit authority = %v; want ErrStaleEpoch", err)
	}
	if _, err := repository.ResolveClientMutationDraft(ctx, liveAccount, logical, 7, "missing-authority-draft"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("missing draft authority = %v; want ErrNotFound", err)
	}
	if err := repository.ResolveClientMutationDraftForSubmit(ctx, liveAccount, logical, 7, "missing-authority-draft"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("missing draft submit authority = %v; want ErrNotFound", err)
	}
	foreignLogical := logicalMailboxID(t, bytes.Repeat([]byte{0x77}, 32))
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, foreignLogical, "draft-authority-provider-foreign", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_logical_mailboxes SET authority_epoch=7 WHERE account_id=$1 AND id=$2", liveAccount.String(), foreignLogical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveClientMutationDraft(ctx, liveAccount, foreignLogical, 7, draft.ID); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("foreign logical draft authority = %v; want ErrNotFound", err)
	}
	if err := repository.ResolveClientMutationDraftForSubmit(ctx, liveAccount, foreignLogical, 7, draft.ID); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("foreign logical draft submit authority = %v; want ErrNotFound", err)
	}
	foreignAccount := mustAccountID("00000000-0000-0000-0000-000000000098")
	if _, err := repository.ResolveClientMutationDraft(ctx, foreignAccount, logical, 7, draft.ID); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("foreign account draft authority = %v; want ErrNotFound", err)
	}
	if err := repository.ResolveClientMutationDraftForSubmit(ctx, foreignAccount, logical, 7, draft.ID); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("foreign account draft submit authority = %v; want ErrNotFound", err)
	}
}

// Draft delete resolves an active durable provider view before child prepare.
// The local generation fences durable admission, while ExpectedUIDValidity is
// an internal, ephemeral server-namespace precondition for the eventual UID
// command; neither coordinate comes from the signed client operation.
func TestLiveClientMutationDraftResolutionReturnsActiveProviderUIDValidity(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "DRAFTS", 4); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET observed_uid_validity=17 WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='DRAFTS' AND epoch=4", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	rfc := []byte("Message-ID: <draft-routing@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nexact")
	digest := mail.Digest(rfc)
	draft := mail.Draft{
		ID: "draft-routing", Revision: 1, UpdatedAt: time.Now().UTC(), LogicalMailbox: logical,
		From: []mail.Address{{Mailbox: "sender@example.test"}}, To: []mail.Address{{Mailbox: "recipient@example.test"}},
		RFCMessageID: "<draft-routing@example.test>", RFC5322: rfc, ContentDigest: digest[:],
		ProviderRef: &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 4}, RawID: "42"}, SyncState: mail.DraftAppended,
	}
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatal(err)
	}
	got, err := repository.ResolveClientMutationDraft(ctx, liveAccount, logical, 1, draft.ID)
	want := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 4}, ExpectedUIDValidity: 17}
	if err != nil || got != want {
		t.Fatalf("ResolveClientMutationDraft() = %#v, %v; want %#v, nil", got, err, want)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET observed_uid_validity=NULL WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='DRAFTS' AND epoch=4", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveClientMutationDraft(ctx, liveAccount, logical, 1, draft.ID); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("ResolveClientMutationDraft(missing UIDVALIDITY) = %v; want ErrNotFound", err)
	}
	if err := repository.ResolveClientMutationDraftForSubmit(ctx, liveAccount, logical, 1, draft.ID); err != nil {
		t.Fatalf("ResolveClientMutationDraftForSubmit() = %v; want no mailbox-UID dependency", err)
	}
}

func TestLiveClientMutationArchiveUsesGmailAllMailWithoutArchiveRole(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "[Gmail]/All Mail", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET observed_uid_validity=17 WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='[Gmail]/All Mail' AND epoch=1", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_provider_mailbox_roles(account_id,logical_mailbox,provider_mailbox_id,provider_epoch,special_use) VALUES($1,$2,$3,1,$4)", liveAccount.String(), logical.Bytes(), "[Gmail]/All Mail", string(provider.SpecialUseAll)); err != nil {
		t.Fatal(err)
	}
	all, err := repository.ResolveClientMutationSpecialUseMailbox(ctx, liveAccount, logical, 1, provider.SpecialUseAll)
	want := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/All Mail", Epoch: 1}, ExpectedUIDValidity: 17}
	if err != nil || all != want {
		t.Fatalf("All Mail archive destination = %#v, %v; want %#v", all, err, want)
	}
	if _, err := repository.ResolveClientMutationSpecialUseMailbox(ctx, liveAccount, logical, 1, provider.SpecialUseArchive); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("synthetic Archive destination = %v; want ErrNotFound", err)
	}
}

// TestLiveClientMutationResolutionFindsOnlyActiveSpecialUseDestinations covers
// archive and draft routing. The signed variant selects a semantic role; the
// repository alone chooses the active provider mailbox and its own epoch.
func TestLiveClientMutationResolutionFindsOnlyActiveSpecialUseDestinations(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureGoogleSetupLogical(t, repository, logical)
	mailboxes := googleSetupMailboxes(40)
	if _, err := repository.SavePendingGoogle(ctx, provider.PendingGoogleProvision{Account: liveAccount, ProviderIdentity: "resolver@example.test", Mailboxes: mailboxes}); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AssignPendingGoogle(ctx, liveAccount, provider.PendingGoogleAssignment{LogicalMailboxID: logical, Handles: googleSetupHandles(40, 48)}); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET observed_uid_validity=17 WHERE account_id=$1 AND logical_mailbox=$2 AND active", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	archive, err := repository.ResolveClientMutationSpecialUseMailbox(ctx, liveAccount, logical, 1, provider.SpecialUseArchive)
	wantArchive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Archive", Epoch: 1}, ExpectedUIDValidity: 17}
	if err != nil || archive != wantArchive {
		t.Fatalf("archive destination = %#v, %v; want %#v, nil", archive, err, wantArchive)
	}
	drafts, err := repository.ResolveClientMutationSpecialUseMailbox(ctx, liveAccount, logical, 1, provider.SpecialUseDrafts)
	wantDrafts := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 1}, ExpectedUIDValidity: 17}
	if err != nil || drafts != wantDrafts {
		t.Fatalf("draft destination = %#v, %v; want %#v, nil", drafts, err, wantDrafts)
	}
	if _, err := repository.ResolveClientMutationSpecialUseMailbox(ctx, liveAccount, logical, 2, provider.SpecialUseArchive); !errors.Is(err, mail.ErrStaleEpoch) {
		t.Fatalf("stale writer authority for special-use destination = %v; want ErrStaleEpoch", err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET active=false WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='[Gmail]/Archive'", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveClientMutationSpecialUseMailbox(ctx, liveAccount, logical, 1, provider.SpecialUseArchive); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("inactive archive destination = %v; want ErrNotFound", err)
	}
	if _, err := repository.pool.Exec(ctx, "DELETE FROM node_provider_mailbox_roles WHERE account_id=$1 AND logical_mailbox=$2 AND special_use=$3", liveAccount.String(), logical.Bytes(), string(provider.SpecialUseDrafts)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveClientMutationSpecialUseMailbox(ctx, liveAccount, logical, 1, provider.SpecialUseDrafts); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("missing Drafts role = %v; want ErrNotFound", err)
	}
	if _, err := repository.ResolveClientMutationSpecialUseMailbox(ctx, mustAccountID("00000000-0000-0000-0000-000000000099"), logical, 1, provider.SpecialUseDrafts); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("foreign special-use resolution = %v; want ErrNotFound", err)
	}
}

// TestLiveClientMutationResolutionFindsOnlyActiveMailboxPaths: a move names its
// destination by the path mirror coordinates publish; only an active mailbox
// of the same logical mailbox at the writer epoch resolves.
func TestLiveClientMutationResolutionFindsOnlyActiveMailboxPaths(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureGoogleSetupLogical(t, repository, logical)
	mailboxes := googleSetupMailboxes(40)
	if _, err := repository.SavePendingGoogle(ctx, provider.PendingGoogleProvision{Account: liveAccount, ProviderIdentity: "mover@example.test", Mailboxes: mailboxes}); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AssignPendingGoogle(ctx, liveAccount, provider.PendingGoogleAssignment{LogicalMailboxID: logical, Handles: googleSetupHandles(40, 48)}); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET observed_uid_validity=17 WHERE account_id=$1 AND logical_mailbox=$2 AND active", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	destination, err := repository.ResolveClientMutationMailboxPath(ctx, liveAccount, logical, 1, "[Gmail]/Drafts")
	want := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 1}, ExpectedUIDValidity: 17}
	if err != nil || destination != want {
		t.Fatalf("path destination = %#v, %v; want %#v, nil", destination, err, want)
	}
	if _, err := repository.ResolveClientMutationMailboxPath(ctx, liveAccount, logical, 1, "Not/On/This/Node"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("unknown path = %v; want ErrNotFound", err)
	}
	if _, err := repository.ResolveClientMutationMailboxPath(ctx, liveAccount, logical, 2, "[Gmail]/Drafts"); !errors.Is(err, mail.ErrStaleEpoch) {
		t.Fatalf("stale writer authority for a path = %v; want ErrStaleEpoch", err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET active=false WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='[Gmail]/Drafts'", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveClientMutationMailboxPath(ctx, liveAccount, logical, 1, "[Gmail]/Drafts"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("inactive path = %v; want ErrNotFound", err)
	}
	if _, err := repository.ResolveClientMutationMailboxPath(ctx, mustAccountID("00000000-0000-0000-0000-000000000099"), logical, 1, "[Gmail]/Archive"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("foreign path resolution = %v; want ErrNotFound", err)
	}
}

// TestLiveClientMutationResolutionProvesProjectedLabelsFromActiveMembership
// preserves the frozen `Message.Labels[].id` vocabulary without allowing a
// signed label to become an unchecked provider routing reference. The exact
// label/display pair must be proved by active durable membership at the signed
// logical writer epoch; inconsistent projection data is conflict, never a
// guessed display value.
func TestLiveClientMutationResolutionProvesProjectedLabelsFromActiveMembership(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "labels-provider", 31); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_logical_mailboxes SET authority_epoch=7 WHERE account_id=$1 AND id=$2", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	active := mail.ProviderLabel{ID: "label-active", DisplayName: "Active durable label"}
	delta := testDelta(logical, 31, "labels-message-one", "labels-thread", "labels-raw-one", "labels body", 0)
	delta.Provider.ID = "labels-provider"
	delta.Memberships[0].Provider.ID = "labels-provider"
	delta.Memberships[0].Labels = []mail.ProviderLabel{active}
	if err := repository.CommitProviderDelta(ctx, liveAccount, delta); err != nil {
		t.Fatal(err)
	}
	got, err := repository.ResolveClientMutationLabel(ctx, liveAccount, logical, 7, active.ID)
	if err != nil || got != active {
		t.Fatalf("ResolveClientMutationLabel() = %#v, %v; want %#v, nil", got, err, active)
	}
	if _, err := repository.ResolveClientMutationLabel(ctx, liveAccount, logical, 6, active.ID); !errors.Is(err, mail.ErrStaleEpoch) {
		t.Fatalf("stale logical writer epoch label resolution = %v; want ErrStaleEpoch", err)
	}
	if _, err := repository.ResolveClientMutationLabel(ctx, liveAccount, logical, 7, "unknown-label"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("unknown active label = %v; want ErrNotFound", err)
	}
	inconsistent := delta
	inconsistent.Messages[0].ID = "labels-message-two"
	inconsistent.Messages[0].ThreadID = "labels-thread-two"
	inconsistent.Memberships[0].MessageID = "labels-message-two"
	inconsistent.Memberships[0].ProviderStableID = "labels-message-two"
	inconsistent.Memberships[0].ProviderThreadID = "labels-thread-two"
	inconsistent.Memberships[0].RawID = "labels-raw-two"
	inconsistent.Memberships[0].Labels = []mail.ProviderLabel{{ID: active.ID, DisplayName: "Inconsistent display"}}
	// The second durable membership is a later provider delta, not a replay of
	// the first projection revision.
	inconsistent.ExpectedRevision = 1
	inconsistent.Revision = 2
	inconsistent.ExpectedCursor = cursorFor(1)
	inconsistent.Cursor = cursorFor(2)
	if err := repository.CommitProviderDelta(ctx, liveAccount, inconsistent); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveClientMutationLabel(ctx, liveAccount, logical, 7, active.ID); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("inconsistent durable label display = %v; want ErrConflict", err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET active=false WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3", liveAccount.String(), logical.Bytes(), "labels-provider"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveClientMutationLabel(ctx, liveAccount, logical, 7, active.ID); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("inactive provider label = %v; want ErrNotFound", err)
	}
	if _, err := repository.ResolveClientMutationLabel(ctx, mustAccountID("00000000-0000-0000-0000-000000000099"), logical, 7, active.ID); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("foreign account label resolution = %v; want ErrNotFound", err)
	}
}

// A role or path mailbox the Node has not observed yet (no UIDVALIDITY: its
// first sync after the import is still running) is not found for every
// caller, and says why, so a client mutation can be asked again instead of settled
// as a durable conflict. A missing role stays a plain ErrNotFound.
func TestLiveClientMutationUnobservedSpecialUseMailboxSaysSo(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureGoogleSetupLogical(t, repository, logical)
	if _, err := repository.SavePendingGoogle(ctx, provider.PendingGoogleProvision{Account: liveAccount, ProviderIdentity: "unobserved@example.test", Mailboxes: googleSetupMailboxes(40)}); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.AssignPendingGoogle(ctx, liveAccount, provider.PendingGoogleAssignment{LogicalMailboxID: logical, Handles: googleSetupHandles(40, 48)}); err != nil {
		t.Fatal(err)
	}
	_, err := repository.ResolveClientMutationSpecialUseMailbox(ctx, liveAccount, logical, 1, provider.SpecialUseDrafts)
	if !errors.Is(err, mail.ErrNotFound) || !errors.Is(err, mail.ErrMailboxNotObserved) {
		t.Fatalf("unobserved Drafts = %v; want ErrNotFound and ErrMailboxNotObserved", err)
	}
	_, err = repository.ResolveClientMutationMailboxPath(ctx, liveAccount, logical, 1, "[Gmail]/Drafts")
	if !errors.Is(err, mail.ErrNotFound) || !errors.Is(err, mail.ErrMailboxNotObserved) {
		t.Fatalf("unobserved move destination = %v; want ErrNotFound and ErrMailboxNotObserved", err)
	}
	// Only a mailbox that can still become observed is worth waiting for: a
	// blocked one, or one whose first baseline finished without a UIDVALIDITY,
	// is plain not found.
	permanent := func(state string) {
		t.Helper()
		_, err := repository.ResolveClientMutationSpecialUseMailbox(ctx, liveAccount, logical, 1, provider.SpecialUseDrafts)
		if !errors.Is(err, mail.ErrNotFound) || errors.Is(err, mail.ErrMailboxNotObserved) {
			t.Fatalf("%s Drafts = %v; want a plain ErrNotFound", state, err)
		}
		_, err = repository.ResolveClientMutationMailboxPath(ctx, liveAccount, logical, 1, "[Gmail]/Drafts")
		if !errors.Is(err, mail.ErrNotFound) || errors.Is(err, mail.ErrMailboxNotObserved) {
			t.Fatalf("%s move destination = %v; want a plain ErrNotFound", state, err)
		}
	}
	setDrafts := func(set string) {
		t.Helper()
		if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET "+set+" WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='[Gmail]/Drafts'", liveAccount.String(), logical.Bytes()); err != nil {
			t.Fatal(err)
		}
	}
	setDrafts("blocked_error_tag='permission'")
	permanent("blocked")
	setDrafts("blocked_error_tag=NULL,baseline_state='complete',cursor='c1',projection_revision=1")
	permanent("baselined")
	setDrafts("baseline_state='pending',cursor='',projection_revision=0")
	if _, err := repository.ResolveClientMutationSpecialUseMailbox(ctx, liveAccount, logical, 1, provider.SpecialUseDrafts); !errors.Is(err, mail.ErrMailboxNotObserved) {
		t.Fatalf("unblocked, first baseline pending again: %v; want ErrMailboxNotObserved", err)
	}
	if _, err := repository.pool.Exec(ctx, "DELETE FROM node_provider_mailbox_roles WHERE account_id=$1 AND logical_mailbox=$2 AND special_use=$3", liveAccount.String(), logical.Bytes(), string(provider.SpecialUseDrafts)); err != nil {
		t.Fatal(err)
	}
	_, err = repository.ResolveClientMutationSpecialUseMailbox(ctx, liveAccount, logical, 1, provider.SpecialUseDrafts)
	if !errors.Is(err, mail.ErrNotFound) || errors.Is(err, mail.ErrMailboxNotObserved) {
		t.Fatalf("missing Drafts role = %v; want a plain ErrNotFound", err)
	}
}
