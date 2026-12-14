package device

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/bodytext"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// TestParityWithSwiftImport syncs testdata/parity (the corpus Swift's IMAPSyncService synced into SQLiteMailStore,
// dumping testdata/parity/expected.json; the Swift engine and its dumping test were deleted in P4-g, so expected.json
// is now a frozen record of what Swift imported, never regenerated) through the device
// engine, and compares every moved table, row by row and column by column. Differences the core makes on purpose
// are listed in knownDifferences with their reason; anything else fails.

type parityManifest struct {
	Account struct {
		ID, Email, Username, Password string
	}
	Mailboxes []struct {
		Name, SpecialUse string
	}
	UIDValidity map[string]uint32
	Messages    []parityMessage
	Steps       []struct {
		Description string
		Actions     []struct {
			Op           string
			Mailbox      string
			UID          uint32
			File         string
			Flags        []string
			InternalDate string
		}
		Sync struct {
			MailboxPaths    []string
			IncrementalOnly bool
		}
	}
}

type parityMessage struct {
	Mailbox      string
	UID          uint32
	File         string
	Flags        []string
	InternalDate string
}

type parityExpected struct {
	Steps []struct {
		Description string
		Tables      map[string][]map[string]any
		AppTables   map[string][]map[string]any
	}
	Volatile    []string
	JSONColumns []string
}

// knownDifferences: table.column → why the core's value differs from Swift's on purpose (or for now).
var knownDifferences = map[string]string{
	// Swift writes membership flags only in a reconcile's applyMessageStates; the core keeps the FLAGS of the fetch
	// that imported the message, which applyMessageStates would have written anyway.
	"mailbox_messages.flags": "flags stored at import",
	// Swift sets internal_date only for an incremental Inbox candidate (providerArrivalAt); the core keeps every
	// membership's INTERNALDATE, which the search projection's sort date and the Sent list read.
	"mailbox_messages.internal_date": "INTERNALDATE kept for every membership",
	// mailbox_sync_state's progress columns: Swift counts the pass's candidate UIDs, the core the generation's
	// memberships; uid_next and highest_mod_sequence are the core's cursor facts Swift never wrote.
	"mailbox_sync_state.downloaded_count":     "memberships, not the pass's candidates",
	"mailbox_sync_state.estimated_total":      "memberships plus what the sweep still reads",
	"mailbox_sync_state.uid_next":             "written by the core",
	"mailbox_sync_state.highest_mod_sequence": "written by the core",
	// A single-part HTML body: Swift keeps the line ending that ends the part, the provider's MIME decoder (pinned
	// by Protocol/provider-fixtures' MIME corpus) drops it. The text is the same; the HTML's fingerprint differs.
	"mail_search_documents.body_source_fingerprint": "derived from body_html (see messages.body_html)",
	// The projection's revision counts trigger fires: the core writes each document fewer times.
	"mail_search_state.revision": "fewer projection writes",
}

// skippedTables are written by Swift's migrations, not its sync (builtin labels, search singletons), or are the
// FTS mirror.
var skippedTables = []string{"mail_labels", "mail_search_html_backfill", "mail_search_maintenance"}

