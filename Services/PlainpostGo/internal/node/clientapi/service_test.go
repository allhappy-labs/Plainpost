package clientapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// These tests name the client-facing failures that the new service must make
// observable. The SQL owner below proves the same boundary against PostgreSQL;
// this store is only the narrow module seam needed to exercise cursor and wire
// behavior without a database.
func TestClientProjectionSnapshotUsesPrincipalBoundStablePages(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000001")
	logical := clientMailbox(t, 1)
	when := time.Date(2026, 8, 15, 12, 0, 0, 123456000, time.UTC)
	store := &clientProjectionStoreFake{snapshot: projectionSnapshotPage{
		Head:  9,
		Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}},
		Messages: []projectionMessage{
			clientProjectionMessage("same-time-a", when, logical),
			clientProjectionMessage("same-time-b", when, logical),
			clientProjectionMessage("older", when.Add(-time.Microsecond), logical),
		},
	}}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(1)}, &clientAttachmentIssuer{})

	first, err := service.Snapshot(context.Background(), principal, SnapshotRequest{Limit: 2})
	if err != nil {
		t.Fatalf("Snapshot(first) = %v", err)
	}
	if got := messageIDs(first.Messages); len(got) != 2 || got[0] != "same-time-a" || got[1] != "same-time-b" || first.NextCursor == "" || first.Revision != "9" {
		t.Fatalf("Snapshot(first) = %#v, want deterministic ties and cursor", first)
	}
	if store.snapshotCalls != 1 || store.snapshotRequests[0].Limit != 3 {
		t.Fatalf("first snapshot calls/limit = %d/%d, want one limit+1 query", store.snapshotCalls, store.snapshotRequests[0].Limit)
	}

	second, err := service.Snapshot(context.Background(), principal, SnapshotRequest{After: first.NextCursor, Limit: 2})
	if err != nil {
		t.Fatalf("Snapshot(second) = %v", err)
	}
	if got := messageIDs(second.Messages); len(got) != 1 || got[0] != "older" || second.NextCursor != "" || second.Revision != "9" {
		t.Fatalf("Snapshot(second) = %#v, want nonoverlapping terminal tail", second)
	}
	if boundary := store.snapshotRequests[1].After; boundary == nil || boundary.MessageID != "same-time-b" || !boundary.ReceivedAt.Equal(when) {
		t.Fatalf("snapshot continuation boundary = %#v, want last deterministic key", boundary)
	}
}

func TestClientProjectionSnapshotCursorPreservesDatabaseMicrosecondBoundary(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000015")
	logical := clientMailbox(t, 15)
	when := time.Date(2026, 8, 15, 12, 0, 0, 654321000, time.UTC)
	store := &clientProjectionStoreFake{snapshot: projectionSnapshotPage{
		Head:  15,
		Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}},
		Messages: []projectionMessage{
			clientProjectionMessage("newer", when, logical),
			clientProjectionMessage("older-same-wire-second", when.Add(-time.Microsecond), logical),
		},
	}}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(15)}, &clientAttachmentIssuer{})

	first, err := service.Snapshot(context.Background(), principal, SnapshotRequest{Limit: 1})
	if err != nil || len(first.Messages) != 1 || first.NextCursor == "" || first.Messages[0].ReceivedAt != "2026-08-15T12:00:00Z" {
		t.Fatalf("first microsecond page = %#v, %v", first, err)
	}
	second, err := service.Snapshot(context.Background(), principal, SnapshotRequest{After: first.NextCursor, Limit: 1})
	if err != nil || len(second.Messages) != 1 || second.Messages[0].ID != "older-same-wire-second" {
		t.Fatalf("microsecond continuation = %#v, %v; want next DB sort tuple", second, err)
	}
	if boundary := store.snapshotRequests[1].After; boundary == nil || !boundary.ReceivedAt.Equal(when) {
		t.Fatalf("microsecond cursor boundary = %#v, want exact DB timestamp %s", boundary, when)
	}
}

func TestClientProjectionSnapshotCursorSupportsTaskOneTimestampRange(t *testing.T) {
	key := [32]byte{1}
	for _, receivedAt := range []time.Time{
		time.Date(1, time.January, 1, 0, 0, 0, 1000, time.UTC),
		time.Date(9999, time.December, 31, 23, 59, 59, 999999000, time.UTC),
	} {
		encoded, err := encodeSnapshotCursor(key, snapshotCursor{head: 1, limit: 1, receivedAt: receivedAt, messageID: "message"})
		if err != nil {
			t.Fatalf("encode %s = %v", receivedAt, err)
		}
		decoded, err := decodeSnapshotCursor(key, encoded)
		if err != nil || !decoded.receivedAt.Equal(receivedAt) {
			t.Fatalf("round-trip %s = %#v, %v", receivedAt, decoded, err)
		}
	}
}

func TestClientProjectionSnapshotHasNoSpuriousCursorAtExactBoundary(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000002")
	logical := clientMailbox(t, 2)
	store := &clientProjectionStoreFake{snapshot: projectionSnapshotPage{
		Head:  3,
		Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}},
		Messages: []projectionMessage{
			clientProjectionMessage("first", time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC), logical),
			clientProjectionMessage("second", time.Date(2026, 8, 15, 11, 0, 0, 0, time.UTC), logical),
		},
	}}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(2)}, &clientAttachmentIssuer{})

	page, err := service.Snapshot(context.Background(), principal, SnapshotRequest{Limit: 2})
	if err != nil {
		t.Fatalf("Snapshot() = %v", err)
	}
	if len(page.Messages) != 2 || page.NextCursor != "" || page.Revision != "3" {
		t.Fatalf("exact snapshot page = %#v, want terminal two-record page", page)
	}
}

