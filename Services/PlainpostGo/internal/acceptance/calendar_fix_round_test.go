package acceptance

// Fix-round acceptance owners run against the task-owned sabre/dav basic
// server through the production Node runtime: invitation surface (C1-C4, I7),
// reconnect with pending work (I3) and destination calendars (I6).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5/pgxpool"
)

const newYorkVTimezone = "BEGIN:VTIMEZONE\r\nTZID:America/New_York\r\nBEGIN:DAYLIGHT\r\nTZOFFSETFROM:-0500\r\nTZOFFSETTO:-0400\r\nTZNAME:EDT\r\nDTSTART:19700308T020000\r\nRRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=2SU\r\nEND:DAYLIGHT\r\nBEGIN:STANDARD\r\nTZOFFSETFROM:-0400\r\nTZOFFSETTO:-0500\r\nTZNAME:EST\r\nDTSTART:19701101T020000\r\nRRULE:FREQ=YEARLY;BYMONTH=11;BYDAY=1SU\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n"

// fixRoundSeriesICS is a weekly New York series copy: %[1]s uid, %[2]s title,
// %[3]s organizer, %[4]s attendee.
const fixRoundSeriesICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost Acceptance//Organizer//EN\r\n" + newYorkVTimezone + "BEGIN:VEVENT\r\nUID:%[1]s@organizer.calendar.test\r\nDTSTAMP:20260902T080000Z\r\nSEQUENCE:2\r\nDTSTART;TZID=America/New_York:20261104T090000\r\nDTEND;TZID=America/New_York:20261104T100000\r\nRRULE:FREQ=WEEKLY;COUNT=10\r\nSUMMARY:%[2]s\r\nORGANIZER;CN=Organizer:mailto:%[3]s\r\nATTENDEE;PARTSTAT=ACCEPTED;ROLE=CHAIR:mailto:%[3]s\r\nATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:%[4]s\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

// fixRoundOccurrenceICS invites to the 11 November occurrence of that series.
const fixRoundOccurrenceICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost Acceptance//Organizer//EN\r\nMETHOD:REQUEST\r\n" + newYorkVTimezone + "BEGIN:VEVENT\r\nUID:%[1]s@organizer.calendar.test\r\nDTSTAMP:20260903T080000Z\r\nSEQUENCE:2\r\nRECURRENCE-ID;TZID=America/New_York:20261111T090000\r\nDTSTART;TZID=America/New_York:20261111T090000\r\nDTEND;TZID=America/New_York:20261111T100000\r\nSUMMARY:%[2]s\r\nORGANIZER;CN=Organizer:mailto:%[3]s\r\nATTENDEE;PARTSTAT=ACCEPTED;ROLE=CHAIR:mailto:%[3]s\r\nATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:%[4]s\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

// fixRoundFixture is a basic-server attendee whose calendar is seeded before
// the connection is set up.
func fixRoundFixture(t *testing.T, userName string, seed func(f *basicInvitationFixture)) *basicInvitationFixture {
	t.Helper()
	profile := calendarServer(t, "basic")
	pki := newCalendarTestPKI(t)
	proxy := newDAVProxy(t, profile, pki)
	sink := newSMTPSink(t, pki)
	user := profile.user(t, userName)
	node := newCalendarAcceptanceNode(t, sink, calendarNodeOptions{caldav: proxy.network(), identity: user.Email})
	f := &basicInvitationFixture{profile: profile, node: node, proxy: proxy, sink: sink, direct: profile.direct(t, user), user: user, organizer: "organizer@external.calendar.test", tag: calendarRunTag(userName)}
	if seed != nil {
		seed(f)
	}
	f.connection = node.connectCalDAV(proxy, user, "fix-setup-"+userName)
	node.window(time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), 7, "Europe/Zurich")
	return f
}

func (f *basicInvitationFixture) respond(inv clientapi.CalendarInvitation, operation, response string) calendar.Command {
	return calendar.Command{OperationID: operation, Connection: calendar.ConnectionID(f.connection.ID), Generation: f.connection.Generation, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: participation(response)}
}

func (f *basicInvitationFixture) writesSince(before int) []davCall {
	return f.proxy.writes()[before:]
}

