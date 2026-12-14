package router_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	policy "github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"io"
	"math"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The router's readers of node-client-v1: router-v1 and backoff-v1's router half (its mirror half is P6-m's),
// over a real core store, the scripted fake Node (nodetest) and a scripted Direct route. The Node port models
// router-v1's session sender: Send is a request on the wire, ReconcilePending the answer retained at dispatch.

// origin is the scenario clock's start (RouterVectorWorld.origin): instants are reported in seconds from it.
var origin = time.Unix(1_800_000_000, 0).UTC()

const nodeID = nodetest.VectorNode

func TestVectorRouter(t *testing.T) {
	contracttest.Run(t, "node-client-v1", "router-v1.json", func(t *testing.T, c contracttest.Case) {
		runRouterCase(t, c)
	})
}

func TestVectorBackoff(t *testing.T) {
	contracttest.Run(t, "node-client-v1", "backoff-v1.json", func(t *testing.T, c contracttest.Case) {
		var head struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(c.Input, &head); err != nil {
			t.Fatal(err)
		}
		switch head.Kind {
		case "directDeferral":
			var input struct {
				Kind    string `json:"kind"`
				Attempt int    `json:"attempt"`
			}
			c.DecodeInput(t, &input)
			got := map[string]any{"seconds": int(router.DirectDeferralBackoff(input.Attempt).Seconds())}
			compareJSON(t, got, c.Expect)
		case "constants":
			var expect map[string]any
			c.DecodeExpect(t, &expect)
			// The router's half; the mirror's keys are P6-m's reader.
			got := map[string]any{"directDeferralLimit": router.DirectDeferralLimit, "directDeferralMaxAgeSeconds": int(router.DirectDeferralMaxAge.Seconds()),
				"directDeferralRestartGapSeconds": int(router.DirectDeferralRestart.Seconds()), "directDeferralWindowSeconds": int(router.DirectDeferralWindow.Seconds())}
			for key := range expect {
				if strings.HasPrefix(key, "mirror") {
					delete(expect, key)
				}
			}
			compareJSON(t, got, mustJSON(t, expect))
		case "scenario":
			runRouterCase(t, c)
		case "mirrorBackoff", "mirrorLoop":
			t.Skip("the mirror half of backoff-v1 is core/nodeclient/mirror's reader (P6-m)")
		default:
			t.Fatalf("unknown kind %q", head.Kind)
		}
	})
}

func runRouterCase(t *testing.T, c contracttest.Case) {
	var input struct {
		Kind  string            `json:"kind"`
		Setup *json.RawMessage  `json:"setup"`
		Steps []json.RawMessage `json:"steps"`
	}
	c.DecodeInput(t, &input)
	if input.Kind == "directConstants" {
		got := map[string]any{"undoStackDepth": router.UndoStackDepth, "undoEntryLifetimeSeconds": int(router.UndoEntryLifetime.Seconds()),
			"directRetryCapSeconds": int(router.DirectRetryCap.Seconds()), "directGiveUpSeconds": int(router.DirectGiveUp.Seconds())}
		compareJSON(t, got, c.Expect)
		return
	}
	if input.Kind == "bulkConstants" {
		got := map[string]any{"bulkIntentMinimum": router.BulkIntentMinimum, "bulkMaxMessages": policy.BulkMaxMessages,
			"bulkMaxPayloadBytes": policy.BulkMaxPayloadBytes, "bulkReadIntervalSeconds": int(router.BulkReadInterval.Seconds())}
		compareJSON(t, got, c.Expect)
		return
	}
	if input.Kind == "constants" {
		got := map[string]any{"queuedSendLifetimeSeconds": int(router.QueuedSendLifetime.Seconds()), "headStallPassLimit": router.HeadStallPassLimit,
			"headStallWindowSeconds": int(router.HeadStallWindow.Seconds()), "pendingSaveReplays": router.DefaultPendingSaves}
		compareJSON(t, got, c.Expect)
		return
	}
	if input.Kind != "scenario" {
		t.Fatalf("unknown kind %q", input.Kind)
	}
	var setup worldSetup
	if input.Setup != nil {
		decodeStrict(t, *input.Setup, &setup)
	}
	w := newWorld(t, setup)
	trace := []any{}
	w.traffic()
	for index, raw := range input.Steps {
		var head struct {
			Op string `json:"op"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			t.Fatal(err)
		}
		entry := map[string]any{}
		result, err := w.step(head.Op, raw)
		if err != nil {
			t.Fatalf("step %d (%s): %v", index, raw, err)
		}
		if result != nil {
			entry["result"] = result
		}
		requests, direct := w.traffic()
		if head.Op == "seedMessage" || head.Op == "completeMirrorBootstrap" || head.Op == "reseedMirror" {
			requests, direct = []string{}, []string{}
		}
		entry["requests"] = requests
		entry["direct"] = direct
		entry["intents"] = w.intentStates()
		trace = append(trace, entry)
	}
	compareJSON(t, map[string]any{"trace": trace}, c.Expect)
}

type worldSetup struct {
	Accounts    []string `json:"accounts"`
	Attach      *bool    `json:"attach"`
	ZeroBackoff bool     `json:"zeroBackoff"`
	Policy      string   `json:"policy"`
	Folders     []struct {
		Path string `json:"path"`
		Use  string `json:"use"`
	} `json:"folders"`
	Grant *struct {
		Provider string   `json:"provider"`
		Scopes   []string `json:"scopes"`
	} `json:"grant"`
	// DeviceJobs is the platform's Config.deviceJobs for the routed scheduling cases (schedule_vector_test.go).
	DeviceJobs []string `json:"deviceJobs"`
	// BulkMinimum is Config.BulkMinimum for the bulk intent cases (bulk_vector_test.go): their batches are small.
	BulkMinimum int `json:"bulkMinimum"`
}

type world struct {
	t        testing.TB
	ctx      context.Context
	db       *sqlite.DB
	node     *nodetest.Node
	scripter *nodetest.Scripter
	custody  *nodetest.Custody
	clock    *nodetest.Clock
	setup    worldSetup
	router   *router.Router
	sessions *sessions
	direct   *scriptedDirect
	grants   *grants
	accounts []string
	facts    map[string]nodeclient.AccountFacts

	mu        sync.Mutex
	messages  map[string]string // ref → message ID
	drafts    map[string]string // ref → draft ID
	intents   map[string]string // ref → operation ID
	refOrder  []string
	linkLater map[string]bool // refs whose Node copy the next mirror pass links
	uids      map[string]int64
	nextUID   int64
	held      map[string]*heldChange
	undo      map[string]string // perform ref → its undo entry ID
	seenReq   int
	seenDir   int
	// signs counts the mutations signed (Swift's FakeNodeMailServer.signedMutationCount).
	signs atomic.Int64
	// keys names the scheduling cases' idempotency keys (keyName).
	keys map[string]string
}

type heldChange struct {
	gate *nodetest.Gate
	done chan heldResult
}

type heldResult struct {
	dispatch router.Dispatch
	err      error
}

func newWorld(t testing.TB, setup worldSetup) *world {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	clock := nodetest.NewClock(origin)
	node := nodetest.New(t, nodetest.Config{Clock: clock})
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.NewKey())
	if len(setup.Accounts) == 0 {
		setup.Accounts = []string{"node"}
	}
	w := &world{t: t, ctx: ctx, db: db, node: node, scripter: nodetest.NewScripter(node), custody: custody, clock: clock, setup: setup,
		direct: &scriptedDirect{}, grants: &grants{}, facts: map[string]nodeclient.AccountFacts{},
		messages: map[string]string{}, drafts: map[string]string{}, intents: map[string]string{}, linkLater: map[string]bool{},
		uids: map[string]int64{}, nextUID: 40, held: map[string]*heldChange{}, undo: map[string]string{}}
	w.sessions = &sessions{w: w, transport: nodetest.NewTransport(node), reachable: true, clients: map[string]*nodetest.RouterClient{}}
	w.direct.names = w.name
	w.direct.destination = w.destination
	switch setup.Policy {
	case "", string(router.PolicyProduction), string(router.PolicyDevice):
	default:
		t.Fatalf("unknown policy %q", setup.Policy)
	}
	for index := range setup.Accounts {
		account := fmt.Sprintf("acc-%d", index)
		w.accounts = append(w.accounts, account)
		custody.Enroll(account, nodetest.Enrollment{NodeAccountID: nodetest.VectorOperationAccount, ClientID: nodetest.VectorOperationClient,
			NodeID: nodeID, TrustEpoch: 1, Endpoint: node.URL()})
	}
	if setup.Grant != nil {
		for _, account := range w.accounts {
			w.grants.set(account, setup.Grant.Provider, setup.Grant.Scopes)
		}
	}
	w.router = w.newRouter()
	if setup.Attach == nil || *setup.Attach {
		w.router.Attach(w.sessions)
	}
	for index, source := range setup.Accounts {
		switch source {
		case "direct":
			w.seedFolders(index)
			w.seedDirectSource(index)
		case "node", "fallback":
			if err := w.flip(index, source); err != nil {
				t.Fatalf("setup flip %d: %v", index, err)
			}
		default:
			t.Fatalf("unknown source %q", source)
		}
	}
	return w
}

func (w *world) newRouter() *router.Router {
	cfg := router.Config{Store: w.db, Direct: w.direct, Clock: w.clock, OpenedAt: w.clock.Now(), Grants: w.grants, Policy: router.Policy(w.setup.Policy),
		Sleep: func(context.Context, time.Duration) error { return nil }, Scheduler: newVectorScheduler(w), DeviceJobs: w.setup.DeviceJobs,
		BulkMinimum: w.setup.BulkMinimum}
	if w.setup.ZeroBackoff {
		cfg.Backoff = func(int) time.Duration { return 0 }
	}
	return router.New(cfg)
}

func (w *world) logical(index int) identity.LogicalMailboxID { return nodetest.AccountLogical(index) }

// seedFolders gives a Direct account its folders (setup.folders, or INBOX, Archive, Trash, Junk and Projects).
func (w *world) seedFolders(index int) {
	type folder struct{ path, use string }
	folders := []folder{{"INBOX", ""}, {"Archive", `\Archive`}, {"Trash", `\Trash`}, {"Junk", `\Junk`}, {"Projects", ""}}
	if w.setup.Folders != nil {
		folders = nil
		for _, f := range w.setup.Folders {
			folders = append(folders, folder{f.Path, f.Use})
		}
	}
	for _, f := range folders {
		var use any
		if f.use != "" {
			use = f.use
		}
		if err := w.db.ExecForTest(w.ctx, `INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES (?, ?, ?, ?, ?)`,
			w.accounts[index]+":"+f.path, w.accounts[index], f.path, f.path, use); err != nil {
			w.t.Fatal(err)
		}
	}
}

// destination is where a Direct account placement lands at the provider: a move's folder, else the account's Archive or
// Trash folder.
func (w *world) destination(account string, kind sqlite.MailIntentKind, folder *string) string {
	if folder != nil && kind != sqlite.MailIntentDelete {
		return *folder
	}
	use := `\Archive`
	if kind == sqlite.MailIntentDelete {
		use = `\Trash`
	}
	rows, err := w.db.DumpRows(w.ctx, `SELECT path FROM mailboxes WHERE account_id = ? AND special_use = ?`, account, use)
	if err != nil || len(rows) == 0 {
		return ""
	}
	return rows[0]["path"].(string)
}

// look is how a message shows: its copies' folders ('<path> (local)' for a placeholder) and its star.
func (w *world) look(ref string) (map[string]any, error) {
	id, err := w.message(ref)
	if err != nil {
		return nil, err
	}
	rows, err := w.db.DumpRows(w.ctx, `SELECT mm.mailbox_path, mm.uid_validity, mm.flags FROM mailbox_messages mm
		JOIN messages m ON m.id = mm.message_id WHERE mm.message_id = ? AND m.is_deleted = 0`, id)
	if err != nil {
		return nil, err
	}
	folders := []string{}
	flagged := false
	for _, row := range rows {
		path := row["mailbox_path"].(string)
		if row["uid_validity"].(int64) == 0 {
			path += " (local)"
		}
		folders = append(folders, path)
		if flags, _ := row["flags"].(string); strings.Contains(strings.ToLower(flags), "flagged") {
			flagged = true
		}
	}
	sort.Strings(folders)
	return map[string]any{"folders": folders, "flagged": flagged}, nil
}

func (w *world) apply(family sqlite.OpFamily, op map[string]any, at time.Time) (json.RawMessage, error) {
	raw, err := json.Marshal(op)
	if err != nil {
		return nil, err
	}
	results, err := w.db.ApplyOps(w.ctx, family, []json.RawMessage{raw}, func() time.Time { return at })
	if err != nil {
		return nil, err
	}
	return results[0], nil
}

// flip moves account index to mode (node or fallback), making it Node-backed first.
func (w *world) flip(index int, mode string) error {
	account := w.accounts[index]
	current, err := w.db.AccountMailSourceOf(w.ctx, account)
	if err != nil {
		return err
	}
	facts := w.facts[account]
	logical := identity.EncodeLogicalMailboxID(w.logical(index))
	next := sqlite.AccountMailSource{AccountID: account, Kind: "node_backed", Mode: &mode, NodeID: ptr(nodeID), LogicalMailboxID: &logical,
		ProviderIdentity: ptr(fmt.Sprintf("user%d@example.test", index)), Generation: current.Generation + 1}
	if current.IsNodeBacked() {
		if *current.Mode == mode {
			return nil
		}
		next = current
		next.Mode = &mode
		next.Generation = current.Generation + 1
	}
	_, err = w.apply(sqlite.FamilyJournal, map[string]any{"kind": "ReplaceMailSource", "source": next, "expectedGeneration": current.Generation,
		"deliveryJobsUnresolved": facts.DeliveryJobsUnresolved, "jobsUnresolved": facts.JobsUnresolved, "deletionPending": facts.DeletionPending}, w.clock.Now())
	return err
}

func (w *world) accountIndex(raw *int) int {
	if raw == nil {
		return 0
	}
	if *raw < 0 || *raw >= len(w.accounts) {
		w.t.Fatalf("no account %d", *raw)
	}
	return *raw
}

func (w *world) scope(index int) map[string]any {
	return map[string]any{"accountID": w.accounts[index], "nodeID": nodeID, "logicalMailboxID": identity.EncodeLogicalMailboxID(w.logical(index))}
}

// seedMessage puts a message in the store: linked, as the mirror commits a Node message; else a local one direct
// sync left (no Node link).
func (w *world) seedMessage(ref string, index int, linked bool) error {
	account := w.accounts[index]
	id := "msg-" + ref
	w.mu.Lock()
	w.nextUID++
	uid := w.nextUID
	w.uids[ref] = uid
	w.mu.Unlock()
	if linked {
		if err := w.commitMirrored(index, "node-"+ref, id, 1, uid); err != nil {
			return err
		}
		if err := w.completeBootstrap(index); err != nil {
			return err
		}
	} else {
		if err := w.db.ExecForTest(w.ctx, `INSERT INTO messages (id, from_email, subject, preview, body_text, smart_category, mailbox_path, account_id,
			rfc_message_id, sent_at) VALUES (?, 'a@example.test', 'Hi', 'Hi', 'Hi', 'personal', 'INBOX', ?, ?, 0)`, id, account, "<local-"+ref+"@example.test>"); err != nil {
			return err
		}
		if err := w.db.ExecForTest(w.ctx, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES (?, 'INBOX', 7, ?, ?)`,
			account, uid, id); err != nil {
			return err
		}
	}
	w.mu.Lock()
	w.messages[ref] = id
	w.mu.Unlock()
	return nil
}

func (w *world) commitMirrored(index int, nodeMessage, id string, validity, uid int64) error {
	message := map[string]any{"id": id, "from": "a@example.test", "subject": "Hi", "preview": "Hi", "body": "Hi", "isSeen": false,
		"mailboxPath": "INBOX", "isDeleted": false, "references": []string{}, "to": []string{"b@example.test"}, "cc": []string{}}
	membership := map[string]any{"key": map[string]any{"accountID": w.accounts[index], "mailboxPath": "INBOX", "uidValidity": validity, "uid": uid}, "flags": []string{}}
	_, err := w.apply(sqlite.FamilyMirror, map[string]any{"kind": "CommitMirroredMessage", "message": message,
		"metadata": map[string]any{"to": []string{}, "cc": []string{}, "bcc": []string{}, "attachments": []any{}, "messageIdentifiers": []string{}},
		"scope":    w.scope(index), "nodeMessageID": nodeMessage, "memberships": []any{membership}, "notification": map[string]any{"kind": "ineligible"},
		"preserveExistingBodies": false, "hydration": "complete", "nodeAttachmentIDs": []string{}}, w.clock.Now())
	return err
}

func (w *world) completeBootstrap(index int) error {
	bootstrap := w.scope(index)
	bootstrap["snapshotCursor"] = ""
	bootstrap["complete"] = true
	bootstrap["reconcileState"] = "none"
	bootstrap["snapshotGeneration"] = 0
	bootstrap["sweepPending"] = false
	bootstrap["needsReseed"] = false
	bootstrap["everComplete"] = true
	_, err := w.apply(sqlite.FamilyMirror, map[string]any{"kind": "SaveNodeMirrorAccountBootstrap", "bootstrap": bootstrap, "accountExists": true}, w.clock.Now())
	return err
}

// mirrorPass is what a mirror pass does here: link the local messages the Node got a copy of, then finish the
// account's bootstrap.
func (w *world) mirrorPass() error {
	w.mu.Lock()
	later := w.linkLater
	w.linkLater = map[string]bool{}
	w.mu.Unlock()
	refs := make([]string, 0, len(later))
	for ref := range later {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	for _, ref := range refs {
		w.mu.Lock()
		id, uid := w.messages[ref], w.uids[ref]
		w.mu.Unlock()
		if err := w.commitMirrored(0, "node-"+ref, id, 7, uid); err != nil {
			return err
		}
	}
	return w.completeBootstrap(0)
}

func (w *world) makeDraft(ref string, index int, body string) error {
	id := "drf_vector_" + ref
	_, _, err := w.db.SaveDraft(w.ctx, sqlite.DraftRecord{ID: id, AccountID: w.accounts[index], From: fmt.Sprintf("user%d@example.test", index),
		To: []string{"to@example.test"}, Cc: []string{}, Bcc: []string{}, Subject: "Vector", BodyPlain: body, CreatedBy: "local-user"}, nil)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.drafts[ref] = id
	w.mu.Unlock()
	return nil
}

func (w *world) remember(ref, operationID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, known := w.intents[ref]; !known {
		w.refOrder = append(w.refOrder, ref)
	}
	w.intents[ref] = operationID
}

// name is a Direct call's ref for an ID.
func (w *world) name(id string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	for ref, known := range w.messages {
		if known == id {
			return ref
		}
	}
	for ref, known := range w.drafts {
		if known == id {
			return ref
		}
	}
	return id
}

func (w *world) traffic() (requests, direct []string) {
	all := w.node.Requests()
	calls := w.direct.log()
	w.mu.Lock()
	defer w.mu.Unlock()
	requests = append([]string{}, all[w.seenReq:]...)
	direct = append([]string{}, calls[w.seenDir:]...)
	w.seenReq, w.seenDir = len(all), len(calls)
	return requests, direct
}

func (w *world) intentStates() map[string]any {
	w.mu.Lock()
	named := map[string]string{}
	for ref, id := range w.intents {
		named[ref] = id
	}
	w.mu.Unlock()
	states := map[string]any{}
	for ref, id := range named {
		record, err := w.db.MailIntent(w.ctx, id)
		if err != nil {
			w.t.Fatal(err)
		}
		if record == nil {
			states[ref] = nil
			continue
		}
		row := map[string]any{"state": string(record.State), "route": nil}
		if record.Route != nil {
			row["route"] = string(*record.Route)
		}
		if record.NotBefore != nil {
			row["notBefore"] = int(math.Round(*record.NotBefore - sqlite.TimeSeconds(origin)))
		}
		if record.Withdrawal != nil {
			row["withdrawal"] = string(*record.Withdrawal)
		}
		if record.DeferralCount > 0 || record.DeferralReason != nil {
			row["deferrals"] = record.DeferralCount
			row["deferralReason"] = nil
			if record.DeferralReason != nil {
				row["deferralReason"] = string(*record.DeferralReason)
			}
			row["nextAttemptAt"] = nil
			if record.NextAttemptAt != nil {
				row["nextAttemptAt"] = int(math.Round(*record.NextAttemptAt - sqlite.TimeSeconds(origin)))
			}
		}
		states[ref] = row
	}
	return states
}

func dispatchJSON(d router.Dispatch) map[string]any {
	out := map[string]any{"state": string(d.State), "route": nil, "outcome": string(d.Outcome)}
	if d.Route != nil {
		out["route"] = string(*d.Route)
	}
	if d.Outcome == router.OutcomeFailed {
		out["failure"] = d.Failure
	}
	if d.Detail != "" {
		out["detail"] = d.Detail
	}
	return out
}

func errorJSON(err error) map[string]any {
	for _, known := range []error{router.ErrNotNodeBacked, router.ErrInvalidIntent, router.ErrSendInProgress, router.ErrMessageNotFound,
		router.ErrNotCancellable, router.ErrNoTrashFolder, router.ErrUndoExpired, router.ErrAlreadyUndone, router.ErrNoUndoEntry, router.ErrNotBulk} {
		if errors.Is(err, known) {
			return map[string]any{"error": known.Error()}
		}
	}
	return map[string]any{"error": err.Error()}
}

// step is the router-v1 vocabulary (the fixture's description). Node ops go through nodetest's Scripter.
type stepArgs struct {
	Op         string          `json:"op"`
	Ref        string          `json:"ref"`
	Account    *int            `json:"account"`
	Linked     *bool           `json:"linked"`
	Message    string          `json:"message"`
	Intent     string          `json:"intent"`
	Folder     *string         `json:"folder"`
	Draft      string          `json:"draft"`
	Body       *string         `json:"body"`
	Mode       string          `json:"mode"`
	Value      *bool           `json:"value"`
	Times      *int            `json:"times"`
	Failure    string          `json:"failure"`
	Open       *bool           `json:"open"`
	Seconds    *int64          `json:"seconds"`
	SecondsAgo *int64          `json:"secondsAgo"`
	Facts      json.RawMessage `json:"facts"`
	Window     *int64          `json:"undoWindowSeconds"`
	Entry      string          `json:"entry"`
	As         string          `json:"as"`
	Where      string          `json:"where"`
	Route      string          `json:"route"`
}

var routerOps = map[string][]string{
	"seedMessage": {"ref", "account", "linked"}, "completeMirrorBootstrap": {}, "makeDraft": {"ref", "account", "body"},
	"perform": {"ref", "intent", "message", "folder", "undoWindowSeconds"}, "send": {"ref", "draft"}, "saveDraft": {"ref", "draft"},
	"look": {"message"}, "cancel": {"ref"}, "undo": {"entry", "as"}, "undoStack": {}, "providerState": {"message", "where"},
	"dispatchPending": {"account"}, "settle": {"account"}, "reroute": {"account"}, "flip": {"account", "mode"},
	"reachable": {"value"}, "nodeFailBeforeDispatch": {"times"}, "directFail": {"failure", "times"},
	"directUnreachable": {"value"}, "vault": {"open"}, "advance": {"seconds"}, "restart": {}, "attach": {}, "reattach": {},
	"linkOnNode": {"message"}, "reseedMirror": {"account"}, "journalCrashed": {"ref", "intent", "message", "secondsAgo", "route"},
	"facts": {"account", "facts"}, "nodeDrainRetained": {}, "nodeFailReconcile": {"times"},
	"performHeld": {"ref", "intent", "message"}, "release": {"ref"},
}

func (w *world) step(op string, raw json.RawMessage) (any, error) {
	if allowed, ours := bulkOps[op]; ours {
		if err := onlyKeys(raw, append([]string{"op"}, allowed...)); err != nil {
			return nil, err
		}
		return w.bulkStep(op, raw)
	}
	if allowed, ours := scheduleOps[op]; ours {
		if err := onlyKeys(raw, append([]string{"op"}, allowed...)); err != nil {
			return nil, err
		}
		return w.scheduleStep(op, raw)
	}
	if allowed, ours := routerOps[op]; ours {
		if err := onlyKeys(raw, append([]string{"op"}, allowed...)); err != nil {
			return nil, err
		}
	} else {
		handled, err := w.scripter.Apply(raw)
		if err != nil {
			return nil, err
		}
		if !handled {
			return nil, fmt.Errorf("unknown op %q", op)
		}
		return nil, nil
	}
	var s stepArgs
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	times := 1
	if s.Times != nil {
		times = *s.Times
	}
	switch op {
	case "seedMessage":
		return nil, w.seedMessage(s.Ref, w.accountIndex(s.Account), s.Linked != nil && *s.Linked)
	case "completeMirrorBootstrap":
		return nil, w.mirrorPass()
	case "reseedMirror":
		index := w.accountIndex(s.Account)
		_, err := w.apply(sqlite.FamilyMirror, map[string]any{"kind": "SeedNodeMirrorAccount", "scope": w.scope(index), "accountExists": true}, w.clock.Now())
		return nil, err
	case "linkOnNode":
		w.mu.Lock()
		_, known := w.uids[s.Message]
		w.linkLater[s.Message] = true
		w.mu.Unlock()
		if !known {
			return nil, fmt.Errorf("no message %s", s.Message)
		}
		return nil, nil
	case "makeDraft":
		body := "Hello from the vector"
		if s.Body != nil {
			body = *s.Body
		}
		return nil, w.makeDraft(s.Ref, w.accountIndex(s.Account), body)
	case "perform":
		id, err := w.message(s.Message)
		if err != nil {
			return nil, err
		}
		options := router.IntentOptions{}
		if s.Window != nil {
			options.UndoWindow, options.Undo = time.Duration(*s.Window)*time.Second, true
		}
		dispatch, err := w.router.PerformIntentWith(w.ctx, sqlite.MailIntentKind(s.Intent), id, s.Folder, options)
		if err != nil {
			return errorJSON(err), nil
		}
		w.remember(s.Ref, dispatch.OperationID)
		if dispatch.UndoEntryID != "" {
			w.mu.Lock()
			w.undo[s.Ref] = dispatch.UndoEntryID
			w.mu.Unlock()
		}
		return dispatchJSON(dispatch), nil
	case "look":
		return w.look(s.Message)
	case "cancel":
		w.mu.Lock()
		operationID, ok := w.intents[s.Ref]
		w.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("no intent %s", s.Ref)
		}
		dispatch, err := w.router.CancelIntent(w.ctx, operationID)
		if err != nil {
			return errorJSON(err), nil
		}
		return dispatchJSON(dispatch), nil
	case "undo":
		w.mu.Lock()
		entryID, ok := w.undo[s.Entry]
		w.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("no undo entry %s", s.Entry)
		}
		steps, err := w.router.Undo(w.ctx, entryID, nil)
		if err != nil {
			return errorJSON(err), nil
		}
		undone := []any{}
		for _, step := range steps {
			if step.Cancelled {
				undone = append(undone, map[string]any{"ref": w.intentRef(step.OperationID), "by": "cancel"})
				continue
			}
			if s.As == "" {
				return nil, fmt.Errorf("undo journaled an inverse with no as")
			}
			// A bulk row's inverse is named <as>/<message>, as its row is <ref>/<message>.
			ref, as := w.intentRef(step.OperationID), s.As
			if _, message, bulk := strings.Cut(ref, "/"); bulk {
				as += "/" + message
			}
			w.remember(as, step.Inverse)
			undone = append(undone, map[string]any{"ref": ref, "by": "inverse", "as": as})
		}
		return map[string]any{"undone": undone}, nil
	case "undoStack":
		stack, err := w.router.UndoStack(w.ctx, "")
		if err != nil {
			return nil, err
		}
		entries := []any{}
		for _, entry := range stack {
			entries = append(entries, map[string]any{"entry": w.undoRef(entry.ID), "state": string(entry.State)})
		}
		return map[string]any{"entries": entries}, nil
	case "providerState":
		switch s.Where {
		case router.PlacementDestination, router.PlacementSource, router.PlacementNone:
		default:
			return nil, fmt.Errorf("unknown where %q", s.Where)
		}
		w.direct.place(s.Message, s.Where)
	case "saveDraft":
		w.mu.Lock()
		draftID, ok := w.drafts[s.Draft]
		w.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("no draft %s", s.Draft)
		}
		dispatch, err := w.router.SaveDraftIntent(w.ctx, draftID, nil, "", nil)
		if err != nil {
			return errorJSON(err), nil
		}
		w.remember(s.Ref, dispatch.OperationID)
		return dispatchJSON(dispatch), nil
	case "send":
		w.mu.Lock()
		draftID, ok := w.drafts[s.Draft]
		w.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("no draft %s", s.Draft)
		}
		dispatch, err := w.router.SendIntent(w.ctx, draftID, nil, "")
		if err != nil {
			return errorJSON(err), nil
		}
		w.remember(s.Ref, dispatch.OperationID)
		return dispatchJSON(dispatch), nil
	case "dispatchPending":
		w.router.DispatchPending(w.ctx, w.accounts[w.accountIndex(s.Account)])
	case "settle":
		w.router.SettleAdmitted(w.ctx, w.accounts[w.accountIndex(s.Account)])
	case "reroute":
		count, err := w.router.RerouteUnstarted(w.ctx, w.accounts[w.accountIndex(s.Account)])
		if err != nil {
			return nil, err
		}
		return map[string]any{"count": count}, nil
	case "flip":
		if err := w.flip(w.accountIndex(s.Account), s.Mode); err != nil {
			name := err.Error()
			if refusal, ok := sqlite.AsRefusal(err); ok {
				name = string(refusal)
			}
			return map[string]any{"written": false, "error": name}, nil
		}
		return map[string]any{"written": true}, nil
	case "facts":
		var facts nodeclient.AccountFacts
		var input map[string]bool
		if err := json.Unmarshal(s.Facts, &input); err != nil {
			return nil, err
		}
		for key, value := range input {
			switch key {
			case "deliveryJobsUnresolved":
				facts.DeliveryJobsUnresolved = value
			case "jobsUnresolved":
				facts.JobsUnresolved = value
			case "deletionPending":
				facts.DeletionPending = value
			default:
				return nil, fmt.Errorf("unknown fact %q", key)
			}
		}
		w.facts[w.accounts[w.accountIndex(s.Account)]] = facts
	case "reachable":
		w.sessions.setReachable(*s.Value)
	case "nodeFailBeforeDispatch":
		w.node.FailNextMutationBeforeDispatch(times)
	case "nodeFailReconcile":
		w.sessions.failReconcile(times)
	case "nodeDrainRetained":
		w.sessions.drainRetained()
	case "directFail":
		w.direct.failNext(s.Failure, times)
	case "directUnreachable":
		w.direct.setUnreachable(*s.Value)
	case "vault":
		w.router.SetVaultOpen(*s.Open)
	case "advance":
		w.clock.Advance(time.Duration(*s.Seconds) * time.Second)
	case "restart":
		w.router = w.newRouter()
		w.sessions.forgetRetained()
		w.router.Attach(w.sessions)
	case "attach", "reattach":
		w.router.Attach(w.sessions)
	case "journalCrashed":
		return nil, w.journalCrashed(s)
	case "performHeld":
		return nil, w.performHeld(s)
	case "release":
		w.mu.Lock()
		held := w.held[s.Ref]
		delete(w.held, s.Ref)
		w.mu.Unlock()
		if held == nil {
			return nil, fmt.Errorf("no held change %s", s.Ref)
		}
		held.gate.Release()
		outcome := <-held.done
		if outcome.err != nil {
			return errorJSON(outcome.err), nil
		}
		w.remember(s.Ref, outcome.dispatch.OperationID)
		return dispatchJSON(outcome.dispatch), nil
	}
	return nil, nil
}

