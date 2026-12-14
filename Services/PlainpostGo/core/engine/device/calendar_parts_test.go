package device

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// P7-i1 (decision 10): the device import's calendar-parts hook, message erasure and the on-demand discovery source,
// over the IMAP fixture with the provider MIME corpus's two calendar cases.

// calendarCorpus is the provider MIME corpus's calendar cases, as raw messages by case ID.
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
		if c.ID == "calendar-invite-request-with-ics-attachment" || c.ID == "calendar-reply-single-part" {
			raw, err := base64.StdEncoding.DecodeString(c.InputBase64)
			if err != nil {
				t.Fatal(err)
			}
			out[c.ID] = raw
		}
	}
	if len(out) != 2 {
		t.Fatalf("corpus calendar cases = %d", len(out))
	}
	return out
}

type calendarHooks struct {
	mu     sync.Mutex
	pages  [][]CalendarPartsMessage
	erased []string
}

func (h *calendarHooks) install(e *Engine) {
	e.cfg.CalendarParts = func(_ context.Context, accountID string, messages []CalendarPartsMessage) {
		if accountID != testAccount {
			panic("calendar parts for another account")
		}
		h.mu.Lock()
		h.pages = append(h.pages, messages)
		h.mu.Unlock()
	}
	e.cfg.MessagesErased = func(_ context.Context, accountID string, ids []string) {
		if accountID != testAccount {
			panic("erasure for another account")
		}
		h.mu.Lock()
		h.erased = append(h.erased, ids...)
		h.mu.Unlock()
	}
}

func (h *calendarHooks) messages() map[string]CalendarPartsMessage {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]CalendarPartsMessage{}
	for _, page := range h.pages {
		for _, m := range page {
			out[m.ID] = m
		}
	}
	return out
}

// subjectID is the stored message ID of the one message with subject.
func (f *fixture) subjectID(subject string) string {
	f.t.Helper()
	rows := f.rows(`SELECT id FROM messages WHERE subject = ?`, subject)
	if len(rows) != 1 {
		f.t.Fatalf("messages with subject %q: %d", subject, len(rows))
	}
	return rows[0]["id"].(string)
}

func TestCalendarPartsHookCarriesTheCorpusInvitationsWithTheirLeaves(t *testing.T) {
	corpus := calendarCorpus(t)
	inbox := []providertest.Message{
		{Raw: corpus["calendar-invite-request-with-ics-attachment"]},
		{Raw: corpus["calendar-reply-single-part"]},
		{Raw: rawMessage("<plain@example.test>", "bob@example.test", "Plain", "No calendar here")},
	}
	f := newFixtureWith(t, providertest.Options{Mailboxes: defaultMailboxes(inbox, nil), Condstore: true}, nil)
	hooks := &calendarHooks{}
	hooks.install(f.engine)
	f.sync(Request{})

	got := hooks.messages()
	invite, reply, plain := f.subjectID("Invitation: Sync"), f.subjectID("Accepted: Sync"), f.subjectID("Plain")
	if len(got) != 3 {
		t.Fatalf("hook heard %d messages, want 3", len(got))
	}
	if parts := got[plain].Parts; len(parts) != 0 {
		t.Fatalf("plain message parts = %+v", parts)
	}
	for _, c := range []struct{ id, path, method, uid string }{
		{invite, "1.3", "REQUEST", "UID:evt-1@example.invalid"},
		{reply, "1", "REPLY", "UID:evt-1@example.invalid"},
	} {
		parts := got[c.id].Parts
		if len(parts) != 1 || parts[0].Path != c.path || parts[0].Method != c.method {
			t.Fatalf("%s parts = %+v", c.method, parts)
		}
		if !bytes.Contains(parts[0].Bytes, []byte("METHOD:"+c.method)) || !bytes.Contains(parts[0].Bytes, []byte(c.uid)) {
			t.Fatalf("%s leaf payload not fetched on the sync's connection (%d bytes)", c.method, len(parts[0].Bytes))
		}
	}
	// A pass with nothing new imports nothing and tells nothing.
	pages := len(hooks.pages)
	f.sync(Request{})
	if len(hooks.pages) != pages {
		t.Fatalf("an unchanged pass called the hook (%d → %d pages)", pages, len(hooks.pages))
	}
}