func waitFor(t *testing.T, what string, timeout time.Duration, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// C1: with the production worker lifetime (response worker and invitation
// reconciler) running, an updated invitation for an existing copy stays
// actionable and linked across ticks, and the running lifetime delivers the
// response. (Without an authenticated-organizer verdict an update is never
// reconciliation work, so no job may demote it.)
func TestCalendarAcceptanceInvitationStaysActionableAcrossWorkerLifetime(t *testing.T) {
	name := ""
	f := fixRoundFixture(t, "u11", func(f *basicInvitationFixture) {
		name = "lifetime-" + f.tag + ".ics"
		f.direct.put(name, withoutMethod(fmt.Sprintf(organizerRequestICS, "lifetime-"+f.tag, "20260915T080000Z", "20260915T090000Z", "Lifetime "+f.tag, f.organizer, f.user.Email)))
	})
	uid := "lifetime-" + f.tag
	update := strings.Replace(fmt.Sprintf(organizerRequestICS, uid, "20260915T080000Z", "20260915T090000Z", "Lifetime updated "+f.tag, f.organizer, f.user.Email), "SEQUENCE:4", "SEQUENCE:5", 1)
	invitations := f.node.deliverInvitation("msg-"+uid, f.organizer, f.user.Email, update)
	if len(invitations) != 1 || invitations[0].State != "actionable" || invitations[0].CalendarEventID == nil {
		t.Fatalf("update invitation = %+v", invitations)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.node.runtime.StartWorkers(ctx, f.node.principal.AccountID)
	defer func() {
		stop, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		if err := f.node.runtime.StopWorkers(stop); err != nil {
			t.Errorf("stop workers: %v", err)
		}
	}()
	// The lifetime's reconciler ticks at start and its response worker every
	// second; reads across several ticks keep the invitation actionable and linked.
	var inv clientapi.CalendarInvitation
	for i := 0; i < 4; i++ {
		time.Sleep(time.Second)
		again := f.node.readInvitations("msg-" + uid)
		if len(again) != 1 || again[0].State != "actionable" || again[0].CalendarEventID == nil {
			t.Fatalf("read %d during the worker lifetime = %+v (jobs: %s)", i, again, f.node.invitationJobStates())
		}
		inv = again[0]
	}
	q := f.respond(inv, "lifetime-accept", "accepted")
	if _, err := f.node.submit(q); err != nil {
		t.Fatalf("response admission: %v", err)
	}
	var final calendar.Receipt
	waitFor(t, "the running worker to deliver the response", 60*time.Second, func() bool {
		final, _ = f.node.receipt(q.OperationID)
		return final.Calendar == "confirmed" && final.Delivery == "confirmed"
	})
	doc, _ := f.direct.get(name)
	if !strings.Contains(doc, "PARTSTAT=ACCEPTED") {
		t.Fatalf("attendee copy after lifetime response:\n%s", doc)
	}
	accepted, data, _ := f.sink.snapshot()
	if len(accepted) != 1 || data != 1 {
		t.Fatalf("SMTP submissions = %d (DATA %d), want 1", len(accepted), data)
	}
	requireLines(t, "lifetime REPLY", parseReplyMIME(t, accepted[0].Data).doc, "METHOD:REPLY", "SEQUENCE:5")
	if states := f.node.invitationJobStates(); strings.Contains(states, "review") {
		t.Fatalf("reconciliation demoted the invitation: jobs %s", states)
	}
	if after := f.node.readInvitations("msg-" + uid); len(after) != 1 || after[0].CalendarEventID == nil {
		t.Fatalf("invitation after the response = %+v", after)
	}
	writeCalendarEvidence(t, "fix-invitation-worker-lifetime", map[string]any{"receipt": final, "workerTicks": ">=4", "replySequence": 5, "smtp": 1})
}

// C2: an occurrence invitation from another timezone resolves to the stored
// series outside every browsed week, and the response saves an override in the
// same resource with one conditional write.
func TestCalendarAcceptanceSeriesOccurrenceInvitationOutsideBrowsedWeeks(t *testing.T) {
	name := ""
	f := fixRoundFixture(t, "u12", func(f *basicInvitationFixture) {
		name = "series-" + f.tag + ".ics"
		f.direct.put(name, fmt.Sprintf(fixRoundSeriesICS, "series-"+f.tag, "Series "+f.tag, f.organizer, f.user.Email))
	})
	uid := "series-" + f.tag
	invitations := f.node.deliverInvitation("msg-"+uid, f.organizer, f.user.Email, fmt.Sprintf(fixRoundOccurrenceICS, uid, "Series "+f.tag, f.organizer, f.user.Email))
	if len(invitations) != 1 || invitations[0].State != "actionable" || invitations[0].CalendarEventID == nil {
		t.Fatalf("occurrence invitation (week of 14 Sep browsed in Zurich) = %+v", invitations)
	}
	before := len(f.proxy.writes())
	q := f.respond(invitations[0], "series-tentative", "tentative")
	if _, err := f.node.submit(q); err != nil {
		t.Fatalf("admission: %v", err)
	}
	if err := f.node.runWorker(time.Now()); err != nil {
		t.Fatalf("worker: %v", err)
	}
	final, _ := f.node.receipt(q.OperationID)
	if final.Calendar != "confirmed" || final.Delivery != "confirmed" {
		t.Fatalf("receipt = %+v", final)
	}
	writes := f.writesSince(before)
	if len(writes) != 1 || writes[0].Method != "PUT" || !strings.HasSuffix(writes[0].Path, "/"+name) || writes[0].IfMatch == "" {
		t.Fatalf("writes = %+v, want one conditional PUT of the series resource", writes)
	}
	doc, _ := f.direct.get(name)
	if countLines(doc, "RRULE:FREQ=WEEKLY;COUNT=10") != 1 || !strings.Contains(doc, "RECURRENCE-ID;TZID=America/New_York:20261111T090000") || !strings.Contains(doc, "PARTSTAT=TENTATIVE") || countLines(doc, "BEGIN:VEVENT") != 2 {
		t.Fatalf("series copy after occurrence response:\n%s", doc)
	}
	writeCalendarEvidence(t, "fix-series-occurrence-invitation", map[string]any{"receipt": final, "providerPUTs": 1, "resource": "series (override added)"})
}

// C3: a resource the Node cannot project is skipped with a bounded issue while
// the rest of the calendar stays visible and keeps synchronizing.
func TestCalendarAcceptanceUnprojectableResourceLeavesCalendarVisible(t *testing.T) {
	var good, goodETag string
	f := fixRoundFixture(t, "u13", func(f *basicInvitationFixture) {
		good = "good-" + f.tag + ".ics"
		goodETag = f.direct.put(good, "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost Acceptance//EN\r\nBEGIN:VEVENT\r\nUID:good-"+f.tag+"\r\nDTSTAMP:20260902T080000Z\r\nDTSTART:20260915T090000Z\r\nDTEND:20260915T100000Z\r\nSUMMARY:Good "+f.tag+"\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
		f.direct.put("range-"+f.tag+".ics", "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost Acceptance//EN\r\nBEGIN:VEVENT\r\nUID:range-"+f.tag+"@organizer.calendar.test\r\nDTSTAMP:20260902T080000Z\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nRRULE:FREQ=DAILY;COUNT=5\r\nSUMMARY:Range master "+f.tag+"\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:range-"+f.tag+"@organizer.calendar.test\r\nDTSTAMP:20260902T080000Z\r\nRECURRENCE-ID;RANGE=THISANDFUTURE:20260916T090000Z\r\nDTSTART:20260916T110000Z\r\nDTEND:20260916T120000Z\r\nSUMMARY:Range future "+f.tag+"\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	})
	week := time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)
	result := f.node.window(week, 7, "UTC")
	tagged := eventsTagged(result, f.tag)
	if len(tagged) != 1 || tagged[0].Title != "Good "+f.tag || result.Coverage == "failed" || result.Failures[f.connection.ID] != "events_skipped" {
		t.Fatalf("window with an unprojectable resource = %+v coverage=%s failures=%v", tagged, result.Coverage, result.Failures)
	}
	doc, _ := f.direct.get(good)
	f.direct.replace(good, strings.Replace(doc, "SUMMARY:Good "+f.tag, "SUMMARY:Good moved "+f.tag, 1), goodETag)
	result = f.node.window(week, 7, "UTC")
	if tagged := eventsTagged(result, f.tag); len(tagged) != 1 || tagged[0].Title != "Good moved "+f.tag {
		t.Fatalf("later provider change not synchronized alongside the skipped resource: %+v", tagged)
	}
	// Round 2: the unidentifiable resource still makes its UID present, so an
	// invitation for it is never answered by creating a second copy.
	uid := "range-" + f.tag
	invitations := f.node.deliverInvitation("msg-"+uid, f.organizer, f.user.Email, fmt.Sprintf(organizerRequestICS, uid, "20260916T110000Z", "20260916T120000Z", "Range invite "+f.tag, f.organizer, f.user.Email))
	if len(invitations) != 1 || invitations[0].CalendarEventID != nil {
		t.Fatalf("invitation for an unidentifiable resource = %+v", invitations)
	}
	before := len(f.proxy.writes())
	if _, err := f.node.submit(f.respond(invitations[0], "range-accept", "accepted")); err == nil || problemCategory(err) != clientapi.ProblemConflict {
		t.Fatalf("response for an unidentifiable resource = %v, want conflict", err)
	}
	if err := f.node.runWorker(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, data, _ := f.sink.snapshot(); len(f.proxy.writes()) != before || data != 0 {
		t.Fatalf("unidentifiable resource produced writes=%d smtp=%d", len(f.proxy.writes())-before, data)
	}
	writeCalendarEvidence(t, "fix-unprojectable-resource", map[string]any{"visible": 1, "failure": "events_skipped", "laterSync": "applied", "responseForUnidentifiableUID": "conflict, 0 writes, 0 SMTP"})
}

// discoveryParts is the IMAP boundary for on-demand calendar discovery: every
// discovery call (single or batched) is one provider session.
type discoveryParts struct {
	mu         sync.Mutex
	parts      map[string][]provider.CalendarPart
	bodies     map[string][]byte
	sessions   int
	discovered map[string]int
}

func (s *discoveryParts) DiscoverCalendarParts(_ context.Context, ref provider.ProviderMessageRef) ([]provider.CalendarPart, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions++
	s.discovered[ref.RawID]++
	return s.parts[ref.RawID], nil
}
func (s *discoveryParts) DiscoverCalendarPartsBatch(_ context.Context, refs []provider.ProviderMessageRef) ([][]provider.CalendarPart, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions++
	out := make([][]provider.CalendarPart, len(refs))
	for i, ref := range refs {
		s.discovered[ref.RawID]++
		out[i] = s.parts[ref.RawID]
	}
	return out, nil
}
func (s *discoveryParts) FetchPart(_ context.Context, _ identity.LogicalMailboxID, q provider.PartRequest) (provider.FetchedPart, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	body, ok := s.bodies[q.Ref.RawID]
	if !ok {
		return nil, errors.New("unknown part")
	}
	return fetchedCalendarPart{io.NopCloser(bytes.NewReader(body))}, nil
}

type fetchedCalendarPart struct{ io.ReadCloser }

func (fetchedCalendarPart) Descriptor() provider.PartDescriptor {
	return provider.PartDescriptor{Path: "2", MIMEType: "text/calendar"}
}
func (fetchedCalendarPart) BytesRead() uint64                 { return 0 }
func (fetchedCalendarPart) SHA256() ([sha256.Size]byte, bool) { return [sha256.Size]byte{}, false }

// C4: opening a thread whose messages predate calendar descriptor capture
// discovers their calendar leaves in one provider session, once; reopening the
// thread opens no further sessions.
func TestCalendarAcceptanceThreadInvitationDiscoveryOpensOneSession(t *testing.T) {
	attendee := "discovery@acceptance.calendar.test"
	source := &discoveryParts{parts: map[string][]provider.CalendarPart{}, bodies: map[string][]byte{}, discovered: map[string]int{}}
	node := newCalendarAcceptanceNode(t, nil, calendarNodeOptions{identity: attendee, sources: []attachment.PartSource{source}})
	ctx := context.Background()
	tag := calendarRunTag("discovery")
	ids := []string{"thread-a-" + tag, "thread-b-" + tag, "thread-plain-" + tag}
	delta := mail.ProviderDelta{LogicalMailbox: node.mailbox, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, Revision: 1, Cursor: "c1", BaselineComplete: true}
	for i, id := range ids {
		raw := strconv.Itoa(i + 1)
		delta.Messages = append(delta.Messages, mail.Message{ID: mail.MessageID(id), ThreadID: mail.ThreadID("thread-" + tag), From: []mail.Address{{Mailbox: "organizer@external.calendar.test"}}, To: []mail.Address{{Mailbox: attendee}}, Subject: "Planning", ReceivedAt: time.Now().UTC()})
		delta.Memberships = append(delta.Memberships, mail.Membership{LogicalMailbox: node.mailbox, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, RawID: raw, MessageID: mail.MessageID(id)})
		if i < 2 {
			ics := fmt.Sprintf(organizerRequestICS, fmt.Sprintf("discovery-%d-%s", i, tag), "20260915T080000Z", "20260915T090000Z", "Discovery "+tag, "organizer@external.calendar.test", attendee)
			source.parts[raw] = []provider.CalendarPart{{Path: "2", Method: "REQUEST", ContentType: "text/calendar; charset=utf-8; method=REQUEST"}}
			source.bodies[raw] = []byte(ics)
		}
	}
	if _, err := node.repo.CommitProjectionDelta(ctx, node.principal.AccountID, delta); err != nil {
		t.Fatal(err)
	}
	node.revision, node.cursor = 1, "c1"
	// These messages were synchronized before descriptor capture existed.
	pool, err := pgxpool.New(ctx, schemaURL(t, node.databaseURL, node.schema))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, "DELETE FROM node_mail_calendar_discovery WHERE account_id=$1", node.principal.AccountID.String()); err != nil {
		t.Fatal(err)
	}
	read := func() []clientapi.CalendarInvitation {
		t.Helper()
		result, err := node.service.CalendarInvitations(ctx, node.principal, clientapi.CalendarInvitationReadRequest{MessageIDs: ids})
		if err != nil {
			t.Fatalf("thread invitation read: %v", err)
		}
		return result.Invitations
	}
	first := read()
	if len(first) != 2 {
		t.Fatalf("thread invitations = %+v", first)
	}
	sessions := source.sessions
	for i := 0; i < 3; i++ {
		if again := read(); len(again) != 2 {
			t.Fatalf("reopen %d = %+v", i, again)
		}
	}
	if sessions != 1 || source.sessions != sessions {
		t.Fatalf("provider discovery sessions: first open %d, after three reopens %d; want one", sessions, source.sessions)
	}
	for raw, count := range source.discovered {
		if count != 1 {
			t.Fatalf("message %s discovered %d times", raw, count)
		}
	}
	writeCalendarEvidence(t, "fix-thread-discovery-sessions", map[string]any{"messages": len(ids), "invitations": 2, "providerSessions": sessions, "reopenSessions": 0})
}

// I3: a reconnect that fails keeps the working connection and its pending
// response, which is then delivered once; a later successful reconnect advances
// the generation and new responses use it.
func TestCalendarAcceptanceFailedReconnectKeepsPendingWork(t *testing.T) {
	f := newBasicInvitationFixture(t, "u14")
	ctx := context.Background()
	q := f.invite(t, "reconnect-pending", "accepted", "20260915T100000Z", "20260915T110000Z")
	if admitted, err := f.node.submit(q); err != nil || admitted.Calendar != "pending" {
		t.Fatalf("admission = %+v, %v", admitted, err)
	}
	email, box := f.user.Email, f.node.mailboxID()
	reconnect := func(operation, password string) clientapi.CalendarConnectionResult {
		t.Helper()
		result, err := f.node.service.ConfigureCalendar(ctx, f.node.principal, clientapi.CalendarConnectionCommand{OperationID: operation, ConnectionID: &f.connection.ID, ExpectedGeneration: f.connection.Generation, Kind: "caldav",
			Configuration:   clientapi.CalendarConfiguration{CalDAV: &clientapi.CalendarCalDAVConfiguration{Endpoint: f.proxy.endpoint(), Username: f.user.Username, Password: password, ApprovedRedirectOrigins: []string{}}},
			AttendeeAddress: &email, SendingMailboxID: &box})
		if err != nil {
			t.Fatalf("reconnect %s: %v", operation, err)
		}
		return result
	}
	failed := reconnect("reconnect-typo", "not-the-password-"+f.tag)
	if failed.State != "failed" {
		t.Fatalf("reconnect with a wrong password = %+v", failed)
	}
	if generation, enabled := f.node.connectionState(f.connection.ID); generation != f.connection.Generation || !enabled {
		t.Fatalf("failed reconnect changed the working connection: generation=%d enabled=%v", generation, enabled)
	}
	if err := f.node.runWorker(time.Now()); err != nil {
		t.Fatalf("worker: %v", err)
	}
	if final, _ := f.node.receipt(q.OperationID); final.Calendar != "confirmed" || final.Delivery != "confirmed" || f.putsFor(q) != 1 {
		t.Fatalf("pending response after failed reconnect = %+v puts=%d", final, f.putsFor(q))
	}
	ok := reconnect("reconnect-ok", f.user.Password)
	if ok.State != "confirmed" || ok.Connection.Generation != f.connection.Generation+1 {
		t.Fatalf("successful reconnect = %+v", ok)
	}
	f.connection = ok.Connection
	// Until the reconnected calendars complete a synchronization, whether an
	// invitation's event exists is unknown: the card reports the calendar as
	// still syncing and nothing is written.
	earlyUID := "reconnect-early-" + f.tag
	before := len(f.proxy.writes())
	early := f.node.deliverInvitation("msg-"+earlyUID, f.organizer, f.user.Email, fmt.Sprintf(organizerRequestICS, earlyUID, "20260917T100000Z", "20260917T110000Z", "Invite "+earlyUID, f.organizer, f.user.Email))
	if len(early) != 1 || early[0].State != "unresolved" || early[0].Revision != calendar.InvitationIndexPending {
		t.Fatalf("invitation before the reconnected index is built = %+v", early)
	}
	if len(f.proxy.writes()) != before {
		t.Fatal("pending invitation read wrote to the provider")
	}
	f.node.window(time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), 7, "UTC")
	next := f.invite(t, "reconnect-next", "declined", "20260916T100000Z", "20260916T110000Z")
	if next.Generation != ok.Connection.Generation {
		t.Fatalf("new response generation = %d", next.Generation)
	}
	if _, err := f.node.submit(next); err != nil {
		t.Fatal(err)
	}
	if err := f.node.runWorker(time.Now()); err != nil {
		t.Fatal(err)
	}
	if final, _ := f.node.receipt(next.OperationID); final.Calendar != "confirmed" || final.Delivery != "confirmed" {
		t.Fatalf("response after reconnect = %+v", final)
	}
	if accepted, data, _ := f.sink.snapshot(); len(accepted) != 2 || data != 2 {
		t.Fatalf("SMTP submissions = %d (DATA %d), want 2 (no resend)", len(accepted), data)
	}
	writeCalendarEvidence(t, "fix-failed-reconnect-pending-work", map[string]any{"failedReconnect": "failed", "pendingDelivered": 1, "generation": ok.Connection.Generation})
}

// I6: with two writable calendars, a response that creates a new attendee copy
// requires a chosen destination and writes only to that calendar.
func TestCalendarAcceptanceUnseenInvitationUsesChosenCalendar(t *testing.T) {
	second := ""
	f := fixRoundFixture(t, "u15", func(f *basicInvitationFixture) {
		parent := strings.TrimSuffix(strings.TrimSuffix(f.user.Calendar, "/"), "default") // /dav.php/calendars/u15/
		second = parent + "second-" + f.tag + "/"
		resp, _ := f.direct.do("MKCALENDAR", second, []byte(`<?xml version="1.0" encoding="utf-8"?><c:mkcalendar xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:set><d:prop><d:displayname>Second `+f.tag+`</d:displayname></d:prop></d:set></c:mkcalendar>`), map[string]string{"Content-Type": "application/xml"})
		if resp.StatusCode != 201 {
			t.Fatalf("MKCALENDAR = %d", resp.StatusCode)
		}
	})
	var target calendar.CalendarID
	for _, c := range f.connection.Calendars {
		if c.Name == "Second "+f.tag && c.Writable {
			target = calendar.CalendarID(c.ID)
		}
	}
	if len(f.connection.Calendars) != 2 || target == "" {
		t.Fatalf("discovered calendars = %+v", f.connection.Calendars)
	}
	uid := "unseen-" + f.tag
	invitations := f.node.deliverInvitation("msg-"+uid, f.organizer, f.user.Email, fmt.Sprintf(organizerRequestICS, uid, "20260917T100000Z", "20260917T110000Z", "Unseen "+f.tag, f.organizer, f.user.Email))
	if len(invitations) != 1 || invitations[0].State != "actionable" || invitations[0].CalendarEventID != nil {
		t.Fatalf("unseen invitation = %+v", invitations)
	}
	before := len(f.proxy.writes())
	q := f.respond(invitations[0], "unseen-no-target", "accepted")
	if _, err := f.node.submit(q); !errors.Is(err, calendar.ErrTargetCalendarRequired) {
		t.Fatalf("response without destination = %v", err)
	}
	q.OperationID = "unseen-chosen"
	q.TargetCalendar = &target
	if _, err := f.node.submit(q); err != nil {
		t.Fatalf("response with destination: %v", err)
	}
	if err := f.node.runWorker(time.Now()); err != nil {
		t.Fatal(err)
	}
	if final, _ := f.node.receipt(q.OperationID); final.Calendar != "confirmed" || final.Delivery != "confirmed" {
		t.Fatalf("receipt = %+v", final)
	}
	writes := f.writesSince(before)
	if len(writes) != 1 || writes[0].Method != "PUT" || !strings.Contains(writes[0].Path, "/second-"+f.tag+"/") || writes[0].IfNoneMatch != "*" {
		t.Fatalf("writes = %+v, want one create-if-absent PUT in the chosen calendar", writes)
	}
	writeCalendarEvidence(t, "fix-unseen-invitation-destination", map[string]any{"withoutTarget": "target_calendar_required", "providerPUTs": 1, "calendar": "chosen"})
}

// I7: a response to an invitation newer than the stored copy (before the
// reconciler runs) is delivered to the existing copy with the invitation's own
// sequence instead of conflicting.
func TestCalendarAcceptanceUpdatedInvitationRespondsToExistingCopy(t *testing.T) {
	name := ""
	f := fixRoundFixture(t, "u16", func(f *basicInvitationFixture) {
		name = "updated-" + f.tag + ".ics"
		f.direct.put(name, withoutMethod(fmt.Sprintf(organizerRequestICS, "updated-"+f.tag, "20260918T080000Z", "20260918T090000Z", "Updated "+f.tag, f.organizer, f.user.Email)))
	})
	uid := "updated-" + f.tag
	update := strings.Replace(fmt.Sprintf(organizerRequestICS, uid, "20260918T100000Z", "20260918T110000Z", "Updated "+f.tag, f.organizer, f.user.Email), "SEQUENCE:4", "SEQUENCE:6", 1)
	invitations := f.node.deliverInvitation("msg-"+uid, f.organizer, f.user.Email, update)
	if len(invitations) != 1 || invitations[0].State != "actionable" || invitations[0].CalendarEventID == nil || invitations[0].Sequence != 6 {
		t.Fatalf("updated invitation = %+v", invitations)
	}
	before := len(f.proxy.writes())
	q := f.respond(invitations[0], "updated-accept", "accepted")
	if _, err := f.node.submit(q); err != nil {
		t.Fatalf("admission: %v", err)
	}
	if err := f.node.runWorker(time.Now()); err != nil {
		t.Fatal(err)
	}
	final, _ := f.node.receipt(q.OperationID)
	if final.Calendar != "confirmed" || final.Delivery != "confirmed" {
		t.Fatalf("receipt = %+v", final)
	}
	writes := f.writesSince(before)
	if len(writes) != 1 || !strings.HasSuffix(writes[0].Path, "/"+name) || writes[0].IfMatch == "" {
		t.Fatalf("writes = %+v, want one conditional PUT of the existing copy", writes)
	}
	accepted, _, _ := f.sink.snapshot()
	if len(accepted) != 1 {
		t.Fatalf("SMTP submissions = %d", len(accepted))
	}
	reply := parseReplyMIME(t, accepted[0].Data)
	requireLines(t, "updated REPLY", reply.doc, "METHOD:REPLY", "UID:"+uid+"@organizer.calendar.test", "SEQUENCE:6")
	doc, _ := f.direct.get(name)
	if !strings.Contains(doc, "PARTSTAT=ACCEPTED") {
		t.Fatalf("existing copy after response:\n%s", doc)
	}
	writeCalendarEvidence(t, "fix-updated-invitation-response", map[string]any{"receipt": final, "replySequence": 6, "providerPUTs": 1})
}

// invitationJobStates lists durable reconciliation job states (diagnostics).
func (n *calendarAcceptanceNode) invitationJobStates() string {
	pool, err := pgxpool.New(context.Background(), schemaURL(n.t, n.databaseURL, n.schema))
	if err != nil {
		return err.Error()
	}
	defer pool.Close()
	rows, err := pool.Query(context.Background(), "SELECT state FROM node_calendar_invitation_jobs WHERE account_id=$1 ORDER BY state", n.principal.AccountID.String())
	if err != nil {
		return err.Error()
	}
	defer rows.Close()
	states := []string{}
	for rows.Next() {
		var state string
		_ = rows.Scan(&state)
		states = append(states, state)
	}
	return strings.Join(states, ",")
}

// Round 2, I1: a disconnect settles every retained response so its receipt is
// terminal; after reconnecting, a response that was never sent is sent exactly
// once, and a response whose send is uncertain is never sent again.
func TestCalendarAcceptanceDisconnectSettlesRetainedResponses(t *testing.T) {
	ctx := context.Background()
	evidence := map[string]any{}
	for _, tc := range []struct {
		name, user             string
		prepare                func(f *basicInvitationFixture) *calendar.Worker
		calendar, delivery     string
		settledCal, settledDel string
		sendsAfterReconnect    int
	}{
		{name: "calendar-in-flight", user: "u17", calendar: "in_flight", delivery: "pending", settledCal: "uncertain", settledDel: "failed", sendsAfterReconnect: 1, prepare: func(f *basicInvitationFixture) *calendar.Worker {
			worker := *f.node.runtime.Worker
			worker.Checkpoint = func(at string) error {
				if at == "after_provider" {
					return errors.New("injected process stop")
				}
				return nil
			}
			return &worker
		}},
		{name: "delivery-pending", user: "u18", calendar: "confirmed", delivery: "pending", settledCal: "confirmed", settledDel: "failed", sendsAfterReconnect: 1, prepare: func(f *basicInvitationFixture) *calendar.Worker {
			f.sink.setDown(true)
			worker := *f.node.runtime.Worker
			return &worker
		}},
		{name: "delivery-uncertain", user: "u19", calendar: "confirmed", delivery: "uncertain", settledCal: "confirmed", settledDel: "uncertain", sendsAfterReconnect: 0, prepare: func(f *basicInvitationFixture) *calendar.Worker {
			f.sink.setMode(smtpDropAfterData)
			worker := *f.node.runtime.Worker
			return &worker
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBasicInvitationFixture(t, tc.user)
			q := f.invite(t, "settle-"+tc.name, "accepted", "20260919T100000Z", "20260919T110000Z")
			if _, err := f.node.submit(q); err != nil {
				t.Fatal(err)
			}
			worker := tc.prepare(f)
			now := time.Now()
			worker.Now = func() time.Time { return now }
			_ = worker.RunOnce(ctx)
			before, _ := f.node.receipt(q.OperationID)
			if string(before.Calendar) != tc.calendar || string(before.Delivery) != tc.delivery {
				t.Fatalf("receipt before disconnect = %+v", before)
			}
			f.sink.setDown(false)
			f.sink.setMode(smtpAccept)
			if _, err := f.node.service.DisconnectCalendar(ctx, f.node.principal, clientapi.CalendarDisconnectCommand{OperationID: "settle-disconnect-" + tc.name, ConnectionID: f.connection.ID, ExpectedGeneration: f.connection.Generation}); err != nil {
				t.Fatal(err)
			}
			settled, ok := f.node.receipt(q.OperationID)
			if !ok || string(settled.Calendar) != tc.settledCal || string(settled.Delivery) != tc.settledDel || tc.settledDel == "failed" && settled.Code != "disconnected" {
				t.Fatalf("receipt after disconnect = %+v (known %v)", settled, ok)
			}
			_, dataBefore, _ := f.sink.snapshot()
			// Reconnect the same server account and answer the same invitation again.
			f.connection = f.node.connectCalDAV(f.proxy, f.user, "settle-reconnect-"+tc.name)
			f.node.window(time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), 7, "UTC")
			current := f.node.readInvitations("msg-settle-" + tc.name + "-" + f.tag)
			if len(current) != 1 || current[0].State != "actionable" {
				t.Fatalf("invitation after reconnect = %+v", current)
			}
			again := f.respond(current[0], "settle-again-"+tc.name, "accepted")
			result, err := f.node.submit(again)
			if err != nil {
				t.Fatalf("response after reconnect: %v", err)
			}
			for i := 1; i <= 3; i++ {
				if err := f.node.runWorker(now.Add(time.Duration(i) * time.Hour)); err != nil {
					t.Fatal(err)
				}
			}
			_, dataAfter, _ := f.sink.snapshot()
			if dataAfter-dataBefore != tc.sendsAfterReconnect {
				t.Fatalf("SMTP DATA after reconnect = %d, want %d (response receipt %+v)", dataAfter-dataBefore, tc.sendsAfterReconnect, result)
			}
			if final, _ := f.node.receipt(q.OperationID); final != settled {
				t.Fatalf("settled receipt changed after reconnect: %+v", final)
			}
			evidence[tc.name] = map[string]any{"beforeDisconnect": before, "settled": settled, "sendsAfterReconnect": tc.sendsAfterReconnect}
		})
	}
	writeCalendarEvidence(t, "round2-disconnect-settlement", evidence)
}
