package postgres

import (
	"context"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"strings"
	"testing"
	"time"
)

const invitationRaw = "Content-Type: text/calendar; method=REQUEST\r\nFrom: org@example.test\r\nTo: me@example.test\r\n\r\nBEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:u\r\nDTSTAMP:20260913T080000Z\r\nDTSTART:20260914T090000Z\r\nORGANIZER:mailto:org@example.test\r\nATTENDEE:mailto:me@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func TestInvitationLiveDurableIngressAndScope(t *testing.T) {
	r, logical := liveRepository(t)
	ctx := context.Background()
	if err := r.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	n, err := provider.NormalizeMIMEMessage(strings.NewReader(invitationRaw))
	if err != nil {
		t.Fatal(err)
	}
	delta := testDelta(logical, 1, "m", "t", "1", "body", 0)
	delta.Messages[0].Attachments = nil
	delta.Messages[0].From = []mail.Address{{Mailbox: "org@example.test"}}
	delta.Messages[0].To = []mail.Address{{Mailbox: "me@example.test"}}
	for _, p := range n.CalendarParts {
		delta.Messages[0].CalendarParts = append(delta.Messages[0].CalendarParts, mail.CalendarPart{Path: p.Path, Method: p.Method, ContentType: p.ContentType})
	}
	if _, err := r.CommitProjectionDelta(ctx, liveAccount, delta); err != nil {
		t.Fatal(err)
	}
	parts, _, err := r.InvitationParts(ctx, liveAccount, "m")
	if err != nil || len(parts) != 1 || parts[0].Method != "REQUEST" || len(parts[0].Bytes) != 0 {
		t.Fatalf("descriptor %+v %v", parts, err)
	}
	body := strings.SplitN(invitationRaw, "\r\n\r\n", 2)[1]
	duplicateMIME := "Content-Type: multipart/mixed; boundary=invite\r\n\r\n--invite\r\nContent-Type: text/calendar; method=REQUEST\r\n\r\n" + body + "\r\n--invite\r\nContent-Type: text/calendar; method=REQUEST\r\nContent-Disposition: attachment; filename=renamed.ics\r\n\r\n" + body + "\r\n--invite--\r\n"
	decoded, err := provider.DecodeCalendarParts(strings.NewReader(duplicateMIME))
	if len(decoded) != 2 {
		t.Fatalf("inline/attached copies=%d", len(decoded))
	}
	if err != nil {
		t.Fatal(err)
	}
	s := calendar.InvitationService{Store: r, ParseInvitations: ical.ParseInvitations, MessageIdentity: r.InvitationMessageIdentity}
	got, err := s.IngestInvitation(ctx, liveAccount, "m", decoded[0].Bytes)
	if err != nil || len(got) != 1 || got[0].State != "unresolved" {
		t.Fatalf("%+v %v", got, err)
	}
	got, err = r.Invitations(ctx, liveAccount, []string{"m"})
	if err != nil || len(got) != 1 || got[0].UID != "u" {
		t.Fatalf("durability %+v %v", got, err)
	}
	foreign := identity.AccountID{8}
	got, err = r.Invitations(ctx, foreign, []string{"m"})
	if err != nil || len(got) != 0 {
		t.Fatalf("scope %+v %v", got, err)
	}
	var count int
	// An untrusted invitation can never be reconciled, so no job is queued.
	if err := r.pool.QueryRow(ctx, "SELECT count(*) FROM node_calendar_invitation_jobs WHERE account_id=$1", liveAccount.String()).Scan(&count); err != nil || count != 0 {
		t.Fatalf("jobs %d %v", count, err)
	}
	if _, err := s.IngestInvitation(ctx, liveAccount, "m", decoded[1].Bytes); err != nil {
		t.Fatal(err)
	}
	if err := r.pool.QueryRow(ctx, "SELECT count(*) FROM node_calendar_invitations").Scan(&count); err != nil || count != 1 {
		t.Fatalf("duplicate %d %v", count, err)
	}
}

