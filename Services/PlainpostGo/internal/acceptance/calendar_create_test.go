package acceptance

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

// A new event on every server: written once, create-if-absent, by the worker;
// found in the week under the ID its receipt named. With guests a basic server
// gets one METHOD:REQUEST mail and a scheduling server's own delivery sends none.
func TestCalendarAcceptanceCreateEventOnEveryServer(t *testing.T) {
	config := loadCalendarE2EConfig(t)
	for _, profile := range config.Servers {
		t.Run(profile.ID, func(t *testing.T) {
			pki := newCalendarTestPKI(t)
			proxy := newDAVProxy(t, profile, pki)
			sink := newSMTPSink(t, pki)
			user := profile.user(t, "u3")
			node := newCalendarAcceptanceNode(t, sink, calendarNodeOptions{caldav: proxy.network(), identity: user.Email})
			connection := node.connectCalDAV(proxy, user, "create-setup")
			target := ""
			for _, col := range connection.Calendars {
				if col.Writable {
					target = col.ID
					break
				}
			}
			if target == "" {
				t.Fatal("no writable calendar")
			}
			tag := calendarRunTag(profile.ID)
			submit := func(id, title, start, end string, guests ...string) calendar.Receipt {
				t.Helper()
				if guests == nil {
					guests = []string{}
				}
				q := calendar.Command{OperationID: id + "-" + tag, Connection: calendar.ConnectionID(connection.ID), Generation: connection.Generation, Scope: "occurrence", Create: &calendar.Create{
					Calendar: calendar.CalendarID(target), Title: title + " " + tag, Repeat: "none", Guests: guests, Conference: "none",
					Start: calendar.CalendarTime{Kind: "date_time", Value: start, Timezone: "Europe/Zurich"},
					End:   calendar.CalendarTime{Kind: "date_time", Value: end, Timezone: "Europe/Zurich"},
				}}
				writes := len(proxy.writes())
				admitted, err := node.submit(q)
				if err != nil || admitted.Calendar != "pending" || admitted.Event == "" {
					t.Fatalf("%s admission = %+v, %v", id, admitted, err)
				}
				if len(proxy.writes()) != writes {
					t.Fatalf("%s admission performed a provider write", id)
				}
				if err := node.runWorker(time.Now()); err != nil {
					t.Fatalf("%s worker: %v", id, err)
				}
				final, ok := node.receipt(q.OperationID)
				if !ok || final.Calendar != "confirmed" || final.Revision == "" {
					t.Fatalf("%s final receipt = %+v", id, final)
				}
				// Later process lifetimes and an exact retry find nothing to do.
				for i := 1; i <= 2; i++ {
					if err := node.runWorker(time.Now().Add(time.Duration(i) * time.Hour)); err != nil {
						t.Fatal(err)
					}
				}
				if again, err := node.submit(q); err != nil || again.Calendar != "confirmed" {
					t.Fatalf("%s retry = %+v, %v", id, again, err)
				}
				added := proxy.writes()[writes:]
				if len(added) != 1 || added[0].Method != "PUT" || added[0].IfNoneMatch != "*" || added[0].IfMatch != "" {
					t.Fatalf("%s provider writes = %+v, want one create-if-absent PUT", id, added)
				}
				return final
			}

			// A year from now, so the events lie ahead of the clock the worker runs on (#15).
			zurich, err := time.LoadLocation("Europe/Zurich")
			if err != nil {
				t.Fatal(err)
			}
			day := time.Now().In(zurich).AddDate(1, 0, 0)
			at := func(days int, clock string) string { return day.AddDate(0, 0, days).Format("2006-01-02") + "T" + clock }
			plain := submit("create-plain", "Plain", at(0, "09:00:00"), at(0, "09:30:00"))
			if accepted, _, _ := sink.snapshot(); len(accepted) != 0 {
				t.Fatalf("a create without guests mailed %d", len(accepted))
			}
			from := day.AddDate(0, 0, -1)
			week := node.window(time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC), 7, "UTC")
			found := false
			for _, event := range week.Events {
				found = found || event.ID == string(plain.Event)
			}
			if !found {
				t.Fatalf("receipt names %s, not an event of the week: %+v", plain.Event, week.Events)
			}

			guest := "guest@external.calendar.test"
			invited := submit("create-guests", "Invited", at(1, "09:00:00"), at(1, "09:30:00"), guest)
			accepted, _, _ := sink.snapshot()
			if profile.Mode == "scheduling" {
				if invited.Owner != "caldav_server" || invited.Delivery != "not_needed" || len(accepted) != 0 {
					t.Fatalf("scheduling server: %+v, mail %d", invited, len(accepted))
				}
				return
			}
			if invited.Owner != "email" || invited.Delivery != "confirmed" || len(accepted) != 1 {
				t.Fatalf("basic server: %+v, mail %d", invited, len(accepted))
			}
			sent := accepted[0]
			if !strings.EqualFold(sent.From, user.Email) || len(sent.To) != 1 || sent.To[0] != guest {
				t.Fatalf("envelope from=%s to=%v", sent.From, sent.To)
			}
			if !strings.Contains(string(sent.Data), "method=REQUEST") {
				t.Fatalf("invitation isn't a REQUEST:\n%s", sent.Data)
			}
		})
	}
}

// A dev host's port discovery probes every loopback listener with HTTP and TLS. That
// isn't a mail session, and the suite's zero-mail assertions must not see it.
func TestSMTPSinkCountsOnlyWhatSpeaksSMTP(t *testing.T) {
	sink := newSMTPSink(t, newCalendarTestPKI(t))
	address := sink.listener.Addr().String()
	sessions := func() int {
		_, _, count := sink.snapshot()
		return count
	}
	for _, probe := range []string{"GET / HTTP/1.1\r\nhost: localhost\r\n\r\n", "\x16\x03\x01\x05\xc8"} {
		conn, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = conn.Write([]byte(probe))
		time.Sleep(300 * time.Millisecond)
		_ = conn.Close()
	}
	// A slow knock that never greets.
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	_ = conn.Close()
	if got := sessions(); got != 0 {
		t.Fatalf("probes counted as %d sessions", got)
	}
	conn, err = net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	reader := bufio.NewReader(conn)
	if _, err = reader.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	_, _ = conn.Write([]byte("EHLO client\r\n"))
	if _, err = reader.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	if got := sessions(); got != 1 {
		t.Fatalf("a real session counted as %d", got)
	}
}
