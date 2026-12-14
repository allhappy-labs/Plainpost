package calendar

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// P7-i1 (decision 10, decision 9's new-calendar-mail trigger): invitations on Direct mail, end to end over a real
// device sync from the IMAP fixture (the provider MIME corpus's two calendar cases, a well-formed REQUEST and a plain
// message), the real core-mail.sqlite and core-calendar.sqlite, and the device's on-demand discovery source.

const mailPassword = "fixture-pass"

// deviceMail is the calendar's mail port over core-mail.sqlite (the core's directCalendarMailPort).
type deviceMail struct {
	db       *sqlite.DB
	accounts *accounts.Engine
	// aliases, when set, are the account's verified addresses (else testEmail alone).
	aliases *atomic.Pointer[[]string]
}

func (p deviceMail) Messages(ctx context.Context, a identity.AccountID, ids []string) (map[string]calendarsqlite.MailMessage, error) {
	out := map[string]calendarsqlite.MailMessage{}
	accountID := ""
	for _, id := range p.accounts.IDs() {
		if own, _ := device.AccountIdentity(id); own == a {
			accountID = id
		}
	}
	if accountID == "" {
		return out, nil
	}
	rows, err := p.db.CalendarMailMessages(ctx, accountID, ids)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if _, seen := out[row.MessageID]; !seen {
			out[row.MessageID] = calendarsqlite.MailMessage{Ref: device.MessageRef(accountID, row.MailboxPath, uint32(row.UIDValidity), row.UID),
				ThreadID: row.ThreadID, From: []string{row.From}, Recipients: strings.Split(row.To, ",")}
		}
	}
	return out, nil
}

func (p deviceMail) VerifiedAliases(context.Context, identity.AccountID) ([]string, error) {
	if p.aliases != nil {
		if list := p.aliases.Load(); list != nil {
			return append([]string(nil), *list...), nil
		}
	}
	return []string{testEmail}, nil
}

// lazyParts is Config.Parts over the device engine made after the calendar's.
type lazyParts struct{ device *device.Engine }

func (l *lazyParts) FetchPart(ctx context.Context, logical identity.LogicalMailboxID, r provider.PartRequest) (provider.FetchedPart, error) {
	return l.device.CalendarParts().FetchPart(ctx, logical, r)
}
func (l *lazyParts) DiscoverCalendarParts(ctx context.Context, ref provider.ProviderMessageRef) ([]provider.CalendarPart, error) {
	return l.device.CalendarParts().DiscoverCalendarParts(ctx, ref)
}
func (l *lazyParts) DiscoverCalendarPartsBatch(ctx context.Context, refs []provider.ProviderMessageRef) ([][]provider.CalendarPart, error) {
	return l.device.CalendarParts().DiscoverCalendarPartsBatch(ctx, refs)
}

type mailWorld struct {
	t        *testing.T
	server   *providertest.Server
	mailDB   *sqlite.DB
	calDir   string
	calDB    *calendarsqlite.DB
	device   *device.Engine
	engine   *Engine
	clock    *testClock
	accounts *accounts.Engine
	hookOn   atomic.Bool
	changes  atomic.Int64
	aliases  atomic.Pointer[[]string]
}

// mail is the world's mail port (its verified aliases follow w.aliases).
func (w *mailWorld) mail() deviceMail {
	return deviceMail{db: w.mailDB, accounts: w.accounts, aliases: &w.aliases}
}

