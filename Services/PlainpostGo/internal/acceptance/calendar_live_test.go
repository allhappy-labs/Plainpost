package acceptance

// Live calendar acceptance owners, executed only by
// `Scripts/test-calendar-e2e.sh --live` with explicit authorization. They reuse
// the fixture Node assembly with the production outbound policy (public-network
// CalDAV, system trust roots, default Google client) and real SMTP/IMAP.
//
// Safety: the runner and these owners independently validate the authorization
// scope and the recipient allowlist before any send. Every address a provider
// or SMTP could notify is re-checked against the allowlist at the point of use.
// Config values are never logged; evidence carries only opaque case IDs,
// outcomes and counts.

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
	smtpwire "github.com/allhappy-labs/plainpost/services/core/provider/smtp/wire"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
)

const (
	calendarLiveAuthorizedEnv = "PLAINPOST_CALENDAR_LIVE_AUTHORIZED"
	calendarLiveConfigEnv     = "PLAINPOST_CALENDAR_TEST_CONFIG"
	calendarLiveScope         = "plainpost-calendar-live-acceptance-v1"
)

var calendarLiveCaseIDs = []string{"live-google-edit", "live-purelymail-edit", "live-basic-rsvp-organizer-evidence", "live-scheduling-server-zero-smtp", "live-google-rsvp"}

type calendarLiveConfig struct {
	Authorization struct {
		Scope      string `json:"scope"`
		ApprovedBy string `json:"approvedBy"`
		ApprovedAt string `json:"approvedAt"`
	} `json:"authorization"`
	RecipientAllowlist []string                    `json:"recipientAllowlist"`
	Cases              map[string]calendarLiveCase `json:"cases"`
}

type calendarLiveCase struct {
	DedicatedTestCalendar bool                    `json:"dedicatedTestCalendar"`
	Organizer             string                  `json:"organizer"`
	Attendee              string                  `json:"attendee"`
	Recipients            []string                `json:"recipients"`
	Guests                []string                `json:"guests"`
	CalDAV                *calendarLiveCalDAV     `json:"caldav"`
	OrganizerCalDAV       *calendarLiveCalDAV     `json:"organizerCaldav"`
	Google                *calendarLiveGoogle     `json:"google"`
	OrganizerReadback     *calendarLiveGoogle     `json:"organizerGoogle"`
	SMTP                  *calendarLiveMailServer `json:"smtp"`
	OrganizerIMAP         *calendarLiveMailServer `json:"organizerImap"`
}

type calendarLiveCalDAV struct {
	Endpoint    string `json:"endpoint"`
	Username    string `json:"username"`
	Password    string `json:"password"`
	CalendarURL string `json:"calendarURL"`
}

type calendarLiveGoogle struct {
	ClientID            string `json:"clientID"`
	ClientSecret        string `json:"clientSecret"`
	RedirectURI         string `json:"redirectURI"`
	AuthorizationCode   string `json:"authorizationCode"`
	CodeVerifier        string `json:"codeVerifier"`
	CalendarID          string `json:"calendarID"`
	EventID             string `json:"eventID"`
	ReadbackAccessToken string `json:"readbackAccessToken"`
}