func (w *world) intentRef(operationID string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	for ref, id := range w.intents {
		if id == operationID {
			return ref
		}
	}
	return operationID
}

func (w *world) undoRef(entryID string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	for ref, id := range w.undo {
		if id == entryID {
			return ref
		}
	}
	return entryID
}

func (w *world) message(ref string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	id, ok := w.messages[ref]
	if !ok {
		return "", fmt.Errorf("no message %s", ref)
	}
	return id, nil
}

// journalCrashed journals a Node dispatch begun secondsAgo before now that no router holds.
func (w *world) journalCrashed(s stepArgs) error {
	id, err := w.message(s.Message)
	if err != nil {
		return err
	}
	ago := int64(60)
	if s.SecondsAgo != nil {
		ago = *s.SecondsAgo
	}
	w.mu.Lock()
	w.nextUID++
	operationID := fmt.Sprintf("00000000-0000-4000-8000-%012d", w.nextUID)
	w.mu.Unlock()
	then := w.clock.Now().Add(-time.Duration(ago) * time.Second)
	route := "node"
	journal := "JournalMailIntent"
	switch s.Route {
	case "", "node":
	case "direct":
		// A Direct account's change is journaled and shown in one write, as the router does.
		route, journal = "direct", "JournalDirectMailIntent"
	default:
		return fmt.Errorf("unknown route %q", s.Route)
	}
	family := sqlite.FamilyJournal
	if journal == "JournalDirectMailIntent" {
		family = sqlite.FamilyDirect
	}
	if _, err := w.apply(family, map[string]any{"kind": journal, "operationID": operationID, "accountID": w.accounts[0],
		"intentKind": s.Intent, "messageID": id, "now": sqlite.TimeSeconds(then)}, then); err != nil {
		return err
	}
	if _, err := w.apply(sqlite.FamilyJournal, map[string]any{"kind": "BeginMailIntentDispatch", "operationID": operationID, "route": route,
		"now": sqlite.TimeSeconds(then)}, then); err != nil {
		return err
	}
	w.remember(s.Ref, operationID)
	return nil
}