func TestParityWithSwiftImport(t *testing.T) {
	dir := filepath.Join("testdata", "parity")
	var manifest parityManifest
	var expected parityExpected
	readJSON(t, filepath.Join(dir, "manifest.json"), &manifest)
	readJSON(t, filepath.Join(dir, "expected.json"), &expected)

	var boxes []providertest.Mailbox
	for _, m := range manifest.Mailboxes {
		box := providertest.Mailbox{Name: m.Name, SpecialUse: m.SpecialUse}
		for _, message := range manifest.Messages {
			if message.Mailbox == m.Name {
				box.Messages = append(box.Messages, providertest.Message{UID: message.UID, Flags: message.Flags,
					Raw: readFile(t, filepath.Join(dir, message.File)), InternalDate: parseDate(t, message.InternalDate, time.Now())})
			}
		}
		boxes = append(boxes, box)
	}
	base := manifest.UIDValidity[manifest.Mailboxes[0].Name]
	server := providertest.Start(t, providertest.Options{Password: manifest.Account.Password, Mailboxes: boxes, UIDValidityBase: base, Condstore: true})
	for name, validity := range manifest.UIDValidity {
		if got := server.UIDValidity(name); got != validity {
			t.Fatalf("fixture UIDVALIDITY of %s = %d, want %d", name, got, validity)
		}
	}
	imap, smtp := server.Endpoints()
	db, err := sqlite.Open(context.Background(), t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secrets := &memorySecrets{values: map[host.SecretRef][]byte{}}
	id := manifest.Account.ID
	imapRef, _ := host.NewDeviceSecretRef(id, host.SecretKindIMAPPassword)
	smtpRef, _ := host.NewDeviceSecretRef(id, host.SecretKindSMTPPassword)
	_ = secrets.Put(context.Background(), imapRef, []byte(manifest.Account.Password))
	_ = secrets.Put(context.Background(), smtpRef, []byte(manifest.Account.Password))
	registry := accounts.New(accounts.Deps{Secrets: secrets})
	if err := registry.Register(accounts.Account{ID: id, Email: manifest.Account.Email, Username: manifest.Account.Username,
		IMAP: accounts.Endpoint{Host: imap.Host, Port: imap.Port, Security: accounts.IMAPSecuritySSL},
		SMTP: accounts.Endpoint{Host: smtp.Host, Port: smtp.Port, Security: accounts.IMAPSecuritySTARTTLS},
		Auth: accounts.AuthPassword, IMAPPassword: imapRef, SMTPPassword: smtpRef}); err != nil {
		t.Fatal(err)
	}
	var newMail [][]string
	engine := New(Config{Store: db, Accounts: registry, Events: Events{NewMail: func(_ string, ids, _ []string) { newMail = append(newMail, ids) }}})
	defer engine.Close()

	volatile := map[string]bool{}
	for _, column := range expected.Volatile {
		volatile[column] = true
	}
	jsonColumns := map[string]bool{}
	for _, column := range expected.JSONColumns {
		jsonColumns[column] = true
	}
	for index, step := range manifest.Steps {
		arrival := time.Now().Add(-60 * time.Second).Truncate(time.Second)
		for _, action := range step.Actions {
			applyParityAction(t, server, registry, id, dir, action.Op, action.Mailbox, action.UID, action.File, action.Flags)
		}
		// Swift's incremental-scope sync (the periodic one, reconciling flags too) is the core's background pass:
		// both raise new-mail alerts; a full-scope sync (the first) is a refresh, which raises none.
		trigger := TriggerRefresh
		if step.Sync.IncrementalOnly {
			trigger = TriggerBackground
		}
		if err := engine.SyncNow(context.Background(), Request{AccountID: id, Trigger: trigger, Mailboxes: step.Sync.MailboxPaths}); err != nil {
			t.Fatalf("step %d: %v", index+1, err)
		}
		want := expected.Steps[index]
		clear(parityHTMLOnly)
		for _, row := range want.Tables["messages"] {
			id, _ := row["id"].(string)
			html, _ := row["body_html"].(string)
			if text, _ := row["body_text"].(string); text == "" && html != "" {
				parityHTMLOnly[id] = html
			}
		}
		var differences []string
		for table, rows := range want.Tables {
			if rows == nil || slices.Contains(skippedTables, table) {
				continue
			}
			from := table
			if table == "messages" {
				// Swift's messages row carries its bodies; the core keeps them in message_bodies.
				from = sqlite.MessagesWithBodies
			}
			got, err := db.DumpRows(context.Background(), "SELECT * FROM "+from)
			if err != nil {
				t.Fatalf("dump %s: %v", table, err)
			}
			differences = append(differences, compareTable(table, rows, got, arrival, volatile, jsonColumns)...)
		}
		if events := want.AppTables["mac_new_mail_events"]; len(events) > 0 {
			var ids []string
			for _, event := range events {
				ids = append(ids, event["message_id"].(string))
			}
			var got []string
			if len(newMail) > 0 {
				got = newMail[len(newMail)-1]
			}
			if !slices.Equal(got, ids) {
				differences = append(differences, fmt.Sprintf("NewMail = %v, Swift's mac_new_mail_events = %v", got, ids))
			}
		} else if index == 0 && len(newMail) > 0 {
			differences = append(differences, fmt.Sprintf("the first sync raised NewMail %v", newMail))
		}
		for _, d := range differences {
			t.Errorf("step %d: %s", index+1, d)
		}
	}
}

func applyParityAction(t *testing.T, server *providertest.Server, registry *accounts.Engine, accountID, dir, op, mailboxName string, uid uint32, file string, flags []string) {
	t.Helper()
	switch op {
	case "deliver":
		got := server.Deliver(mailboxName, readFile(t, filepath.Join(dir, file)))
		if got != uid {
			t.Fatalf("delivered UID %d, want %d", got, uid)
		}
		return
	}
	account, _ := registry.Account(accountID)
	session, err := openSession(context.Background(), account, "parity-pass", false)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	ref := provider.MailboxRef{Logical: logicalMailbox(accountID), Provider: mail.ProviderMailbox{ID: mailboxName, Epoch: 1},
		ExpectedUIDValidity: server.UIDValidity(mailboxName)}
	messageRef := provider.ProviderMessageRef{Mailbox: ref, RawID: fmt.Sprint(uid)}
	var operation provider.Operation
	switch op {
	case "setFlags":
		var current []string
		for _, m := range server.Messages(mailboxName) {
			if m.UID == uid {
				current = m.Flags
			}
		}
		set := &provider.SetFlagsOperation{Ref: messageRef}
		for _, flag := range []struct {
			name string
			flag provider.MessageFlag
		}{{`\Seen`, provider.FlagSeen}, {`\Flagged`, provider.FlagFlagged}, {`\Answered`, provider.FlagAnswered}} {
			want, had := slices.Contains(flags, flag.name), slices.Contains(current, flag.name)
			if want && !had {
				set.Add = append(set.Add, flag.flag)
			} else if had && !want {
				set.Remove = append(set.Remove, flag.flag)
			}
		}
		operation = provider.Operation{ID: "parity-flags", Kind: provider.OperationSetFlags, SetFlags: set}
	case "expunge":
		// A move out of the mailbox is an expunge from its point of view (the fixture has no bare expunge).
		trash := provider.MailboxRef{Logical: ref.Logical, Provider: mail.ProviderMailbox{ID: "Trash", Epoch: 1}, ExpectedUIDValidity: server.UIDValidity("Trash")}
		operation = provider.Operation{ID: "parity-expunge", Kind: provider.OperationMove, Move: &provider.MoveOperation{Ref: messageRef, Destination: trash}}
	default:
		t.Fatalf("unknown action %s", op)
	}
	if outcome, err := session.Apply(context.Background(), operation); err != nil || outcome.State == provider.OutcomeConflicted {
		t.Fatalf("%s: %v %+v", op, err, outcome)
	}
}

// compareTable pairs rows by their first column set that both sides agree identifies them (the table's primary
// key columns, read from the expected rows' shape) and compares every column.
// parityHTMLOnly is the body_html of each message Swift stored without plain text, by message ID, in the step being
// compared (TestParityWithSwiftImport fills it before comparing the step).
var parityHTMLOnly = map[string]string{}

// htmlOnlyHTML is the HTML of the message a parity row belongs to (a messages row by its id, a search document by its
// message_id), when Swift stored that message without plain text.
func htmlOnlyHTML(row map[string]any) (string, bool) {
	id, ok := row["id"].(string)
	if !ok {
		id, _ = row["message_id"].(string)
	}
	html, ok := parityHTMLOnly[id]
	return html, ok
}

func compareTable(table string, want []map[string]any, got []map[string]any, arrival time.Time, volatile, jsonColumns map[string]bool) []string {
	key := rowKey(table)
	index := func(rows []map[string]any) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, row := range rows {
			out[key(row)] = row
		}
		return out
	}
	wantRows, gotRows := index(want), index(got)
	var out []string
	keys := make([]string, 0, len(wantRows)+len(gotRows))
	for k := range wantRows {
		keys = append(keys, k)
	}
	for k := range gotRows {
		if _, ok := wantRows[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		w, inWant := wantRows[k]
		g, inGot := gotRows[k]
		switch {
		case !inWant:
			out = append(out, fmt.Sprintf("%s: the core has an extra row %s", table, k))
			continue
		case !inGot:
			out = append(out, fmt.Sprintf("%s: the core lacks row %s", table, k))
			continue
		}
		for column, wantValue := range w {
			name := table + "." + column
			if volatile[name] || knownDifferences[name] != "" {
				continue
			}
			gotValue := g[column]
			if name == "messages.body_html" {
				// See body_source_fingerprint above: compared without the part's final line ending.
				wantValue, gotValue = trimFinalNewline(wantValue), trimFinalNewline(gotValue)
			}
			if html, ok := htmlOnlyHTML(w); ok && wantValue == "" && (name == "messages.preview" || name == "mail_search_documents.preview") {
				// Swift previewed the plain part alone, so an HTML-only message had none; the core previews its HTML's
				// text (bodytext.MessagePreview). Checked against the HTML rather than skipped.
				wantValue = bodytext.MessagePreview("", html, bodytext.DefaultPreviewLimit)
			}
			if !sameValue(wantValue, gotValue, arrival, jsonColumns[name]) {
				out = append(out, fmt.Sprintf("%s %s %s: Swift %s, core %s", table, k, column, show(wantValue), show(gotValue)))
			}
		}
	}
	return out
}

func rowKey(table string) func(map[string]any) string {
	keys := map[string][]string{
		"messages": {"id"}, "threads": {"id"}, "mailboxes": {"id"},
		"mailbox_messages":             {"account_id", "mailbox_path", "uid_validity", "uid"},
		"mailbox_sync_state":           {"account_id", "mailbox_path"},
		"incoming_message_attachments": {"message_id", "part_path"},
		"mail_search_documents":        {"message_id"},
		"mail_search_state":            {"account_id"},
		"message_seen_intents":         {"message_id"},
		"mail_rule_message_actions":    {"message_id", "action"},
	}[table]
	return func(row map[string]any) string {
		if keys == nil {
			encoded, _ := json.Marshal(row)
			return string(encoded)
		}
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprint(normalize(row[k])))
		}
		return strings.Join(parts, "|")
	}
}

