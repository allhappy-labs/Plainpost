package tenanterase

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/internal/node/convobject"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduledmail"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/snooze"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantadmin"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	eraseTestPassword = "abcdabcdabcdabcd"
	snoozedFolder     = "Plainpost/Snoozed"
)

// seededMailbox is one tenant's account with one mailbox on a fake
// provider: a snoozed thread in Plainpost/Snoozed, a pending scheduled send
// and a Google Calendar connection.
type seededMailbox struct {
	tenant       tenant.ID
	account      identity.AccountID
	logical      identity.LogicalMailboxID
	server       *providertest.Server
	inbox        string
	drafts       string
	snoozed      []byte
	draft        []byte
	sendJob      string
	refreshToken string
	epoch        uint64
}

type noopReconfigurer struct{}

func (noopReconfigurer) Reconfigure(context.Context, identity.AccountID) error { return nil }

// seedMailbox imports one mailbox for record's tenant: Gmail with an app
// password (the fake's endpoints are Gmail's for the test), or generic
// IMAP on its own fake. The projection then shows the snoozed message in
// the folder, as a provider sync would have left it.
func (f *eraseLive) seedMailbox(t *testing.T, record tenant.Record, seed byte, gmail bool) *seededMailbox {
	return f.seedMailboxWith(t, record, seed, gmail, true)
}

// seedMailboxWith is seedMailbox; inFolder false leaves the snoozed message
// in the Inbox (its move into the folder has not run yet).
func (f *eraseLive) seedMailboxWith(t *testing.T, record tenant.Record, seed byte, gmail, inFolder bool) *seededMailbox {
	t.Helper()
	ctx := tenant.WithID(context.Background(), record.ID)
	user := fmt.Sprintf("user%d@gmail.com", seed)
	if !gmail {
		user = fmt.Sprintf("user%d@example.com", seed)
	}
	snoozed := []byte(fmt.Sprintf("Message-ID: <snoozed-%d@example.test>\r\nFrom: Ada <ada@example.test>\r\nTo: %s\r\nSubject: Later\r\nDate: Mon, 10 Aug 2026 12:34:56 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nsnoozed body %d\r\n", seed, user, seed))
	mailboxes := append(providertest.DefaultMailboxes(gmail), providertest.Mailbox{Name: snoozedFolder})
	if inFolder {
		mailboxes[len(mailboxes)-1].Messages = []providertest.Message{{Raw: snoozed}}
	} else {
		mailboxes[0].Messages = []providertest.Message{{Raw: snoozed}}
	}
	server := providertest.Start(t, providertest.Options{Gmail: gmail, User: user, Password: eraseTestPassword, Mailboxes: mailboxes})
	imapEndpoint, smtpEndpoint := server.Endpoints()
	m := &seededMailbox{tenant: record.ID, account: eraseTestAccount(t, seed), server: server, snoozed: snoozed, inbox: "INBOX", refreshToken: fmt.Sprintf("1//refresh-%d", seed)}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{seed}, 32))
	if err != nil {
		t.Fatal(err)
	}
	m.logical = logical
	if err := f.runtime.EnsureAccount(ctx, m.account); err != nil {
		t.Fatal(err)
	}
	store, err := f.secretStore(ctx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	opener, err := provider.NewOpener(provider.GoogleOAuthRuntimeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	importer, err := provider.NewProviderImport(provider.ProviderImportDependencies{
		Opener: opener, Secrets: secrets.CorePort(store), Repository: f.runtime, Reconfigurer: noopReconfigurer{}, Digest: provider.NewProviderImportDigest(secrets.CorePort(store)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if gmail {
		t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, imapEndpoint, smtpEndpoint))
		m.drafts = "[Gmail]/Drafts"
		if _, err := importer.ImportGmailAppPassword(ctx, m.account, provider.GmailPasswordImport{
			Logical: logical, ExpectedIdentity: user, Password: []byte(eraseTestPassword),
			Roles: map[provider.SpecialUse]string{provider.SpecialUseInbox: "INBOX", provider.SpecialUseSent: "[Gmail]/Sent Mail", provider.SpecialUseDrafts: "[Gmail]/Drafts", provider.SpecialUseTrash: "[Gmail]/Trash"},
		}); err != nil {
			t.Fatalf("ImportGmailAppPassword: %v", err)
		}
	} else {
		m.drafts = "Drafts"
		if _, err := importer.ImportIMAP(ctx, m.account, provider.IMAPImport{
			Logical: logical, ExpectedIdentity: user, Username: user, Password: []byte(eraseTestPassword),
			Profile: provider.GenericProfile{IMAP: imapEndpoint, SMTP: smtpEndpoint, Authentication: provider.AuthenticationPassword, SentPolicy: provider.SentAppendRequired,
				Overrides: provider.MailboxOverrides{SentID: "Sent", TrashID: "Trash"}, ProviderIdentity: user},
			Roles: map[provider.SpecialUse]string{provider.SpecialUseInbox: "INBOX", provider.SpecialUseSent: "Sent", provider.SpecialUseDrafts: "Drafts", provider.SpecialUseTrash: "Trash", provider.SpecialUseArchive: "Archive"},
		}); err != nil {
			t.Fatalf("ImportIMAP: %v", err)
		}
	}
	f.seedProjection(t, ctx, m, inFolder)
	f.seedScheduledSend(t, ctx, m, user)
	f.seedCalendar(t, ctx, store, m)
	return m
}

// seedProjection makes the projection what a sync would leave: observed
// UID validities, the snooze folder, and the snoozed message in it under
// an active snooze.
func (f *eraseLive) seedProjection(t *testing.T, ctx context.Context, m *seededMailbox, inFolder bool) {
	t.Helper()
	exec := func(statement string, args ...any) {
		t.Helper()
		if err := f.runtime.Transact(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, statement, args...)
			return err
		}); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	var epoch uint64
	if err := f.runtime.Transact(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT epoch FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='INBOX'", m.account.String(), m.logical.Bytes()).Scan(&epoch)
	}); err != nil {
		t.Fatalf("INBOX epoch: %v", err)
	}
	m.epoch = epoch
	exec("UPDATE node_logical_mailboxes SET authority_epoch=1 WHERE account_id=$1 AND id=$2 AND authority_epoch=0", m.account.String(), m.logical.Bytes())
	if err := f.runtime.EnsureProviderMailbox(ctx, m.account, m.logical, snoozedFolder, epoch); err != nil {
		t.Fatal(err)
	}
	for _, name := range m.server.Mailboxes() {
		if validity := m.server.UIDValidity(name); validity != 0 {
			exec("UPDATE node_provider_mailboxes SET observed_uid_validity=$4 WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3", m.account.String(), m.logical.Bytes(), name, int64(validity))
		}
	}
	where := snoozedFolder
	if !inFolder {
		where = "INBOX"
	}
	uid := m.server.Messages(where)[0].UID
	messageID := "snoozed-message"
	exec("INSERT INTO node_threads(account_id,id) VALUES($1,'T-snoozed')", m.account.String())
	exec(`INSERT INTO node_messages(account_id,id,thread_id,sender,subject,received_at,search_document,rfc_message_id) VALUES($1,$2,'T-snoozed','Ada','Later',now(),to_tsvector('simple',''),$3)`,
		m.account.String(), messageID, fmt.Sprintf("<snoozed-%d@example.test>", m.logical[0]))
	exec(`INSERT INTO node_memberships(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,message_id) VALUES($1,$2,$3,$4,$5,$6)`,
		m.account.String(), m.logical.Bytes(), where, int64(epoch), strconv.FormatUint(uint64(uid), 10), messageID)
	exec(`INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload) VALUES($1,'snooze-job',$2,'snooze_return',$3,'{}')`,
		m.account.String(), m.logical.Bytes(), time.Now().Add(48*time.Hour))
	if err := f.runtime.Transact(ctx, func(tx pgx.Tx) error {
		return f.runtime.InsertSnooze(ctx, tx, nodepostgres.Snooze{AccountID: m.account, JobID: "snooze-job", LogicalMailbox: m.logical, ThreadID: "T-snoozed",
			FolderPath: snoozedFolder, WakeAt: time.Now().Add(48 * time.Hour), Refs: []nodepostgres.SnoozeRef{{MessageID: messageID, RFCMessageID: fmt.Sprintf("<snoozed-%d@example.test>", m.logical[0])}},
			State: nodepostgres.SnoozeActive})
	}); err != nil {
		t.Fatal(err)
	}
}