// performHeld starts a change whose mutation the Node holds on the wire until release.
func (w *world) performHeld(s stepArgs) error {
	id, err := w.message(s.Message)
	if err != nil {
		return err
	}
	gate := w.node.Hold("/v1/mutations")
	held := &heldChange{gate: gate, done: make(chan heldResult, 1)}
	before, err := w.db.MailIntents(w.ctx, w.accounts[0], allStates()...)
	if err != nil {
		return err
	}
	r := w.router
	go func() {
		dispatch, err := r.PerformIntent(w.ctx, sqlite.MailIntentKind(s.Intent), id, nil, "")
		held.done <- heldResult{dispatch: dispatch, err: err}
	}()
	select {
	case <-gate.Arrived():
	case outcome := <-held.done:
		return fmt.Errorf("the held change never reached the Node: %+v %v", outcome.dispatch, outcome.err)
	case <-time.After(5 * time.Second):
		return fmt.Errorf("the held change never reached the Node")
	}
	after, err := w.db.MailIntents(w.ctx, w.accounts[0], allStates()...)
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, row := range before {
		known[row.OperationID] = true
	}
	var fresh []string
	for _, row := range after {
		if !known[row.OperationID] {
			fresh = append(fresh, row.OperationID)
		}
	}
	if len(fresh) != 1 {
		return fmt.Errorf("expected one new journal row, found %d", len(fresh))
	}
	w.remember(s.Ref, fresh[0])
	w.mu.Lock()
	w.held[s.Ref] = held
	w.mu.Unlock()
	return nil
}

