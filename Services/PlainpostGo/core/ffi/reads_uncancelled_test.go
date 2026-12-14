//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"context"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// seedListMessages writes n Inbox messages for one account, one thread each.
func seedListMessages(t testing.TB, handle int64, n int) {
	t.Helper()
	seed := `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ` + strconv.Itoa(n) + `)
INSERT INTO messages (id, thread_id, from_email, from_display_name, subject, preview, smart_category, mailbox_path,
                      sent_at, account_id)
SELECT 'msg_' || i, 'thr_' || i, 'sender' || (i % 500) || '@example.com', 'Sender ' || (i % 500),
       'Subject ' || i, 'Preview of message ' || i, 'primary', 'INBOX', 1700000000 + i, 'acc_me'
FROM n;`
	if err := lookup(handle).sync.store.ExecScript(context.Background(), seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// onHostThread runs f on a goroutine locked to its OS thread, as a host's call is (the host's thread runs Go
// code locked to it while it is in Go).
func onHostThread(f func()) {
	done := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		f()
		close(done)
	}()
	<-done
}

// callChoice is a store read's call cancellation (readSpec.Uncancelled) and why.
type callChoice struct {
	// uncancelled: "always", "per request" (its members decide; flips in TestUncancelledCallsDecidePerRequest), or
	// "never" (Uncancelled nil: Close interrupts every call).
	uncancelled string
	reason      string
}

// callChoices is every store read's choice (R5; P5-f had set it per kind). A call answers uncancelled only when the
// request bounds its work small: a few keys, or a page over an indexed order (reads_uncancelled.go's caps). Submits
// keep their cancellation either way.
var callChoices = map[string]callChoice{
	// Bounded whatever the request: one key, or a table of user scale.
	"Search":                {"always", "S2c: a search page is capped (limit ≤ 100) and its statements stop at the page"},
	"SearchSuggestions":     {"always", "S2c: capped suggestion sections"},
	"SearchIndexState":      {"always", "S2c: one state row"},
	"KnowledgeSearch":       {"always", "S2c: a ranked page, limit ≤ 1000"},
	"MailSources":           {"always", "one row per account"},
	"NodeSearchAccounts":    {"always", "P6-n: the mail sources, one row per account"},
	"ConversationReference": {"always", "one message or thread by key"},
	"AutoDraftFacts":        {"always", "one message by key, and its owner's drafts (user scale)"},
	"Mailboxes":             {"always", "the folders table (user scale), by id"},
	"AttachmentBytes":       {"always", "one attachment part by key"},
	"InlineImageParts":      {"always", "one message's parts by key"},
	"ReplyDraftThreads":     {"always", "the drafts table (user scale), each a key lookup"},
	"DirectSendIntents":     {"always", "one revision, or one account's unsettled intents (user scale)"},
	"SyncPreferences":       {"always", "one account's preferences"},
	"SyncStatus":            {"always", "sync-state tables of one row per account or folder"},
	"UndoStack":             {"always", "client-runtime A4: one stack, trimmed to 20 entries on every insert"},
	"SendAndDoneStatus":     {"always", "parity core: one core_store_meta row by key"},
	"ActionCatalog":         {"always", "agent-actions slice 5: a fixed table, and at most 64 accounts by key with their folder list"},
	"ActivityLog":           {"always", "TF-14: a page of at most 200 entries in seq order, on the account or conversation index"},
	"ReadAction":            {"always", "agent-actions slice 5: refused in Validate before any store is read"},
	"AgentGrants":           {"always", "agent-actions slice 7: at most 32 grants in force and the ones that ended in the last 90 days, by primary key order"},
	"ActionApprovals":       {"always", "agent-actions #71: at most 500 records of a queue bounded to 200 waiting and 30 days of answered ones"},
	"MessageAccount":        {"always", "one message by key"},
	"ReadThread":            {"always", "one thread by key"},
	"MessageAttachments":    {"always", "one message's attachments by key"},
	"MessageBody":           {"always", "client-runtime C2: one message's body by key"},
	"NodeMessageLinks":      {"always", "P6-q: link keys or messages by index (at most 1000, the schema's), or a page over the links' key (limit ≤ 1000)"},
	"NodeSendIntents":       {"always", "P6-q: one account's unresolved Node sends by index (user scale)"},
	// P7-a1 (decision 5): the calendar's calls read core-calendar.sqlite locally, bounded by the request: ≤ 16
	// accounts, ≤ 200 IDs, one window (a Node account's from the core's window cache, never the network).
	"CalendarAccess":      {"always", "one account's route and calendar state"},
	"CalendarConnections": {"always", "≤ 16 accounts' connections (≤ 200 calendars each)"},
	"CalendarWindow":      {"always", "≤ 16 accounts' events in one window, from local state"},
	"CalendarEvent":       {"always", "one event by key"},
	"CalendarInvitations": {"always", "≤ 200 messages' invitations by key"},
	"CalendarReceipts":    {"always", "≤ 200 operations' receipts by key"},
	// The request's members decide.
	"ChangesSince":            {"per request", "a keyset page over core_changes' key; uncancelled up to 1000 rows"},
	"ChangeSetSince":          {"per request", "B1: a keyset page over core_changes' key, then key lookups capped at ChangeSetIDsBound messages and threads; uncancelled up to 100 entries"},
	"Labels":                  {"per request", "labels by key (or all, user scale); uncancelled up to 1000 IDs"},
	"RuleActions":             {"per request", "a key lookup per message; up to 1000"},
	"AutoDoneLog":             {"per request", "a key lookup per message; up to 1000"},
	"AutoDoneConversation":    {"per request", "per message: its thread and the triage pins; up to 1000 and a small triage"},
	"MessagesInTrashOrSpam":   {"per request", "a key lookup per message; up to 1000"},
	"SmartInboxLabelState":    {"per request", "labels by key; up to 1000"},
	"AutoDraftMarkers":        {"per request", "a key lookup per draft; a legacy_subject_ draft reads its account's legacy messages"},
	"MailboxRows":             {"never", "C1: walks the list in batches and reads each conversation's messages by thread (a split ranks the whole Inbox); several statements per page"},
	"MailboxPage":             {"per request", "a folder, Starred, Sent, Done or Smart Inbox page walks an index to its LIMIT; a text query, or the label, muted, contact and split lists, rank or scan first"},
	"ReminderChips":           {"per request", "per message, the returns by index; up to 1000 and a small triage"},
	"ReminderReturnMessages":  {"per request", "a key lookup per Message-ID; up to 1000"},
	"Messages":                {"per request", "a key lookup per message; up to 1000"},
	"SeenIntents":             {"per request", "a key lookup per message; up to 1000"},
	"NotificationMessages":    {"per request", "every account: a walk of the ids to the page; filtered, the walk passes other accounts' mail"},
	"MessageArrivals":         {"per request", "a key lookup per message; up to 1000"},
	"Drafts":                  {"per request", "drafts by key (answers: two index lookups each), or the drafts table (user scale)"},
	"SendRequests":            {"per request", "by key, or the send requests table (user scale)"},
	"MessageOwners":           {"per request", "key lookups up to 1000 entries; a legacy_subject_ key reads every message's subject"},
	"SplitAssignments":        {"per request", "per message, its split's rules; up to 1000 and a small triage"},
	"UnknownCategoryMessages": {"per request", "per message, a key lookup and the pins; up to 1000 and a small triage"},
	"MailIntents":             {"per request", "P6-q: operation or message keys, or the unreported-outcome page over its partial index, up to 1000; an account's sends, the sends since a time and the fallback deferrals grow with the journal"},
	// Work that grows with the store, whatever the request.
	"MessagesQuery":           {"never", "most filters and orders sort every match before the LIMIT (1…1000)"},
	"Threads":                 {"never", "every thread"},
	"Memberships":             {"never", "a whole mailbox's memberships"},
	"MessageCounts":           {"never", "counts over the store"},
	"MailboxMessageIDs":       {"never", "a whole mailbox"},
	"InboxOlderThan":          {"never", "the whole Inbox before a date"},
	"Correspondents":          {"never", "scans up to 100,000 messages"},
	"UnsubscribeCandidates":   {"never", "every message from a sender"},
	"SmartInboxInputs":        {"never", "an account's messages since a date"},
	"KnowledgeMailboxes":      {"never", "a DISTINCT over every membership and message"},
	"KnowledgeCounts":         {"never", "counts over the store"},
	"AutoDraftCandidates":     {"never", "every message since a date"},
	"LabelAssignments":        {"never", "a label's assignments, uncapped"},
	"LabelUsage":              {"never", "counts over a label's messages"},
	"RuleRunItems":            {"never", "a run's items, uncapped"},
	"AccountDeletionFacts":    {"never", "facts over an account's messages"},
	"MailboxCount":            {"never", "a count over a list (the long read ResetStore's tests cancel)"},
	"UnreadCounts":            {"never", "a count over a list"},
	"FolderUnreadCounts":      {"never", "counts over an account's folders"},
	"SplitCounts":             {"never", "counts over the Inbox"},
	"TrimChanges":             {"never", "the writer's own store"},
	"RuleCandidates":          {"never", "sorts every live message by COALESCE(sent_at, 0), which no index orders, before its LIMIT"},
	"ConversationSiblings":    {"never", "a legacy (thr_uid_) thread in the Inbox reads every Inbox message"},
	"ConversationFacts":       {"never", "its join reads every message of the account (the legacy-subject arm of its OR)"},
	"ThreadDetail":            {"never", "a legacy (thr_uid_) thread reads the owner's whole Inbox by subject"},
	"ConversationOpen":        {"never", "client-runtime C2: ThreadDetail's read, so a legacy thread reads the owner's whole Inbox"},
	"AutoDoneCandidates":      {"never", "groups and sorts every Auto Done candidate before its LIMIT"},
	"NodeClientStatus":        {"never", "P6-q: counts over each Node-backed account's journal rows"},
	"NodeBulkJobs":            {"never", "P6-q: every unsettled bulk job with all its hidden rows (a large Done hides thousands)"},
	"SendRequestIDs":          {"never", "P6-q: json_extract over every send request; no index orders the payload"},
	"Definitions":             {"never", "every stored definition of the parts asked for (up to 100,000 overrides)"},
	"Jobs":                    {"always", "P6-j: core_jobs (the device's own Undo Sends and snoozes; finished ones trimmed after 7 days)"},
	"SnoozedMessages":         {"always", "P6-d1g: the device's live local snoozes (a handful) with the messages each holds (at most 500)"},
	"FeatureAvailability":     {"always", "CR-7: the mail sources (one row per account), then two keyed reads per listed account (at most 200)"},
	"BootstrapManifestStatus": {"always", "#87: one keyed core_store_meta row"},
	"MailRuleRoutes":          {"always", "CR-9: two keyed reads per listed account (at most 200), as FeatureAvailability"},
	"PreviewRuleOnExisting":   {"never", "CR-9: every candidate of the rule's scope a page at a time (RuleCandidates' unindexed order), then reads per match"},
	"MailRuleRunStatus":       {"always", "#82: one run by key and its items (one run's mail)"},
	"UserRecordChanges":       {"never", "P6-u1: a page of the host's inbox (limit ≤ 1000), read by the host's sync loop, never on a UI path"},
}

// TestEveryStoreReadDecidesItsCallCancellation: each store read states its call cancellation and why, and the
// statement matches the spec: "never" has no Uncancelled, "always" answers true for its zero request, "per
// request" has one (its flips are TestUncancelledCallsDecidePerRequest's).
func TestEveryStoreReadDecidesItsCallCancellation(t *testing.T) {
	for _, spec := range readSpecs {
		choice, stated := callChoices[spec.Kind]
		switch {
		case spec.Direct != nil:
			if stated || spec.Uncancelled != nil {
				t.Errorf("%s answers with no store held: it takes no call cancellation choice", spec.Kind)
			}
			continue
		case !stated || choice.reason == "":
			t.Errorf("%s: state its call cancellation in callChoices, with why", spec.Kind)
			continue
		}
		switch choice.uncancelled {
		case "never":
			if spec.Uncancelled != nil {
				t.Errorf("%s is stated never uncancelled but sets Uncancelled", spec.Kind)
			}
		case "always", "per request":
			if spec.Uncancelled == nil {
				t.Errorf("%s is stated %s uncancelled but has no Uncancelled", spec.Kind, choice.uncancelled)
			}
		default:
			t.Errorf("%s: unknown choice %q", spec.Kind, choice.uncancelled)
		}
	}
	for kind := range callChoices {
		if readSpecsByKind[kind] == nil {
			t.Errorf("callChoices names %s, which isn't a read kind", kind)
		}
	}
}

// parseTestRequest is a request envelope's request.
func parseTestRequest(t *testing.T, raw string) api.Request {
	t.Helper()
	var envelope api.RequestEnvelope
	if err := envelope.UnmarshalJSON([]byte(`{"request":` + raw + `}`)); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return envelope.Request
}

// jsonStrings is n JSON strings prefix0…, comma-separated.
func jsonStrings(prefix string, n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = strconv.Quote(prefix + strconv.Itoa(i))
	}
	return strings.Join(parts, ",")
}