func TestInvitationLiveJobClaimAndUnlinkedReview(t *testing.T) {
	r, logical := liveRepository(t)
	ctx := context.Background()
	if err := r.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	delta := testDelta(logical, 1, "m", "t", "1", "body", 0)
	if _, err := r.CommitProjectionDelta(ctx, liveAccount, delta); err != nil {
		t.Fatal(err)
	}
	v := calendar.Invitation{ID: "i", Event: "e", MessageID: "m", UID: "u", Organizer: "org", State: "actionable", Method: "REQUEST", Trusted: true}
	if err := r.UpsertInvitations(ctx, liveAccount, "m", []calendar.Invitation{v}); err != nil {
		t.Fatal(err)
	}
	jobs, err := r.PendingInvitationJobs(ctx, liveAccount)
	if err != nil || len(jobs) != 1 || !jobs[0].Trusted {
		t.Fatalf("jobs %+v %v", jobs, err)
	}
	if _, err := r.InvitationTarget(ctx, liveAccount, v); err == nil {
		t.Fatal("unsolicited gained target")
	}
	_, claimed, err := r.ClaimInvitationJob(ctx, liveAccount, "i")
	if err != nil || !claimed {
		t.Fatal("claim", err)
	}
	_, claimed, err = r.ClaimInvitationJob(ctx, liveAccount, "i")
	if err != nil || claimed {
		t.Fatal("claim replay", err)
	}
	if err := r.FinishInvitationJob(ctx, liveAccount, "i", "review", nil); err != nil {
		t.Fatal(err)
	}
	reviewed, err := r.Invitations(ctx, liveAccount, []string{"m"})
	if err != nil || len(reviewed) != 1 || reviewed[0].State != "unresolved" {
		t.Fatalf("review projection %+v %v", reviewed, err)
	}
	if err := r.FinishInvitationJob(ctx, liveAccount, "i", "done", nil); err == nil {
		t.Fatal("terminal review job was changed")
	}
}