func allStates() []sqlite.MailIntentState {
	return []sqlite.MailIntentState{sqlite.MailIntentPending, sqlite.MailIntentDispatching, sqlite.MailIntentAdmitted, sqlite.MailIntentConfirmed,
		sqlite.MailIntentUncertain, sqlite.MailIntentFailed, sqlite.MailIntentUnconfirmed, sqlite.MailIntentUnconfirmedAfterRemoval}
}

// sessions is the supervisor's reachable client per account, over the fake Node. The transport's retained answer
// is the world's (nodetest.Transport): one sender, as the Swift reader's transport.
type sessions struct {
	w         *world
	transport *nodetest.Transport
	mu        sync.Mutex
	reachable bool
	clients   map[string]*nodetest.RouterClient
}

var _ router.Sessions = (*sessions)(nil)
var _ router.NodeClient = (*nodetest.RouterClient)(nil)

func (s *sessions) Client(_ context.Context, account, node string) (router.NodeClient, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.reachable || node != nodeID {
		return nil, false
	}
	c := s.clients[account]
	if c == nil {
		c = s.transport.Client(&client{s: s, account: account, epochs: map[identity.LogicalMailboxID]uint64{}})
		s.clients[account] = c
	}
	return c, true
}

func (s *sessions) setReachable(value bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reachable = value
}