func TestClientProjectionCursorRejectsAccountFamilyAndLimitSubstitutionBeforeStoreAccess(t *testing.T) {
	first := clientPrincipal(t, "10000000-0000-4000-8000-000000000003")
	second := clientPrincipal(t, "10000000-0000-4000-8000-000000000004")
	logical := clientMailbox(t, 3)
	store := &clientProjectionStoreFake{snapshot: projectionSnapshotPage{
		Head:  4,
		Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}},
		Messages: []projectionMessage{
			clientProjectionMessage("first", time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC), logical),
			clientProjectionMessage("second", time.Date(2026, 8, 15, 11, 0, 0, 0, time.UTC), logical),
		},
	}, deltaPages: []projectionDeltaPage{{Head: 4, Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}}}}}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(3)}, &clientAttachmentIssuer{})
	page, err := service.Snapshot(context.Background(), first, SnapshotRequest{Limit: 1})
	if err != nil || page.NextCursor == "" {
		t.Fatalf("Snapshot() = %#v, %v; want cursor", page, err)
	}
	before := store.snapshotCalls
	for _, request := range []struct {
		principal sessionauth.Principal
		request   SnapshotRequest
	}{
		{second, SnapshotRequest{After: page.NextCursor, Limit: 1}},
		{first, SnapshotRequest{After: page.NextCursor, Limit: 2}},
	} {
		if _, err := service.Snapshot(context.Background(), request.principal, request.request); ProblemCategory(err) != ProblemStaleCursor {
			t.Fatalf("substituted snapshot cursor = %v, want stale cursor", err)
		}
	}
	if store.snapshotCalls != before {
		t.Fatalf("substituted snapshot cursor reached store %d times", store.snapshotCalls-before)
	}
	if _, err := service.Deltas(context.Background(), first, DeltaRequest{After: page.NextCursor, Limit: 1}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("snapshot cursor accepted as delta cursor = %v", err)
	}
}

func TestClientProjectionSnapshotStalesOnHeadScopeAndBaselineDrift(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000005")
	logical := clientMailbox(t, 5)
	store := &clientProjectionStoreFake{snapshot: projectionSnapshotPage{
		Head:  7,
		Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}},
		Messages: []projectionMessage{
			clientProjectionMessage("first", time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC), logical),
			clientProjectionMessage("second", time.Date(2026, 8, 15, 11, 0, 0, 0, time.UTC), logical),
		},
	}}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(5)}, &clientAttachmentIssuer{})
	page, err := service.Snapshot(context.Background(), principal, SnapshotRequest{Limit: 1})
	if err != nil || page.NextCursor == "" {
		t.Fatalf("Snapshot(first) = %#v, %v", page, err)
	}

	store.snapshot.Head++
	if _, err := service.Snapshot(context.Background(), principal, SnapshotRequest{After: page.NextCursor, Limit: 1}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("advanced head continuation = %v, want stale cursor", err)
	}
	store.snapshot.Head--
	store.snapshot.Scope = append(store.snapshot.Scope, projectionScope{LogicalMailbox: clientMailbox(t, 6), ProviderMailboxID: "archive", ProviderEpoch: 1})
	if _, err := service.Snapshot(context.Background(), principal, SnapshotRequest{After: page.NextCursor, Limit: 1}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("changed active scope continuation = %v, want stale cursor", err)
	}
	store.snapshotErr = postgres.ErrProjectionUnavailable
	if _, err := service.Snapshot(context.Background(), principal, SnapshotRequest{Limit: 1}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("incomplete baseline snapshot = %v, want unavailable", err)
	}
}

func TestClientProjectionMapsBodiesWithinEnvelopeAndIssuesOpaqueAttachmentIDs(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000006")
	logical := clientMailbox(t, 7)
	message := clientProjectionMessage("message", time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC), logical)
	message.Message.TextBody = mail.BodyValue{State: mail.BodyComplete, Value: strings.Repeat("t", 700<<10)}
	message.Message.HTMLBody = mail.BodyValue{State: mail.BodyComplete, Value: strings.Repeat("h", 700<<10)}
	message.Message.Attachments = []mail.Attachment{{PartID: "provider-part-42", Filename: "invoice.pdf", MIME: "application/pdf", Size: 42, Disposition: mail.DispositionAttachment}}
	message.Flags = []mail.MessageFlag{mail.FlagSeen, mail.FlagFlagged}
	message.Labels = []string{"label-b", "label-a"}
	issuer := &clientAttachmentIssuer{prefix: "opaque-attachment-"}
	store := &clientProjectionStoreFake{snapshot: projectionSnapshotPage{Head: 8, Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}}, Messages: []projectionMessage{message}}}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(6)}, issuer)

	page, err := service.Snapshot(context.Background(), principal, SnapshotRequest{Limit: 1})
	if err != nil {
		t.Fatalf("Snapshot() = %v", err)
	}
	got := page.Messages[0]
	if got.TextBody.State != BodyComplete || got.TextBody.Value == nil || got.HTMLBody.State != BodyOmittedOversized || got.HTMLBody.Value != nil {
		t.Fatalf("oversized body fallback = %#v/%#v, want complete text and omitted HTML", got.TextBody, got.HTMLBody)
	}
	if len(got.Attachments) != 1 || got.Attachments[0].ID != "opaque-attachment-1" || strings.Contains(got.Attachments[0].ID, "provider-part") {
		t.Fatalf("attachment wire ID = %#v, want opaque ID without provider part", got.Attachments)
	}
	if strings.Contains(string(mustEncodeSnapshotPage(t, page)), "provider-part-42") {
		t.Fatal("snapshot wire leaked provider attachment part ID")
	}
	if got.Flags[0] != "flagged" || got.Flags[1] != "seen" || got.Labels[0] != "label-a" || got.Labels[1] != "label-b" {
		t.Fatalf("message membership union = flags=%v labels=%v, want sorted deduplicated values", got.Flags, got.Labels)
	}
	if issuer.calls != 1 || issuer.account != principal.AccountID || issuer.owner != logical || issuer.messageID != "message" || issuer.partID != "provider-part-42" {
		t.Fatalf("attachment issuer call = %#v, want account-scoped smallest-owner opaque issue", issuer)
	}
}

