package clientapi

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/jackc/pgx/v5/pgxpool"
)

const otherUIDICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:someone-else\r\nDTSTAMP:20260913T120000Z\r\nDTSTART:20260915T090000Z\r\nDTEND:20260915T100000Z\r\nSUMMARY:Other\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

// A stored resource carrying the invitation's UID that the index cannot fully
// identify, or a collection whose UID index was never built, means the event's
// existence is unknown: a response is refused as a conflict and never creates a
// second copy (no provider write, no mail).
func TestCalendarLiveUnknownExistenceNeverCreatesSecondCopy(t *testing.T) {
	rangeICS := strings.Replace(responseICS, "SUMMARY:Original\r\nEND:VEVENT\r\n", "SUMMARY:Original\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:u\r\nDTSTAMP:20260913T120000Z\r\nRECURRENCE-ID;RANGE=THISANDFUTURE:20260921T090000Z\r\nDTSTART:20260921T110000Z\r\nDTEND:20260921T120000Z\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:me@example.test\r\nSUMMARY:Future\r\nEND:VEVENT\r\n", 1)
	oversizedICS := strings.Replace(responseICS, "SUMMARY:Original\r\n", "SUMMARY:Original\r\nATTACH;ENCODING=BASE64;VALUE=BINARY:"+strings.Repeat("QUJD", (2<<20)/4+1)+"\r\n", 1)
	for _, tc := range []struct {
		name, data string
		unbuilt    bool
	}{
		{name: "range-recurrence-id", data: rangeICS},
		{name: "oversized", data: oversizedICS},
		{name: "index-not-built", data: responseICS, unbuilt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newInvitationLifetime(t, otherUIDICS, 0)
			ctx := context.Background()
			resource := calendar.Resource{Account: l.account, Connection: l.conn.ID, Calendar: l.col.ID, Kind: "caldav", ProviderID: l.col.ProviderID + "existing.ics", Revision: `"e1"`, Data: []byte(tc.data)}
			if err := l.repo.PublishProjection(ctx, l.account, l.conn.ID, 1, l.col.ID, "first", &calendar.Batch{Complete: true, Resources: []calendar.Resource{resource}, Checkpoint: "second"}, time.Now(), nil); err != nil {
				t.Fatal(err)
			}
			l.provider.resources[resource.ProviderID] = resource
			if tc.unbuilt {
				// The state migration 0036 leaves until a collection's next complete sync.
				markUIDIndexUnbuilt(t, l)
			}
			l.deliver(t, "unknown-"+tc.name, "host@example.test", "me@example.test", strings.Replace(responseICS, "VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:REQUEST\r\n", 1))
			invitations := l.read(t, "unknown-"+tc.name)
			if len(invitations) != 1 || invitations[0].CalendarEventID != nil {
				t.Fatalf("invitation = %+v", invitations)
			}
			inv := invitations[0]
			status := calendar.Participation("accepted")
			q := calendar.Command{OperationID: "unknown-" + tc.name, Connection: l.conn.ID, Generation: 1, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: &status}
			_, err := l.service.SubmitCalendar(ctx, l.principal, CalendarCommandRequest{Command: q})
			if err == nil || ProblemCategory(err) != ProblemConflict || errors.Is(err, calendar.ErrTargetCalendarRequired) {
				t.Fatalf("response with unknown existence = %v, want conflict", err)
			}
			sender := &calendarLiveMail{}
			for i := 0; i < 2; i++ {
				if err := l.worker(sender, time.Now().Add(time.Duration(i)*time.Hour)).RunOnce(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if l.provider.writes != 0 || len(sender.messages) != 0 {
				t.Fatalf("unknown existence produced provider writes=%d mail=%d", l.provider.writes, len(sender.messages))
			}
			if !tc.unbuilt {
				return
			}
			// The next complete synchronization builds the index: the stored copy resolves.
			if err := l.repo.PublishProjection(ctx, l.account, l.conn.ID, 1, l.col.ID, "second", &calendar.Batch{Complete: true, Reset: true, Resources: []calendar.Resource{l.source, resource}, Checkpoint: "rebuilt"}, time.Now(), nil); err != nil {
				t.Fatal(err)
			}
			rebuilt := l.read(t, "unknown-"+tc.name)
			if len(rebuilt) != 1 || rebuilt[0].State != "actionable" {
				t.Fatalf("invitation after the index build = %+v", rebuilt)
			}
			q.OperationID, q.Revision = "after-index-build", rebuilt[0].Revision
			admitted, err := l.service.SubmitCalendar(ctx, l.principal, CalendarCommandRequest{Command: q})
			if err != nil || admitted.Receipt.Calendar != "pending" {
				t.Fatalf("response after the index build = %+v, %v", admitted, err)
			}
			if err := l.worker(sender, time.Now().Add(3*time.Hour)).RunOnce(ctx); err != nil {
				t.Fatal(err)
			}
			// The existing copy is updated in place (If-Match), never duplicated.
			if l.provider.writes != 1 || len(l.provider.resources) != 2 || len(sender.messages) != 1 {
				t.Fatalf("after index build: writes=%d resources=%d mail=%d", l.provider.writes, len(l.provider.resources), len(sender.messages))
			}
		})
	}
}

func markUIDIndexUnbuilt(t *testing.T, l *invitationLifetime) {
	t.Helper()
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, os.Getenv("TEST_POSTGRES_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	rows, err := admin.Query(ctx, "SELECT table_schema FROM information_schema.tables WHERE table_name='node_calendar_sync_generations' AND table_schema LIKE 'clientapi_mutation_%'")
	if err != nil {
		t.Fatal(err)
	}
	var schemas []string
	for rows.Next() {
		var schema string
		if err := rows.Scan(&schema); err != nil {
			t.Fatal(err)
		}
		schemas = append(schemas, schema)
	}
	rows.Close()
	updated := int64(0)
	for _, schema := range schemas {
		tag, err := admin.Exec(ctx, "UPDATE "+schema+".node_calendar_sync_generations SET uid_indexed=false WHERE account_id=$1 AND connection_id=$2", l.account.String(), string(l.conn.ID))
		if err != nil {
			t.Fatal(err)
		}
		updated += tag.RowsAffected()
	}
	if updated == 0 {
		t.Fatal("no sync generation row to mark unbuilt")
	}
}