func (s *sessions) failReconcile(times int) { s.transport.FailReconcile(times) }

func (s *sessions) drainRetained() { s.transport.Forget() }

// forgetRetained: a new process has no transport memory.
func (s *sessions) forgetRetained() { s.transport.Forget() }

// client is one account's session sender: requests over the fake Node's HTTP/2 client (unsigned: the fake Node
// verifies no session here), mutations signed through the fake custody. An answer lost after dispatch is
// ErrTransportFailureAfterDispatch, which the transport retains.
type client struct {
	s       *sessions
	account string
	mu      sync.Mutex
	epochs  map[identity.LogicalMailboxID]uint64
}

func (c *client) Send(ctx context.Context, request nodeclient.Request) (nodeclient.Response, error) {
	node := c.s.w.node
	httpRequest, err := http.NewRequestWithContext(ctx, request.Method, node.URL()+request.Path, bytes.NewReader(request.Body))
	if err != nil {
		return nodeclient.Response{}, err
	}
	if len(request.Body) > 0 {
		httpRequest.Header.Set("Content-Type", "application/json")
	}
	response, err := node.Client().Do(httpRequest)
	if err != nil {
		if errors.Is(err, nodetest.ErrUnreachable) || strings.Contains(err.Error(), nodetest.ErrUnreachable.Error()) {
			return nodeclient.Response{}, fmt.Errorf("%w: %v", nodeclient.ErrNodeUnreachable, err)
		}
		return nodeclient.Response{}, fmt.Errorf("%w: %v", nodeclient.ErrTransportFailureAfterDispatch, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nodeclient.Response{}, fmt.Errorf("%w: %v", nodeclient.ErrTransportFailureAfterDispatch, err)
	}
	return nodeclient.Response{Status: response.StatusCode, Header: response.Header, Body: body}, nil
}

func (c *client) SetAuthorityEpoch(logical identity.LogicalMailboxID, epoch uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if epoch > c.epochs[logical] {
		c.epochs[logical] = epoch
	}
}

func (c *client) SignMutation(ctx context.Context, logical identity.LogicalMailboxID, key string, variant []byte, actor activity.OperationActor) ([]byte, error) {
	c.mu.Lock()
	epoch, ok := c.epochs[logical]
	c.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no authority epoch for the mailbox")
	}
	c.s.w.signs.Add(1)
	return c.s.w.custody.SignOperation(ctx, c.account, nodeclient.OperationToSign{Actor: actor, LogicalMailboxID: logical, IdempotencyKey: key,
		IssuedAt: c.s.w.clock.Now().UTC().Truncate(time.Second), Variant: variant, AuthorityEpoch: epoch})
}