// TestUncancelledCallsDecidePerRequest: a "per request" kind answers a small request uncancelled and a large or
// unbounded one cancellable; the "always" kinds answer every request uncancelled.
func TestUncancelledCallsDecidePerRequest(t *testing.T) {
	page := func(members string) string {
		return `{"kind":"MailboxPage","query":{"accounts":{"all":true,"ids":[]},` + members + `}}`
	}
	triage := func(returns int) string {
		ids := make([]string, returns)
		for i := range ids {
			ids[i] = `{"accountID":"a","rfcMessageIDs":["<r` + strconv.Itoa(i) + `@x>"],"returnedAt":1}`
		}
		return `{"splits":[],"overrides":[],"smartInboxEnabled":false,"accounts":[],"returns":[` +
			strings.Join(ids, ",") + `],"now":0,"timeZone":"UTC"}`
	}
	done := func(accounts ...string) string {
		var parts []string
		for _, a := range accounts {
			parts = append(parts, `{"accountID":"`+a+`","archive":"Archive","excluded":["Trash"]}`)
		}
		return `"done":[` + strings.Join(parts, ",") + `]`
	}
	owners := func(members string) string { return `{"kind":"MessageOwners",` + members + `}` }
	cases := []struct {
		name    string
		request string
		want    bool
	}{
		{"Inbox page of 500", page(`"list":"mailbox","path":"INBOX","limit":500`), true},
		{"Inbox page of 5000", page(`"list":"mailbox","path":"INBOX","limit":5000`), false},
		{"Inbox page with a text query", page(`"list":"mailbox","path":"INBOX","limit":50,"query":"invoice"`), false},
		{"Inbox page with a blank query", page(`"list":"mailbox","path":"INBOX","limit":50,"query":"  "`), true},
		{"Inbox page with 2 returns", page(`"list":"mailbox","path":"INBOX","limit":50,"triage":` + triage(2)), true},
		{"Inbox page with 2000 returns", page(`"list":"mailbox","path":"INBOX","limit":50,"triage":` + triage(2000)), false},
		{"Starred page", page(`"list":"flagged","limit":50`), true},
		{"Smart Inbox page", page(`"list":"smartInbox","limit":50`), true},
		{"Done page, each account once", page(`"list":"done","limit":50,` + done("a", "b")), true},
		{"Done page, an account twice", page(`"list":"done","limit":50,` + done("a", "a")), false},
		{"muted list, 2 roots", page(`"list":"muted","limit":50,"roots":["r1","r2"]`), false},
		{"muted list, 5000 roots", page(`"list":"muted","limit":50,"roots":[` + jsonStrings("r", 5000) + `]`), false},
		{"label list", page(`"list":"label","limit":50,"labelID":"l"`), false},
		{"contact list", page(`"list":"contact","limit":50,"address":"a@x"`), false},
		{"split list", page(`"list":"split","limit":50,"splitID":"important","triage":` + triage(0)), false},
		{"MessageOwners, 10 keys", owners(`"messageIDs":[` + jsonStrings("m", 10) + `]`), true},
		{"MessageOwners, 5000 keys", owners(`"messageIDs":[` + jsonStrings("m", 5000) + `]`), false},
		{"MessageOwners, thread conversation keys", owners(`"conversations":[{"key":"thr_1"},{"key":"message_2"}]`), true},
		{"MessageOwners, a legacy_subject_ key", owners(`"conversations":[{"key":"legacy_subject_hello"}]`), false},
		{"NotificationMessages, every account", `{"kind":"NotificationMessages","accounts":{"all":true,"ids":[]},"limit":256}`, true},
		{"NotificationMessages, two accounts", `{"kind":"NotificationMessages","accounts":{"all":false,"ids":["a","b"]},"limit":256}`, false},
		{"Messages, 10 ids", `{"kind":"Messages","ids":[` + jsonStrings("m", 10) + `]}`, true},
		{"Messages, 5000 ids", `{"kind":"Messages","ids":[` + jsonStrings("m", 5000) + `]}`, false},
		{"ChangesSince, 500", `{"kind":"ChangesSince","seq":0,"limit":500}`, true},
		{"ChangesSince, 10000", `{"kind":"ChangesSince","seq":0,"limit":10000}`, false},
		{"ChangeSetSince, 100", `{"kind":"ChangeSetSince","seq":0,"limit":100}`, true},
		{"ChangeSetSince, 1000", `{"kind":"ChangeSetSince","seq":0,"limit":1000}`, false},
		{"AutoDraftMarkers, a thread key", `{"kind":"AutoDraftMarkers","drafts":[{"messageID":"m","accountID":"a","threadKey":"thr_1"}]}`, true},
		{"AutoDraftMarkers, a legacy key", `{"kind":"AutoDraftMarkers","drafts":[{"messageID":"m","accountID":"a","threadKey":"legacy_subject_x"}]}`, false},
		{"Drafts, answers for 100", `{"kind":"Drafts","ids":[` + jsonStrings("d", 100) + `],"answers":true}`, true},
		{"SplitAssignments, 10 with 2 returns", `{"kind":"SplitAssignments","messageIDs":["m"],"triage":` + triage(2) + `}`, true},
		{"SplitAssignments, 2000 returns", `{"kind":"SplitAssignments","messageIDs":["m"],"triage":` + triage(2000) + `}`, false},
		{"MailIntents, 10 operations", `{"kind":"MailIntents","operationIDs":[` + jsonStrings("o", 10) + `]}`, true},
		{"MailIntents, 10 waiting messages", `{"kind":"MailIntents","waitingForNode":[` + jsonStrings("m", 10) + `]}`, true},
		{"MailIntents, unreported page of 50", `{"kind":"MailIntents","unreportedSends":{"after":0,"afterOperationID":"","limit":50}}`, true},
		{"MailIntents, an account's latest sends", `{"kind":"MailIntents","latestSendsOf":"a"}`, false},
		{"MailIntents, sends since", `{"kind":"MailIntents","sends":{"states":["failed"],"updatedAfter":0}}`, false},
		{"MailIntents, fallback deferrals", `{"kind":"MailIntents","deferredInFallback":true}`, false},
		// P6-u2: a part the request leaves out is the stored definitions', which it doesn't bound.
		{"SplitAssignments, stored definitions", `{"kind":"SplitAssignments","messageIDs":["m"],"triage":` +
			`{"smartInboxEnabled":false,"accounts":[],"now":0,"timeZone":"UTC"}}`, false},
		{"ReminderChips, stored returns", `{"kind":"ReminderChips","messageIDs":["m"],"triage":` +
			`{"splits":[],"overrides":[],"smartInboxEnabled":false,"accounts":[],"now":0,"timeZone":"UTC"}}`, false},
	}
	for _, c := range cases {
		request := parseTestRequest(t, c.request)
		spec := readSpecsByKind[readKind(request)]
		if spec == nil || spec.Uncancelled == nil {
			t.Errorf("%s: %s has no per-request choice", c.name, readKind(request))
			continue
		}
		if got := spec.Uncancelled(request); got != c.want {
			t.Errorf("%s: uncancelled = %v, want %v", c.name, got, c.want)
		}
	}
}

