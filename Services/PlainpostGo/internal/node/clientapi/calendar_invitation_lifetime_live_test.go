package clientapi

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

// invitationLifetime drives the production invitation ingress, reconciler and
// response admission over a live repository. Only the provider and SMTP are
// synthetic boundaries (calendarLiveFixture).
type invitationLifetime struct {
	*calendarLiveFixture
	principal sessionauth.Principal
	revision  uint64
	cursor    string
	ingress   *CalendarRuntime
}

func newInvitationLifetime(t *testing.T, ics string, day int) *invitationLifetime {
	t.Helper()
	f := newCalendarLiveFixture(t, "me@example.test", ics, day)
	ctx := context.Background()
	// A real generic mailbox assignment: its provider identity is the verified
	// recipient alias for invitation provenance.
	profile := provider.GenericProfile{IMAP: provider.Endpoint{Host: "imap.calendar.test", Port: 993, Security: provider.TransportImplicitTLS}, SMTP: provider.Endpoint{Host: "smtp.calendar.test", Port: 587, Security: provider.TransportSTARTTLS}, Authentication: provider.AuthenticationPassword, SentPolicy: provider.SentProviderManaged, ProviderIdentity: "me@example.test"}
	config := provider.SessionConfig{Account: f.account, Logical: f.conn.SendingMailbox, Provider: provider.ProviderGeneric, IMAPUsername: "me@example.test", SMTPUsername: "me@example.test", Generic: &profile}
	if err := f.repo.EnsureGenericProviderSession(ctx, f.account, f.conn.SendingMailbox, "DRAFTS", 1, config); err != nil {
		t.Fatalf("seed mailbox assignment: %v", err)
	}
	// Production-assembled invitation read and reconciler over the same store.
	production := NewCalendarRuntime(f.repo, f.repo, nil, CalendarOAuthConfig{})
	if production.Invitations == nil || production.Reconciler == nil {
		t.Fatal("production invitation owners were not assembled")
	}
	f.runtime.Invitations = production.Invitations
	f.runtime.Reconciler = production.Reconciler
	principal := clientAPIHTTPPrincipalForPolicy()
	principal.AccountID = f.account
	return &invitationLifetime{calendarLiveFixture: f, principal: principal, ingress: production}
}

// deliver commits one received message through the projection path, with its
// calendar part captured by the production MIME classifier.
func (l *invitationLifetime) deliver(t *testing.T, messageID, from, to, ics string) {
	t.Helper()
	raw := "From: <" + from + ">\r\nTo: <" + to + ">\r\nSubject: Invitation\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=invite\r\n\r\n--invite\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nYou are invited.\r\n--invite\r\nContent-Type: text/calendar; charset=utf-8; method=REQUEST\r\n\r\n" + ics + "\r\n--invite--\r\n"
	normalized, err := provider.NormalizeMIMEMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := provider.DecodeCalendarParts(strings.NewReader(raw))
	if err != nil || len(decoded) != 1 || len(normalized.CalendarParts) != 1 {
		t.Fatalf("invitation MIME parts = %d/%d %v", len(decoded), len(normalized.CalendarParts), err)
	}
	part := mail.CalendarPart{Path: normalized.CalendarParts[0].Path, Method: normalized.CalendarParts[0].Method, ContentType: normalized.CalendarParts[0].ContentType, Bytes: decoded[0].Bytes}
	l.revision++
	cursor := fmt.Sprintf("invite-c%d", l.revision)
	box := l.conn.SendingMailbox
	delta := mail.ProviderDelta{LogicalMailbox: box, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, ExpectedCursor: l.cursor, ExpectedRevision: l.revision - 1, Revision: l.revision, Cursor: cursor,
		Messages:    []mail.Message{{ID: mail.MessageID(messageID), ThreadID: mail.ThreadID("thread-" + messageID), From: []mail.Address{{Mailbox: from}}, To: []mail.Address{{Mailbox: to}}, Subject: "Invitation", ReceivedAt: time.Now(), CalendarParts: []mail.CalendarPart{part}}},
		Memberships: []mail.Membership{{LogicalMailbox: box, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: strconv.FormatUint(l.revision, 10), MessageID: mail.MessageID(messageID)}},
	}
	if _, err := l.repo.CommitProjectionDelta(context.Background(), l.account, delta); err != nil {
		t.Fatalf("commit invitation message: %v", err)
	}
	l.cursor = cursor
}

func (l *invitationLifetime) read(t *testing.T, messageID string) []CalendarInvitation {
	t.Helper()
	result, err := l.service.CalendarInvitations(context.Background(), l.principal, CalendarInvitationReadRequest{MessageIDs: []string{messageID}})
	if err != nil {
		t.Fatalf("invitation read: %v", err)
	}
	return result.Invitations
}