func TestClientProjectionMapsEmptyNormalizedArraysToFrozenWireArrays(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000018")
	logical := clientMailbox(t, 18)
	item := clientProjectionMessage("empty-arrays", time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC), logical)
	item.Message.InReplyTo = nil
	item.Message.References = nil
	item.Labels = nil
	service := newService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(18)}, &clientAttachmentIssuer{})
	mapped, err := service.mapMessage(context.Background(), principal.AccountID, item)
	if err != nil || mapped.InReplyTo == nil || mapped.References == nil || mapped.Labels == nil {
		t.Fatalf("empty normalized arrays = %#v, %v; want non-nil frozen wire arrays", mapped, err)
	}
	if _, err := EncodeMessageResultV1(MessageResult{Message: mapped}); err != nil {
		t.Fatalf("empty normalized message did not encode: %v", err)
	}
}

func TestClientProjectionSnapshotStopsBeforeLaterEnvelopeOverflowAndMessageFallsBack(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000011")
	logical := clientMailbox(t, 11)
	when := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)
	first := clientProjectionMessage("first", when, logical)
	second := clientProjectionMessage("second", when.Add(-time.Second), logical)
	second.Message.TextBody = mail.BodyValue{State: mail.BodyComplete, Value: strings.Repeat("t", 700<<10)}
	second.Message.HTMLBody = mail.BodyValue{State: mail.BodyComplete, Value: strings.Repeat("h", 700<<10)}
	store := &clientProjectionStoreFake{snapshot: projectionSnapshotPage{Head: 12, Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}}, Messages: []projectionMessage{first, second}}, messages: map[string]projectionMessage{
		principal.AccountID.String() + "/second": second,
	}}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(11)}, &clientAttachmentIssuer{})

	page, err := service.Snapshot(context.Background(), principal, SnapshotRequest{Limit: 2})
	if err != nil || len(page.Messages) != 1 || page.Messages[0].ID != "first" || page.NextCursor == "" {
		t.Fatalf("later-overflow snapshot = %#v, %v; want first record and continuation", page, err)
	}
	next, err := service.Snapshot(context.Background(), principal, SnapshotRequest{After: page.NextCursor, Limit: 2})
	if err != nil || len(next.Messages) != 1 || next.Messages[0].ID != "second" || next.Messages[0].HTMLBody.State != BodyOmittedOversized {
		t.Fatalf("continued oversized snapshot = %#v, %v; want one-message body fallback", next, err)
	}
	read, err := service.Message(context.Background(), principal, MessageRequest{MessageID: "second"})
	if err != nil || read == nil || read.Message.TextBody.State != BodyComplete || read.Message.HTMLBody.State != BodyOmittedOversized {
		t.Fatalf("oversized Message() = %#v, %v; want same fallback", read, err)
	}
}

func TestClientProjectionBodyFallbackOmitsHTMLThenTextUntilItFits(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000016")
	logical := clientMailbox(t, 16)
	message := clientProjectionMessage("both-oversized", time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC), logical)
	message.Message.HTMLBody = mail.BodyValue{State: mail.BodyComplete, Value: "html"}
	message.Message.TextBody = mail.BodyValue{State: mail.BodyComplete, Value: strings.Repeat("t", 1<<20)}
	store := &clientProjectionStoreFake{snapshot: projectionSnapshotPage{Head: 16, Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}}, Messages: []projectionMessage{message}}, messages: map[string]projectionMessage{
		principal.AccountID.String() + "/both-oversized": message,
	}}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(16)}, &clientAttachmentIssuer{})
	page, err := service.Snapshot(context.Background(), principal, SnapshotRequest{Limit: 1})
	if err != nil || len(page.Messages) != 1 || page.Messages[0].HTMLBody.State != BodyOmittedOversized || page.Messages[0].TextBody.State != BodyOmittedOversized {
		t.Fatalf("snapshot body fallback = %#v, %v; want HTML then text omitted", page, err)
	}
	read, err := service.Message(context.Background(), principal, MessageRequest{MessageID: "both-oversized"})
	if err != nil || read == nil || read.Message.HTMLBody.State != BodyOmittedOversized || read.Message.TextBody.State != BodyOmittedOversized {
		t.Fatalf("message body fallback = %#v, %v; want HTML then text omitted", read, err)
	}
}