func TestCalendarPartsErasureOnDeleteAndOnAnotherClientsExpunge(t *testing.T) {
	corpus := calendarCorpus(t)
	inbox := []providertest.Message{
		{Raw: corpus["calendar-invite-request-with-ics-attachment"]},
		{Raw: corpus["calendar-reply-single-part"]},
	}
	f := newFixtureWith(t, providertest.Options{Mailboxes: defaultMailboxes(inbox, nil), Condstore: true}, nil)
	hooks := &calendarHooks{}
	hooks.install(f.engine)
	f.sync(Request{})
	invite, reply := f.subjectID("Invitation: Sync"), f.subjectID("Accepted: Sync")

	// Delete Permanently through the device (a confirmed erase): the hook hears the message.
	f.act(ActionRequest{MessageID: reply, Action: ActionDelete})
	f.sync(Request{Mailboxes: []string{"Trash"}})
	if erased := f.act(ActionRequest{MessageID: reply, Action: ActionDeletePermanently, ShownIn: "Trash"}); !erased.Deleted {
		t.Fatalf("erase %+v", erased)
	}
	hooks.mu.Lock()
	erased := append([]string(nil), hooks.erased...)
	hooks.mu.Unlock()
	if !contains(erased, reply) || contains(erased, invite) {
		t.Fatalf("erased after delete = %v", erased)
	}

	// Another client expunges the invitation: the next pass erases it here, and the hook hears it.
	other := New(Config{Store: openStore(t), Accounts: f.accounts})
	t.Cleanup(other.Close)
	if err := other.SyncNow(context.Background(), Request{AccountID: testAccount}); err != nil {
		t.Fatal(err)
	}
	inviteThere := ""
	rows, err := other.cfg.Store.DumpRows(context.Background(), `SELECT id FROM messages WHERE subject = 'Invitation: Sync'`)
	if err != nil || len(rows) != 1 {
		t.Fatalf("other store: %v %d", err, len(rows))
	}
	inviteThere = rows[0]["id"].(string)
	if _, err := other.PerformAction(context.Background(), ActionRequest{AccountID: testAccount, MessageID: inviteThere, Action: ActionDelete}); err != nil {
		t.Fatal(err)
	}
	if err := other.SyncNow(context.Background(), Request{AccountID: testAccount, Mailboxes: []string{"Trash"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := other.PerformAction(context.Background(), ActionRequest{AccountID: testAccount, MessageID: inviteThere, Action: ActionDeletePermanently, ShownIn: "Trash"}); err != nil {
		t.Fatal(err)
	}
	f.sync(Request{})
	hooks.mu.Lock()
	erased = append([]string(nil), hooks.erased...)
	hooks.mu.Unlock()
	if !contains(erased, invite) {
		t.Fatalf("erased after the expunge = %v", erased)
	}
	if n := f.count(`SELECT is_deleted FROM messages WHERE id = ?`, invite); n != 1 {
		t.Fatal("the expunged invitation is not erased locally")
	}
}

func TestCalendarPartsSourceDiscoversAndFetchesOnDemand(t *testing.T) {
	corpus := calendarCorpus(t)
	inbox := []providertest.Message{
		{Raw: corpus["calendar-invite-request-with-ics-attachment"]},
		{Raw: corpus["calendar-reply-single-part"]},
		{Raw: rawMessage("<plain@example.test>", "bob@example.test", "Plain", "No calendar here")},
	}
	// No hook: mail synced as before P7-i1.
	f := newFixtureWith(t, providertest.Options{Mailboxes: defaultMailboxes(inbox, nil), Condstore: true}, nil)
	f.sync(Request{})
	validity := f.server.UIDValidity("INBOX")
	ref := func(subject string) provider.ProviderMessageRef {
		rows := f.rows(`SELECT mm.uid FROM mailbox_messages mm JOIN messages m ON m.id = mm.message_id WHERE m.subject = ? AND mm.mailbox_path = 'INBOX'`, subject)
		if len(rows) != 1 {
			t.Fatalf("%s memberships %d", subject, len(rows))
		}
		return MessageRef(testAccount, "INBOX", validity, rows[0]["uid"].(int64))
	}
	refs := []provider.ProviderMessageRef{ref("Invitation: Sync"), ref("Accepted: Sync"), ref("Plain")}
	source := f.engine.CalendarParts()
	logins := f.server.Logins()
	found, err := source.DiscoverCalendarPartsBatch(context.Background(), refs)
	if err != nil {
		t.Fatal(err)
	}
	if f.server.Logins() != logins+1 {
		t.Fatalf("a batch discovery signed in %d times, want once", f.server.Logins()-logins)
	}
	var methods []string
	for _, parts := range found {
		for _, p := range parts {
			methods = append(methods, p.Path+" "+p.Method)
		}
	}
	sort.Strings(methods)
	if len(found) != 3 || len(found[2]) != 0 || len(methods) != 2 || methods[0] != "1 REPLY" || methods[1] != "1.3 REQUEST" {
		t.Fatalf("discovered %v (%d results)", methods, len(found))
	}
	part, err := source.FetchPart(context.Background(), refs[0].Mailbox.Logical, provider.PartRequest{Ref: refs[0], Path: "1.3"})
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := io.ReadAll(part)
	_ = part.Close()
	if !bytes.Contains(payload, []byte("METHOD:REQUEST")) || part.BytesRead() != uint64(len(payload)) {
		t.Fatalf("fetched leaf: %d bytes", len(payload))
	}
	// Another account's mailbox is not this account's: nothing is opened for it.
	foreign := MessageRef("acc_other", "INBOX", validity, 1)
	if _, err := source.DiscoverCalendarParts(context.Background(), foreign); err == nil {
		t.Fatal("a foreign account's ref was discovered")
	}
	if _, err := source.FetchPart(context.Background(), refs[0].Mailbox.Logical, provider.PartRequest{Ref: foreign, Path: "1"}); err == nil {
		t.Fatal("a ref of another mailbox was fetched")
	}
}

func openStore(t *testing.T) *sqlite.DB {
	t.Helper()
	db, err := sqlite.Open(context.Background(), t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func contains(list []string, value string) bool {
	for _, v := range list {
		if v == value {
			return true
		}
	}
	return false
}