// A production invitation (no authenticated organizer verdict) must stay
// actionable across the whole worker lifetime, including reconciler ticks,
// and a response must be admitted and delivered.
func TestCalendarLiveInvitationStaysActionableAcrossReconcilerLifetime(t *testing.T) {
	l := newInvitationLifetime(t, responseICS, 14)
	ctx := context.Background()
	l.deliver(t, "lifetime-message", "host@example.test", "me@example.test", strings.Replace(responseICS, "VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:REQUEST\r\n", 1))
	first := l.read(t, "lifetime-message")
	if len(first) != 1 || first[0].State != "actionable" {
		t.Fatalf("ingested invitation = %+v", first)
	}
	// Several reconciler ticks, as the 30 s production loop would run them.
	for i := 0; i < 3; i++ {
		if err := l.ingress.Reconciler.RunOnce(ctx, l.account); err != nil {
			t.Fatalf("reconciler tick %d: %v", i, err)
		}
	}
	after := l.read(t, "lifetime-message")
	if len(after) != 1 || after[0].State != "actionable" {
		t.Fatalf("invitation after reconciler ticks = %+v", after)
	}
	inv := after[0]
	status := calendar.Participation("accepted")
	q := calendar.Command{OperationID: "lifetime-op", Connection: l.conn.ID, Generation: l.conn.Generation, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: &status}
	admitted, err := l.service.SubmitCalendar(ctx, l.principal, CalendarCommandRequest{Command: q})
	if err != nil || admitted.Receipt.Calendar != "pending" {
		t.Fatalf("response admission = %+v, %v", admitted, err)
	}
	sender := &calendarLiveMail{}
	for i := 0; i < 3; i++ {
		if err := l.worker(sender, time.Now().Add(time.Duration(i)*time.Hour)).RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if err := l.ingress.Reconciler.RunOnce(ctx, l.account); err != nil {
			t.Fatal(err)
		}
	}
	op, err := l.repo.Operation(ctx, l.account, q.OperationID)
	if err != nil || op.Receipt.Calendar != "confirmed" || op.Receipt.Delivery != "confirmed" || len(sender.messages) != 1 {
		t.Fatalf("delivered receipt = %+v, %v, mail=%d", op.Receipt, err, len(sender.messages))
	}
}

func manyInvitationsICS(uid string, masters bool, count int) string {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nMETHOD:REQUEST\r\n")
	event := func(id, extra string, day int) {
		start := time.Date(2026, 9, 14, 9, 0, 0, 0, time.UTC).AddDate(0, 0, day)
		fmt.Fprintf(&b, "BEGIN:VEVENT\r\nUID:%s\r\nDTSTAMP:20260913T120000Z\r\n%sDTSTART:%s\r\nDTEND:%s\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:me@example.test\r\nSUMMARY:Bound %s\r\nEND:VEVENT\r\n", id, extra, start.Format("20060102T150405Z"), start.Add(time.Hour).Format("20060102T150405Z"), id)
	}
	if masters {
		event(uid, "RRULE:FREQ=DAILY;COUNT=400\r\n", 0)
		for i := 1; i <= count; i++ {
			rid := time.Date(2026, 9, 14, 9, 0, 0, 0, time.UTC).AddDate(0, 0, i)
			event(uid, "RECURRENCE-ID:"+rid.Format("20060102T150405Z")+"\r\n", i)
		}
	} else {
		for i := 0; i < count; i++ {
			event(fmt.Sprintf("%s-%03d", uid, i), "", i)
		}
	}
	b.WriteString("END:VCALENDAR\r\n")
	return b.String()
}

// A recurring invitation with many exceptions is one series invitation, and a
// message with more individually actionable invitations than a read carries
// yields one bounded invitation_limit entry instead of failing the thread.
func TestCalendarLiveInvitationReadGroupsSeriesAndBoundsLargeMessages(t *testing.T) {
	l := newInvitationLifetime(t, responseICS, 0)
	l.deliver(t, "series-exceptions", "host@example.test", "me@example.test", manyInvitationsICS("series-with-exceptions", true, 300))
	l.deliver(t, "at-bound", "host@example.test", "me@example.test", manyInvitationsICS("bound", false, 200))
	l.deliver(t, "over-bound", "host@example.test", "me@example.test", manyInvitationsICS("over", false, 250))
	series := l.read(t, "series-exceptions")
	if len(series) != 1 || series[0].RecurrenceID != "" || series[0].State != "actionable" {
		t.Fatalf("series with exceptions = %d invitations (first %+v)", len(series), series)
	}
	bound := l.read(t, "at-bound")
	if len(bound) != 200 {
		t.Fatalf("message at the bound returned %d invitations", len(bound))
	}
	encode := func(label string, ids []string) CalendarInvitationReadResult {
		t.Helper()
		result, err := l.service.CalendarInvitations(context.Background(), l.principal, CalendarInvitationReadRequest{MessageIDs: ids})
		if err != nil {
			t.Fatalf("%s read failed: %v", label, err)
		}
		raw, err := encodeCalendarFamily("invitation-read-result", result)
		if err != nil || len(raw) > 1<<20 {
			t.Fatalf("%s read does not fit the response: %d bytes, %v", label, len(raw), err)
		}
		return result
	}
	if got := encode("at bound", []string{"at-bound"}); len(got.Invitations) != 200 {
		t.Fatalf("encoded bound read = %d", len(got.Invitations))
	}
	over := encode("over bound", []string{"over-bound"})
	if len(over.Invitations) != 1 || over.Invitations[0].State != "informational" || over.Invitations[0].Revision != "invitation_limit" {
		t.Fatalf("over-bound message = %+v", over.Invitations)
	}
	thread := encode("thread", []string{"series-exceptions", "at-bound", "over-bound"})
	if len(thread.Invitations) > 200 || len(thread.Invitations) < 3 {
		t.Fatalf("thread read returned %d invitations", len(thread.Invitations))
	}
}