func calendarCorpus(t *testing.T) map[string][]byte {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "provider-fixtures", "mime-corpus.json"))
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		Cases []struct {
			ID          string `json:"id"`
			InputBase64 string `json:"inputBase64"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(contents, &corpus); err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, c := range corpus.Cases {
		if strings.HasPrefix(c.ID, "calendar-") {
			raw, _ := base64.StdEncoding.DecodeString(c.InputBase64)
			out[c.ID] = raw
		}
	}
	if out["calendar-invite-request-with-ics-attachment"] == nil || out["calendar-reply-single-part"] == nil {
		t.Fatal("the corpus's calendar cases are missing")
	}
	return out
}

func invitationMail(messageID, ics string) []byte {
	return []byte("Message-ID: " + messageID + "\r\nFrom: Olga <organizer@example.test>\r\nTo: " + testEmail + "\r\nSubject: Invitation: Review\r\n" +
		"Date: Tue, 10 Nov 2026 09:00:00 +0000\r\nMIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=alt\r\n\r\n" +
		"--alt\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nYou are invited.\r\n" +
		"--alt\r\nContent-Type: text/calendar; charset=utf-8; method=REQUEST\r\n\r\n" + ics + "--alt--\r\n")
}

func plainMail(messageID, subject string) []byte {
	return []byte("Message-ID: " + messageID + "\r\nFrom: bob@example.test\r\nTo: " + testEmail + "\r\nSubject: " + subject +
		"\r\nDate: Tue, 10 Nov 2026 10:00:00 +0000\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nNo calendar.\r\n")
}

func newMailWorld(t *testing.T, inbox []providertest.Message) *mailWorld {
	t.Helper()
	ctx := context.Background()
	w := &mailWorld{t: t, clock: &testClock{now: time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)}, calDir: t.TempDir()}
	w.hookOn.Store(true)
	boxes := providertest.DefaultMailboxes(false)
	for i := range boxes {
		if boxes[i].Name == "INBOX" {
			boxes[i].Messages = inbox
		}
	}
	w.server = providertest.Start(t, providertest.Options{Mailboxes: boxes, Condstore: true, Password: mailPassword})
	imap, smtp := w.server.Endpoints()
	vault := &memoryVault{values: map[host.SecretRef][]byte{}}
	imapRef, _ := host.NewDeviceSecretRef(testAccountID, host.SecretKindIMAPPassword)
	smtpRef, _ := host.NewDeviceSecretRef(testAccountID, host.SecretKindSMTPPassword)
	_ = vault.Put(ctx, imapRef, []byte(mailPassword))
	_ = vault.Put(ctx, smtpRef, []byte(mailPassword))
	w.accounts = accounts.New(accounts.Deps{Secrets: vault})
	if err := w.accounts.Register(accounts.Account{ID: testAccountID, Email: testEmail, Username: testEmail, Auth: accounts.AuthPassword,
		IMAPPassword: imapRef, SMTPPassword: smtpRef,
		IMAP: accounts.Endpoint{Host: imap.Host, Port: imap.Port, Security: accounts.IMAPSecuritySSL},
		SMTP: accounts.Endpoint{Host: smtp.Host, Port: smtp.Port, Security: accounts.IMAPSecuritySTARTTLS}}); err != nil {
		t.Fatal(err)
	}
	var err error
	w.mailDB, err = sqlite.Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	parts := &lazyParts{}
	w.engine = New(Config{Accounts: w.accounts, Secrets: vault, Outbox: func() Outbox { return nil },
		Direct: func(context.Context, string) (bool, error) { return true, nil }, Parts: parts, Now: w.clock.Now,
		Changed: func(_, scope string, _ []string) {
			if scope == ScopeInvitations {
				w.changes.Add(1)
			}
		}})
	w.calDB, err = calendarsqlite.Open(ctx, w.calDir, store.Writer, calendarsqlite.Options{Epoch: "epoch-1", Now: w.clock.Now,
		Mail: w.mail(), SecretsRetired: w.engine.SecretsRetired})
	if err != nil {
		t.Fatal(err)
	}
	w.engine.Attach(w.calDB)
	w.device = device.New(device.Config{Store: w.mailDB, Accounts: w.accounts, Now: w.clock.Now,
		CalendarParts: func(ctx context.Context, accountID string, messages []device.CalendarPartsMessage) {
			if !w.hookOn.Load() {
				return
			}
			out := make([]MailMessage, 0, len(messages))
			for _, m := range messages {
				out = append(out, MailMessage{ID: m.ID, Parts: m.Parts})
			}
			if err := w.engine.MailArrived(ctx, accountID, out); err != nil {
				t.Errorf("MailArrived: %v", err)
			}
		},
		MessagesErased: func(ctx context.Context, accountID string, ids []string) {
			if err := w.engine.ForgetMessages(ctx, accountID, ids); err != nil {
				t.Errorf("ForgetMessages: %v", err)
			}
		}})
	parts.device = w.device
	t.Cleanup(func() {
		w.device.Close()
		w.engine.Close()
		_ = w.calDB.Close()
		_ = w.mailDB.Close()
	})
	return w
}

func (w *mailWorld) sync(mailboxes ...string) {
	w.t.Helper()
	if err := w.device.SyncNow(context.Background(), device.Request{AccountID: testAccountID, Mailboxes: mailboxes}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *mailWorld) id(subject string) string {
	w.t.Helper()
	rows, err := w.mailDB.DumpRows(context.Background(), `SELECT id FROM messages WHERE subject = ? AND is_deleted = 0`, subject)
	if err != nil || len(rows) != 1 {
		w.t.Fatalf("message %q: %v (%d rows)", subject, err, len(rows))
	}
	return rows[0]["id"].(string)
}

// invitations is the Invitations call, by message.
func (w *mailWorld) invitations(ids ...string) map[string][]string {
	w.t.Helper()
	got, err := w.engine.Invitations(context.Background(), testAccountID, ids)
	if err != nil {
		w.t.Fatalf("Invitations: %v", err)
	}
	out := map[string][]string{}
	for _, inv := range got {
		out[inv.MessageID] = append(out[inv.MessageID], inv.State+"/"+inv.Revision)
	}
	return out
}

// rowCount counts a calendar table's rows for one of the account's messages, straight from the file (no presence
// filter).
func (w *mailWorld) rowCount(table, messageID string) int {
	w.t.Helper()
	return w.rowCountOf(testAccountID, table, messageID)
}

func (w *mailWorld) rowCountOf(accountID, table, messageID string) int {
	w.t.Helper()
	a, _ := device.AccountIdentity(accountID)
	rows, err := w.calDB.MessageRows(context.Background(), a, messageID)
	if err != nil {
		w.t.Fatal(err)
	}
	n, ok := rows[table]
	if !ok {
		w.t.Fatalf("no table %s", table)
	}
	return n
}

func (w *mailWorld) discovery(id string) string {
	w.t.Helper()
	a, _ := device.AccountIdentity(testAccountID)
	d, err := w.calDB.InvitationDiscovery(context.Background(), a, id)
	if err != nil {
		w.t.Fatal(err)
	}
	return d.State
}

// TestInvitationsFromADeviceSyncOfTheCorpus: the corpus's calendar cases and a well-formed REQUEST come in through a
// device sync; the hook describes every message (a plain one too) and the loop ingests the leaves the sync fetched,
// with no further provider session. A message erased on the device loses every calendar row.
func TestInvitationsFromADeviceSyncOfTheCorpus(t *testing.T) {
	corpus := calendarCorpus(t)
	w := newMailWorld(t, []providertest.Message{
		{Raw: corpus["calendar-invite-request-with-ics-attachment"]},
		{Raw: corpus["calendar-reply-single-part"]},
		{Raw: invitationMail("<review@example.test>", invitationRequest)},
		{Raw: plainMail("<plain@example.test>", "Plain")},
	})
	w.sync()
	corpusInvite, corpusReply := w.id("Invitation: Sync"), w.id("Accepted: Sync")
	review, plain := w.id("Invitation: Review"), w.id("Plain")
	for _, id := range []string{corpusInvite, corpusReply, review, plain} {
		if state := w.discovery(id); state != "described" {
			t.Fatalf("%s discovery marker %q, want described", id, state)
		}
	}
	if n := w.rowCount("calendar_mail_parts", review); n != 1 {
		t.Fatalf("review leaves stored = %d", n)
	}

	logins := w.server.Logins()
	w.engine.Pass(context.Background())
	if w.server.Logins() != logins {
		t.Fatalf("the ingest opened %d provider sessions; the sync fetched the leaves", w.server.Logins()-logins)
	}
	if w.changes.Load() == 0 {
		t.Fatal("no calendarChanged{invitations} after the ingest")
	}
	got := w.invitations(corpusInvite, corpusReply, review, plain)
	if w.server.Logins() != logins {
		t.Fatal("an Invitations call reached the provider")
	}
	if len(got[review]) != 1 || strings.HasPrefix(got[review][0], "unresolved/") || strings.Contains(got[review][0], "pending_parse") || strings.Contains(got[review][0], "invalid_calendar") {
		t.Fatalf("well-formed REQUEST: %v", got[review])
	}
	if len(got[plain]) != 0 {
		t.Fatalf("plain message: %v", got[plain])
	}
	// Their leaves name no organizer or attendee: the ingest answers them invalid, as the Node's ingest does.
	for _, id := range []string{corpusInvite, corpusReply} {
		if len(got[id]) != 1 || got[id][0] != "informational/"+"invalid_calendar" {
			t.Fatalf("corpus message %s: %v", id, got[id])
		}
	}

	// Erasure: delete the REQUEST on the device (to Trash, then Delete Permanently there).
	ctx := context.Background()
	if _, err := w.device.PerformAction(ctx, device.ActionRequest{AccountID: testAccountID, MessageID: review, Action: device.ActionDelete}); err != nil {
		t.Fatal(err)
	}
	w.sync("Trash")
	if r, err := w.device.PerformAction(ctx, device.ActionRequest{AccountID: testAccountID, MessageID: review, Action: device.ActionDeletePermanently, ShownIn: "Trash"}); err != nil || !r.Deleted {
		t.Fatalf("erase: %+v %v", r, err)
	}
	for _, table := range []string{"calendar_invitations", "calendar_invitation_events", "calendar_invitation_jobs", "calendar_mail_parts", "calendar_mail_discovery"} {
		if n := w.rowCount(table, review); n != 0 {
			t.Fatalf("%s keeps %d rows of the erased message", table, n)
		}
	}
	if n := w.rowCount("calendar_mail_parts", corpusReply); n != 1 {
		t.Fatalf("the erasure took another message's leaves (%d)", n)
	}
}

// TestInvitationsOnDemandDiscoveryOfOldMail: mail synced before the hook (P7-i1's switch) has no leaves stored; an
// Invitations call answers what's stored and queues the message; the loop discovers its leaves through one IMAP
// session (BODYSTRUCTURE), fetches the REQUEST leaf, ingests it and says calendarChanged{invitations}. A plain message
// is discovered once and never again.
func TestInvitationsOnDemandDiscoveryOfOldMail(t *testing.T) {
	w := newMailWorld(t, []providertest.Message{
		{Raw: invitationMail("<old-review@example.test>", invitationRequest)},
		{Raw: plainMail("<old-plain@example.test>", "Old plain")},
	})
	w.hookOn.Store(false)
	w.sync()
	review, plain := w.id("Invitation: Review"), w.id("Old plain")
	if state := w.discovery(review); state != "" {
		t.Fatalf("marker %q before any read", state)
	}
	logins := w.server.Logins()
	if got := w.invitations(review, plain); len(got) != 0 {
		t.Fatalf("an undiscovered message answered %v", got)
	}
	if w.server.Logins() != logins {
		t.Fatal("the call reached the provider")
	}
	before := w.changes.Load()
	w.engine.Pass(context.Background())
	if w.changes.Load() == before {
		t.Fatal("no calendarChanged{invitations} after the discovery")
	}
	if opened := w.server.Logins() - logins; opened < 1 || opened > 2 {
		t.Fatalf("discovery and the leaf's fetch opened %d sessions", opened)
	}
	if w.discovery(review) != "discovered" || w.discovery(plain) != "discovered" {
		t.Fatalf("markers %q %q", w.discovery(review), w.discovery(plain))
	}
	got := w.invitations(review, plain)
	if len(got[review]) != 1 || strings.Contains(got[review][0], "pending_parse") || len(got[plain]) != 0 {
		t.Fatalf("after the discovery: %v", got)
	}
	logins = w.server.Logins()
	w.invitations(review, plain)
	w.engine.Pass(context.Background())
	if w.server.Logins() != logins {
		t.Fatal("a discovered message was discovered again")
	}
}

// TestInvitationsNewCalendarMailRefreshesTheSubscribedWindow: decision 9's trigger. New mail with calendar leaves makes
// the account's subscribed window due at once; new mail without makes nothing due.
func TestInvitationsNewCalendarMailRefreshesTheSubscribedWindow(t *testing.T) {
	w := newMailWorld(t, nil)
	week := week()
	if _, err := w.engine.Refresh(context.Background(), testAccountID, &week, true); err != nil {
		t.Fatal(err)
	}
	due := func() bool {
		w.engine.mu.Lock()
		defer w.engine.mu.Unlock()
		sub := w.engine.subs[testAccountID]
		return sub != nil && !w.clock.Now().Before(sub.next)
	}
	w.server.Deliver("INBOX", plainMail("<p2@example.test>", "Plain two"))
	w.sync()
	if due() {
		t.Fatal("mail without calendar leaves made the window due")
	}
	w.server.Deliver("INBOX", invitationMail("<r2@example.test>", invitationRequest))
	w.sync()
	if !due() {
		t.Fatal("new calendar mail didn't make the subscribed window due")
	}
}

// TestInvitationsAccountIsolation: another account reads nothing of this account's messages, and its hook describes
// nothing of them.
func TestInvitationsAccountIsolation(t *testing.T) {
	w := newMailWorld(t, []providertest.Message{{Raw: invitationMail("<iso@example.test>", invitationRequest)}})
	other := "acc_other"
	imapRef, _ := host.NewDeviceSecretRef(other, host.SecretKindIMAPPassword)
	smtpRef, _ := host.NewDeviceSecretRef(other, host.SecretKindSMTPPassword)
	if err := w.accounts.Register(accounts.Account{ID: other, Email: "other@example.test", Username: "other@example.test", Auth: accounts.AuthPassword,
		IMAPPassword: imapRef, SMTPPassword: smtpRef,
		IMAP: accounts.Endpoint{Host: "imap.example.test", Port: 993, Security: accounts.IMAPSecuritySSL},
		SMTP: accounts.Endpoint{Host: "smtp.example.test", Port: 587, Security: accounts.IMAPSecuritySTARTTLS}}); err != nil {
		t.Fatal(err)
	}
	w.sync()
	w.engine.Pass(context.Background())
	review := w.id("Invitation: Review")
	if got := w.invitations(review); len(got[review]) != 1 {
		t.Fatalf("own read: %v", got)
	}
	if _, err := w.engine.Invitations(context.Background(), other, []string{review}); err == nil {
		t.Fatal("another account read this account's message")
	}
	if err := w.engine.MailArrived(context.Background(), other, []MailMessage{{ID: review}}); err != nil {
		t.Fatal(err)
	}
	a, _ := device.AccountIdentity(other)
	if d, _ := w.calDB.InvitationDiscovery(context.Background(), a, review); d.State != "" || w.rowCountOf(other, "calendar_mail_parts", review) != 0 {
		t.Fatalf("another account described this account's message: %q", d.State)
	}
	// The other account's erasure of the same ID leaves this account's rows.
	if err := w.engine.ForgetMessages(context.Background(), other, []string{review}); err != nil {
		t.Fatal(err)
	}
	if n := w.rowCount("calendar_invitations", review); n == 0 {
		t.Fatal("another account's erasure took this account's invitation")
	}
}

// TestInvitationsReaderCorePeeks: a reader core (the Mac app's) answers from its read-only handle and writes nothing: a
// leaf the hook stored but the writer hasn't ingested yet shows pending_parse (one that can't parse shows
// invalid_calendar at once), a message never described shows nothing; once the writer's loop ingested it the reader
// shows the invitation.
func TestInvitationsReaderCorePeeks(t *testing.T) {
	corpus := calendarCorpus(t)
	w := newMailWorld(t, []providertest.Message{
		{Raw: corpus["calendar-reply-single-part"]},
		{Raw: invitationMail("<reader-review@example.test>", invitationRequest)},
		{Raw: plainMail("<reader-plain@example.test>", "Plain")},
	})
	w.sync()
	reply, review, plain := w.id("Accepted: Sync"), w.id("Invitation: Review"), w.id("Plain")
	ro, err := calendarsqlite.Open(context.Background(), w.calDir, store.Reader, calendarsqlite.Options{Epoch: "epoch-1", Now: w.clock.Now,
		Mail: deviceMail{db: w.mailDB, accounts: w.accounts}})
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	reader := New(Config{Accounts: w.accounts, Direct: func(context.Context, string) (bool, error) { return true, nil }, Now: w.clock.Now})
	reader.Attach(ReadOnly(ro))
	defer reader.Close()
	read := func() map[string][]string {
		got, err := reader.Invitations(context.Background(), testAccountID, []string{reply, review, plain})
		if err != nil {
			t.Fatalf("reader Invitations: %v", err)
		}
		out := map[string][]string{}
		for _, inv := range got {
			out[inv.MessageID] = append(out[inv.MessageID], inv.State+"/"+inv.Revision)
		}
		return out
	}
	got := read()
	if len(got[review]) != 1 || got[review][0] != "unresolved/pending_parse" || len(got[reply]) != 1 || got[reply][0] != "informational/invalid_calendar" || len(got[plain]) != 0 {
		t.Fatalf("before the writer's ingest: %v", got)
	}
	w.engine.Pass(context.Background())
	got = read()
	if len(got[review]) != 1 || got[review][0] == "unresolved/pending_parse" || len(got[plain]) != 0 {
		t.Fatalf("after the writer's ingest: %v", got)
	}
}

// TestCalendarPartsHookTiming reports what the calendar-parts hook adds to a device mail sync: a first sync of a mailbox
// of n plain messages (it imports the newest 100, the default recent limit) and an incremental one of 50 (one with a
// calendar leaf), with the hook and without. Full size (1,000) with
// PLAINPOST_CALENDAR_TIMING=1; it only reports.
func TestCalendarPartsHookTiming(t *testing.T) {
	n, _ := timingSize(1000)
	measure := func(hook bool) (first, incremental time.Duration) {
		var inbox []providertest.Message
		for i := 0; i < n; i++ {
			inbox = append(inbox, providertest.Message{Raw: plainMail(fmt.Sprintf("<t%d@example.test>", i), fmt.Sprintf("Plain %d", i))})
		}
		w := newMailWorld(t, inbox)
		w.hookOn.Store(hook)
		start := time.Now()
		w.sync("INBOX")
		first = time.Since(start)
		for i := 0; i < 49; i++ {
			w.server.Deliver("INBOX", plainMail(fmt.Sprintf("<u%d@example.test>", i), fmt.Sprintf("New %d", i)))
		}
		w.server.Deliver("INBOX", invitationMail("<u-invite@example.test>", invitationRequest))
		start = time.Now()
		w.sync("INBOX")
		return first, time.Since(start)
	}
	offFirst, offIncremental := measure(false)
	onFirst, onIncremental := measure(true)
	t.Logf("calendar-parts hook, %d-message mailbox: first sync (newest 100) %v → %v; 50 new (one invitation) %v → %v", n, offFirst, onFirst, offIncremental, onIncremental)
}
