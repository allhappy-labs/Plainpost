package ffi

import (
	"bytes"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/mail"
)

// TestCalendarDeviceAcceptance is the device engine against real CalDAV servers (P7-e1;
// Scripts/test-calendar-e2e.sh --fixture --device starts sabre/dav (basic), Baikal (RFC 6638 scheduling) and Radicale
// (sync-token) and names them in PLAINPOST_CALENDAR_E2E_CONFIG). It lives here, not in internal/acceptance: the
// device engine runs on core-calendar.sqlite, and nothing outside the core may link the core's SQLite store
// (internal/boundary). Per server, through the ABI of a writer core: setup, a seeded event synced into the window,
// a create whose PUT reply the proxy loses (read back: ONE event) with its retry, an RSVP to an invitation that came
// by mail, and the disconnect. A basic server's invitation and reply go out once through the device outbox's SMTP;
// a scheduling server delivers them itself (no SMTP).
func TestCalendarDeviceAcceptance(t *testing.T) {
	path := os.Getenv("PLAINPOST_CALENDAR_E2E_CONFIG")
	if path == "" {
		t.Skip("PLAINPOST_CALENDAR_E2E_CONFIG names the servers (Scripts/test-calendar-e2e.sh --fixture --device)")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Servers []acceptanceServer `json:"servers"`
	}
	if err := json.Unmarshal(raw, &config); err != nil || len(config.Servers) == 0 {
		t.Fatalf("config: %v", err)
	}
	for _, server := range config.Servers {
		t.Run(server.ID, func(t *testing.T) { runDeviceAcceptance(t, server) })
	}
}

type acceptanceServer struct {
	ID       string `json:"id"`
	Mode     string `json:"mode"`
	Upstream string `json:"upstream"`
	Users    []struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Email    string `json:"email"`
		Calendar string `json:"calendar"`
	} `json:"users"`
}

// lossyProxy is the TLS front of a plain-HTTP server (the device refuses http): it forwards everything, and loses
// the reply of the next PUT when told to (the PUT has applied).
type lossyProxy struct {
	mu       sync.Mutex
	dropPut  bool
	server   *httptest.Server
	upstream *url.URL
}