func TestClientProjectionSnapshotMakesRoomForContinuationCursor(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000017")
	logical := clientMailbox(t, 17)
	when := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)
	item := clientProjectionMessage("near-budget", when, logical)
	item.Message.TextBody = mail.BodyValue{State: mail.BodyComplete, Value: ""}
	service := newService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(17)}, &clientAttachmentIssuer{})
	wire, err := service.mapMessage(context.Background(), principal.AccountID, item)
	if err != nil {
		t.Fatal(err)
	}
	cursor, err := encodeSnapshotCursor([32]byte{17}, snapshotCursor{head: 17, limit: 1, receivedAt: when, messageID: item.Message.ID})
	if err != nil {
		t.Fatal(err)
	}
	withCursor := SnapshotPage{Messages: []Message{wire}, NextCursor: cursor, Revision: "17"}
	encoded, err := EncodeSnapshotPageV1(withCursor)
	if err != nil {
		t.Fatal(err)
	}
	bytesForText := maxCanonicalFamilyBytes - len(encoded) + 1
	if bytesForText <= 0 || bytesForText > 1<<20 {
		t.Fatalf("unexpected continuation budget %d", bytesForText)
	}
	item.Message.TextBody.Value = strings.Repeat("t", bytesForText)
	store := &clientProjectionStoreFake{snapshot: projectionSnapshotPage{Head: 17, Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}}, Messages: []projectionMessage{item, clientProjectionMessage("later", when.Add(-time.Second), logical)}}}
	service.store = store
	page, err := service.Snapshot(context.Background(), principal, SnapshotRequest{Limit: 1})
	if err != nil || len(page.Messages) != 1 || page.NextCursor == "" || page.Messages[0].TextBody.State != BodyOmittedOversized || !snapshotFits(page) {
		t.Fatalf("continuation-budget page = %#v, %v; want successful body fallback with cursor", page, err)
	}
}

func TestClientProjectionFailsClosedBeforeStoreForInvalidPrincipalUnavailableAndOversizedMetadata(t *testing.T) {
	logical := clientMailbox(t, 12)
	store := &clientProjectionStoreFake{snapshot: projectionSnapshotPage{Head: 4, Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}}, Messages: []projectionMessage{clientProjectionMessage("message", time.Now().UTC(), logical)}}}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(12)}, &clientAttachmentIssuer{})
	if _, err := service.Snapshot(context.Background(), sessionauth.Principal{}, SnapshotRequest{Limit: 1}); ProblemCategory(err) != ProblemUnauthorized || store.snapshotCalls != 0 {
		t.Fatalf("zero principal snapshot = %v after %d store calls, want unauthorized before store", err, store.snapshotCalls)
	}
	store.snapshotErr = postgres.ErrProjectionUnavailable
	if _, err := service.Snapshot(context.Background(), clientPrincipal(t, "10000000-0000-4000-8000-000000000012"), SnapshotRequest{Limit: 1}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("zero-head/incomplete-baseline snapshot = %v, want unavailable", err)
	}
	store.snapshotErr = nil
	store.snapshot.Messages[0].Message.TextBody = mail.BodyValue{State: mail.BodyAbsent}
	store.snapshot.Messages[0].Message.HTMLBody = mail.BodyValue{State: mail.BodyAbsent}
	store.snapshot.Messages[0].Message.Subject = strings.Repeat("m", 1<<20)
	if _, err := service.Snapshot(context.Background(), clientPrincipal(t, "10000000-0000-4000-8000-000000000012"), SnapshotRequest{Limit: 1}); ProblemCategory(err) != ProblemConflict {
		t.Fatalf("metadata-too-large snapshot = %v, want conflict", err)
	}
}

func TestClientProjectionMessageHidesCrossAccountRecords(t *testing.T) {
	owner := clientPrincipal(t, "10000000-0000-4000-8000-000000000007")
	other := clientPrincipal(t, "10000000-0000-4000-8000-000000000008")
	logical := clientMailbox(t, 8)
	store := &clientProjectionStoreFake{messages: map[string]projectionMessage{
		owner.AccountID.String() + "/only-owner": clientProjectionMessage("only-owner", time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC), logical),
	}}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(7)}, &clientAttachmentIssuer{})

	result, err := service.Message(context.Background(), other, MessageRequest{MessageID: "only-owner"})
	if err != nil || result != nil {
		t.Fatalf("foreign Message() = %#v, %v; want indistinguishable no object", result, err)
	}
	result, err = service.Message(context.Background(), owner, MessageRequest{MessageID: "only-owner"})
	if err != nil || result == nil || result.Message.ID != "only-owner" {
		t.Fatalf("owner Message() = %#v, %v; want message", result, err)
	}
}

func TestClientProjectionDeltasBootstrapAndCommittedShapes(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000009")
	logical := clientMailbox(t, 9)
	store := &clientProjectionStoreFake{deltaPages: []projectionDeltaPage{
		{Head: 7, Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}}},
		{Head: 11, Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}}, Changes: []projectionDeltaChange{
			clientDeltaChange(logical, 8, 0, mail.ProjectionUpsert, "message", "thread"),
			clientDeltaChange(logical, 8, 1, mail.ProjectionMembershipRemoved, "", ""),
			clientDeltaChange(logical, 9, 0, mail.ProjectionTombstoned, "message", ""),
			clientDeltaChange(logical, 9, 1, mail.ProjectionEpochReset, "", ""),
			clientDeltaChange(logical, 9, 2, mail.ProjectionBaselineComplete, "", ""),
		}},
	}}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(9)}, &clientAttachmentIssuer{})

	bootstrap, err := service.Deltas(context.Background(), principal, DeltaRequest{Limit: 5})
	if err != nil || bootstrap.Revision != "7" || len(bootstrap.Changes) != 0 || bootstrap.NextCursor == "" {
		t.Fatalf("bootstrap Deltas() = %#v, %v; want authenticated tail checkpoint", bootstrap, err)
	}
	if !store.deltaRequests[0].Bootstrap || store.deltaRequests[0].Limit != 6 {
		t.Fatalf("bootstrap delta request = %#v, want explicit bootstrap with limit+1", store.deltaRequests[0])
	}
	page, err := service.Deltas(context.Background(), principal, DeltaRequest{After: bootstrap.NextCursor, Limit: 5})
	if err != nil {
		t.Fatalf("Deltas() = %v", err)
	}
	if page.Revision != "11" || page.NextCursor == "" || len(page.Changes) != 5 {
		t.Fatalf("delta page = %#v, want five committed shapes and refreshed tail checkpoint", page)
	}
	for index, want := range []struct {
		kind            string
		message, thread bool
	}{
		{"upsert", true, true},
		{"membership_removed", false, false},
		{"tombstoned", true, false},
		{"epoch_reset", false, false},
		{"baseline_complete", false, false},
	} {
		got := page.Changes[index]
		if got.Kind != want.kind || (got.MessageID != nil) != want.message || (got.ThreadID != nil) != want.thread {
			t.Fatalf("delta %d = %#v, want %s message=%t thread=%t", index, got, want.kind, want.message, want.thread)
		}
	}
	if request := store.deltaRequests[1]; request.Base != 7 || request.Target != 0 || request.AfterRevision != 7 || request.AfterOrdinal != -1 || request.Limit != 6 {
		t.Fatalf("terminal tail request = %#v, want authenticated moving-tail baseline", request)
	}
}

