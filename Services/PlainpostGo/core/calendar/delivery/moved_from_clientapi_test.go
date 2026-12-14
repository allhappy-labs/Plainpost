package delivery

// Moved from internal/node/clientapi by P7-x2 with the code they test; names
// and assertions unchanged.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"mime"
	netmail "net/mail"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/admission"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/core/limit"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const responseICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:u\r\nDTSTAMP:20260913T120000Z\r\nSEQUENCE:4\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:me@example.test\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:guest@example.test\r\nSUMMARY:Original\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

const recurringResponseICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:series\r\nDTSTAMP:20260913T120000Z\r\nSEQUENCE:2\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nRRULE:FREQ=DAILY;COUNT=3\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:me@example.test\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:guest@example.test\r\nSUMMARY:Standup été\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func calendarMIMEBody(t *testing.T, mime []byte) []byte {
	t.Helper()
	header, body, ok := bytes.Cut(mime, []byte("\r\n\r\n"))
	if !ok || !bytes.Contains(header, []byte("Content-Type: text/calendar; charset=utf-8; method=")) || !bytes.HasPrefix(header, []byte("Date: ")) && !bytes.Contains(header, []byte("\r\nDate: ")) {
		t.Fatalf("not an RFC 6047 calendar entity: %q", header)
	}
	if bytes.Contains(header, []byte("Content-Transfer-Encoding: base64")) {
		decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(string(body), "\r\n", ""))
		if err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	return body
}

func TestCalendarResponseCodecFreezesReplyAndOrganizerRequest(t *testing.T) {
	r := calendar.Resource{Kind: "caldav", Data: []byte(responseICS)}
	inv := calendar.Invitation{UID: "u", Organizer: "host@example.test", AttendeeAddress: "me@example.test", Sequence: 4}
	if err := InspectResponse(r, inv); err != nil {
		t.Fatal(err)
	}
	prepared, m, e := PrepareReply(r, inv, "accepted")
	if e != nil || m.From != "me@example.test" || len(m.To) != 1 || m.To[0] != "host@example.test" || !strings.Contains(string(prepared.Data), "PARTSTAT=ACCEPTED:mailto:me@example.test") || !strings.Contains(string(prepared.Data), "PARTSTAT=ACCEPTED:mailto:guest@example.test") {
		t.Fatal(string(prepared.Data), m, e)
	}
	reply := calendarMIMEBody(t, m.MIME)
	if !bytes.Contains(m.MIME, []byte("method=REPLY")) || !bytes.Contains(reply, []byte("METHOD:REPLY")) || !bytes.Contains(reply, []byte("UID:u")) || !bytes.Contains(reply, []byte("SEQUENCE:4")) || bytes.Contains(reply, []byte("guest@example.test")) || !bytes.Contains(reply, []byte("ORGANIZER:mailto:host@example.test")) {
		t.Fatal("reply identity lost", string(reply))
	}
	edited, e := admission.PrepareEdit(r, "", "series", calendar.Edit{Title: "Changed"})
	if e != nil {
		t.Fatal(e)
	}
	request, e := PrepareUpdate(r, edited)
	body := calendarMIMEBody(t, request.MIME)
	if e != nil || request.From != "host@example.test" || strings.Join(request.To, ",") != "me@example.test,guest@example.test" || !bytes.Contains(body, []byte("METHOD:REQUEST")) || !bytes.Contains(body, []byte("SEQUENCE:5")) || !bytes.Contains(body, []byte("ORGANIZER:mailto:host@example.test")) {
		t.Fatal(request, e)
	}
	// Attendee changes and organizer replacement are not ordinary updates.
	foreign := calendar.Resource{Kind: "caldav", Data: []byte(strings.Replace(string(edited.Data), "host@example.test", "intruder@example.test", 1))}
	if _, e := PrepareUpdate(r, foreign); e == nil {
		t.Fatal("organizer identity replaced by update")
	}
	if _, e := PrepareUpdate(r, r); e == nil {
		t.Fatal("update without SEQUENCE increment froze a REQUEST")
	}
}