// A response whose delivery was confirmed survives disconnect as a scrubbed
// receipt; the same response after reconnecting (new connection UUID) replays
// that receipt and never sends a second time.
func TestCalendarLiveDisconnectKeepsDeliveredResponseAndPreventsResend(t *testing.T) {
	l := newInvitationLifetime(t, responseICS, 14)
	ctx := context.Background()
	l.deliver(t, "resend-message", "host@example.test", "me@example.test", strings.Replace(responseICS, "VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:REQUEST\r\n", 1))
	invitations := l.read(t, "resend-message")
	if len(invitations) != 1 || invitations[0].State != "actionable" {
		t.Fatalf("invitation = %+v", invitations)
	}
	inv := invitations[0]
	status := calendar.Participation("accepted")
	first := calendar.Command{OperationID: "before-disconnect", Connection: l.conn.ID, Generation: 1, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: &status}
	if _, err := l.service.SubmitCalendar(ctx, l.principal, CalendarCommandRequest{Command: first}); err != nil {
		t.Fatal(err)
	}
	sender := &calendarLiveMail{}
	for i := 0; i < 2; i++ {
		if err := l.worker(sender, time.Now().Add(time.Duration(i)*time.Hour)).RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	delivered, err := l.repo.Operation(ctx, l.account, first.OperationID)
	if err != nil || delivered.Receipt.Delivery != "confirmed" || len(sender.messages) != 1 {
		t.Fatalf("delivered = %+v, %v, mail=%d", delivered.Receipt, err, len(sender.messages))
	}
	if err := l.repo.Disconnect(ctx, l.account, l.conn.ID, 1); err != nil {
		t.Fatal(err)
	}
	retained, err := l.repo.Operation(ctx, l.account, first.OperationID)
	if err != nil || retained.Receipt != delivered.Receipt {
		t.Fatalf("delivered receipt lost on disconnect: %+v, %v", retained.Receipt, err)
	}
	if retained.Frozen == nil || len(retained.Frozen.Mail.MIME) != 0 || len(retained.Frozen.Prepared.Data) != 0 || len(retained.Frozen.Source.Data) != 0 {
		t.Fatal("retained receipt kept frozen provider payload or MIME")
	}
	// Reconnect: a new connection UUID over the same calendar and identity.
	next := l.conn
	next.ID, next.Generation = "10000000-0000-4000-8000-000000000092", 1
	col := calendar.Collection{ID: "response-cal-2", Connection: next.ID, ProviderID: l.col.ProviderID, Writable: true}
	if err := l.repo.PutConnection(ctx, next, 0); err != nil {
		t.Fatal(err)
	}
	if err := l.repo.PutCollections(ctx, l.account, next.ID, 1, []calendar.Collection{col}); err != nil {
		t.Fatal(err)
	}
	source := l.provider.resources[l.source.ProviderID]
	source.Connection, source.Calendar = next.ID, col.ID
	if err := l.repo.PublishProjection(ctx, l.account, next.ID, 1, col.ID, "", &calendar.Batch{Complete: true, Resources: []calendar.Resource{source}, Checkpoint: "reconnected"}, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	again := first
	again.OperationID, again.Connection = "after-reconnect", next.ID
	result, err := l.service.SubmitCalendar(ctx, l.principal, CalendarCommandRequest{Command: again})
	if err != nil || result.Receipt.OperationID != first.OperationID || result.Receipt.Delivery != "confirmed" {
		t.Fatalf("same response after reconnect = %+v, %v", result.Receipt, err)
	}
	for i := 2; i < 5; i++ {
		if err := l.worker(sender, time.Now().Add(time.Duration(i)*time.Hour)).RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(sender.messages) != 1 {
		t.Fatalf("response sent %d times across reconnect", len(sender.messages))
	}
}