// seedScheduledSend saves a draft and schedules its send.
func (f *eraseLive) seedScheduledSend(t *testing.T, ctx context.Context, m *seededMailbox, user string) {
	t.Helper()
	draftID := fmt.Sprintf("draft-%d", m.logical[0])
	m.draft = []byte(fmt.Sprintf("Message-ID: <%s@plainpost.local>\r\nFrom: %s\r\nTo: Grace <grace@example.test>\r\nSubject: Scheduled\r\n\r\nexact scheduled bytes %d", draftID, user, m.logical[0]))
	digest := mail.Digest(m.draft)
	draft := mail.Draft{ID: mail.DraftID(draftID), Revision: 1, Subject: "Scheduled", UpdatedAt: time.Now().UTC().Truncate(time.Second), LogicalMailbox: m.logical,
		From: []mail.Address{{Mailbox: user}}, To: []mail.Address{{DisplayName: "Grace", Mailbox: "grace@example.test"}},
		RFCMessageID: "<" + draftID + "@plainpost.local>", RFC5322: m.draft, ContentDigest: digest[:],
		ProviderRef: &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: m.drafts, Epoch: m.epoch}, RawID: "1"}, SyncState: mail.DraftAppended}
	if err := f.runtime.SaveDraft(ctx, m.account, draft, 0); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	m.sendJob = "send-job"
	if err := f.runtime.Transact(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload) VALUES($1,$2,$3,'scheduled_send',$4,$5)`,
			m.account.String(), m.sendJob, m.logical.Bytes(), time.Now().Add(72*time.Hour), []byte(`{"draft_id":"`+draftID+`","to":["Grace"],"subject":"Scheduled"}`))
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// seedCalendar connects Google Calendar with a refresh token.
func (f *eraseLive) seedCalendar(t *testing.T, ctx context.Context, store *secrets.PostgresSecretStore, m *seededMailbox) {
	t.Helper()
	connection := uuid.New()
	if err := f.runtime.Transact(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO node_calendar_connections(account_id,id,generation,enabled,provider_kind,delivery_owner) VALUES($1,$2,1,true,'google','google')`, m.account.String(), connection)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	credential, err := json.Marshal(google.Credential{AccessToken: "access", RefreshToken: m.refreshToken, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := json.Marshal(calendarStoredCredential{Generation: 1, OperationID: "setup", Credential: credential})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := secrets.NewCalendarSecretRef(m.account, connection, secrets.SecretKindCalendarOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, ref, stored); err != nil {
		t.Fatal(err)
	}
}

// revokeRecorder stands in for Google's revocation endpoint.
type revokeRecorder struct {
	mu     sync.Mutex
	tokens []string
	client *http.Client
}

func newRevokeRecorder(t *testing.T) *revokeRecorder {
	t.Helper()
	recorder := &revokeRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		recorder.mu.Lock()
		recorder.tokens = append(recorder.tokens, form.Get("token"))
		recorder.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	target, _ := url.Parse(server.URL)
	recorder.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "oauth2.googleapis.com" || r.URL.Path != "/revoke" {
			t.Errorf("revocation went to %s", r.URL.Redacted())
		}
		forwarded := r.Clone(r.Context())
		forwarded.URL.Scheme, forwarded.URL.Host, forwarded.Host = target.Scheme, target.Host, target.Host
		return http.DefaultTransport.RoundTrip(forwarded)
	})}
	return recorder
}