func TestClientProjectionDeltaCursorBindsTargetScopeAccountLimitAndBoundary(t *testing.T) {
	first := clientPrincipal(t, "10000000-0000-4000-8000-000000000013")
	second := clientPrincipal(t, "10000000-0000-4000-8000-000000000014")
	logical := clientMailbox(t, 13)
	scope := []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}}
	store := &clientProjectionStoreFake{deltaPages: []projectionDeltaPage{
		{Head: 7, Scope: scope},
		{Head: 10, Scope: []projectionScope{{LogicalMailbox: clientMailbox(t, 14), ProviderMailboxID: "archive", ProviderEpoch: 1}}, Changes: []projectionDeltaChange{clientDeltaChange(logical, 9, 0, mail.ProjectionTombstoned, "two", "")}},
		{Head: 10, Scope: scope, Changes: []projectionDeltaChange{
			clientDeltaChange(logical, 8, 0, mail.ProjectionUpsert, "one", "thread-one"),
			clientDeltaChange(logical, 8, 1, mail.ProjectionMembershipRemoved, "", ""),
			clientDeltaChange(logical, 9, 0, mail.ProjectionTombstoned, "two", ""),
		}},
		// The current database head may advance after target=10; a frozen delta
		// continuation still returns its original target and remaining tuple.
		{Head: 10, Scope: scope, Changes: []projectionDeltaChange{clientDeltaChange(logical, 9, 0, mail.ProjectionTombstoned, "two", "")}},
	}}
	key := cursorKey(13)
	bootstrapService := newService(store, &clientProjectionSecretStore{key: key}, &clientAttachmentIssuer{})
	bootstrap, err := bootstrapService.Deltas(context.Background(), first, DeltaRequest{Limit: 2})
	if err != nil || bootstrap.NextCursor == "" || bootstrap.Revision != "7" {
		t.Fatalf("bootstrap Deltas() = %#v, %v; want reusable authenticated tail", bootstrap, err)
	}

	// A restart keeps the encrypted account cursor key, so the next service
	// instance must accept the tail token without reopening a decimal baseline.
	service := newService(store, &clientProjectionSecretStore{key: key}, &clientAttachmentIssuer{})
	before := len(store.deltaRequests)
	for _, request := range []struct {
		principal sessionauth.Principal
		request   DeltaRequest
	}{
		{second, DeltaRequest{After: bootstrap.NextCursor, Limit: 2}},
		{first, DeltaRequest{After: bootstrap.NextCursor, Limit: 1}},
	} {
		if _, err := service.Deltas(context.Background(), request.principal, request.request); ProblemCategory(err) != ProblemStaleCursor {
			t.Fatalf("substituted delta cursor = %v, want stale cursor", err)
		}
	}
	if len(store.deltaRequests) != before {
		t.Fatalf("account or limit substitution reached store %d times", len(store.deltaRequests)-before)
	}
	if _, err := service.Deltas(context.Background(), first, DeltaRequest{After: bootstrap.NextCursor, Limit: 2}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("scope-substituted delta cursor = %v, want stale cursor", err)
	}

	page, err := service.Deltas(context.Background(), first, DeltaRequest{After: bootstrap.NextCursor, Limit: 2})
	if err != nil || page.Revision != "10" || len(page.Changes) != 2 || page.NextCursor == "" {
		t.Fatalf("first Deltas() = %#v, %v; want frozen target cursor", page, err)
	}
	next, err := service.Deltas(context.Background(), first, DeltaRequest{After: page.NextCursor, Limit: 2})
	if err != nil || next.Revision != "10" || len(next.Changes) != 1 || next.NextCursor == "" {
		t.Fatalf("frozen-target continuation = %#v, %v; want refreshed tail", next, err)
	}
	request := store.deltaRequests[len(store.deltaRequests)-1]
	if request.Base != 7 || request.Target != 10 || request.AfterRevision != 8 || request.AfterOrdinal != 1 || request.Limit != 3 {
		t.Fatalf("delta continuation request = %#v, want base/target/last tuple/limit binding", request)
	}
}