func sameValue(want, got any, arrival time.Time, isJSON bool) bool {
	if offset, ok := want.(map[string]any); ok {
		if seconds, ok := offset["arrivalOffset"].(float64); ok {
			value, isNumber := normalize(got).(float64)
			return isNumber && math.Abs(value-(float64(arrival.Unix())+seconds)) <= 5
		}
		if hash, ok := offset["sha256"]; ok {
			g, ok := got.(map[string]any)
			return ok && g["sha256"] == hash && normalize(g["length"]) == normalize(offset["length"])
		}
	}
	if isJSON {
		ws, wok := want.(string)
		gs, gok := got.(string)
		if wok && gok {
			var wv, gv any
			if json.Unmarshal([]byte(ws), &wv) == nil && json.Unmarshal([]byte(gs), &gv) == nil {
				a, _ := json.Marshal(wv)
				b, _ := json.Marshal(gv)
				return string(a) == string(b)
			}
		}
	}
	return normalize(want) == normalize(got)
}

// normalize makes JSON numbers and SQLite integers comparable, and text read as bytes a string.
func normalize(value any) any {
	switch v := value.(type) {
	case int64:
		return float64(v)
	case int:
		return float64(v)
	case []byte:
		return string(v)
	case bool:
		if v {
			return float64(1)
		}
		return float64(0)
	}
	return value
}

func show(value any) string {
	encoded, err := json.Marshal(normalize(value))
	if err != nil {
		return fmt.Sprint(value)
	}
	if len(encoded) > 300 {
		return string(encoded[:300]) + "…"
	}
	return string(encoded)
}

func readJSON(t *testing.T, path string, into any) {
	t.Helper()
	if err := json.Unmarshal(readFile(t, path), into); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func parseDate(t *testing.T, value string, now time.Time) time.Time {
	t.Helper()
	if value == "now-60s" {
		return now.Add(-60 * time.Second).Truncate(time.Second)
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatalf("date %q: %v", value, err)
	}
	return parsed
}

func trimFinalNewline(value any) any {
	if text, ok := value.(string); ok {
		return strings.TrimSuffix(text, "\r\n")
	}
	return value
}