func TestCalendarResponseReplyPreservesOriginalOccurrence(t *testing.T) {
	r := calendar.Resource{Kind: "caldav", Data: []byte(recurringResponseICS)}
	inv := calendar.Invitation{UID: "series", Organizer: "host@example.test", AttendeeAddress: "me@example.test", RecurrenceID: "20260915T090000Z", Sequence: 2}
	prepared, m, err := PrepareReply(r, inv, "tentative")
	if err != nil {
		t.Fatal(err)
	}
	reply := calendarMIMEBody(t, m.MIME)
	if !bytes.Contains(m.MIME, []byte("Content-Transfer-Encoding: base64")) || !bytes.Contains(reply, []byte("RECURRENCE-ID:20260915T090000Z")) || !bytes.Contains(reply, []byte("SEQUENCE:2")) || bytes.Contains(reply, []byte("RRULE")) || bytes.Contains(reply, []byte("guest@example.test")) {
		t.Fatal("occurrence reply lost identity or included other attendees", string(reply))
	}
	doc, err := ical.Decode(prepared.Data)
	if err != nil || len(doc.Calendar.Events()) != 2 {
		t.Fatal("attendee copy must add only the responded occurrence", err, string(prepared.Data))
	}
}

type calendarSubmissionSession struct {
	provider.ProviderSession
	got   provider.Operation
	calls int
	err   error
}

func (s *calendarSubmissionSession) Apply(_ context.Context, q provider.Operation) (provider.OperationOutcome, error) {
	s.got = q
	s.calls++
	return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyMissing}, s.err
}

func TestCalendarMailAdapterUsesMappedProviderApply(t *testing.T) {
	p := struct{ AccountID identity.AccountID }{}
	p.AccountID, _ = identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	box, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{2}, 32))
	session := &calendarSubmissionSession{}
	fence := error(nil)
	laneErr := error(nil)
	adapter := Mail{
		Fence: func(context.Context, identity.AccountID, identity.LogicalMailboxID, string) error { return fence },
		WithSession: func(ctx context.Context, a identity.AccountID, b identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
			if a != p.AccountID || b != box {
				t.Fatal("wrong mailbox")
			}
			if laneErr != nil {
				return laneErr
			}
			return fn(session)
		}}
	m := calendar.MailSubmission{ID: "op", MessageID: "<id@example.test>", From: "me@example.test", To: []string{"host@example.test"}, MIME: []byte("Message-ID: <id@example.test>\r\n\r\nFrozen")}
	out, e := adapter.Submit(context.Background(), p.AccountID, box, m)
	if e != nil || out.SentCopy != provider.SentCopyMissing || session.got.Kind != provider.OperationSubmit || session.got.ID != "op" || !bytes.Equal(session.got.Submit.Message, m.MIME) || session.got.Submit.EnvelopeFrom != m.From || session.got.Submit.MessageID != m.MessageID || strings.Join(session.got.Submit.Recipients, ",") != "host@example.test" {
		t.Fatal(out, e, session.got)
	}
	var undispatched *calendar.NotDispatchedError
	for name, setup := range map[string]func(){
		"lane":     func() { laneErr = calendar.ErrRemapRequired },
		"fence":    func() { laneErr, fence = nil, calendar.ErrRemapRequired },
		"deadline": func() { laneErr, fence = context.DeadlineExceeded, nil },
	} {
		setup()
		calls := session.calls
		if _, e := adapter.Submit(context.Background(), p.AccountID, box, m); !errors.As(e, &undispatched) || session.calls != calls {
			t.Fatal(name, "pre-dispatch failure must prove no submission", e)
		}
	}
	laneErr, fence, session.err = nil, nil, errors.New("reset during DATA")
	if _, e := adapter.Submit(context.Background(), p.AccountID, box, m); e == nil || errors.As(e, &undispatched) {
		t.Fatal("an attempted submission must stay ambiguous", e)
	}
	ctx := calendar.WithDispatchFence(context.Background(), func(context.Context) error { return calendar.ErrTrustChanged })
	calls := session.calls
	if _, e := adapter.Submit(ctx, p.AccountID, box, m); !errors.As(e, &undispatched) || !errors.Is(e, calendar.ErrTrustChanged) || session.calls != calls {
		t.Fatal("in-lane durable fence did not block submission", e)
	}
}

const recurringOrganizerICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:weekly\r\nDTSTAMP:20260913T120000Z\r\nSEQUENCE:3\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nRRULE:FREQ=DAILY;COUNT=3\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:host@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:me@example.test\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:guest@example.test\r\nSUMMARY:Weekly\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func TestCalendarOrganizerUpdateFirstOccurrenceOverride(t *testing.T) {
	r := calendar.Resource{Kind: "caldav", Data: []byte(recurringOrganizerICS)}
	edited, err := admission.PrepareEdit(r, "20260915T090000Z", "occurrence", calendar.Edit{Title: "Moved standup"})
	if err != nil {
		t.Fatal(err)
	}
	request, err := PrepareUpdate(r, edited)
	if err != nil {
		t.Fatal("first occurrence override of an organizer meeting rejected:", err)
	}
	body := calendarMIMEBody(t, request.MIME)
	if request.From != "host@example.test" || strings.Join(request.To, ",") != "me@example.test,guest@example.test" || !bytes.Contains(body, []byte("METHOD:REQUEST")) || !bytes.Contains(body, []byte("RECURRENCE-ID:20260915T090000Z")) || !bytes.Contains(body, []byte("SEQUENCE:4")) || !bytes.Contains(body, []byte("SUMMARY:Moved standup")) {
		t.Fatalf("occurrence REQUEST incomplete: %+v %s", request, body)
	}
	// A new override must inherit the master's guests exactly.
	added := calendar.Resource{Kind: "caldav", Data: []byte(strings.Replace(string(edited.Data), "RECURRENCE-ID:20260915T090000Z\r\n", "RECURRENCE-ID:20260915T090000Z\r\nATTENDEE:mailto:intruder@example.test\r\n", 1))}
	if bytes.Equal(added.Data, edited.Data) {
		t.Fatal("fixture did not add an override attendee")
	}
	if _, err := PrepareUpdate(r, added); err == nil {
		t.Fatal("override with a new attendee froze a REQUEST to unverified recipients")
	}
	// An override that does not advance SEQUENCE past the master is not significant.
	stale := calendar.Resource{Kind: "caldav", Data: []byte(strings.Replace(string(edited.Data), "SEQUENCE:4", "SEQUENCE:3", 1))}
	if _, err := PrepareUpdate(r, stale); err == nil {
		t.Fatal("override without SEQUENCE increment froze a REQUEST")
	}
	// Removing a component is not an ordinary update.
	if _, err := PrepareUpdate(edited, r); err == nil {
		t.Fatal("removed override accepted as update")
	}
}

// A CalDAV server may rewrite the stored copy (property order, folding, added
// server properties). Reconciliation after a lost acknowledgement compares the
// written intent, not bytes; anything that cannot be proven stays unconfirmed.
func TestCalendarReconcileComparesSemanticIntent(t *testing.T) {
	source := calendar.Resource{Kind: "caldav", ProviderID: "/cal/e.ics", Revision: `"v1"`, Data: []byte(responseICS)}
	invitation := calendar.Invitation{UID: "u", Organizer: "host@example.test", AttendeeAddress: "me@example.test", Sequence: 4, Method: "REQUEST"}
	prepared, _, err := PrepareReply(source, invitation, "accepted")
	if err != nil {
		t.Fatal(err)
	}
	status := calendar.Participation("accepted")
	op := calendar.OperationRecord{Command: calendar.Command{Response: &status}, ResolvedEvent: &calendar.Event{Key: calendar.EventKey{UID: "u", Organizer: "host@example.test"}}, Frozen: &calendar.FrozenOperation{Source: source, Prepared: prepared, Attendee: "me@example.test"}}
	rewritten := strings.Replace(string(prepared.Data), "BEGIN:VEVENT\r\n", "BEGIN:VEVENT\r\nX-SERVER-STAMP:rewritten\r\n", 1)
	rewritten = strings.Replace(rewritten, "PRODID:-//test//EN\r\n", "PRODID:-//server//EN\r\n", 1)
	current := calendar.Resource{Kind: "caldav", ProviderID: source.ProviderID, Revision: `"v2"`, Data: []byte(rewritten)}
	if bytes.Equal(current.Data, prepared.Data) {
		t.Fatal("fixture did not rewrite the copy")
	}
	if !ReconcileResponse(current, op) {
		t.Fatal("server-rewritten copy with the written participation was not reconciled")
	}
	other := current
	other.Data = []byte(strings.Replace(rewritten, "PARTSTAT=ACCEPTED:mailto:me@example.test", "PARTSTAT=DECLINED:mailto:me@example.test", 1))
	if ReconcileResponse(other, op) {
		t.Fatal("a different participation was confirmed")
	}
	resequenced := current
	resequenced.Data = []byte(strings.Replace(rewritten, "SEQUENCE:4", "SEQUENCE:5", 1))
	if ReconcileResponse(resequenced, op) {
		t.Fatal("a copy with a different organizer revision was confirmed")
	}
}