func TestInvitationLiveReplyRequiresOutstandingOwnedEvent(t *testing.T) {
	r, store := calendarLiveStore(t)
	ctx := context.Background()
	c := calendarLiveConnection(liveAccount)
	c.AttendeeAddress = "org"
	if err := store.PutConnection(ctx, c, 0); err != nil {
		t.Fatal(err)
	}
	col := calendar.Collection{ID: "cal", Connection: c.ID, ProviderID: "/cal", Writable: true}
	if err := store.PutCollections(ctx, liveAccount, c.ID, 1, []calendar.Collection{col}); err != nil {
		t.Fatal(err)
	}
	resource := calendar.Resource{Account: liveAccount, Connection: c.ID, Calendar: col.ID, Kind: "caldav", ProviderID: "/event", Revision: "etag", Data: []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:u\r\nDTSTAMP:20260913T080000Z\r\nDTSTART:20260914T090000Z\r\nORGANIZER:mailto:org\r\nATTENDEE:mailto:guest\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")}
	event := calendar.Event{ID: "event", Key: calendar.EventKey{Account: liveAccount, Connection: c.ID, Calendar: col.ID, ProviderID: resource.ProviderID, UID: "u", Organizer: "org"}, CanEditOccurrence: true, Revision: "etag"}
	batch := calendar.Batch{Complete: true, Checkpoint: "c", Resources: []calendar.Resource{resource}}
	if err := store.PublishProjection(ctx, liveAccount, c.ID, 1, col.ID, "", &batch, time.Now(), []calendar.Event{event}); err != nil {
		t.Fatal(err)
	}
	v := calendar.Invitation{UID: "u", Organizer: "org", AttendeeAddress: "guest", Method: "REPLY", Trusted: true}
	target, err := r.InvitationTarget(ctx, liveAccount, v)
	if err != nil || target.Resource.ProviderID != "/event" {
		t.Fatalf("outstanding target %+v %v", target, err)
	}
	v.Organizer = "impostor"
	if _, err := r.InvitationTarget(ctx, liveAccount, v); err == nil {
		t.Fatal("impostor organizer gained reply target")
	}
}

type invitationReviewProvider struct {
	calendar.Provider
	resource calendar.Resource
	writes   int
}

func (p *invitationReviewProvider) Get(context.Context, calendar.Collection, string) (calendar.Resource, error) {
	return p.resource, nil
}
func (p *invitationReviewProvider) Put(_ context.Context, _ calendar.Collection, r calendar.Resource, _ string) (calendar.Resource, error) {
	p.writes++
	p.resource = r
	return r, nil
}
func TestInvitationLiveConflictingRepliesNeverReachProvider(t *testing.T) {
	r, logical := liveRepository(t)
	ctx := context.Background()
	if err := r.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	c := calendarLiveConnection(liveAccount)
	c.AttendeeAddress = "org@example.test"
	if err := r.PutConnection(ctx, c, 0); err != nil {
		t.Fatal(err)
	}
	col := calendar.Collection{ID: "cal", Connection: c.ID, ProviderID: "/cal", Writable: true}
	if err := r.PutCollections(ctx, liveAccount, c.ID, 1, []calendar.Collection{col}); err != nil {
		t.Fatal(err)
	}
	body := strings.SplitN(invitationRaw, "\r\n\r\n", 2)[1]
	resource := calendar.Resource{Account: liveAccount, Connection: c.ID, Calendar: col.ID, Kind: "caldav", ProviderID: "/event", Revision: "etag", Data: []byte(body)}
	event := calendar.Event{ID: "event", Key: calendar.EventKey{Account: liveAccount, Connection: c.ID, Calendar: col.ID, ProviderID: "/event", UID: "u", Organizer: "org@example.test"}, CanEditOccurrence: true, Revision: "etag"}
	batch := calendar.Batch{Complete: true, Checkpoint: "c", Resources: []calendar.Resource{resource}}
	if err := r.PublishProjection(ctx, liveAccount, c.ID, 1, col.ID, "", &batch, time.Now(), []calendar.Event{event}); err != nil {
		t.Fatal(err)
	}
	service := calendar.InvitationService{Store: r, ParseInvitations: ical.ParseInvitations, MessageIdentity: func(context.Context, identity.AccountID, string) (calendar.MessageProvenance, error) {
		return calendar.MessageProvenance{From: "me@example.test", Recipients: []string{"org@example.test"}, VerifiedAliases: []string{"org@example.test"}, AuthenticatedOrganizer: true}, nil
	}}
	for i, partstat := range []string{"ACCEPTED", "DECLINED"} {
		id := fmt.Sprintf("m%d", i)
		delta := testDelta(logical, 1, id, "t", fmt.Sprint(i+1), "body", uint64(i))
		if _, err := r.CommitProjectionDelta(ctx, liveAccount, delta); err != nil {
			t.Fatal(err)
		}
		reply := strings.ReplaceAll(strings.ReplaceAll(body, "METHOD:REQUEST", "METHOD:REPLY"), "ATTENDEE:", "ATTENDEE;PARTSTAT="+partstat+":")
		if _, err := service.IngestInvitation(ctx, liveAccount, id, []byte(reply)); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	p := &invitationReviewProvider{resource: resource}
	worker := calendar.InvitationReconciler{Store: r, Factory: func(context.Context, calendar.Connection) (calendar.Provider, error) { calls++; return p, nil }, Apply: ical.ReconcileInvitation}
	if err := worker.RunOnce(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	if calls != 0 || p.writes != 0 {
		t.Fatalf("semantic conflict reached provider: factories=%d writes=%d", calls, p.writes)
	}
}

func invitationJobFixture(t *testing.T) (*Repository, identity.LogicalMailboxID) {
	t.Helper()
	r, logical := liveRepository(t)
	ctx := context.Background()
	if err := r.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		d := testDelta(logical, 1, fmt.Sprintf("m%d", i), "t", fmt.Sprint(i+1), "body", uint64(i))
		if _, err := r.CommitProjectionDelta(ctx, liveAccount, d); err != nil {
			t.Fatal(err)
		}
	}
	return r, logical
}
func TestInvitationLiveDelayedPartSchedulesAfterSettlement(t *testing.T) {
	r, _ := invitationJobFixture(t)
	ctx := context.Background()
	first := calendar.Invitation{ID: "first", MessageID: "m0", UID: "one", Method: "REQUEST", State: "actionable", Trusted: true}
	if err := r.UpsertInvitations(ctx, liveAccount, "m0", []calendar.Invitation{first}); err != nil {
		t.Fatal(err)
	}
	worker := calendar.InvitationReconciler{Store: r, Factory: func(context.Context, calendar.Connection) (calendar.Provider, error) {
		t.Fatal("unlinked job reached provider")
		return nil, nil
	}, Apply: ical.ReconcileInvitation}
	if err := worker.RunOnce(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	second := first
	second.ID = "second"
	second.UID = "two"
	if err := r.UpsertInvitations(ctx, liveAccount, "m0", []calendar.Invitation{second}); err != nil {
		t.Fatal(err)
	}
	pending, err := r.PendingInvitationJobs(ctx, liveAccount)
	if err != nil || len(pending) != 1 || pending[0].ID != "second" {
		t.Fatalf("late part stranded or old replay: %+v %v", pending, err)
	}
	if err := r.UpsertInvitations(ctx, liveAccount, "m0", []calendar.Invitation{first}); err != nil {
		t.Fatal(err)
	}
	pending, err = r.PendingInvitationJobs(ctx, liveAccount)
	if err != nil || len(pending) != 1 || pending[0].ID != "second" {
		t.Fatalf("settled revision replay: %+v %v", pending, err)
	}
}
func TestInvitationLiveJobPaginationNeverStrandsMessageTail(t *testing.T) {
	r, _ := invitationJobFixture(t)
	ctx := context.Background()
	for msg := 0; msg < 2; msg++ {
		rows := []calendar.Invitation{}
		for i := 0; i < 150; i++ {
			id := fmt.Sprintf("%d-%03d", msg, i)
			rows = append(rows, calendar.Invitation{ID: calendar.InvitationID(id), MessageID: fmt.Sprintf("m%d", msg), UID: id, Method: "REQUEST", State: "actionable", Trusted: true})
		}
		if err := r.UpsertInvitations(ctx, liveAccount, fmt.Sprintf("m%d", msg), rows); err != nil {
			t.Fatal(err)
		}
	}
	worker := calendar.InvitationReconciler{Store: r, Factory: func(context.Context, calendar.Connection) (calendar.Provider, error) {
		t.Fatal("unexpected provider")
		return nil, nil
	}, Apply: ical.ReconcileInvitation}
	if err := worker.RunOnce(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	remaining, err := r.PendingInvitationJobs(ctx, liveAccount)
	if err != nil || len(remaining) != 44 {
		t.Fatalf("message tail lost: count=%d err=%v", len(remaining), err)
	}
	if err := worker.RunOnce(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	remaining, err = r.PendingInvitationJobs(ctx, liveAccount)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("jobs left %d %v", len(remaining), err)
	}
}
func TestInvitationLiveClaimImmediatelyExposesUncertainty(t *testing.T) {
	r, _ := invitationJobFixture(t)
	ctx := context.Background()
	v := calendar.Invitation{ID: "claim", MessageID: "m0", UID: "u", Method: "REQUEST", State: "actionable", Trusted: true}
	if err := r.UpsertInvitations(ctx, liveAccount, "m0", []calendar.Invitation{v}); err != nil {
		t.Fatal(err)
	}
	_, claimed, err := r.ClaimInvitationJob(ctx, liveAccount, "claim")
	if err != nil || !claimed {
		t.Fatal("claim", err)
	}
	rows, err := r.Invitations(ctx, liveAccount, []string{"m0"})
	if err != nil || len(rows) != 1 || rows[0].State != "unresolved" {
		t.Fatalf("crashed claim still actionable: %+v %v", rows, err)
	}
	pending, err := r.PendingInvitationJobs(ctx, liveAccount)
	if err != nil || len(pending) != 0 {
		t.Fatal("uncertain claim automatically retried", err)
	}
}

func invitationLinkedFixture(t *testing.T) (*Repository, calendar.Resource, calendar.Invitation) {
	t.Helper()
	r, _ := invitationJobFixture(t)
	ctx := context.Background()
	c := calendarLiveConnection(liveAccount)
	c.AttendeeAddress = "me@example.test"
	if err := r.PutConnection(ctx, c, 0); err != nil {
		t.Fatal(err)
	}
	col := calendar.Collection{ID: "cal", Connection: c.ID, ProviderID: "/cal", Writable: true}
	if err := r.PutCollections(ctx, liveAccount, c.ID, 1, []calendar.Collection{col}); err != nil {
		t.Fatal(err)
	}
	body := strings.SplitN(invitationRaw, "\r\n\r\n", 2)[1]
	body = strings.Replace(body, "DTSTART:20260914T090000Z", "DTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nRRULE:FREQ=DAILY;COUNT=3", 1)
	resource := calendar.Resource{Account: liveAccount, Connection: c.ID, Calendar: col.ID, Kind: "caldav", ProviderID: "/event", Revision: "etag", Data: []byte(body)}
	event := calendar.Event{ID: "event", Key: calendar.EventKey{Account: liveAccount, Connection: c.ID, Calendar: col.ID, ProviderID: "/event", UID: "u", Organizer: "org@example.test"}, Revision: "etag"}
	batch := calendar.Batch{Complete: true, Checkpoint: "c", Resources: []calendar.Resource{resource}}
	if err := r.PublishProjection(ctx, liveAccount, c.ID, 1, col.ID, "", &batch, time.Now(), []calendar.Event{event}); err != nil {
		t.Fatal(err)
	}
	v := calendar.Invitation{ID: "linked", MessageID: "m0", UID: "u", Organizer: "org@example.test", AttendeeAddress: "me@example.test", Method: "REQUEST", Trusted: true, State: "actionable"}
	match, err := r.ResolveInvitation(ctx, liveAccount, c.ID, v)
	if err != nil {
		t.Fatal("index resolution of the linked copy:", err)
	}
	if err := r.LinkInvitation(ctx, liveAccount, match, v); err != nil {
		t.Fatal(err)
	}
	return r, resource, v
}
func TestInvitationLiveFirstDetachedUsesLinkedMaster(t *testing.T) {
	r, _, v := invitationLinkedFixture(t)
	v.RecurrenceID = "2026-09-15T09:00:00Z"
	for _, method := range []string{"REQUEST", "CANCEL"} {
		v.Method = method
		if _, err := r.InvitationTarget(context.Background(), liveAccount, v); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
	}
}

type invitationCrashStore struct {
	*Repository
	crash bool
}

func (s invitationCrashStore) FinishInvitationJob(ctx context.Context, a identity.AccountID, id, state string, result *calendar.InvitationResult) error {
	if s.crash {
		return errors.New("simulated process stop before durable finish")
	}
	return s.Repository.FinishInvitationJob(ctx, a, id, state, result)
}

type invitationETagProvider struct {
	calendar.Provider
	resource calendar.Resource
	writes   int
	stop     bool
}

func (p *invitationETagProvider) Get(context.Context, calendar.Collection, string) (calendar.Resource, error) {
	return p.resource, nil
}
func (p *invitationETagProvider) Put(_ context.Context, _ calendar.Collection, r calendar.Resource, expected string) (calendar.Resource, error) {
	if expected != p.resource.Revision {
		return calendar.Resource{}, calendar.ErrConflict
	}
	p.writes++
	r.Revision = fmt.Sprintf("etag-%d", p.writes)
	r.Data = []byte(strings.Replace(string(r.Data), "END:VCALENDAR", "X-SERVER:authoritative\r\nEND:VCALENDAR", 1))
	p.resource = r
	if p.stop {
		return calendar.Resource{}, errors.New("lost write response")
	}
	return r, nil
}
func TestInvitationLiveAuthoritativeResourceAndCrashFences(t *testing.T) {
	for _, phase := range []string{"complete", "after_provider_io", "before_finish"} {
		t.Run(phase, func(t *testing.T) {
			r, resource, base := invitationLinkedFixture(t)
			ctx := context.Background()
			for i, day := range []string{"15", "16"} {
				v := base
				v.ID = calendar.InvitationID(fmt.Sprintf("update-%d", i))
				v.RecurrenceID = "2026-09-" + day + "T09:00:00Z"
				payload := strings.Replace(string(resource.Data), "RRULE:FREQ=DAILY;COUNT=3", "RECURRENCE-ID:202609"+day+"T090000Z\r\nSEQUENCE:1", 1)
				payload = strings.ReplaceAll(payload, "DTSTART:20260914T090000Z", "DTSTART:202609"+day+"T110000Z")
				payload = strings.ReplaceAll(payload, "DTEND:20260914T100000Z", "DTEND:202609"+day+"T120000Z")
				parsed, err := ical.ParseInvitations([]byte(payload))
				if err != nil {
					t.Fatal(err)
				}
				v.Payload = []byte(payload)
				v.Sequence = parsed[0].Sequence
				v.Stamp = parsed[0].Stamp
				if err := r.UpsertInvitations(ctx, liveAccount, "m0", []calendar.Invitation{v}); err != nil {
					t.Fatal(err)
				}
				if phase != "complete" {
					break
				}
			}
			p := &invitationETagProvider{resource: resource, stop: phase == "after_provider_io"}
			worker := calendar.InvitationReconciler{Store: invitationCrashStore{r, phase == "before_finish"}, Factory: func(context.Context, calendar.Connection) (calendar.Provider, error) { return p, nil }, Apply: ical.ReconcileInvitation}
			err := worker.RunOnce(ctx, liveAccount)
			if phase == "before_finish" && err == nil {
				t.Fatal("missing finish fault")
			}
			if phase != "before_finish" && err != nil {
				t.Fatal(err)
			}
			if phase != "complete" {
				rows, err := r.Invitations(ctx, liveAccount, []string{"m0"})
				if err != nil || len(rows) != 1 || rows[0].State != "unresolved" {
					t.Fatalf("crash remained actionable: %+v %v", rows, err)
				}
				worker.Store = r
				if err := worker.RunOnce(ctx, liveAccount); err != nil {
					t.Fatal(err)
				}
				if p.writes != 1 {
					t.Fatalf("uncertain effect replayed: %d", p.writes)
				}
				return
			}
			stored, err := r.Resources(ctx, liveAccount, []calendar.CalendarID{"cal"})
			if err != nil || len(stored) != 1 || stored[0].Revision != "etag-2" || string(stored[0].Data) != string(p.resource.Data) || p.writes != 2 {
				t.Fatalf("authoritative result lost: %+v writes=%d %v", stored, p.writes, err)
			}
			coordinator := calendar.NewCoordinator(r, nil, func(ctx context.Context, res calendar.Resource, w calendar.Window) ([]calendar.Event, error) {
				doc, err := ical.Decode(res.Data)
				if err != nil {
					return nil, err
				}
				events, err := ical.Project(ctx, doc, calendar.EventKey{Account: res.Account, Connection: res.Connection, Calendar: res.Calendar, ProviderID: res.ProviderID}, w)
				for i := range events {
					events[i].Revision = res.Revision
				}
				return events, err
			}, time.Now)
			snapshot, err := coordinator.Read(ctx, liveAccount, []calendar.CalendarID{"cal"}, calendar.Window{Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC), Timezone: "UTC"})
			if err != nil || len(snapshot.Events) != 3 {
				t.Fatalf("public projection: %+v %v", snapshot, err)
			}
			moved := 0
			for _, event := range snapshot.Events {
				if strings.Contains(event.Start.Value, "T11:00:00") {
					moved++
				}
			}
			if moved != 2 {
				t.Fatalf("partial occurrence projection %+v", snapshot.Events)
			}
		})
	}
}