// listPageRequest is the Inbox's first page of limit rows.
func listPageRequest(limit int) []byte {
	return []byte(`{"request":{"kind":"MailboxPage","query":{"list":"mailbox","path":"INBOX",` +
		`"accounts":{"all":true,"ids":[]},"limit":` + strconv.Itoa(limit) + `}}}`)
}

// TestAListPageCallIsntInterruptedByClose: a bounded read answered by call (here MailboxPage) runs on a context Close
// doesn't cancel, so mattn steps its rows on the calling thread; Close waits for it and it answers its page whole
// (TestASearchCallIsntInterruptedByClose's twin for the other reads).
func TestAListPageCallIsntInterruptedByClose(t *testing.T) {
	writer, _ := openCore(t, nil, newRecorder().host())
	seedListMessages(t, writer, 20_000)
	request := listPageRequest(uncancelledItems)
	started := time.Now()
	if response := decodeResponse(t, Call(writer, request)); !response.Ok {
		t.Fatalf("the page = %+v", response.Error)
	}
	alone := time.Since(started)
	answered := make(chan api.ResponseEnvelope, 1)
	go func() { answered <- decodeResponse(t, Call(writer, request)) }()
	time.Sleep(alone / 4)
	Close(writer)
	response := <-answered
	if response.Ok {
		if n := len(response.Result.MailboxPageResult.Messages); n != uncancelledItems {
			t.Fatalf("a page of %d rows", n)
		}
		return
	}
	if response.Error.Code != api.CoreErrorCodeClosed || response.Error.Message != "no open core has this handle" {
		t.Fatalf("the call during Close = %+v", response.Error)
	}
}