var _ wire.Session = (*client)(nil)

// scriptedDirect is the scripted Direct route (ScriptedDirectMailDispatcher): it logs each call by ref, fails the
// next calls as scripted, and while unreachable defers every call as the mail server unreachable.
type scriptedDirect struct {
	mu             sync.Mutex
	approvedHashes []string
	failures       []string
	calls          []string
	unreachable    bool
	names          func(string) string
	// destination resolves where a Direct account placement lands; placed is what a verification read answers by
	// message ref (providerState; default source); copyUID numbers the copies a placement reports (COPYUID).
	destination func(account string, kind sqlite.MailIntentKind, folder *string) string
	placed      map[string]string
	copyUID     int64
}

func (d *scriptedDirect) place(ref, where string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.placed == nil {
		d.placed = map[string]string{}
	}
	d.placed[ref] = where
}

var _ router.DirectAccount = (*scriptedDirect)(nil)

// PerformAt is a Direct account's placement or star on the copy it took out: logged with that copy's folder; a placement
// answers with its new copy (COPYUID).
func (d *scriptedDirect) PerformAt(_ context.Context, change router.DirectChange) (router.DirectEffect, error) {
	entry := string(change.Kind) + " " + d.names(change.MessageID)
	if change.Folder != nil {
		entry += " " + *change.Folder
	}
	entry += " @" + change.At.MailboxPath
	if err := d.callFailing(entry, change); err != nil {
		return router.DirectEffect{}, err
	}
	effect := router.DirectEffect{}
	switch change.Kind {
	case sqlite.MailIntentArchive, sqlite.MailIntentDelete, sqlite.MailIntentMove:
		path := d.destination(change.Account, change.Kind, change.Folder)
		d.mu.Lock()
		d.copyUID++
		uid := 100 + d.copyUID
		d.mu.Unlock()
		effect.MailboxPath = path
		effect.Destination = &sqlite.StableMessageKey{AccountID: change.Account, MailboxPath: path, UIDValidity: 9, UID: uid}
	}
	return effect, nil
}