func createForTest(repeat string) *calendar.Create {
	return &calendar.Create{Calendar: "me@example.test", Title: "Planning", Repeat: repeat, Guests: []string{}, Conference: "none",
		Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T09:30:00", Timezone: "Europe/Zurich"},
		End:   calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T10:00:00", Timezone: "Europe/Zurich"}}
}

func caldavCreateCoordinates(t *testing.T) (calendar.Connection, calendar.Collection, identity.AccountID) {
	t.Helper()
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	conn := calendar.Connection{ID: "conn", Account: account, Generation: 1, Enabled: true, Kind: "caldav", Delivery: "email", AttendeeAddress: "me@example.test"}
	return conn, calendar.Collection{ID: "cal", Connection: "conn", ProviderID: "https://dav.example.test/cal/", Writable: true}, account
}

func TestOrganizerInviteMIMEHasMethodRequestAndAllGuests(t *testing.T) {
	conn, col, account := caldavCreateCoordinates(t)
	seed := calendar.CreateSeed(account, "op")
	create := createForTest("none")
	e := calendar.NewEvent{OperationID: "op", ProviderID: col.ProviderID + calendar.CalDAVResourceName(seed), UID: calendar.CalDAVUID(seed), Organizer: conn.AttendeeAddress, Title: "Plan\r\nBcc: evil@example.test é", Start: create.Start, End: create.End, Guests: []string{"ada@example.test", "bob@example.test"}}
	prepared, err := admission.PrepareCreate(context.Background(), conn, col, e, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	m, err := PrepareInvite(prepared.Resource)
	if err != nil {
		t.Fatal(err)
	}
	if m.From != "me@example.test" || strings.Join(m.To, ",") != "ada@example.test,bob@example.test" {
		t.Fatalf("%+v", m)
	}
	text := string(m.MIME)
	header, body, _ := strings.Cut(text, "\r\n\r\n")
	if !strings.Contains(header, "method=REQUEST") || !strings.Contains(header, "To: <ada@example.test>, <bob@example.test>") {
		t.Fatalf("header %s", header)
	}
	if strings.Contains(header, "\r\nBcc:") {
		t.Fatalf("title injected a header: %s", header)
	}
	subject := ""
	for _, line := range strings.Split(strings.ReplaceAll(header, "\r\n ", " "), "\r\n") {
		if strings.HasPrefix(line, "Subject: ") {
			subject = line
		}
	}
	decoded, err := new(mime.WordDecoder).DecodeHeader(strings.TrimPrefix(subject, "Subject: "))
	if err != nil || !strings.HasPrefix(decoded, "Invitation: Plan") || !strings.Contains(decoded, "@ ") || !strings.Contains(decoded, "2026") {
		t.Fatalf("subject %q %v", decoded, err)
	}
	payload := body
	if strings.Contains(header, "base64") {
		raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(body, "\r\n", ""))
		if err != nil {
			t.Fatal(err)
		}
		payload = string(raw)
	}
	if !strings.Contains(payload, "METHOD:REQUEST") || !strings.Contains(payload, "SEQUENCE:0") {
		t.Fatalf("payload %s", payload)
	}
	// The stored event carries no METHOD: CalDAV objects never do.
	if strings.Contains(string(prepared.Resource.Data), "METHOD:") {
		t.Fatal("METHOD in the stored object")
	}
}

func TestReconcileCalendarCreateCalDAV(t *testing.T) {
	conn, col, account := caldavCreateCoordinates(t)
	seed := calendar.CreateSeed(account, "op")
	create := createForTest("none")
	e := calendar.NewEvent{OperationID: "op", ProviderID: col.ProviderID + calendar.CalDAVResourceName(seed), UID: calendar.CalDAVUID(seed), Organizer: conn.AttendeeAddress, Title: create.Title, Start: create.Start, End: create.End}
	prepared, err := admission.PrepareCreate(context.Background(), conn, col, e, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	o := calendar.OperationRecord{Account: account, Command: calendar.Command{Create: create}, Frozen: &calendar.FrozenOperation{Prepared: prepared.Resource, Attendee: conn.AttendeeAddress}}
	copied := prepared.Resource
	copied.Revision = `"v1"`
	if !ReconcileResponse(copied, o) {
		t.Fatal("exact copy not proven")
	}
	copied.Data = []byte(strings.Replace(string(prepared.Resource.Data), "PRODID:", "X-SERVER:added\r\nPRODID:", 1))
	if !ReconcileResponse(copied, o) {
		t.Fatal("a server's rewrite of the same event not proven")
	}
	copied.Data = []byte(strings.Replace(string(prepared.Resource.Data), calendar.CalDAVUID(seed), "someone-else", 1))
	if ReconcileResponse(copied, o) {
		t.Fatal("another event proved this create")
	}
	copied.Data = []byte(strings.Replace(string(prepared.Resource.Data), "SEQUENCE:0", "SEQUENCE:1", 1))
	if ReconcileResponse(copied, o) {
		t.Fatal("a later edit passes as the frozen write, so stale mail could follow")
	}
}

// RFC 5322: no header line over 998 octets, whatever the guest list or title.
func TestInvitationHeadersFoldWithFiftyGuestsAndALongTitle(t *testing.T) {
	conn, col, account := caldavCreateCoordinates(t)
	seed := calendar.CreateSeed(account, "op")
	create := createForTest("none")
	guests := make([]string, 50)
	for i := range guests {
		guests[i] = "guest-with-a-rather-long-name-" + strconv.Itoa(i) + "@example.test"
	}
	title := strings.Repeat("x", 1023)
	e := calendar.NewEvent{OperationID: "op", ProviderID: col.ProviderID + calendar.CalDAVResourceName(seed), UID: calendar.CalDAVUID(seed), Organizer: conn.AttendeeAddress, Title: title, Start: create.Start, End: create.End, Guests: guests}
	prepared, err := admission.PrepareCreate(context.Background(), conn, col, e, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	m, err := PrepareInvite(prepared.Resource)
	if err != nil {
		t.Fatal(err)
	}
	header, _, _ := strings.Cut(string(m.MIME), "\r\n\r\n")
	for _, line := range strings.Split(header, "\r\n") {
		if len(line) > 78 {
			t.Fatalf("%d-octet header line: %.90s", len(line), line)
		}
	}
	parsed, err := netmail.ReadMessage(strings.NewReader(string(m.MIME)))
	if err != nil {
		t.Fatal(err)
	}
	to, err := parsed.Header.AddressList("To")
	if err != nil || len(to) != 50 || to[49].Address != guests[49] {
		t.Fatalf("%d addresses, %v", len(to), err)
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(parsed.Header.Get("Subject"))
	if err != nil || !strings.Contains(subject, title) {
		t.Fatalf("subject %.60q %v", subject, err)
	}
}

func TestCalendarMailDeliveryHoldsToTheRecipientLimit(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	box2, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{1}, 32))
	opened := false
	delivery := Mail{RecipientLimit: limit.Fixed(1), WithSession: func(context.Context, identity.AccountID, identity.LogicalMailboxID, func(provider.ProviderSession) error) error {
		opened = true
		return nil
	}}
	_, err := delivery.Submit(context.Background(), account, box2, calendar.MailSubmission{To: []string{"a@example.test", "b@example.test"}})
	if !errors.Is(err, calendar.ErrRecipientLimit) || opened {
		t.Fatalf("%v, opened %v", err, opened)
	}
	var undispatched *calendar.NotDispatchedError
	if !errors.As(err, &undispatched) {
		t.Fatalf("%v", err)
	}
	if _, err = delivery.Submit(context.Background(), account, box2, calendar.MailSubmission{To: []string{"a@example.test"}}); err != nil || !opened {
		t.Fatalf("%v, opened %v", err, opened)
	}
}