func TestClientProjectionDeltasRejectUnauthenticatedBaselinesBeforeStore(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000021")
	store := &clientProjectionStoreFake{}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(21)}, &clientAttachmentIssuer{})

	for _, after := range []string{"7", "0", "07", "arbitrary-generic-cursor"} {
		t.Run(after, func(t *testing.T) {
			before := len(store.deltaRequests)
			if _, err := service.Deltas(context.Background(), principal, DeltaRequest{After: after, Limit: 1}); ProblemCategory(err) != ProblemStaleCursor {
				t.Fatalf("Deltas(%q) = %v, want stale cursor", after, err)
			}
			if len(store.deltaRequests) != before {
				t.Fatalf("Deltas(%q) reached store %d times", after, len(store.deltaRequests)-before)
			}
		})
	}
}

func TestClientProjectionDeltasMapRetentionToStaleCursor(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000010")
	store := &clientProjectionStoreFake{deltaErr: postgres.ErrProjectionStale}
	key := cursorKey(10)
	service := newService(store, &clientProjectionSecretStore{key: key}, &clientAttachmentIssuer{})
	after := clientDeltaContinuation(t, key, principal, nil, 1, 2, 1, 1, -1)
	if _, err := service.Deltas(context.Background(), principal, DeltaRequest{After: after, Limit: 1}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("retained-away delta = %v, want stale cursor", err)
	}
	if len(store.deltaRequests) != 1 {
		t.Fatalf("retained-away cursor reached store %d times, want one", len(store.deltaRequests))
	}
}

func TestClientProjectionDeltasMapsLostFrozenTargetToStaleCursor(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000019")
	store := &clientProjectionStoreFake{deltaErr: postgres.ErrProjectionStale}
	key := cursorKey(19)
	service := newService(store, &clientProjectionSecretStore{key: key}, &clientAttachmentIssuer{})
	after := clientDeltaContinuation(t, key, principal, nil, 1, 2, 1, 1, -1)
	if _, err := service.Deltas(context.Background(), principal, DeltaRequest{After: after, Limit: 1}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("lost frozen target delta = %v, want stale cursor", err)
	}
	if len(store.deltaRequests) != 1 {
		t.Fatalf("lost-target cursor reached store %d times, want one", len(store.deltaRequests))
	}
}

func TestClientProjectionDeltasRejectsMalformedDurableChangeShape(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000020")
	logical := clientMailbox(t, 20)
	store := &clientProjectionStoreFake{deltaPages: []projectionDeltaPage{{
		Head: 2, Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}},
		Changes: []projectionDeltaChange{{Revision: 2, Ordinal: 0, Change: mail.ProjectionChange{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, Kind: mail.ProjectionUpsert}}},
	}}}
	key := cursorKey(20)
	service := newService(store, &clientProjectionSecretStore{key: key}, &clientAttachmentIssuer{})
	scope := []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}}
	after := clientDeltaContinuation(t, key, principal, scope, 1, 2, 1, 1, -1)
	if _, err := service.Deltas(context.Background(), principal, DeltaRequest{After: after, Limit: 1}); ProblemCategory(err) != ProblemConflict {
		t.Fatalf("malformed durable upsert = %v, want conflict", err)
	}
}