// heavyMutedRequest is a muted list of 1000 roots over messages whose Message-IDs aren't ASCII, so every message
// takes Swift's per-root test: seconds of work that no request member bounds.
func heavyMutedRequest() []byte {
	return []byte(`{"request":{"kind":"MailboxPage","query":{"list":"muted","accounts":{"all":true,"ids":[]},` +
		`"limit":50,"roots":[` + jsonStrings("é-root-", 1000) + `]}}}`)
}

func seedHeavyMuted(t *testing.T, handle int64, n int) {
	t.Helper()
	seedListMessages(t, handle, n)
	if err := lookup(handle).sync.store.ExecScript(context.Background(),
		`UPDATE messages SET rfc_message_id = '<é' || id || '@example.com>', in_reply_to = '<é' || thread_id || '@example.com>';`); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// TestAnUnboundedCallIsInterruptedByClose: a call whose request doesn't bound its work (R5's heavy muted list) keeps
// a context Close cancels: Close interrupts it within closeBound instead of waiting for it to finish. A stop slower
// than the bound is tried again, on a fresh core, up to three times (the machine may be loaded).
func TestAnUnboundedCallIsInterruptedByClose(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 20k messages and runs a multi-second read")
	}
	const closeBound = 500 * time.Millisecond
	request := heavyMutedRequest()
	var slowest time.Duration
	for try := range 4 {
		writer, _ := openCore(t, nil, newRecorder().host())
		seedHeavyMuted(t, writer, 20_000)
		answered := make(chan api.ResponseEnvelope, 1)
		started := time.Now()
		go func() { answered <- decodeResponse(t, Call(writer, request)) }()
		time.Sleep(200 * time.Millisecond)
		closing := time.Now()
		Close(writer)
		var response api.ResponseEnvelope
		select {
		case response = <-answered:
		case <-time.After(time.Minute):
			t.Fatal("the call never answered")
		}
		stopped := time.Since(closing)
		if response.Ok {
			t.Fatalf("the heavy read answered whole %v after its call: Close waited for it instead of interrupting it", time.Since(started))
		}
		if response.Error.Code != api.CoreErrorCodeClosed {
			t.Fatalf("the interrupted call = %+v", response.Error)
		}
		slowest = max(slowest, stopped)
		if stopped <= closeBound {
			t.Logf("Close stopped the read %v after its call (try %d)", stopped, try+1)
			return
		}
		t.Logf("try %d: Close took %v", try+1, stopped)
	}
	t.Fatalf("Close took %v to stop an unbounded read (bound %v), on every try", slowest, closeBound)
}

// BenchmarkListPageCallOnHostThread: a 500-row MailboxPage by call from a thread locked to its goroutine, as the
// apps call. P5-f, system SQLite, load ~4: 8.0 ms before UncancelledCall (about 16 µs a row in hand-offs), 3.8 ms
// after. R5 keeps it: a 500-row page is under uncancelledItems.
func BenchmarkListPageCallOnHostThread(b *testing.B) {
	writer, _ := openCore(b, nil, newRecorder().host())
	seedListMessages(b, writer, 2000)
	request := listPageRequest(500)
	onHostThread(func() {
		for b.Loop() {
			Call(writer, request)
		}
	})
}
