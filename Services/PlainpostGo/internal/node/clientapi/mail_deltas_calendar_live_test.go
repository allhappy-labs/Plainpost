package clientapi

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// outlookInlineInvitationMIME is an invitation as Outlook sends it: the
// calendar is the third alternative of the body, with no attachment and no
// .ics file name.
const outlookInlineInvitationMIME = "MIME-Version: 1.0\r\n" +
	"Content-Type: multipart/alternative; boundary=\"alt\"\r\n\r\n" +
	"--alt\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nPlanning\r\n" +
	"--alt\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Planning</p>\r\n" +
	"--alt\r\nContent-Type: text/calendar; charset=utf-8; method=REQUEST\r\n\r\nBEGIN:VCALENDAR\r\nMETHOD:REQUEST\r\nEND:VCALENDAR\r\n" +
	"--alt--\r\n"

// attachedInvitationMIME carries its calendar as an .ics attachment.
const attachedInvitationMIME = "MIME-Version: 1.0\r\n" +
	"Content-Type: multipart/mixed; boundary=\"mix\"\r\n\r\n" +
	"--mix\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nSee the invitation\r\n" +
	"--mix\r\nContent-Type: text/calendar; method=REQUEST; name=\"invite.ics\"\r\nContent-Disposition: attachment; filename=\"invite.ics\"\r\n\r\nBEGIN:VCALENDAR\r\nMETHOD:REQUEST\r\nEND:VCALENDAR\r\n" +
	"--mix--\r\n"

// normalizedCalendarParts is what the Node's ingest records for raw: the
// provider classifier's calendar descriptors and its attachment count.
func normalizedCalendarParts(t *testing.T, raw string) ([]mail.CalendarPart, int) {
	t.Helper()
	normalized, err := provider.NormalizeMIMEMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	parts := make([]mail.CalendarPart, 0, len(normalized.CalendarParts))
	for _, part := range normalized.CalendarParts {
		parts = append(parts, mail.CalendarPart{Path: part.Path, Method: part.Method, ContentType: part.ContentType})
	}
	return parts, len(normalized.Parts)
}

func commitLiveCalendarMailModeMessage(t *testing.T, repository *postgres.Repository, account identity.AccountID, logical identity.LogicalMailboxID, id string, parts []mail.CalendarPart) {
	t.Helper()
	ctx := context.Background()
	checkpoint, err := repository.LoadMailboxCheckpoint(ctx, account, logical, "DRAFTS")
	if err != nil {
		t.Fatal(err)
	}
	delta := liveClientProjectionDelta(logical, id, "thread-"+id, "raw-"+id, "mailmode "+id, checkpoint.Revision)
	delta.ExpectedCursor, delta.Cursor = checkpoint.Cursor, checkpoint.Cursor+"+"+id
	delta.BaselineComplete = true
	delta.Messages[0].Attachments = nil
	delta.Messages[0].CalendarParts = parts
	delta.Messages[0].ReceivedAt = time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	if _, err := repository.CommitProjectionDelta(ctx, account, delta); err != nil {
		t.Fatal(err)
	}
}

// TestMailModeLiveDeltasMarkCalendarMail: with calendarFlags, the mail delta
// page marks the upsert of an inline (Outlook) invitation and of an attached
// one, never plain mail; without it, or on the legacy route, nothing is marked.
func TestMailModeLiveDeltasMarkCalendarMail(t *testing.T) {
	inline, inlineAttachments := normalizedCalendarParts(t, outlookInlineInvitationMIME)
	if len(inline) != 1 || inlineAttachments != 0 {
		t.Fatalf("inline invitation = %d calendar parts, %d attachments; want 1 and none", len(inline), inlineAttachments)
	}
	attached, attachedAttachments := normalizedCalendarParts(t, attachedInvitationMIME)
	if len(attached) != 1 || attachedAttachments != 1 {
		t.Fatalf("attached invitation = %d calendar parts, %d attachments; want 1 and 1", len(attached), attachedAttachments)
	}

	repository, account, primary := liveClientMutationRepository(t)
	ctx := context.Background()
	principal := mutationVerifierPrincipal(t)
	if err := repository.EnsureGenericProviderSession(ctx, account, primary, "DRAFTS", 1, liveMailModeGenericConfig(account, primary, "ada@example.test")); err != nil {
		t.Fatal(err)
	}
	commitLiveCalendarMailModeMessage(t, repository, account, primary, "baseline", nil)
	secretStore := &clientProjectionSecretStore{key: cursorKey(95)}
	service := newServiceWithSearches(postgresProjectionStore{repository: repository}, secretStore, &clientAttachmentIssuer{}, nil)
	service.calendarMail = repository

	tail, err := service.AllAccountDeltas(ctx, principal, DeltaRequest{Limit: 10, CalendarFlags: true})
	if err != nil {
		t.Fatal(err)
	}
	commitLiveCalendarMailModeMessage(t, repository, account, primary, "invite-inline", inline)
	commitLiveCalendarMailModeMessage(t, repository, account, primary, "invite-attached", attached)
	commitLiveCalendarMailModeMessage(t, repository, account, primary, "plain", nil)

	marked := func(page MailDeltaPage) string {
		var out []string
		for _, change := range page.Changes {
			if change.Kind == "upsert" && change.MessageID != nil {
				out = append(out, *change.MessageID+"="+map[bool]string{true: "calendar", false: "-"}[change.HasCalendarPart])
			} else if change.HasCalendarPart {
				out = append(out, change.Kind+"=calendar")
			}
		}
		return strings.Join(out, ",")
	}
	flagged, err := service.AllAccountDeltas(ctx, principal, DeltaRequest{After: tail.NextCursor, Limit: 10, CalendarFlags: true})
	if got := marked(flagged); err != nil || got != "invite-inline=calendar,invite-attached=calendar,plain=-" {
		t.Fatalf("calendarFlags page = %q, %v", got, err)
	}
	if _, err := EncodeMailDeltaPageV1(flagged); err != nil {
		t.Fatalf("the marked page is not a wire page: %v", err)
	}
	unflagged, err := service.AllAccountDeltas(ctx, principal, DeltaRequest{After: tail.NextCursor, Limit: 10})
	if got := marked(unflagged); err != nil || got != "invite-inline=-,invite-attached=-,plain=-" {
		t.Fatalf("page without calendarFlags = %q, %v; want nothing marked", got, err)
	}
	if _, err := service.Deltas(ctx, principal, DeltaRequest{Limit: 10, CalendarFlags: true}); ProblemCategory(err) != ProblemInvalidRequest {
		t.Fatalf("legacy deltas with calendarFlags = %v, want invalid_request", err)
	}
	service.calendarMail = nil
	if _, err := service.AllAccountDeltas(ctx, principal, DeltaRequest{After: tail.NextCursor, Limit: 10, CalendarFlags: true}); ProblemCategory(err) != ProblemInvalidRequest {
		t.Fatalf("calendarFlags without a reader = %v, want invalid_request", err)
	}
}