func mustEncodeSnapshotPage(t *testing.T, page SnapshotPage) []byte {
	t.Helper()
	encoded, err := EncodeSnapshotPageV1(page)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func messageIDs(messages []Message) []string {
	result := make([]string, len(messages))
	for index, message := range messages {
		result[index] = message.ID
	}
	return result
}

func clientPrincipal(t *testing.T, account string) sessionauth.Principal {
	t.Helper()
	accountID, err := identity.ParseAccountID(account)
	if err != nil {
		t.Fatal(err)
	}
	clientID, err := identity.ParseDeviceID("11111111-1111-4111-8111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	nodeID, err := identity.ParseDeviceID("22222222-2222-4222-8222-222222222222")
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := identity.NewTrustEpoch(1)
	if err != nil {
		t.Fatal(err)
	}
	return sessionauth.Principal{AccountID: accountID, ClientID: clientID, NodeID: nodeID, TrustEpoch: epoch}
}

func clientMailbox(t *testing.T, fill byte) identity.LogicalMailboxID {
	t.Helper()
	raw := make([]byte, 32)
	for index := range raw {
		raw[index] = fill
	}
	mailbox, err := identity.NewLogicalMailboxID(raw)
	if err != nil {
		t.Fatal(err)
	}
	return mailbox
}

func clientProjectionMessage(id string, receivedAt time.Time, logical identity.LogicalMailboxID) projectionMessage {
	return projectionMessage{AttachmentOwner: logical, Message: mail.Message{
		ID: mail.MessageID(id), ThreadID: mail.ThreadID("thread-" + id), Sender: "sender@example.test", Recipients: []string{"recipient@example.test"}, Subject: "subject", ReceivedAt: receivedAt,
		InReplyTo: []string{}, References: []string{}, From: []mail.Address{{Mailbox: "sender@example.test"}}, ReplyTo: []mail.Address{}, To: []mail.Address{{Mailbox: "recipient@example.test"}}, CC: []mail.Address{}, BCC: []mail.Address{},
		TextBody: mail.BodyValue{State: mail.BodyComplete, Value: "text"}, HTMLBody: mail.BodyValue{State: mail.BodyAbsent}, Attachments: []mail.Attachment{},
	}}
}

func clientDeltaChange(logical identity.LogicalMailboxID, revision uint64, ordinal int, kind mail.ProjectionChangeKind, messageID, threadID string) projectionDeltaChange {
	change := mail.ProjectionChange{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, Kind: kind}
	if messageID != "" {
		change.MessageID = mail.MessageID(messageID)
	}
	if threadID != "" {
		change.ThreadID = mail.ThreadID(threadID)
	}
	return projectionDeltaChange{Revision: revision, Ordinal: ordinal, Change: change}
}

func clientDeltaContinuation(t *testing.T, key []byte, principal sessionauth.Principal, scope []projectionScope, base, target uint64, limit uint16, afterRevision uint64, afterOrdinal int) string {
	t.Helper()
	if len(key) != 32 {
		t.Fatalf("cursor key length = %d, want 32", len(key))
	}
	var stableKey [32]byte
	copy(stableKey[:], key)
	accountHash := projectionDigest(stableKey, "account", []byte(principal.AccountID.String()))
	scopeHash := projectionScopeDigest(stableKey, scope, 0)
	cursor, err := encodeDeltaCursor(stableKey, deltaCursor{accountHash: accountHash, scopeHash: scopeHash, base: base, target: target, limit: limit, afterRevision: afterRevision, afterOrdinal: afterOrdinal})
	if err != nil {
		t.Fatal(err)
	}
	return cursor
}

func cursorKey(seed byte) []byte {
	key := make([]byte, 32)
	key[0] = seed
	return key
}

type clientProjectionStoreFake struct {
	snapshot         projectionSnapshotPage
	snapshotErr      error
	snapshotCalls    int
	snapshotRequests []projectionSnapshotRequest
	deltaPages       []projectionDeltaPage
	deltaErr         error
	deltaRequests    []projectionDeltaRequest
	messages         map[string]projectionMessage
	readErr          error
	primary          identity.LogicalMailboxID
	primaryFound     bool
	primaryErr       error
}

func (store *clientProjectionStoreFake) PrimaryLogicalMailbox(context.Context, identity.AccountID) (identity.LogicalMailboxID, bool, error) {
	return store.primary, store.primaryFound, store.primaryErr
}

func (store *clientProjectionStoreFake) Snapshot(_ context.Context, _ identity.AccountID, request projectionSnapshotRequest) (projectionSnapshotPage, error) {
	store.snapshotCalls++
	store.snapshotRequests = append(store.snapshotRequests, request)
	if store.snapshotErr != nil {
		return projectionSnapshotPage{}, store.snapshotErr
	}
	page := store.snapshot
	if request.After != nil {
		filtered := page.Messages[:0]
		for _, message := range page.Messages {
			if message.Message.ReceivedAt.Before(request.After.ReceivedAt) || message.Message.ReceivedAt.Equal(request.After.ReceivedAt) && string(message.Message.ID) > string(request.After.MessageID) {
				filtered = append(filtered, message)
			}
		}
		page.Messages = filtered
	}
	if len(page.Messages) > request.Limit {
		page.Messages = page.Messages[:request.Limit]
	}
	return page, nil
}

func (store *clientProjectionStoreFake) Deltas(_ context.Context, _ identity.AccountID, request projectionDeltaRequest) (projectionDeltaPage, error) {
	store.deltaRequests = append(store.deltaRequests, request)
	if store.deltaErr != nil {
		return projectionDeltaPage{}, store.deltaErr
	}
	if len(store.deltaPages) == 0 {
		return projectionDeltaPage{}, errors.New("unexpected delta query")
	}
	page := store.deltaPages[0]
	store.deltaPages = store.deltaPages[1:]
	if len(page.Changes) > request.Limit {
		page.Changes = page.Changes[:request.Limit]
	}
	return page, nil
}

func (store *clientProjectionStoreFake) ReadMessages(ctx context.Context, account identity.AccountID, ids []mail.MessageID) ([]projectionMessage, error) {
	messages := make([]projectionMessage, 0, len(ids))
	for _, id := range ids {
		message, err := store.ReadMessage(ctx, account, id)
		if err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	return messages, nil
}

func (store *clientProjectionStoreFake) ReadMessage(_ context.Context, account identity.AccountID, id mail.MessageID) (projectionMessage, error) {
	if store.readErr != nil {
		return projectionMessage{}, store.readErr
	}
	message, ok := store.messages[account.String()+"/"+string(id)]
	if !ok {
		return projectionMessage{}, mail.ErrNotFound
	}
	return message, nil
}

type clientProjectionSecretStore struct{ key []byte }

// Get answers every kind with key; the attachment wrap root takes it as its
// generation 1 (u64be(1) ‖ key).
func (store *clientProjectionSecretStore) Get(_ context.Context, ref secrets.SecretRef) ([]byte, error) {
	if ref.Kind() == secrets.SecretKindAttachmentBlobWrapRoot {
		return append([]byte{0, 0, 0, 0, 0, 0, 0, 1}, store.key...), nil
	}
	return append([]byte(nil), store.key...), nil
}
func (*clientProjectionSecretStore) Put(context.Context, secrets.SecretRef, []byte) error {
	return errors.New("not used")
}
func (*clientProjectionSecretStore) Delete(context.Context, secrets.SecretRef) error {
	return errors.New("not used")
}
func (*clientProjectionSecretStore) Rotate(context.Context, secrets.KeyVersion) error {
	return errors.New("not used")
}

type clientAttachmentIssuer struct {
	prefix    string
	calls     int
	account   identity.AccountID
	owner     identity.LogicalMailboxID
	messageID mail.MessageID
	partID    string
}

func (issuer *clientAttachmentIssuer) Issue(_ context.Context, account identity.AccountID, owner identity.LogicalMailboxID, messageID mail.MessageID, descriptor mail.Attachment) (string, error) {
	issuer.calls++
	issuer.account, issuer.owner, issuer.messageID, issuer.partID = account, owner, messageID, descriptor.PartID
	prefix := issuer.prefix
	if prefix == "" {
		prefix = "opaque-attachment-"
	}
	return prefix + "1", nil
}

func (*clientAttachmentIssuer) Open(context.Context, identity.AccountID, string) (attachment.OpenedCapability, error) {
	return attachment.OpenedCapability{}, attachment.ErrNotFound
}

// snapshotSizer answers exactly as snapshotFits on the page it has grown.
func TestSnapshotSizerMatchesSnapshotFits(t *testing.T) {
	logical := clientMailbox(t, 21)
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000021")
	service := newService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(21)}, &clientAttachmentIssuer{})
	when := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	var messages []Message
	for index := range 64 {
		item := clientProjectionMessage("message-"+strconv.Itoa(index), when.Add(-time.Duration(index)*time.Second), logical)
		// Bodies from tiny to large, so the page fills up partway through.
		item.Message.TextBody.Value = strings.Repeat("b", (index*7919)%(maxCanonicalFamilyBytes/12))
		message, err := service.mapMessage(context.Background(), principal.AccountID, item)
		if err != nil {
			t.Fatal(err)
		}
		messages = append(messages, message)
	}
	sizer := newSnapshotSizer("9")
	var page []Message
	refused := false
	for _, message := range messages {
		candidate := append(append([]Message(nil), page...), message)
		want := snapshotFits(SnapshotPage{Messages: candidate, Revision: "9"})
		if got := sizer.add(message); got != want {
			t.Fatalf("after %d messages, sizer.add = %t, snapshotFits = %t", len(page), got, want)
		}
		if !want {
			refused = true
			break
		}
		page = candidate
	}
	if !refused {
		t.Fatal("the page never filled up; the test needs larger bodies")
	}
}

// NA-2: the per-account snapshot is the bootstrap of a client that took a delta cursor first and replays the deltas
// afterwards, so a commit between two pages must not restart it: a large mailbox on an active account never finished
// otherwise. The legacy snapshot has no such replay and stays bound to the head. A changed scope is stale on both.
func TestAccountSnapshotContinuationSurvivesACommit(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000015")
	logical := clientMailbox(t, 15)
	store := &clientProjectionStoreFake{snapshot: projectionSnapshotPage{
		Head:  7,
		Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}},
		Messages: []projectionMessage{
			clientProjectionMessage("first", time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC), logical),
			clientProjectionMessage("second", time.Date(2026, 8, 15, 11, 0, 0, 0, time.UTC), logical),
		},
	}}
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(15)}, &clientAttachmentIssuer{})
	page, err := service.AccountSnapshot(context.Background(), principal, AccountSnapshotRequest{Limit: 1, LogicalMailboxID: logical})
	if err != nil || page.NextCursor == "" {
		t.Fatalf("AccountSnapshot(first) = %#v, %v", page, err)
	}
	store.snapshot.Head++
	if _, err := service.AccountSnapshot(context.Background(), principal, AccountSnapshotRequest{After: page.NextCursor, Limit: 1, LogicalMailboxID: logical}); err != nil {
		t.Fatalf("continuation after a commit = %v, want the next page", err)
	}
	if got := store.snapshotRequests[len(store.snapshotRequests)-1].ExpectedHead; got != 0 {
		t.Fatalf("the account continuation asked the store for head %d", got)
	}
	store.snapshot.Scope = append(store.snapshot.Scope, projectionScope{LogicalMailbox: logical, ProviderMailboxID: "archive", ProviderEpoch: 1})
	if _, err := service.AccountSnapshot(context.Background(), principal, AccountSnapshotRequest{After: page.NextCursor, Limit: 1, LogicalMailboxID: logical}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("changed scope continuation = %v, want stale cursor", err)
	}
}

