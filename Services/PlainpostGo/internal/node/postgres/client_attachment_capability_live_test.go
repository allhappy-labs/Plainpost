package postgres

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// This disposable PostgreSQL 18 owner proves that the durable capability is
// stable across repository instances, account-bound, race-safe, and removed by
// the message foreign key rather than a best-effort cleanup worker.
func TestLiveClientAttachmentCapabilityIsDurableScopedUniqueAndCascades(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	delta := testDelta(logical, 1, "capability-message", "capability-thread", "capability-raw", "capability", 0)
	delta.BaselineComplete = true
	delta.Messages[0].Attachments = []mail.Attachment{
		{PartID: "1.2", Filename: "report.txt", MIME: "text/plain", Size: 4, Disposition: mail.DispositionAttachment},
		{PartID: "1.3", Filename: "second.txt", MIME: "text/plain", Size: 4, Disposition: mail.DispositionAttachment},
	}
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, delta); err != nil {
		t.Fatal(err)
	}
	first := liveCapabilityRecord(t, logical, "capability-message", capabilityHandle(1), delta.Messages[0].Attachments[0])
	metadataDigest := first.MetadataDigest()
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_client_attachment_capabilities(
		account_id,logical_mailbox,message_id,part_id,handle,declared_size,declared_digest,metadata_digest
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, liveAccount.String(), logical.Bytes(), "capability-message", "1.2", strings.Repeat("A", 42)+"B", 4, nil, metadataDigest[:]); err == nil {
		t.Fatal("database accepted a noncanonical raw-base64url handle")
	}
	issued, err := repository.IssueClientAttachmentCapability(ctx, first)
	if err != nil || issued.Handle != first.Handle {
		t.Fatalf("IssueClientAttachmentCapability(first) = %#v, %v", issued, err)
	}
	if _, err := repository.IssueClientAttachmentCapability(ctx, liveCapabilityRecord(t, logical, "capability-message", first.Handle, delta.Messages[0].Attachments[1])); !errors.Is(err, attachment.ErrConflict) {
		t.Fatalf("IssueClientAttachmentCapability(global handle collision) = %v, want conflict", err)
	}
	reused, err := repository.IssueClientAttachmentCapability(ctx, liveCapabilityRecord(t, logical, "capability-message", capabilityHandle(2), delta.Messages[0].Attachments[0]))
	if err != nil || reused.Handle != first.Handle {
		t.Fatalf("IssueClientAttachmentCapability(reuse) = %#v, %v; want stable first handle", reused, err)
	}
	changed := delta.Messages[0].Attachments[0]
	changed.Filename = "renamed-report.txt"
	if _, err := repository.IssueClientAttachmentCapability(ctx, liveCapabilityRecord(t, logical, "capability-message", capabilityHandle(3), changed)); !errors.Is(err, attachment.ErrConflict) {
		t.Fatalf("IssueClientAttachmentCapability(changed metadata) = %v, want conflict", err)
	}

	seedLiveAvailableProjectionAttachment(t, repository, logical, "capability-message", "1.2", "d")
	current, err := repository.ReadClientProjectionMessage(ctx, liveAccount, "capability-message")
	hydrated, found := liveAttachment(current.Message.Attachments, "1.2")
	if err != nil || !found || !hydrated.Hydrated || len(hydrated.ContentDigest) != 32 {
		t.Fatalf("ReadClientProjectionMessage(hydrated) = %#v, %v; want current hydrated digest", current, err)
	}
	resolvedAfterHydration, err := repository.ResolveClientAttachmentCapability(ctx, liveAccount, first.Handle)
	if err != nil || resolvedAfterHydration.Handle != first.Handle || !resolvedAfterHydration.Attachment.Hydrated || !bytes.Equal(resolvedAfterHydration.Attachment.ContentDigest, hydrated.ContentDigest) {
		t.Fatalf("ResolveClientAttachmentCapability(after hydration before reissue) = %#v, %v; want same usable handle and current descriptor", resolvedAfterHydration, err)
	}
	refreshed, err := repository.IssueClientAttachmentCapability(ctx, liveCapabilityRecord(t, logical, "capability-message", capabilityHandle(6), hydrated))
	if err != nil || refreshed.Handle != first.Handle || !refreshed.Attachment.Hydrated || !bytes.Equal(refreshed.Attachment.ContentDigest, hydrated.ContentDigest) {
		t.Fatalf("IssueClientAttachmentCapability(current hydration refresh) = %#v, %v; want same handle and refreshed metadata", refreshed, err)
	}
	if _, err := repository.IssueClientAttachmentCapability(ctx, liveCapabilityRecord(t, logical, "capability-message", capabilityHandle(7), delta.Messages[0].Attachments[0])); !errors.Is(err, attachment.ErrConflict) {
		t.Fatalf("IssueClientAttachmentCapability(stale remote descriptor) = %v, want conflict", err)
	}

	var wait sync.WaitGroup
	errorsByAttempt := make(chan error, 2)
	for _, handle := range []string{capabilityHandle(4), capabilityHandle(5)} {
		handle := handle
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, err := repository.IssueClientAttachmentCapability(ctx, liveCapabilityRecord(t, logical, "capability-message", handle, hydrated))
			errorsByAttempt <- err
		}()
	}
	wait.Wait()
	close(errorsByAttempt)
	for err := range errorsByAttempt {
		if err != nil {
			t.Fatalf("racing IssueClientAttachmentCapability() = %v", err)
		}
	}
	var count int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_client_attachment_capabilities WHERE account_id=$1", liveAccount.String()).Scan(&count); err != nil || count != 1 {
		t.Fatalf("capability count = %d, %v; want one tuple row", count, err)
	}

	resolved, err := repository.ResolveClientAttachmentCapability(ctx, liveAccount, first.Handle)
	if err != nil || resolved.Handle != first.Handle || resolved.Attachment.Filename != "report.txt" || !resolved.Attachment.Hydrated || !bytes.Equal(resolved.Attachment.ContentDigest, hydrated.ContentDigest) {
		t.Fatalf("ResolveClientAttachmentCapability(owner) = %#v, %v", resolved, err)
	}
	foreign := mustAccountID("00000000-0000-4000-8000-000000000099")
	if _, err := repository.ResolveClientAttachmentCapability(ctx, foreign, first.Handle); !errors.Is(err, attachment.ErrNotFound) {
		t.Fatalf("ResolveClientAttachmentCapability(foreign) = %v, want not found", err)
	}
	if _, err := repository.ResolveClientAttachmentCapability(ctx, liveAccount, strings.Repeat("A", 42)+"B"); !errors.Is(err, attachment.ErrNotFound) {
		t.Fatalf("ResolveClientAttachmentCapability(noncanonical) = %v, want not found", err)
	}
	invalid := first
	invalid.Handle = strings.Repeat("A", 42) + "B"
	if _, err := repository.IssueClientAttachmentCapability(ctx, invalid); !errors.Is(err, attachment.ErrInvalid) {
		t.Fatalf("IssueClientAttachmentCapability(noncanonical) = %v, want invalid", err)
	}

	if _, err := repository.pool.Exec(ctx, "DELETE FROM node_messages WHERE account_id=$1 AND id='capability-message'", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveClientAttachmentCapability(ctx, liveAccount, first.Handle); !errors.Is(err, attachment.ErrNotFound) {
		t.Fatalf("ResolveClientAttachmentCapability(after message delete) = %v, want cascade not found", err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_client_attachment_capabilities WHERE account_id=$1", liveAccount.String()).Scan(&count); err != nil || count != 0 {
		t.Fatalf("capability count after cascade = %d, %v; want zero", count, err)
	}
}

func liveCapabilityRecord(t *testing.T, logical identity.LogicalMailboxID, messageID, handle string, descriptor mail.Attachment) attachment.CapabilityRecord {
	t.Helper()
	record, err := attachment.NewCapabilityRecord(liveAccount, logical, mail.MessageID(messageID), descriptor, handle)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func capabilityHandle(fill byte) string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{fill}, 32))
}

func liveAttachment(values []mail.Attachment, partID string) (mail.Attachment, bool) {
	for _, value := range values {
		if value.PartID == partID {
			return value, true
		}
	}
	return mail.Attachment{}, false
}