type calendarLiveMailServer struct {
	Host     string `json:"host"`
	Port     uint16 `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
}

var calendarLiveAddress = regexp.MustCompile(`^[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}$`)

func (c calendarLiveConfig) allowlisted(addresses ...string) error {
	allowed := map[string]bool{}
	for _, a := range c.RecipientAllowlist {
		allowed[strings.ToLower(a)] = true
	}
	for _, a := range addresses {
		a = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(a), "mailto:"))
		if !allowed[a] {
			return errors.New("recipient is not allowlisted")
		}
	}
	return nil
}

// validateCalendarLiveConfig mirrors the runner's validator. It never returns
// config values in its errors.
func validateCalendarLiveConfig(c calendarLiveConfig) error {
	if c.Authorization.Scope != calendarLiveScope || c.Authorization.ApprovedBy == "" || c.Authorization.ApprovedAt == "" {
		return errors.New("authorization scope/approval missing")
	}
	if len(c.RecipientAllowlist) == 0 || len(c.RecipientAllowlist) > 32 {
		return errors.New("recipient allowlist missing or too large")
	}
	for _, a := range c.RecipientAllowlist {
		if !calendarLiveAddress.MatchString(a) {
			return errors.New("allowlist entry is not an exact address")
		}
	}
	known := map[string]bool{}
	for _, id := range calendarLiveCaseIDs {
		known[id] = true
	}
	for id, lc := range c.Cases {
		if !known[id] {
			return errors.New("unknown case id")
		}
		if !lc.DedicatedTestCalendar {
			return errors.New("case does not use a dedicated test calendar")
		}
		addresses := append(append([]string{}, lc.Recipients...), lc.Guests...)
		for _, a := range []string{lc.Organizer, lc.Attendee} {
			if a != "" {
				addresses = append(addresses, a)
			}
		}
		if err := c.allowlisted(addresses...); err != nil {
			return err
		}
		for _, dav := range []*calendarLiveCalDAV{lc.CalDAV, lc.OrganizerCalDAV} {
			if dav == nil {
				continue
			}
			endpoint, err := url.Parse(dav.Endpoint)
			target, targetErr := url.Parse(dav.CalendarURL)
			if err != nil || targetErr != nil || endpoint.Scheme != "https" || target.Scheme != "https" || !strings.EqualFold(endpoint.Host, target.Host) || !strings.HasSuffix(target.Path, "/") {
				return errors.New("CalDAV calendar must be an https collection on the endpoint origin")
			}
		}
	}
	return nil
}

func loadCalendarLiveCase(t *testing.T, id string) (calendarLiveConfig, calendarLiveCase) {
	t.Helper()
	if os.Getenv(calendarLiveAuthorizedEnv) != "1" {
		t.Skipf("%s requires explicit live authorization", id)
	}
	path := os.Getenv(calendarLiveConfigEnv)
	info, err := os.Lstat(path)
	if path == "" || err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		t.Fatal("live config must be an owner-only regular file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("live config unreadable")
	}
	var config calendarLiveConfig
	if json.Unmarshal(raw, &config) != nil {
		t.Fatal("live config is not JSON")
	}
	if err := validateCalendarLiveConfig(config); err != nil {
		t.Fatalf("live config invalid: %v", err)
	}
	lc, ok := config.Cases[id]
	if !ok {
		t.Fatalf("live config has no %s case (BLOCKED)", id)
	}
	return config, lc
}

func liveUser(dav *calendarLiveCalDAV, email string) calendarServerUser {
	target, _ := url.Parse(dav.CalendarURL)
	return calendarServerUser{Username: dav.Username, Password: dav.Password, Email: email, Calendar: target.Path}
}

func liveDirect(t *testing.T, dav *calendarLiveCalDAV, email string) davDirect {
	target, _ := url.Parse(dav.CalendarURL)
	return davDirect{t: t, upstream: target.Scheme + "://" + target.Host, user: liveUser(dav, email), client: &http.Client{Timeout: 30 * time.Second}}
}

func (d davDirect) remove(name string) {
	d.t.Helper()
	resp, _ := d.do("DELETE", d.user.Calendar+name, nil, nil)
	if resp.StatusCode != 204 && resp.StatusCode != 200 && resp.StatusCode != 404 {
		d.t.Errorf("cleanup DELETE status %d", resp.StatusCode)
	}
}

func liveMailSession(config calendarLiveConfig, server *calendarLiveMailServer) *smtpMailSession {
	return &smtpMailSession{endpoint: smtpwire.Endpoint{Host: server.Host, Port: server.Port}, username: server.Username, secret: server.Password,
		tlsConfig: func(string) *tls.Config { return &tls.Config{MinVersion: tls.VersionTLS12} },
		allowed:   func(recipients []string) error { return config.allowlisted(recipients...) }}
}

// refusingSink is an SMTP boundary that must never be used.
func refusingMailSession(t *testing.T) *smtpMailSession {
	return &smtpMailSession{allowed: func([]string) error {
		t.Error("Plainpost SMTP was used where the server owns delivery")
		return errors.New("refused")
	}}
}

func TestCalendarLivePurelymailEdit(t *testing.T) {
	config, lc := loadCalendarLiveCase(t, "live-purelymail-edit")
	if lc.CalDAV == nil {
		t.Fatal("live-purelymail-edit requires caldav (BLOCKED)")
	}
	node := newCalendarAcceptanceNode(t, nil, calendarNodeOptions{mail: liveMailSession(config, &calendarLiveMailServer{})})
	direct := liveDirect(t, lc.CalDAV, lc.Attendee)
	tag := calendarRunTag("live")
	name := "plainpost-live-edit-" + tag + ".ics"
	direct.put(name, fmt.Sprintf(genericSeriesICS, tag))
	defer direct.remove(name)
	connection := node.connectCalDAVEndpoint(lc.CalDAV.Endpoint, liveUser(lc.CalDAV, lc.Attendee), "live-purelymail-setup")
	week := time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)
	occurrences := eventsWithTitle(node.window(week, 7, "UTC"), "Original series "+tag)
	if len(occurrences) != 3 {
		t.Fatalf("live series projected %d occurrences", len(occurrences))
	}
	edit := calendar.Edit{Title: "Live renamed " + tag, Location: occurrences[0].Location, Notes: occurrences[0].Notes}
	receipt, err := node.submit(calendar.Command{OperationID: "live-purelymail-edit", Connection: calendar.ConnectionID(connection.ID), Generation: connection.Generation, Event: calendar.EventID(occurrences[0].ID), Revision: occurrences[0].Revision, Scope: "series", Edit: &edit})
	if err != nil || receipt.Calendar != "confirmed" {
		t.Fatalf("live edit receipt = %v, %v", receipt.Calendar, err)
	}
	doc, _ := direct.get(name)
	requireLines(t, "live readback", doc, "SUMMARY:Live renamed "+tag, "RRULE:FREQ=DAILY;COUNT=5", "EXDATE:20260917T120000Z", "X-SERIES-FIELD:keep-series", "RECURRENCE-ID:20260916T120000Z", "X-EXCEPTION-FIELD:keep-exception")
	// Relaunch: a new Node process over the same durable state reads the edit.
	relaunched := node.window(week, 7, "UTC")
	if len(eventsWithTitle(relaunched, "Live renamed "+tag)) != 3 {
		t.Fatal("edit not visible after refresh")
	}
	writeCalendarEvidence(t, "live-purelymail-edit", map[string]any{"case": "live-purelymail-edit", "outcome": "PASS", "calendar": receipt.Calendar})
}

// oauth is the live Desktop-app client the Node exchanges with; the redirect is
// the loopback URI the authorization code was issued for.
func (g *calendarLiveGoogle) oauth() *clientapi.CalendarOAuthConfig {
	return &clientapi.CalendarOAuthConfig{ClientID: g.ClientID, ClientSecret: func() ([]byte, error) { return []byte(g.ClientSecret), nil }}
}

func liveGoogleSetup(t *testing.T, node *calendarAcceptanceNode, g *calendarLiveGoogle, operation string) clientapi.CalendarConnection {
	t.Helper()
	result, err := node.service.ConfigureCalendar(context.Background(), node.principal, clientapi.CalendarConnectionCommand{OperationID: operation, Kind: "google", Configuration: clientapi.CalendarConfiguration{Google: &clientapi.CalendarGoogleConfiguration{AuthorizationCode: g.AuthorizationCode, CodeVerifier: g.CodeVerifier, ClientID: g.ClientID, RedirectURI: g.RedirectURI}}})
	if err != nil || result.State != "confirmed" {
		t.Fatalf("live Google setup state=%s err=%v", result.State, err)
	}
	return result.Connection
}

type liveGoogleEvent struct {
	Summary   string `json:"summary"`
	Start     struct{ DateTime, TimeZone string }
	Attendees []struct {
		Email          string `json:"email"`
		ResponseStatus string `json:"responseStatus"`
		Self           bool   `json:"self"`
	} `json:"attendees"`
}

// liveGoogleReadback reads an event with raw HTTP, independent of the adapter.
func liveGoogleReadback(t *testing.T, calendarID, eventID, token string) liveGoogleEvent {
	t.Helper()
	req, _ := http.NewRequest("GET", "https://www.googleapis.com/calendar/v3/calendars/"+url.PathEscape(calendarID)+"/events/"+url.PathEscape(eventID), nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatal("independent Google readback failed")
	}
	defer resp.Body.Close()
	var event liveGoogleEvent
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&event) != nil {
		t.Fatalf("independent Google readback status %d", resp.StatusCode)
	}
	return event
}

func TestCalendarLiveGoogleEdit(t *testing.T) {
	config, lc := loadCalendarLiveCase(t, "live-google-edit")
	g := lc.Google
	if g == nil || g.EventID == "" || g.ReadbackAccessToken == "" {
		t.Fatal("live-google-edit requires google event and readback token (BLOCKED)")
	}
	before := liveGoogleReadback(t, g.CalendarID, g.EventID, g.ReadbackAccessToken)
	guests := []string{}
	for _, a := range before.Attendees {
		guests = append(guests, a.Email)
	}
	// sendUpdates=all notifies every guest: all of them must be allowlisted.
	if err := config.allowlisted(guests...); err != nil {
		t.Fatalf("event guests: %v", err)
	}
	node := newCalendarAcceptanceNode(t, nil, calendarNodeOptions{oauth: g.oauth()})
	connection := liveGoogleSetup(t, node, g, "live-google-edit-setup")
	var target *clientapi.CalendarEvent
	for day := 0; day < 5 && target == nil; day++ {
		start := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, day*28-7)
		for _, e := range node.window(start, 28, "UTC").Events {
			if e.Title == before.Summary {
				e := e
				target = &e
			}
		}
	}
	if target == nil {
		t.Fatal("live Google event not projected in the next weeks")
	}
	title := before.Summary + " (Plainpost live " + calendarRunTag("g") + ")"
	receipt, err := node.submit(calendar.Command{OperationID: "live-google-edit", Connection: calendar.ConnectionID(connection.ID), Generation: connection.Generation, Event: calendar.EventID(target.ID), Revision: target.Revision, Scope: "series", Edit: &calendar.Edit{Title: title, Location: target.Location, Notes: target.Notes}})
	if err != nil || receipt.Calendar != "confirmed" {
		t.Fatalf("live Google edit = %s, %v", receipt.Calendar, err)
	}
	after := liveGoogleReadback(t, g.CalendarID, g.EventID, g.ReadbackAccessToken)
	if after.Summary != title || len(after.Attendees) != len(before.Attendees) {
		t.Fatal("independent Google readback does not show the edit with unchanged guests")
	}
	for i := range before.Attendees {
		if !strings.EqualFold(before.Attendees[i].Email, after.Attendees[i].Email) || before.Attendees[i].ResponseStatus != after.Attendees[i].ResponseStatus {
			t.Fatal("guest list or guest responses changed")
		}
	}
	writeCalendarEvidence(t, "live-google-edit", map[string]any{"case": "live-google-edit", "outcome": "PASS", "guestsUnchanged": true})
}

// liveOrganizerMessage waits for one message with the Message-ID in the
// organizer INBOX and returns its bytes.
func liveOrganizerMessage(t *testing.T, server *calendarLiveMailServer, messageID string) []byte {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		client, err := imapwire.DialAndAuthenticate(ctx, imapwire.Endpoint{Host: server.Host, Port: server.Port}, server.Username, server.Password, false, imapwire.Options{DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext, TLSConfig: func(string) *tls.Config { return &tls.Config{MinVersion: tls.VersionTLS12} }})
		if err != nil {
			t.Fatal("organizer IMAP authentication failed")
		}
		if _, err := client.Command(ctx, "EXAMINE INBOX"); err != nil {
			client.Close()
			t.Fatal("organizer INBOX unavailable")
		}
		lines, err := client.Command(ctx, fmt.Sprintf("UID SEARCH HEADER Message-ID %q", messageID))
		uids := []string{}
		for _, line := range lines {
			if strings.HasPrefix(line, "* SEARCH") {
				uids = append(uids, strings.Fields(strings.TrimPrefix(line, "* SEARCH"))...)
			}
		}
		if err == nil && len(uids) > 1 {
			client.Close()
			t.Fatalf("organizer mailbox received %d copies of one REPLY", len(uids))
		}
		if err == nil && len(uids) == 1 {
			body, _, err := client.FetchLiteral(ctx, "UID FETCH "+uids[0]+" BODY.PEEK[]", 3<<20)
			if err != nil {
				client.Close()
				t.Fatal("organizer message fetch failed")
			}
			data, _ := io.ReadAll(body)
			body.Close()
			client.Close()
			return data
		}
		client.Close()
		time.Sleep(10 * time.Second)
	}
	t.Fatal("organizer mailbox did not receive the REPLY within 5 minutes")
	return nil
}

func TestCalendarLiveBasicRSVPOrganizerEvidence(t *testing.T) {
	config, lc := loadCalendarLiveCase(t, "live-basic-rsvp-organizer-evidence")
	if lc.CalDAV == nil || lc.SMTP == nil || lc.OrganizerIMAP == nil || lc.Organizer == "" || lc.Attendee == "" {
		t.Fatal("live basic RSVP requires caldav, smtp, organizerImap, organizer and attendee (BLOCKED)")
	}
	if err := config.allowlisted(lc.Organizer); err != nil {
		t.Fatal(err)
	}
	node := newCalendarAcceptanceNode(t, nil, calendarNodeOptions{identity: lc.Attendee, mail: liveMailSession(config, lc.SMTP)})
	direct := liveDirect(t, lc.CalDAV, lc.Attendee)
	connection := node.connectCalDAVEndpoint(lc.CalDAV.Endpoint, liveUser(lc.CalDAV, lc.Attendee), "live-rsvp-setup")
	tag := calendarRunTag("liversvp")
	for i, response := range []string{"accepted", "tentative", "declined"} {
		uid := fmt.Sprintf("live-rsvp-%d-%s", i, tag)
		start := time.Now().UTC().AddDate(0, 0, 7+i).Truncate(time.Hour)
		request := fmt.Sprintf(organizerRequestICS, uid, start.Format("20060102T150405Z"), start.Add(time.Hour).Format("20060102T150405Z"), "Plainpost live RSVP "+uid, lc.Organizer, lc.Attendee)
		invitations := node.deliverInvitation("live-msg-"+uid, lc.Organizer, lc.Attendee, request)
		if len(invitations) != 1 || invitations[0].State != "actionable" {
			t.Fatal("live invitation not actionable")
		}
		inv := invitations[0]
		q := calendar.Command{OperationID: "live-rsvp-" + response, Connection: calendar.ConnectionID(connection.ID), Generation: connection.Generation, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: participation(response)}
		if _, err := node.submit(q); err != nil {
			t.Fatalf("live %s admission: %v", response, err)
		}
		for attempt := 0; attempt < 3; attempt++ {
			_ = node.runWorker(time.Now())
		}
		final, _ := node.receipt(q.OperationID)
		if final.Calendar != "confirmed" || final.Delivery != "confirmed" {
			t.Fatalf("live %s receipt calendar=%s delivery=%s", response, final.Calendar, final.Delivery)
		}
		record, err := node.repo.Operation(context.Background(), node.principal.AccountID, q.OperationID)
		if err != nil || record.Frozen == nil {
			t.Fatal("frozen submission unavailable")
		}
		reply := parseReplyMIME(t, liveOrganizerMessage(t, lc.OrganizerIMAP, record.Frozen.Mail.MessageID))
		status := map[string]string{"accepted": "ACCEPTED", "tentative": "TENTATIVE", "declined": "DECLINED"}[response]
		if reply.method != "REPLY" || countLines(reply.doc, "ATTENDEE") != 1 || !strings.Contains(reply.doc, "PARTSTAT="+status) {
			t.Fatalf("organizer mailbox REPLY for %s is not parseable/matching", response)
		}
		name := record.Frozen.Prepared.ProviderID[strings.LastIndex(record.Frozen.Prepared.ProviderID, "/")+1:]
		doc, _ := direct.get(name)
		direct.remove(name)
		if !strings.Contains(doc, "PARTSTAT="+status) {
			t.Fatalf("attendee copy status for %s does not match", response)
		}
	}
	writeCalendarEvidence(t, "live-basic-rsvp-organizer-evidence", map[string]any{"case": "live-basic-rsvp-organizer-evidence", "outcome": "PASS", "responses": 3})
}

func TestCalendarLiveSchedulingServer(t *testing.T) {
	_, lc := loadCalendarLiveCase(t, "live-scheduling-server-zero-smtp")
	if lc.CalDAV == nil || lc.OrganizerCalDAV == nil || lc.Organizer == "" || lc.Attendee == "" {
		t.Fatal("live scheduling server requires caldav, organizerCaldav, organizer and attendee (BLOCKED)")
	}
	node := newCalendarAcceptanceNode(t, nil, calendarNodeOptions{identity: lc.Attendee, mail: refusingMailSession(t)})
	organizerClient := liveDirect(t, lc.OrganizerCalDAV, lc.Organizer)
	tag := calendarRunTag("livesched")
	uid := "live-scheduling-" + tag
	start := time.Now().UTC().AddDate(0, 0, 10).Truncate(time.Hour)
	request := fmt.Sprintf(organizerRequestICS, uid, start.Format("20060102T150405Z"), start.Add(time.Hour).Format("20060102T150405Z"), "Plainpost live scheduling "+tag, lc.Organizer, lc.Attendee)
	// Only the allowlisted attendee and organizer are ATTENDEEs of this test event.
	request = strings.Replace(request, "ATTENDEE;PARTSTAT=TENTATIVE:mailto:guest@external.calendar.test\r\n", "", 1)
	object := "plainpost-live-scheduling-" + tag + ".ics"
	organizerClient.put(object, withoutMethod(request))
	defer organizerClient.remove(object)
	connection := node.connectCalDAVEndpoint(lc.CalDAV.Endpoint, liveUser(lc.CalDAV, lc.Attendee), "live-scheduling-setup")
	node.window(start.AddDate(0, 0, -1), 7, "UTC")
	invitations := node.deliverInvitation("live-msg-"+uid, lc.Organizer, lc.Attendee, request)
	if len(invitations) != 1 || invitations[0].CalendarEventID == nil {
		t.Fatal("live scheduling invitation did not resolve to the delivered event")
	}
	inv := invitations[0]
	q := calendar.Command{OperationID: "live-scheduling-accept", Connection: calendar.ConnectionID(connection.ID), Generation: connection.Generation, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: participation("accepted")}
	admitted, err := node.submit(q)
	if err != nil || admitted.Owner != "caldav_server" || admitted.Delivery != "not_needed" {
		t.Fatalf("live scheduling admission owner=%s delivery=%s err=%v", admitted.Owner, admitted.Delivery, err)
	}
	for attempt := 0; attempt < 3; attempt++ {
		_ = node.runWorker(time.Now())
	}
	if final, _ := node.receipt(q.OperationID); final.Calendar != "confirmed" {
		t.Fatalf("live scheduling receipt calendar=%s", final.Calendar)
	}
	organizerDoc, _ := organizerClient.get(object)
	observed := false
	for _, line := range strings.Split(organizerDoc, "\n") {
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "attendee") && strings.HasSuffix(strings.TrimSpace(lower), "mailto:"+strings.ToLower(lc.Attendee)) && strings.Contains(lower, "partstat=accepted") {
			observed = true
		}
	}
	if !observed {
		t.Fatal("server scheduling result not observed by the organizer")
	}
	writeCalendarEvidence(t, "live-scheduling-server-zero-smtp", map[string]any{"case": "live-scheduling-server-zero-smtp", "outcome": "PASS", "smtpSubmissions": 0})
}

func TestCalendarLiveGoogleRSVP(t *testing.T) {
	config, lc := loadCalendarLiveCase(t, "live-google-rsvp")
	g, organizer := lc.Google, lc.OrganizerReadback
	if g == nil || organizer == nil || g.EventID == "" || organizer.EventID == "" || lc.Organizer == "" || lc.Attendee == "" {
		t.Fatal("live Google RSVP requires attendee google, organizerGoogle, organizer and attendee (BLOCKED)")
	}
	before := liveGoogleReadback(t, g.CalendarID, g.EventID, g.ReadbackAccessToken)
	guests := []string{}
	for _, a := range before.Attendees {
		guests = append(guests, a.Email)
	}
	if err := config.allowlisted(guests...); err != nil {
		t.Fatalf("invitation guests: %v", err)
	}
	node := newCalendarAcceptanceNode(t, nil, calendarNodeOptions{identity: lc.Attendee, mail: refusingMailSession(t), oauth: g.oauth()})
	connection := liveGoogleSetup(t, node, g, "live-google-rsvp-setup")
	start, err := time.Parse(time.RFC3339, before.Start.DateTime)
	if err != nil {
		t.Fatal("live Google invitation must be a timed event")
	}
	node.window(start.AddDate(0, 0, -1), 7, "UTC")
	var raw struct {
		ICalUID string `json:"iCalUID"`
	}
	req, _ := http.NewRequest("GET", "https://www.googleapis.com/calendar/v3/calendars/"+url.PathEscape(g.CalendarID)+"/events/"+url.PathEscape(g.EventID), nil)
	req.Header.Set("Authorization", "Bearer "+g.ReadbackAccessToken)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil || json.NewDecoder(resp.Body).Decode(&raw) != nil || raw.ICalUID == "" {
		t.Fatal("live Google invitation UID unavailable")
	}
	resp.Body.Close()
	uid := strings.TrimSuffix(raw.ICalUID, "@google.com")
	request := fmt.Sprintf(organizerRequestICS, uid, start.UTC().Format("20060102T150405Z"), start.UTC().Add(time.Hour).Format("20060102T150405Z"), before.Summary, lc.Organizer, lc.Attendee)
	request = strings.Replace(request, "UID:"+uid+"@organizer.calendar.test", "UID:"+raw.ICalUID, 1)
	invitations := node.deliverInvitation("live-google-msg-"+calendarRunTag("g"), lc.Organizer, lc.Attendee, request)
	if len(invitations) != 1 || invitations[0].CalendarEventID == nil {
		t.Fatal("provider-visible Google invitation did not resolve")
	}
	inv := invitations[0]
	q := calendar.Command{OperationID: "live-google-rsvp", Connection: calendar.ConnectionID(connection.ID), Generation: connection.Generation, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: participation("accepted")}
	if admitted, err := node.submit(q); err != nil || admitted.Owner != "google" {
		t.Fatalf("live Google RSVP admission owner=%s err=%v", admitted.Owner, err)
	}
	for attempt := 0; attempt < 3; attempt++ {
		_ = node.runWorker(time.Now())
	}
	if final, _ := node.receipt(q.OperationID); final.Calendar != "confirmed" {
		t.Fatalf("live Google RSVP receipt calendar=%s", final.Calendar)
	}
	self, organizerView := "", ""
	for _, a := range liveGoogleReadback(t, g.CalendarID, g.EventID, g.ReadbackAccessToken).Attendees {
		if strings.EqualFold(a.Email, lc.Attendee) {
			self = a.ResponseStatus
		}
	}
	for _, a := range liveGoogleReadback(t, organizer.CalendarID, organizer.EventID, organizer.ReadbackAccessToken).Attendees {
		if strings.EqualFold(a.Email, lc.Attendee) {
			organizerView = a.ResponseStatus
		}
	}
	if self != "accepted" || organizerView != "accepted" {
		t.Fatal("provider self response and organizer-side status disagree")
	}
	writeCalendarEvidence(t, "live-google-rsvp", map[string]any{"case": "live-google-rsvp", "outcome": "PASS", "agreement": true})
}

// Deterministic gate owner: the Go validator refuses unauthorized scopes,
// shared calendars and any unallowlisted recipient, without echoing values.
func TestCalendarLiveConfigValidationRefusesUnsafeConfigs(t *testing.T) {
	valid := calendarLiveConfig{RecipientAllowlist: []string{"organizer@test-accounts.example", "attendee@test-accounts.example"}}
	valid.Authorization.Scope, valid.Authorization.ApprovedBy, valid.Authorization.ApprovedAt = calendarLiveScope, "owner", "2026-09-13T00:00:00Z"
	valid.Cases = map[string]calendarLiveCase{"live-basic-rsvp-organizer-evidence": {DedicatedTestCalendar: true, Organizer: "organizer@test-accounts.example", Attendee: "attendee@test-accounts.example", Recipients: []string{"organizer@test-accounts.example"}, CalDAV: &calendarLiveCalDAV{Endpoint: "https://caldav.test-accounts.example/", CalendarURL: "https://caldav.test-accounts.example/cal/test/"}}}
	if err := validateCalendarLiveConfig(valid); err != nil {
		t.Fatalf("valid config refused: %v", err)
	}
	secret := "secret-recipient-value@private.example"
	mutations := map[string]func(*calendarLiveConfig){
		"missing scope":      func(c *calendarLiveConfig) { c.Authorization.Scope = "" },
		"wrong scope":        func(c *calendarLiveConfig) { c.Authorization.Scope = "plainpost-calendar-live-acceptance-v0" },
		"missing approver":   func(c *calendarLiveConfig) { c.Authorization.ApprovedBy = "" },
		"empty allowlist":    func(c *calendarLiveConfig) { c.RecipientAllowlist = nil },
		"wildcard allowlist": func(c *calendarLiveConfig) { c.RecipientAllowlist = append(c.RecipientAllowlist, "*@private.example") },
		"unknown case":       func(c *calendarLiveConfig) { c.Cases["live-anything"] = calendarLiveCase{DedicatedTestCalendar: true} },
		"shared calendar": func(c *calendarLiveConfig) {
			lc := c.Cases["live-basic-rsvp-organizer-evidence"]
			lc.DedicatedTestCalendar = false
			c.Cases["live-basic-rsvp-organizer-evidence"] = lc
		},
		"unallowlisted recipient": func(c *calendarLiveConfig) {
			lc := c.Cases["live-basic-rsvp-organizer-evidence"]
			lc.Recipients = append(lc.Recipients, secret)
			c.Cases["live-basic-rsvp-organizer-evidence"] = lc
		},
		"unallowlisted organizer": func(c *calendarLiveConfig) {
			lc := c.Cases["live-basic-rsvp-organizer-evidence"]
			lc.Organizer = secret
			c.Cases["live-basic-rsvp-organizer-evidence"] = lc
		},
		"unallowlisted guest": func(c *calendarLiveConfig) {
			lc := c.Cases["live-basic-rsvp-organizer-evidence"]
			lc.Guests = []string{secret}
			c.Cases["live-basic-rsvp-organizer-evidence"] = lc
		},
		"cleartext calendar": func(c *calendarLiveConfig) {
			lc := c.Cases["live-basic-rsvp-organizer-evidence"]
			lc.CalDAV = &calendarLiveCalDAV{Endpoint: "http://caldav.test-accounts.example/", CalendarURL: "http://caldav.test-accounts.example/cal/test/"}
			c.Cases["live-basic-rsvp-organizer-evidence"] = lc
		},
	}
	for name, mutate := range mutations {
		raw, _ := json.Marshal(valid)
		var c calendarLiveConfig
		_ = json.Unmarshal(raw, &c)
		mutate(&c)
		err := validateCalendarLiveConfig(c)
		if err == nil {
			t.Fatalf("%s accepted", name)
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "private.example") {
			t.Fatalf("%s error echoed config values", name)
		}
	}
	session := smtpMailSession{allowed: func(r []string) error { return valid.allowlisted(r...) }}
	outcome, err := session.Apply(context.Background(), calendarSubmitOperation("attendee@test-accounts.example", secret))
	if err != nil || outcome.State != provider.OutcomeRejected {
		t.Fatalf("unallowlisted SMTP recipient reached submission: %+v, %v", outcome, err)
	}
}

func calendarSubmitOperation(from string, to ...string) provider.Operation {
	return provider.Operation{ID: "gate", Kind: provider.OperationSubmit, Submit: &provider.SubmitOperation{EnvelopeFrom: from, Recipients: to, Message: []byte("Subject: gate\r\n\r\nbody"), MessageID: "<gate@test-accounts.example>"}}
}

func calendarE2ERunnerPath(t *testing.T) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(filename), "../../../../Scripts/test-calendar-e2e.sh"))
}

func runCalendarE2ERunner(t *testing.T, env []string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{calendarE2ERunnerPath(t)}, args...)...)
	base := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "TMPDIR=" + t.TempDir()}
	cmd.Env = append(base, env...)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	err := cmd.Run()
	code := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return code, output.String()
}

// Deterministic gate owner: --live refuses before starting anything unless
// authorization and an owner-only, git-ignored config with a valid allowlist
// exist; refusals never print config contents.
func TestCalendarE2ERunnerLiveRefusesWithoutAuthorization(t *testing.T) {
	marker := "never-print-this-secret-4f1c"
	writeConfig := func(dir, name string, mode os.FileMode, recipient string) string {
		path := filepath.Join(dir, name)
		doc := fmt.Sprintf(`{"authorization":{"scope":%q,"approvedBy":"owner","approvedAt":"2026-09-13T00:00:00Z"},"recipientAllowlist":["organizer@test-accounts.example"],"cases":{"live-basic-rsvp-organizer-evidence":{"dedicatedTestCalendar":true,"organizer":"organizer@test-accounts.example","recipients":[%q],"caldav":{"endpoint":"https://caldav.test-accounts.example/","username":"u","password":%q,"calendarURL":"https://caldav.test-accounts.example/cal/"}}}}`, calendarLiveScope, recipient, marker)
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	outside := t.TempDir()
	valid := writeConfig(outside, "valid.json", 0o600, "organizer@test-accounts.example")
	unallowlisted := writeConfig(outside, "unallowlisted.json", 0o600, "someone@"+marker+".example")
	readable := writeConfig(outside, "readable.json", 0o644, "organizer@test-accounts.example")
	link := filepath.Join(outside, "link.json")
	if err := os.Symlink(valid, link); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "--quiet", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	tracked := writeConfig(repo, "calendar-live.json", 0o600, "organizer@test-accounts.example")

	for _, tc := range []struct {
		name, reason string
		env          []string
		args         []string
		code         int
	}{
		{name: "no mode", args: nil, code: 2, reason: "usage:"},
		{name: "two modes", args: []string{"--fixture", "--live"}, code: 2, reason: "usage:"},
		{name: "no authorization", args: []string{"--live"}, env: []string{calendarLiveConfigEnv + "=" + valid}, code: 3, reason: "explicit authorization"},
		{name: "wrong authorization", args: []string{"--live"}, env: []string{calendarLiveAuthorizedEnv + "=yes", calendarLiveConfigEnv + "=" + valid}, code: 3, reason: "explicit authorization"},
		{name: "no config", args: []string{"--live"}, env: []string{calendarLiveAuthorizedEnv + "=1"}, code: 3, reason: "PLAINPOST_CALENDAR_TEST_CONFIG is required"},
		{name: "relative config", args: []string{"--live"}, env: []string{calendarLiveAuthorizedEnv + "=1", calendarLiveConfigEnv + "=valid.json"}, code: 3, reason: "absolute path"},
		{name: "missing config", args: []string{"--live"}, env: []string{calendarLiveAuthorizedEnv + "=1", calendarLiveConfigEnv + "=" + filepath.Join(outside, "absent.json")}, code: 3, reason: "not a regular file"},
		{name: "symlink config", args: []string{"--live"}, env: []string{calendarLiveAuthorizedEnv + "=1", calendarLiveConfigEnv + "=" + link}, code: 3, reason: "symbolic link"},
		{name: "group readable", args: []string{"--live"}, env: []string{calendarLiveAuthorizedEnv + "=1", calendarLiveConfigEnv + "=" + readable}, code: 3, reason: "owner-readable only"},
		{name: "not git-ignored", args: []string{"--live"}, env: []string{calendarLiveAuthorizedEnv + "=1", calendarLiveConfigEnv + "=" + tracked}, code: 3, reason: "git-ignored"},
		{name: "unallowlisted recipient", args: []string{"--live"}, env: []string{calendarLiveAuthorizedEnv + "=1", calendarLiveConfigEnv + "=" + unallowlisted}, code: 3, reason: "details withheld"},
		{name: "inherited postgres url", args: []string{"--live"}, env: []string{calendarLiveAuthorizedEnv + "=1", calendarLiveConfigEnv + "=" + valid, "TEST_POSTGRES_URL=postgres://postgres:" + marker + "@127.0.0.1:5435/postgres"}, code: 3, reason: "inherited TEST_POSTGRES_URL is not used"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, output := runCalendarE2ERunner(t, tc.env, tc.args...)
			if code != tc.code || !strings.Contains(output, tc.reason) {
				t.Fatalf("exit %d, output %q; want exit %d containing %q", code, output, tc.code, tc.reason)
			}
			if strings.Contains(output, marker) || strings.Contains(output, "calendar e2e run:") {
				t.Fatalf("refusal printed config contents or started a run: %q", output)
			}
		})
	}
	// Live mode provisions its own database only after authorization and config
	// validation, and hands the Go owners that URL rather than any inherited one.
	script, err := os.ReadFile(calendarE2ERunnerPath(t))
	if err != nil {
		t.Fatal(err)
	}
	body := string(script)
	liveStart := strings.Index(body, "live_main() {")
	liveEnd := strings.Index(body[liveStart:], "\n}\n") + liveStart
	live := body[liveStart:liveEnd]
	order := []string{`[[ "${PLAINPOST_CALENDAR_LIVE_AUTHORIZED:-}" == "1" ]]`, `[[ -z "${TEST_POSTGRES_URL:-}" ]] || live_refuse`, `validate_live_config_contents "$config"`, `ensure_image "$postgres_image"`, "start_postgres", `env -u TEST_POSTGRES_URL TEST_POSTGRES_URL="$(<"$temp_root/postgres-url")" PLAINPOST_REQUIRE_LIVE_POSTGRES=1`, "go test ./internal/acceptance"}
	position := -1
	for _, step := range order {
		next := strings.Index(live, step)
		if next <= position {
			t.Fatalf("live_main does not perform %q after the previous gate (index %d <= %d)", step, next, position)
		}
		position = next
	}
	// The validators accept a correct config (the run itself is not started here).
	cmd := exec.Command("bash", "-c", `source "$1" && validate_live_config_file "$2" && validate_live_config_contents "$2" && echo VALID`, "_", calendarE2ERunnerPath(t), valid)
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "VALID" || strings.Contains(string(out), marker) {
		t.Fatalf("valid live config refused: %v %q", err, out)
	}
}