// Locate is the verification read: logged, it takes the next scripted failure, and answers providerState.
func (d *scriptedDirect) Locate(_ context.Context, change router.DirectChange) (router.Placement, error) {
	ref := d.names(change.MessageID)
	if err := d.callFailing("locate "+ref, change); err != nil {
		return router.Placement{}, err
	}
	d.mu.Lock()
	where, ok := d.placed[ref]
	d.mu.Unlock()
	if !ok {
		where = router.PlacementSource
	}
	placement := router.Placement{Where: where}
	if where == router.PlacementSource {
		at := change.At
		placement.At = &at
	}
	return placement, nil
}

// callFailing is call with the Direct account route's own failures.
func (d *scriptedDirect) callFailing(entry string, change router.DirectChange) error {
	d.mu.Lock()
	var failure string
	if !d.unreachable && len(d.failures) > 0 {
		switch d.failures[0] {
		case "uidGone", "folderMissing", "membershipChanged":
			failure, d.failures = d.failures[0], d.failures[1:]
		}
	}
	d.mu.Unlock()
	switch failure {
	case "uidGone":
		d.record(entry)
		return &router.DirectGone{}
	case "folderMissing":
		d.record(entry)
		folder := ""
		if change.Folder != nil {
			folder = *change.Folder
		}
		return &router.DirectFolderMissing{Folder: folder}
	case "membershipChanged":
		d.record(entry)
		return &router.DirectMembershipChanged{}
	}
	return d.call(entry)
}