func (r *revokeRecorder) received() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.tokens...)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func hasRaw(messages []providertest.Message, raw []byte) bool {
	for _, message := range messages {
		if bytes.Equal(message.Raw, raw) {
			return true
		}
	}
	return false
}

func (f *eraseLive) jobState(t *testing.T, m *seededMailbox, jobID string) string {
	t.Helper()
	ctx := tenant.WithID(context.Background(), m.tenant)
	var state string
	if err := f.runtime.Transact(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT state FROM node_scheduled_jobs WHERE account_id=$1 AND id=$2", m.account.String(), jobID).Scan(&state)
	}); err != nil {
		t.Fatal(err)
	}
	return state
}

// The whole saga against fake providers: A is erased; B, beside it, is
// untouched.
func TestLiveTenantEraseEndToEnd(t *testing.T) {
	f := newEraseLive(t)
	ctx := context.Background()
	a := f.createTenant(t, "erase-e2e-a.tail0000.ts.net")
	b := f.createTenant(t, "erase-e2e-b.tail0000.ts.net")
	ma := f.seedMailbox(t, a, 0xa1, true)
	mb := f.seedMailbox(t, b, 0xb2, false)
	f.seedObject(t, a.ID)
	f.seedObject(t, b.ID)
	// A conversation object in each: the erase takes A's, and B keeps its own.
	for _, m := range []*seededMailbox{ma, mb} {
		scope := identity.EncodeLogicalMailboxID(m.logical)
		key := "cv1_" + strings.Repeat("e", 40)
		write := convobject.Write{OperationID: "op-pin", Writer: "person", At: time.Now(), Object: convobjects.Write{ObjectID: convobjects.SingleObjectID(scope, "pin", "person", key),
			Scope: scope, ConversationKey: key, Keys: []string{key}, ObjectKind: "pin", Owner: "person", Visibility: convobjects.VisibilityOwner, BaseRevision: "0",
			Actor: []byte(`{}`), Payload: []byte(`{}`)}}
		if _, err := f.runtime.ApplyConversationObjectWrite(tenant.WithID(ctx, m.tenant), m.account, write); err != nil {
			t.Fatalf("ApplyConversationObjectWrite: %v", err)
		}
	}
	if rows := f.tenantRows(t, a.ID); rows["node_conversation_objects"] != 1 || rows["node_conversation_object_heads"] != 1 || rows["node_conversation_object_operations"] != 1 {
		t.Fatalf("A's conversation object rows = %v", rows)
	}
	bRows := f.tenantRows(t, b.ID)
	if len(f.tenantRows(t, a.ID)) == 0 || len(bRows) == 0 {
		t.Fatal("the tenants have no rows to erase")
	}
	revoke := newRevokeRecorder(t)
	f.requestErase(t, a.ID)
	saga := f.saga("eraser")
	saga.HTTP = revoke.client
	f.runUntil(t, saga, a.ID, nodepostgres.TenantErasePurged, 10)

	// A's snoozed mail is back in the Inbox and gone from the folder.
	if !hasRaw(ma.server.Messages("INBOX"), ma.snoozed) || len(ma.server.Messages(snoozedFolder)) != 0 {
		t.Fatalf("A's Inbox has the snoozed message = %t, folder holds %d", hasRaw(ma.server.Messages("INBOX"), ma.snoozed), len(ma.server.Messages(snoozedFolder)))
	}
	// A's pending send is in Drafts, byte for byte.
	if drafts := ma.server.Messages(ma.drafts); len(drafts) != 1 || !bytes.Equal(drafts[0].Raw, ma.draft) {
		t.Fatalf("A's Drafts = %d messages; want the scheduled send's exact bytes", len(drafts))
	}
	if len(ma.server.Submissions()) != 0 {
		t.Fatal("the erase sent A's scheduled mail")
	}
	// Only A's Calendar token was revoked.
	if tokens := revoke.received(); len(tokens) != 1 || tokens[0] != ma.refreshToken {
		t.Fatalf("revoked tokens = %v; want A's", tokens)
	}
	if calls, succeeded := f.keys.destroyCalls(a.ID); calls != 1 || succeeded != 1 {
		t.Fatalf("Keys.Destroy(A) calls = %d (%d succeeded), want 1", calls, succeeded)
	}
	if rows := f.tenantRows(t, a.ID); len(rows) != 0 {
		t.Fatalf("A's rows left: %v", rows)
	}
	f.assertNamespaceGone(t, a.ID)

	// The admin read: erased, purged, report 1/0/1/0/1/0.
	admin := tenantadmin.NewHandler(tenantadmin.Dependencies{Repository: f.runtime, Directory: f.directory, Keys: f.keys, SecretStore: f.secretStore, Now: f.clock.Now})
	response := httptest.NewRecorder()
	admin.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/admin/v1/tenants/"+a.ID.String(), nil))
	var read struct {
		Lifecycle string `json:"lifecycle"`
		Erase     struct {
			Phase          string         `json:"phase"`
			KeyDestroyedAt string         `json:"keyDestroyedAt"`
			Report         map[string]int `json:"report"`
		} `json:"erase"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &read) != nil {
		t.Fatalf("GET A = %d %s", response.Code, response.Body)
	}
	wantReport := map[string]int{"snoozesReturned": 1, "snoozesFailed": 0, "sendsSaved": 1, "sendsFailed": 0, "calendarRevoked": 1, "calendarFailed": 0}
	if read.Lifecycle != "erased" || read.Erase.Phase != "purged" || read.Erase.KeyDestroyedAt == "" || fmt.Sprint(read.Erase.Report) != fmt.Sprint(wantReport) {
		t.Fatalf("GET A = %s", response.Body)
	}

	// B: rows, objects, key and provider mailboxes untouched; its send is
	// still pending.
	if after := f.tenantRows(t, b.ID); fmt.Sprint(after) != fmt.Sprint(bRows) {
		t.Fatalf("B's rows changed:\n before %v\n after  %v", bRows, after)
	}
	if _, err := f.keys.DataKey(ctx, b.ID); err != nil {
		t.Fatalf("B's key: %v", err)
	}
	if calls, _ := f.keys.destroyCalls(b.ID); calls != 0 {
		t.Fatal("B's key was destroyed")
	}
	if len(mb.server.Messages(snoozedFolder)) != 1 || hasRaw(mb.server.Messages("INBOX"), mb.snoozed) || len(mb.server.Messages(mb.drafts)) != 0 {
		t.Fatal("B's provider mailboxes changed")
	}
	if state := f.jobState(t, mb, mb.sendJob); state != "scheduled" {
		t.Fatalf("B's scheduled send is %s, want scheduled", state)
	}
	if draft, err := f.runtime.ReadDraft(tenant.WithID(ctx, b.ID), mb.account, mail.DraftID(fmt.Sprintf("draft-%d", mb.logical[0]))); err != nil || !bytes.Equal(draft.RFC5322, mb.draft) {
		t.Fatalf("B's draft = %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "plainpost", "tenants", b.ID.String())); err != nil {
		t.Fatalf("B's object namespace: %v", err)
	}
	// B's scheduled send still fires: its handler, on B's own session,
	// submits the draft at its time.
	f.fireScheduledSend(t, mb)
	if submissions := mb.server.Submissions(); len(submissions) != 1 || !bytes.Contains(submissions[0].Message, []byte("exact scheduled bytes")) {
		t.Fatalf("B's submissions = %d; want its scheduled send", len(submissions))
	}
}

// noDraftCleanup leaves the provider's Drafts copy alone.
type noDraftCleanup struct{}

func (noDraftCleanup) EnsureDraftCleanup(context.Context, identity.AccountID, mail.DraftID, mutation.DraftCleanupExpectation) error {
	return nil
}

// fireScheduledSend runs m's tenant's scheduler at the send's time, with
// the real scheduled_send handler on a session of m's mailbox.
func (f *eraseLive) fireScheduledSend(t *testing.T, m *seededMailbox) {
	t.Helper()
	ctx := tenant.WithID(context.Background(), m.tenant)
	store, err := f.secretStore(ctx, m.tenant)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	saga := f.saga("sender")
	lane := newEraseLane(saga.Opener, store, saga.sessionViews, m.account)
	defer lane.Close()
	at := func() time.Time { return time.Now().Add(73 * time.Hour) }
	handler := &scheduledmail.ScheduledSendHandler{
		Drafts: f.runtime, Sends: f.runtime, Runner: ingest.ActionQueue{Lane: lane.run}, Cleanup: noDraftCleanup{},
		Holds: f.runtime, FollowUps: f.runtime, Jobs: f.runtime, Tx: f.runtime,
		Events: notification.EventPublisher{Sealer: f.runtime.ContentSealer()}, Now: at,
	}
	registry := scheduler.NewRegistry()
	registry.Register(handler)
	worker := &scheduler.Worker{Store: f.runtime, Registry: registry, Owner: "erase-test-sender", Now: at}
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatalf("scheduler RunOnce: %v", err)
	}
	if state := f.jobState(t, m, m.sendJob); state != "done" {
		t.Fatalf("B's send job is %s after its time, want done", state)
	}
}

// With the provider down, the provider steps wait until the provider
// deadline; then the key is destroyed regardless and the report counts
// what could not be done.
func TestEraseDestroysKeyAtProviderDeadlineWhenProviderIsDown(t *testing.T) {
	f := newEraseLive(t)
	a := f.createTenant(t, "erase-down.tail0000.ts.net")
	ma := f.seedMailbox(t, a, 0xc3, true)
	ma.server.SetDown(true)
	revoke := newRevokeRecorder(t)
	f.requestErase(t, a.ID)
	saga := f.saga("eraser")
	saga.HTTP = revoke.client
	for range 2 {
		tick(t, saga)
		if phase := f.phase(t, a.ID); phase != nodepostgres.TenantEraseWorkersStopped {
			t.Fatalf("phase with the provider down = %s, want workers_stopped", phase)
		}
	}
	f.clock.Advance(nodepostgres.TenantEraseProviderWindow + time.Second)
	tick(t, saga)
	erasure := f.erasure(t, a.ID)
	if erasure.Phase != nodepostgres.TenantErasePurged || erasure.KeyDestroyedAt == nil {
		t.Fatalf("erasure after the deadline = %+v", erasure)
	}
	want := nodepostgres.EraseReport{SnoozesFailed: 1, SendsFailed: 1, CalendarRevoked: 1}
	if erasure.Report != want {
		t.Fatalf("report = %+v, want %+v", erasure.Report, want)
	}
	if len(ma.server.Messages(ma.drafts)) != 0 {
		t.Fatal("a draft reached the provider while it was down")
	}
}

// A holder swap in the middle of the drain while snooze moves are still
// queued: the next holder decides from the queue, not from memory, so the
// erase waits until the moves end and the folder lists empty.
func TestEraseHolderSwapMidDrainWaitsForQueuedMoves(t *testing.T) {
	f := newEraseLive(t)
	ctx := context.Background()
	a := f.createTenant(t, "erase-swap.tail0000.ts.net")
	ma := f.seedMailbox(t, a, 0xd4, true)
	tenantCtx := tenant.WithID(ctx, a.ID)
	// A move back of the snoozed message is queued and backing off.
	if err := f.runtime.Transact(tenantCtx, func(tx pgx.Tx) error {
		_, err := ingest.ActionQueue{}.Enqueue(tenantCtx, tx, ingest.Action{AccountID: ma.account.String(), MailboxID: identity.EncodeLogicalMailboxID(ma.logical),
			MessageID: "snoozed-message", Kind: ingest.ActionMove, DestinationRole: "inbox", Source: snooze.ActionSource, SourceRef: "snooze-job:out"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.owner.Exec(ctx, "UPDATE node_ingest_actions SET next_attempt_at=now()+interval '1 hour' WHERE tenant_id=$1", a.ID.String()); err != nil {
		t.Fatal(err)
	}
	f.requestErase(t, a.ID)
	first := f.saga("first")
	first.HTTP = newRevokeRecorder(t).client
	tick(t, first)
	if phase := f.phase(t, a.ID); phase != nodepostgres.TenantEraseWorkersStopped {
		t.Fatalf("phase with a queued move = %s, want workers_stopped", phase)
	}
	// The first holder's process goes away (its sessions close with it); a
	// second one, with nothing in memory, still waits for the queued move.
	first.closeDrain()
	second := f.saga("second")
	second.HTTP = first.HTTP
	for range 2 {
		tick(t, second)
		if phase := f.phase(t, a.ID); phase != nodepostgres.TenantEraseWorkersStopped {
			t.Fatalf("phase after the swap = %s, want workers_stopped while the move is queued", phase)
		}
	}
	if len(ma.server.Messages(snoozedFolder)) != 1 {
		t.Fatal("the folder was emptied while a snooze move was still queued")
	}
	// The move comes due: it runs, the folder lists empty, the erase moves on.
	if _, err := f.owner.Exec(ctx, "UPDATE node_ingest_actions SET next_attempt_at=now()-interval '1 second' WHERE tenant_id=$1 AND state='pending'", a.ID.String()); err != nil {
		t.Fatal(err)
	}
	f.runUntil(t, second, a.ID, nodepostgres.TenantErasePurged, 4)
	if !hasRaw(ma.server.Messages("INBOX"), ma.snoozed) || len(ma.server.Messages(snoozedFolder)) != 0 {
		t.Fatal("the snoozed message is not back in the Inbox")
	}
	if report := f.erasure(t, a.ID).Report; report.SnoozesReturned != 1 || report.SnoozesFailed != 0 || report.SendsSaved != 1 {
		t.Fatalf("report = %+v", report)
	}
}

// A move into the folder that a stopped runtime left running (its lease
// expired) lands first, then the folder is emptied from the provider's
// listing, though the projection never saw the message there.
func TestEraseReturnsMailAStaleMoveInPutInTheFolder(t *testing.T) {
	f := newEraseLive(t)
	ctx := context.Background()
	a := f.createTenant(t, "erase-stale-in.tail0000.ts.net")
	ma := f.seedMailboxWith(t, a, 0xe5, true, false)
	tenantCtx := tenant.WithID(ctx, a.ID)
	if err := f.runtime.Transact(tenantCtx, func(tx pgx.Tx) error {
		_, err := ingest.ActionQueue{}.Enqueue(tenantCtx, tx, ingest.Action{AccountID: ma.account.String(), MailboxID: identity.EncodeLogicalMailboxID(ma.logical),
			MessageID: "snoozed-message", Kind: ingest.ActionMove, DestinationPath: snoozedFolder, Source: snooze.ActionSource, SourceRef: "snooze-job:in"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.owner.Exec(ctx, "UPDATE node_ingest_actions SET state='running', lease_owner='a-stopped-runtime', lease_until=now()-interval '1 minute', attempts=1 WHERE tenant_id=$1", a.ID.String()); err != nil {
		t.Fatal(err)
	}
	f.requestErase(t, a.ID)
	saga := f.saga("eraser")
	saga.HTTP = newRevokeRecorder(t).client
	f.runUntil(t, saga, a.ID, nodepostgres.TenantErasePurged, 4)
	if !hasRaw(ma.server.Messages("INBOX"), ma.snoozed) || len(ma.server.Messages(snoozedFolder)) != 0 {
		t.Fatalf("Inbox has the message = %t, folder holds %d; want it back in the Inbox", hasRaw(ma.server.Messages("INBOX"), ma.snoozed), len(ma.server.Messages(snoozedFolder)))
	}
	moved := false
	for _, command := range ma.server.Commands() {
		if strings.Contains(strings.ToUpper(command), "MOVE") && strings.Contains(command, snoozedFolder) {
			moved = true
		}
	}
	if !moved {
		t.Fatal("the stale move into the folder never ran")
	}
	if report := f.erasure(t, a.ID).Report; report.SnoozesReturned != 1 || report.SnoozesFailed != 0 {
		t.Fatalf("report = %+v", report)
	}
}

// A scheduled send running under a live lease (a run still under way, or a
// stopped runtime's lease not lapsed yet) is waited for: the tenant is not
// purged until the lease expires, and its draft is then saved to Drafts.
func TestEraseWaitsForASendRunningUnderALiveLease(t *testing.T) {
	f := newEraseLive(t)
	ctx := context.Background()
	a := f.createTenant(t, "erase-running-send.tail0000.ts.net")
	ma := f.seedMailbox(t, a, 0xf6, true)
	// No snooze folders here: only the running send holds the erase back.
	for _, statement := range []string{
		"DELETE FROM node_snoozes WHERE tenant_id=$1",
		"DELETE FROM node_scheduled_jobs WHERE tenant_id=$1 AND kind='snooze_return'",
		"UPDATE node_scheduled_jobs SET state='running', lease_owner='a-runtime', lease_until=now()+interval '3 seconds', attempts=1 WHERE tenant_id=$1 AND kind='scheduled_send'",
	} {
		if _, err := f.owner.Exec(ctx, statement, a.ID.String()); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	revoke := newRevokeRecorder(t)
	f.requestErase(t, a.ID)
	saga := f.saga("eraser")
	saga.HTTP = revoke.client
	for range 2 {
		tick(t, saga)
		if phase := f.phase(t, a.ID); phase != nodepostgres.TenantEraseWorkersStopped {
			t.Fatalf("phase while the send's lease is live = %s, want workers_stopped", phase)
		}
	}
	if len(ma.server.Messages(ma.drafts)) != 0 || len(revoke.received()) != 0 {
		t.Fatal("the draft was saved, or Calendar revoked, while the send still ran")
	}
	time.Sleep(3500 * time.Millisecond)
	f.runUntil(t, saga, a.ID, nodepostgres.TenantErasePurged, 4)
	if drafts := ma.server.Messages(ma.drafts); len(drafts) != 1 || !bytes.Equal(drafts[0].Raw, ma.draft) {
		t.Fatalf("Drafts = %d messages; want the running send's exact bytes", len(drafts))
	}
	if report := f.erasure(t, a.ID).Report; report.SendsSaved != 1 || report.SendsFailed != 0 || report.CalendarRevoked != 1 {
		t.Fatalf("report = %+v", report)
	}
}

// A pending send whose Drafts mailbox exists but is not observed yet (the
// account's first sync is still running) is not failed at once: the erase
// tries again on its next tick, within its provider window, and saves the
// draft once Drafts is observed.
func TestEraseWaitsForAnUnobservedDraftsMailbox(t *testing.T) {
	f := newEraseLive(t)
	ctx := context.Background()
	a := f.createTenant(t, "erase-unobserved-drafts.tail0000.ts.net")
	ma := f.seedMailbox(t, a, 0xf8, true)
	for _, statement := range []string{
		"DELETE FROM node_snoozes WHERE tenant_id=$1",
		"DELETE FROM node_scheduled_jobs WHERE tenant_id=$1 AND kind='snooze_return'",
		"UPDATE node_provider_mailboxes SET observed_uid_validity=NULL WHERE tenant_id=$1 AND provider_mailbox_id='" + ma.drafts + "'",
	} {
		if _, err := f.owner.Exec(ctx, statement, a.ID.String()); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	f.requestErase(t, a.ID)
	saga := f.saga("eraser")
	saga.HTTP = newRevokeRecorder(t).client
	for range 2 {
		tick(t, saga)
		if phase := f.phase(t, a.ID); phase != nodepostgres.TenantEraseWorkersStopped {
			t.Fatalf("phase while Drafts is not observed = %s, want workers_stopped", phase)
		}
	}
	if _, err := f.owner.Exec(ctx, "UPDATE node_provider_mailboxes SET observed_uid_validity=$2 WHERE tenant_id=$1 AND provider_mailbox_id='"+ma.drafts+"'", a.ID.String(), int64(ma.server.UIDValidity(ma.drafts))); err != nil {
		t.Fatal(err)
	}
	f.runUntil(t, saga, a.ID, nodepostgres.TenantErasePurged, 4)
	if drafts := ma.server.Messages(ma.drafts); len(drafts) != 1 || !bytes.Equal(drafts[0].Raw, ma.draft) {
		t.Fatalf("Drafts = %d messages; want the pending send's exact bytes", len(drafts))
	}
	if report := f.erasure(t, a.ID).Report; report.SendsSaved != 1 || report.SendsFailed != 0 {
		t.Fatalf("report = %+v", report)
	}
}

// At the provider deadline a send still running under a live lease counts
// as failed.
func TestEraseCountsASendStillRunningAtTheDeadlineAsFailed(t *testing.T) {
	f := newEraseLive(t)
	ctx := context.Background()
	a := f.createTenant(t, "erase-running-deadline.tail0000.ts.net")
	f.seedMailbox(t, a, 0xf7, true)
	for _, statement := range []string{
		"DELETE FROM node_snoozes WHERE tenant_id=$1",
		"DELETE FROM node_scheduled_jobs WHERE tenant_id=$1 AND kind='snooze_return'",
		"UPDATE node_scheduled_jobs SET state='running', lease_owner='a-runtime', lease_until=now()+interval '1 hour', attempts=1 WHERE tenant_id=$1 AND kind='scheduled_send'",
	} {
		if _, err := f.owner.Exec(ctx, statement, a.ID.String()); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	f.requestErase(t, a.ID)
	saga := f.saga("eraser")
	saga.HTTP = newRevokeRecorder(t).client
	tick(t, saga)
	f.clock.Advance(nodepostgres.TenantEraseProviderWindow + time.Second)
	tick(t, saga)
	erasure := f.erasure(t, a.ID)
	if erasure.Phase != nodepostgres.TenantErasePurged || erasure.Report.SendsFailed != 1 || erasure.Report.SendsSaved != 0 {
		t.Fatalf("erasure = %+v", erasure)
	}
}

// seedMicrosoftMailbox imports an Outlook account through the Node's own Microsoft
// client against the fake (its token endpoint answers a fixed token), then seeds what
// any other account has.
func (f *eraseLive) seedMicrosoftMailbox(t *testing.T, record tenant.Record, seed byte) *seededMailbox {
	t.Helper()
	ctx := tenant.WithID(context.Background(), record.ID)
	user := fmt.Sprintf("user%d@contoso.example", seed)
	snoozed := []byte(fmt.Sprintf("Message-ID: <snoozed-%d@example.test>\r\nFrom: Ada <ada@example.test>\r\nTo: %s\r\nSubject: Later\r\nDate: Mon, 10 Aug 2026 12:34:56 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nsnoozed body %d\r\n", seed, user, seed))
	mailboxes := append(providertest.DefaultMailboxes(false), providertest.Mailbox{Name: snoozedFolder, Messages: []providertest.Message{{Raw: snoozed}}})
	server := providertest.Start(t, providertest.Options{XOAuth2: true, User: user, Password: eraseTestPassword, Mailboxes: mailboxes})
	imapEndpoint, smtpEndpoint := server.Endpoints()
	t.Cleanup(provider.WithMicrosoftEndpointsForTest(imapEndpoint, smtpEndpoint))
	m := &seededMailbox{tenant: record.ID, account: eraseTestAccount(t, seed), server: server, snoozed: snoozed, inbox: "INBOX", drafts: "Drafts", refreshToken: fmt.Sprintf("1//refresh-%d", seed)}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{seed}, 32))
	if err != nil {
		t.Fatal(err)
	}
	m.logical = logical
	if err := f.runtime.EnsureAccount(ctx, m.account); err != nil {
		t.Fatal(err)
	}
	store, err := f.secretStore(ctx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	opener := eraseMicrosoftOpener(t)
	tokens := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		body := fmt.Sprintf(`{"access_token":%q,"refresh_token":"synthetic-refresh","token_type":"Bearer","expires_in":3600}`, eraseTestPassword)
		if strings.HasSuffix(request.URL.Path, "/v1.0/me") {
			// Graph /me names the account the import expects.
			body = fmt.Sprintf(`{"id":"00000000-0000-0000-0000-0000000000aa","mail":%q}`, user)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	importer, err := provider.NewProviderImport(provider.ProviderImportDependencies{
		Microsoft: provider.MicrosoftOAuthRuntimeConfig{ClientID: eraseMicrosoftClient}, HTTP: tokens,
		Opener: opener, Secrets: secrets.CorePort(store), Repository: f.runtime, Reconfigurer: noopReconfigurer{}, Digest: provider.NewProviderImportDigest(secrets.CorePort(store)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := importer.ImportMicrosoftAuthorization(ctx, m.account, provider.MicrosoftAuthorizationImport{
		Logical: logical, ExpectedIdentity: user, Code: []byte("synthetic-code"), Verifier: bytes.Repeat([]byte("v"), 43), RedirectURI: "http://127.0.0.1:53682/oauth/mail/microsoft",
	}); err != nil {
		t.Fatalf("ImportMicrosoftAuthorization: %v", err)
	}
	f.seedProjection(t, ctx, m, true)
	f.seedScheduledSend(t, ctx, m, user)
	return m
}

const eraseMicrosoftClient = "5b0e8c1a-1f4e-4c9e-9a59-0d3f1f6a7b21"

func eraseMicrosoftOpener(t *testing.T) *provider.Opener {
	t.Helper()
	opener, err := provider.NewOpener(provider.GoogleOAuthRuntimeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	opener, err = opener.WithMicrosoftOAuth(provider.MicrosoftOAuthRuntimeConfig{ClientID: eraseMicrosoftClient})
	if err != nil {
		t.Fatal(err)
	}
	return opener
}

// An Outlook account drains like any generic account: its snoozes go back to the
// Inbox and its sends to Drafts, over XOAUTH2.
func TestEraseDrainsAMicrosoftAccountLikeGeneric(t *testing.T) {
	f := newEraseLive(t)
	a := f.createTenant(t, "erase-microsoft.tail0000.ts.net")
	m := f.seedMicrosoftMailbox(t, a, 0xd5)
	f.requestErase(t, a.ID)
	saga := f.saga("eraser")
	saga.Opener = eraseMicrosoftOpener(t)
	saga.HTTP = newRevokeRecorder(t).client
	f.runUntil(t, saga, a.ID, nodepostgres.TenantErasePurged, 4)
	if !hasRaw(m.server.Messages("INBOX"), m.snoozed) || len(m.server.Messages(snoozedFolder)) != 0 {
		t.Fatalf("Inbox has the message = %t, folder holds %d", hasRaw(m.server.Messages("INBOX"), m.snoozed), len(m.server.Messages(snoozedFolder)))
	}
	if !hasRaw(m.server.Messages("Drafts"), m.draft) {
		t.Fatal("the scheduled send wasn't saved to Drafts")
	}
	if report := f.erasure(t, a.ID).Report; report.SnoozesReturned != 1 || report.SendsSaved != 1 || report.SnoozesFailed != 0 || report.SendsFailed != 0 {
		t.Fatalf("report = %+v", report)
	}
}

// Microsoft offers a token holder no revocation call, so the erase says plainly how
// many tokens it could only forget; the destroyed key makes them unreadable.
func TestEraseRecordsMicrosoftTokensAsNotRevoked(t *testing.T) {
	var logs lockedLogBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	f := newEraseLive(t)
	a := f.createTenant(t, "erase-microsoft-count.tail0000.ts.net")
	f.seedMicrosoftMailbox(t, a, 0xd6)
	f.requestErase(t, a.ID)
	saga := f.saga("eraser")
	saga.Opener = eraseMicrosoftOpener(t)
	recorder := newRevokeRecorder(t)
	saga.HTTP = recorder.client
	f.runUntil(t, saga, a.ID, nodepostgres.TenantErasePurged, 4)
	text := logs.String()
	if strings.Count(text, "tenant_erase_microsoft_tokens_not_revoked") != 1 || !strings.Contains(text, "count=1") {
		t.Fatalf("log = %s", text)
	}
	if strings.Contains(text, "contoso") || strings.Contains(text, "synthetic-refresh") || strings.Contains(text, eraseTestPassword) {
		t.Fatalf("the log names an account or a token: %s", text)
	}
	for _, token := range recorder.received() {
		if strings.Contains(token, "synthetic-refresh") {
			t.Fatal("a Microsoft token reached Google's revoke")
		}
	}
}

type lockedLogBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// A send a pause held past its due time is still saved to Drafts when a lapse
// erases the paused tenant: it was never sent, and never fails on the way.
func TestLiveEraseOfAPausedTenantSavesHeldSends(t *testing.T) {
	f := newEraseLive(t)
	a := f.createTenant(t, "erase-paused.tail0000.ts.net")
	m := f.seedMailbox(t, a, 0xd6, false)
	ctx := tenant.WithID(context.Background(), a.ID)
	if err := f.runtime.SetTenantLifecycleAndSchedule(context.Background(), a.ID, tenant.Paused, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.Transact(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "UPDATE node_scheduled_jobs SET due_at = clock_timestamp() - interval '1 hour' WHERE id = $1", m.sendJob)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.requestErase(t, a.ID)
	saga := f.saga("eraser")
	f.runUntil(t, saga, a.ID, nodepostgres.TenantErasePurged, 4)
	if !hasRaw(m.server.Messages("Drafts"), m.draft) {
		t.Fatal("the held send wasn't saved to Drafts")
	}
	if report := f.erasure(t, a.ID).Report; report.SendsSaved != 1 || report.SendsFailed != 0 {
		t.Fatalf("report = %+v", report)
	}
}