func newLossyProxy(t *testing.T, upstream string) *lossyProxy {
	u, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	p := &lossyProxy{upstream: u}
	forward := httputil.NewSingleHostReverseProxy(u)
	p.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = u.Host
		if r.Method == http.MethodPut {
			p.mu.Lock()
			drop := p.dropPut
			p.dropPut = false
			p.mu.Unlock()
			if drop {
				recorder := httptest.NewRecorder()
				forward.ServeHTTP(recorder, r)
				if hijacker, ok := w.(http.Hijacker); ok {
					if conn, _, err := hijacker.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
			}
		}
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *lossyProxy) loseNextPutReply() {
	p.mu.Lock()
	p.dropPut = true
	p.mu.Unlock()
}

// davRequest talks to the upstream directly (basic auth), for seeding and checks.
func davRequest(t *testing.T, server acceptanceServer, user int, method, path string, body []byte, headers map[string]string) (int, []byte) {
	t.Helper()
	request, err := http.NewRequest(method, strings.TrimRight(server.Upstream, "/")+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.SetBasicAuth(server.Users[user].Username, server.Users[user].Password)
	for k, v := range headers {
		request.Header.Set(k, v)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var out bytes.Buffer
	_, _ = out.ReadFrom(response.Body)
	return response.StatusCode, out.Bytes()
}

func runDeviceAcceptance(t *testing.T, server acceptanceServer) {
	// The last plain user: a scheduling server's "organizer" stays the organizer.
	user := len(server.Users) - 1
	for user > 0 && server.Users[user].Username == "organizer" {
		user--
	}
	who := server.Users[user]
	domain := who.Email[strings.Index(who.Email, "@")+1:]
	run := make([]byte, 4)
	_, _ = rand.Read(run)
	tag := hex.EncodeToString(run)
	proxy := newLossyProxy(t, server.Upstream)
	calendarTestRoots = certPool(proxy.server)
	t.Cleanup(func() { calendarTestRoots, jobsTestAnchors = nil, nil })

	w := newAccountWorld(t, nil)
	port, der, smtpID := w.smtpFixture("plain", "pw")
	anchor, _ := base64.StdEncoding.DecodeString(der)
	jobsTestAnchors = [][]byte{anchor}
	w.vault.set("acc_me/imapPassword", "pw")
	w.vault.set("acc_me/smtpPassword", "pw")
	w.ok(w.call(fmt.Sprintf(`{"kind":"RegisterAccount","accountID":"acc_me","email":%q,"username":"me@example.com",`+
		`"servers":{"imap":{"host":"127.0.0.1","port":993,"security":"ssl"},"smtp":{"host":"127.0.0.1","port":%d,"security":"implicitTLS"}},`+
		`"authKind":"password","secretRefs":{"imapPassword":{"accountID":"acc_me","kind":"imapPassword"},"smtpPassword":{"accountID":"acc_me","kind":"smtpPassword"}}}`, who.Email, port)))
	w.ok(w.submit(`{"kind":"ResetStore","force":true}`)) // an outbox that trusts the fixture's roots
	// The host finishes its storage import before the reset outbox may enqueue: until then the Direct engine holds
	// the iMIP mail (OutboxHeld), so a basic server's invitation would never leave.
	w.ok(w.submit(`{"kind":"CarryOverHeld"}`))
	dw := &directWorld{accountWorld: w, smtpID: smtpID}

	// An event already on the server (its days move with directWindow's, issue #12).
	seed := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Plainpost device acceptance//EN\r\nBEGIN:VEVENT\r\nUID:seed-" + tag + "\r\nDTSTAMP:" + directICalDay(1) + "T090000Z\r\n" +
		"DTSTART;TZID=Europe/Berlin:" + directICalDay(13) + "T100000\r\nDTEND;TZID=Europe/Berlin:" + directICalDay(13) + "T103000\r\nSUMMARY:Seeded " + tag + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if status, _ := davRequest(t, server, user, "PUT", who.Calendar+"seed-"+tag+".ics", []byte(seed), map[string]string{"Content-Type": "text/calendar; charset=utf-8"}); status != 201 && status != 204 {
		t.Fatalf("seed PUT %d", status)
	}
	// The invitation the user receives (by mail; on a scheduling server the organizer's server also delivers it to the
	// user's calendar, which the setup's first sync reads).
	organizer := "organizer-" + tag + "@" + domain
	if server.Mode == "scheduling" {
		organizer = "organizer@" + domain
	}
	invitation := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Organizer//EN\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:invite-" + tag + "@" + domain + "\r\n" +
		"DTSTAMP:" + directICalDay(10) + "T090000Z\r\nDTSTART:" + directICalDay(16) + "T150000Z\r\nDTEND:" + directICalDay(16) + "T160000Z\r\nSEQUENCE:0\r\nSUMMARY:Review " + tag + "\r\n" +
		"ORGANIZER:mailto:" + organizer + "\r\nATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:" + who.Email + "\r\n" +
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:" + organizer + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if server.Mode == "scheduling" {
		organizerUser := -1
		for i, u := range server.Users {
			if u.Username == "organizer" {
				organizerUser = i
			}
		}
		if organizerUser < 0 {
			t.Fatal("a scheduling server needs its organizer user")
		}
		event := strings.Replace(strings.Replace(invitation, "METHOD:REQUEST\r\n", "", 1), "-//Organizer//EN", "-//Plainpost device acceptance//EN", 1)
		if status, _ := davRequest(t, server, organizerUser, "PUT", server.Users[organizerUser].Calendar+"invite-"+tag+".ics", []byte(event), map[string]string{"Content-Type": "text/calendar; charset=utf-8"}); status != 201 && status != 204 {
			t.Fatalf("organizer PUT %d", status)
		}
	}
	// Setup on the user's calendar collection.
	endpoint := proxy.server.URL + who.Calendar
	result := w.ok(w.submit(fmt.Sprintf(`{"kind":"CalendarConfigure","accountID":"acc_me","command":{"kind":"caldav","operationID":"setup-%s","expectedGeneration":0,`+
		`"caldav":{"endpoint":%q,"username":%q,"password":%q,"approvedRedirectOrigins":[]}}}`, tag, endpoint, who.Username, who.Password))).CalendarConnectionResult
	if result == nil || result.State != api.CalendarWireStepStateConfirmed || len(result.Connection.Calendars) == 0 {
		t.Fatalf("setup %+v", result)
	}
	connection := result.Connection
	scheduling := false
	for _, c := range connection.Calendars {
		scheduling = scheduling || c.Scheduling
	}
	if scheduling != (server.Mode == "scheduling") {
		t.Fatalf("%s: scheduling %v, mode %s", server.ID, scheduling, server.Mode)
	}

	// The seeded event syncs into the window (a refresh within 30 s of the setup's own first sync is throttled, by
	// design: the event is on the server before the setup).
	refreshed := w.ok(w.submit(`{"kind":"CalendarRefresh","accountIDs":["acc_me"],` + directWindow + `,"subscribe":false}`)).CalendarRefreshResult
	if len(refreshed.Accounts) != 1 || refreshed.Accounts[0].Problem != nil {
		raw, _ := json.Marshal(refreshed)
		t.Fatalf("refresh %s", raw)
	}
	titles := func() map[string]int {
		window := w.ok(w.call(`{"kind":"CalendarWindow","accountIDs":["acc_me"],` + directWindow + `,"showDeclined":true}`)).CalendarWindowResult
		out := map[string]int{}
		for _, e := range window.Events {
			out[e.Event.Title]++
		}
		return out
	}
	if got := titles(); got["Seeded "+tag] != 1 {
		window := w.ok(w.call(`{"kind":"CalendarWindow","accountIDs":["acc_me"],` + directWindow + `,"showDeclined":true}`)).CalendarWindowResult
		raw, _ := json.Marshal(window.Accounts)
		refreshedRaw, _ := json.Marshal(refreshed)
		t.Fatalf("window %v: accounts %s, refresh %s, calendars %d", got, raw, refreshedRaw, len(connection.Calendars))
	}

	// A create with a guest whose PUT reply is lost: read back, ONE event; the app's retry is the same operation.
	proxy.loseNextPutReply()
	guest := "guest-" + tag + "@" + domain
	create := strings.Replace(directCreate("create-"+tag, connection, fmt.Sprintf("%q", guest)), `"title":"Design sync"`, `"title":"Design sync `+tag+`"`, 1)
	w.ok(w.submit(create))
	w.ok(w.submit(create))
	created := dw.waitReceipt("create-"+tag, func(r api.CalendarWireReceipt) bool {
		return r.Calendar == api.CalendarWireStepStateConfirmed && r.Delivery != api.CalendarWireStepStatePending && r.Delivery != api.CalendarWireStepStateInFlight
	})
	// The window shows it once the create's own refresh published it (the app hears calendarChanged{window}).
	deadline := time.Now().Add(15 * time.Second)
	for titles()["Design sync "+tag] == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if got := titles(); got["Design sync "+tag] != 1 {
		t.Fatalf("%d created events in the window, want ONE (%+v)", got["Design sync "+tag], created)
	}
	smtpTo := func(to string) int {
		n := 0
		for _, m := range dw.smtpMessages() {
			for _, r := range m.To {
				if r == to {
					n++
				}
			}
		}
		return n
	}
	if scheduling {
		if created.Owner != api.CalendarWireDeliveryCaldavServer || smtpTo(guest) != 0 {
			t.Fatalf("a scheduling server's create %+v mailed %d", created, smtpTo(guest))
		}
	} else if created.Owner != api.CalendarWireDeliveryEmail || created.Delivery != api.CalendarWireStepStateConfirmed || smtpTo(guest) != 1 {
		t.Fatalf("a basic server's create %+v mailed %d invitations, want one", created, smtpTo(guest))
	}

	// An RSVP to the invitation that came by mail.
	seedDeviceInvitation(t, w, "msg-"+tag, who.Email, organizer, invitation)
	invitations := w.ok(w.call(fmt.Sprintf(`{"kind":"CalendarInvitations","accountID":"acc_me","messageIDs":["msg-%s"]}`, tag))).CalendarInvitationsResult.Invitations
	if len(invitations) != 1 || invitations[0].State != api.CalendarWireInvitationStateActionable {
		t.Fatalf("invitations %+v", invitations)
	}
	v := invitations[0]
	rsvp := fmt.Sprintf(`{"kind":"CalendarCommand","accountID":"acc_me","command":{"operationID":"rsvp-%s","connectionID":%q,"generation":%d,"eventID":%q,"invitationID":%q,"revision":%q,"scope":"occurrence","response":"accepted"}}`,
		tag, connection.ID, connection.Generation, v.EventID, v.ID, v.Revision)
	w.ok(w.submit(rsvp))
	w.ok(w.submit(rsvp))
	replied := dw.waitReceipt("rsvp-"+tag, func(r api.CalendarWireReceipt) bool {
		return r.Calendar == api.CalendarWireStepStateConfirmed && r.Delivery != api.CalendarWireStepStatePending && r.Delivery != api.CalendarWireStepStateInFlight
	})
	if scheduling {
		if smtpTo(organizer) != 0 {
			t.Fatalf("a scheduling server's RSVP %+v went by SMTP", replied)
		}
	} else if replied.Delivery != api.CalendarWireStepStateConfirmed || smtpTo(organizer) != 1 {
		t.Fatalf("a basic server's RSVP %+v sent %d REPLYs, want one", replied, smtpTo(organizer))
	}
	time.Sleep(200 * time.Millisecond)
	if !scheduling && smtpTo(organizer) != 1 {
		t.Fatal("the RSVP's REPLY went out twice")
	}

	// Disconnect: the calendar-scope password goes, mail's stays.
	w.ok(w.submit(fmt.Sprintf(`{"kind":"CalendarDisconnect","accountID":"acc_me","operationID":"disconnect-%s","connectionID":%q,"expectedGeneration":%d}`, tag, connection.ID, connection.Generation)))
	deadline = time.Now().Add(5 * time.Second)
	for {
		_, left := w.vault.secret("acc_me/calendarPassword/" + connection.ID)
		if !left {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the disconnect left the CalDAV password")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// seedDeviceInvitation stores a received message with a calendar part, as a device sync (P7-i1) would.
func seedDeviceInvitation(t *testing.T, w *accountWorld, messageID, to, from, ics string) {
	t.Helper()
	c := lookup(w.handle)
	if err := c.sync.store.ExecForTest(c.ctx, `INSERT INTO messages (id, thread_id, from_email, subject, preview, smart_category, account_id, to_emails)
        VALUES (?, 'thr-invite', ?, 'Invitation', 'Invitation', 'primary', 'acc_me', ?)`, messageID, from, to); err != nil {
		t.Fatal(err)
	}
	if err := c.sync.store.ExecForTest(c.ctx, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES ('acc_me', 'INBOX', 1, 43, ?)`, messageID); err != nil {
		t.Fatal(err)
	}
	db, release, err := c.calendarStore(c.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	account, _ := device.AccountIdentity("acc_me")
	if err := db.SaveInvitationParts(c.ctx, account, messageID, []mail.CalendarPart{{Path: "2", Method: "REQUEST", ContentType: "text/calendar", Bytes: []byte(ics)}}); err != nil {
		t.Fatal(err)
	}
}

func certPool(server *httptest.Server) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	return pool
}