func (d *scriptedDirect) record(entry string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, entry)
}

func (d *scriptedDirect) log() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string{}, d.calls...)
}

func (d *scriptedDirect) failNext(failure string, times int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for range times {
		d.failures = append(d.failures, failure)
	}
}

func (d *scriptedDirect) setUnreachable(value bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.unreachable = value
}

func (d *scriptedDirect) call(entry string) error {
	d.mu.Lock()
	d.calls = append(d.calls, entry)
	failure := ""
	switch {
	case d.unreachable:
		failure = "transient"
	case len(d.failures) > 0:
		failure, d.failures = d.failures[0], d.failures[1:]
	}
	d.mu.Unlock()
	switch failure {
	case "":
		return nil
	case "refusal":
		return &router.DirectRefusal{Message: "The provider refused this change."}
	case "deferral":
		return &router.DirectDeferral{Reason: "Plainpost is locked."}
	case "transient":
		return router.TransientDeferral(sqlite.DeferralMailServerUnreachable)
	case "ambiguous":
		return errors.New("the connection was lost after the command")
	}
	return fmt.Errorf("unknown direct failure %q", failure)
}

func (d *scriptedDirect) Perform(_ context.Context, _ string, kind sqlite.MailIntentKind, messageID string, folder *string, _ int64) error {
	entry := string(kind) + " " + d.names(messageID)
	if folder != nil {
		entry += " " + *folder
	}
	return d.call(entry)
}

func (d *scriptedDirect) Send(_ context.Context, draft sqlite.DraftRecord, approvedHash string, _ int64) error {
	d.mu.Lock()
	d.approvedHashes = append(d.approvedHashes, approvedHash)
	d.mu.Unlock()
	return d.call("send " + d.names(draft.ID))
}

func (d *scriptedDirect) SaveDraft(_ context.Context, draft sqlite.DraftRecord, _ string, _ int64) error {
	return d.call("save_draft " + d.names(draft.ID))
}

// grants is mayFallBack over a Google grant's scopes (setup.grant): a grant holding the mail scope may fall back;
// a missing calendar scope never matters. An account without a grant entry (a password account here) may.
type grants struct {
	mu     sync.Mutex
	scopes map[string][]string
}

func (g *grants) set(account, provider string, scopes []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.scopes == nil {
		g.scopes = map[string][]string{}
	}
	g.scopes[account] = append([]string{provider}, scopes...)
}

func (g *grants) MayFallBack(_ context.Context, account string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	grant, ok := g.scopes[account]
	if !ok {
		return true, nil
	}
	return provider.GrantHoldsMailScope(grant[0], vectorScopes(grant[1:])), nil
}

// vectorScopes maps router-v1's scope names onto Google's.
func vectorScopes(names []string) []string {
	out := []string{}
	for _, name := range names {
		switch name {
		case "mail":
			out = append(out, provider.GmailMailScope)
		case "calendar":
			out = append(out, provider.GoogleCalendarScopes()...)
		default:
			out = append(out, name)
		}
	}
	return out
}

func onlyKeys(raw json.RawMessage, allowed []string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for key := range fields {
		found := false
		for _, a := range allowed {
			found = found || a == key
		}
		if !found {
			return fmt.Errorf("unknown argument %q", key)
		}
	}
	return nil
}

func decodeStrict(t *testing.T, raw json.RawMessage, into any) {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
}

func mustJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func compareJSON(t *testing.T, got any, expect json.RawMessage) {
	t.Helper()
	gotRaw := mustJSON(t, got)
	var gotValue, wantValue any
	if err := json.Unmarshal(gotRaw, &gotValue); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(expect, &wantValue); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		pretty := func(v any) string {
			out, _ := json.MarshalIndent(v, "", " ")
			return string(out)
		}
		t.Fatalf("mismatch\n got: %s\nwant: %s", pretty(gotValue), pretty(wantValue))
	}
}

func ptr[T any](value T) *T { return &value }