// NA-3: a cursor is bound to the database's restore generation. After a restore the same revision numbers name
// other changes, so a cursor from before it reads stale and its device mirrors again. A database never restored
// (generation 0) binds nothing extra, so the cursors devices already hold keep working.
func TestClientProjectionCursorsGoStaleAfterARestore(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000016")
	logical := clientMailbox(t, 16)
	scope := []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}}
	key := cursorKey(16)
	var digestKey [sha256.Size]byte
	copy(digestKey[:], key)
	if projectionScopeDigest(digestKey, scope, 0) == projectionScopeDigest(digestKey, scope, 1) || projectionScopeDigest(digestKey, scope, 1) == projectionScopeDigest(digestKey, scope, 2) {
		t.Fatal("the restore generation is not part of the scope digest")
	}
	store := &clientProjectionStoreFake{snapshot: projectionSnapshotPage{
		Head: 7, Scope: scope,
		Messages: []projectionMessage{
			clientProjectionMessage("first", time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC), logical),
			clientProjectionMessage("second", time.Date(2026, 8, 15, 11, 0, 0, 0, time.UTC), logical),
		},
	}}
	service := newService(store, &clientProjectionSecretStore{key: key}, &clientAttachmentIssuer{})
	page, err := service.AccountSnapshot(context.Background(), principal, AccountSnapshotRequest{Limit: 1, LogicalMailboxID: logical})
	if err != nil || page.NextCursor == "" {
		t.Fatalf("AccountSnapshot(first) = %#v, %v", page, err)
	}
	if _, err := service.AccountSnapshot(context.Background(), principal, AccountSnapshotRequest{After: page.NextCursor, Limit: 1, LogicalMailboxID: logical}); err != nil {
		t.Fatalf("continuation without a restore = %v", err)
	}
	store.snapshot.RestoreGeneration = 1
	if _, err := service.AccountSnapshot(context.Background(), principal, AccountSnapshotRequest{After: page.NextCursor, Limit: 1, LogicalMailboxID: logical}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("continuation after a restore = %v, want stale cursor", err)
	}
}
