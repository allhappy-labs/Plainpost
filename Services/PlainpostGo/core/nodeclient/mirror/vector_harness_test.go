package mirror

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// harness is a core store with scenario accounts acc-<i> (Node-backed for the vectors' Node, account i bound to
// logical mailbox A, B, …), the scripted Node, its custody and a lane, as the Swift capture's
// NodeReachabilitySupervisorHarness: the Go side of node-client-v1's mirror fixtures.
type harness struct {
	t        testing.TB
	ctx      context.Context
	clock    *nodetest.Clock
	node     *nodetest.Node
	scripter *nodetest.Scripter
	db       *sqlite.DB
	lane     *nodetest.Lane
	session  nodeclient.Session
	accounts []string
	nodeID   string
}

// laneNodeAccount is the custody record the lane's session uses (the device's Node-account membership).
const laneNodeAccount = "node-account"

// modes: "node", "fallback", or "" for a Direct account.
func newHarness(t testing.TB, modes []string) *harness {
	t.Helper()
	ctx := context.Background()
	clock := nodetest.NewClock(nodetest.Epoch)
	node := nodetest.New(t, nodetest.Config{Clock: clock})
	custody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.KeyFromScalar([]byte{7}))
	custody.Enroll(laneNodeAccount, nodetest.LaneEnrollment(1))
	nodeID, err := identity.ParseDeviceID(nodetest.VectorNode)
	if err != nil {
		t.Fatal(err)
	}
	lane := nodetest.NewLane(node, custody, clock, nodeID)
	t.Cleanup(func() { _ = lane.Close() })
	db, err := sqlite.Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := &harness{t: t, ctx: ctx, clock: clock, node: node, scripter: nodetest.NewScripter(node), db: db, lane: lane,
		nodeID: nodetest.VectorNode}
	for index, mode := range modes {
		account := fmt.Sprintf("acc-%d", index)
		h.accounts = append(h.accounts, account)
		if mode == "" {
			h.exec(`INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES (?, 'direct', 1, 0)`, account)
			continue
		}
		h.exec(`INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
			VALUES (?, 'node_backed', ?, ?, ?, ?, 1, 0)`, account, mode, h.nodeID, h.logical(index), fmt.Sprintf("imap:user%d@example.test", index))
	}
	session, err := lane.Session(ctx, h.accountOrNone(), laneNodeAccount)
	if err != nil {
		t.Fatal(err)
	}
	h.session = session
	return h
}

// captureSenderSession replays the capture's sender: the Swift capture's fake sender failed an offline Node with a
// plain transport error (which NodeSyncClient.execute asks once more), not NodeSessionError.nodeUnreachable (which
// it never retries, Swift NodeSyncClient.swift :386, :525). The lane says ErrNodeUnreachable; here it is a plain
// error again, so the vectors pin the capture's requests while production keeps Swift's no-retry rule.
type captureSenderSession struct{ nodeclient.Session }

type captureTransportError struct{ cause error }

func (e captureTransportError) Error() string { return "capture sender: " + e.cause.Error() }

func plainUnreachable(err error) error {
	if errors.Is(err, nodeclient.ErrNodeUnreachable) {
		return captureTransportError{err}
	}
	return err
}

func (s captureSenderSession) Send(ctx context.Context, request nodeclient.Request) (nodeclient.Response, error) {
	response, err := s.Session.Send(ctx, request)
	return response, plainUnreachable(err)
}

func (s captureSenderSession) Stream(ctx context.Context, request nodeclient.Request, dst io.Writer) (nodeclient.StreamResponse, error) {
	response, err := s.Session.Stream(ctx, request, dst)
	return response, plainUnreachable(err)
}

func (h *harness) accountOrNone() string {
	if len(h.accounts) > 0 {
		return h.accounts[0]
	}
	return "acc-0"
}

func (h *harness) logical(index int) string { return logicalKey(nodetest.AccountLogical(index)) }

func (h *harness) exec(query string, args ...any) {
	h.t.Helper()
	if err := h.db.ExecForTest(h.ctx, query, args...); err != nil {
		h.t.Fatalf("exec %q: %v", query, err)
	}
}

func (h *harness) rows(query string, args ...any) []map[string]any {
	h.t.Helper()
	rows, err := h.db.DumpRows(h.ctx, query, args...)
	if err != nil {
		h.t.Fatalf("query %q: %v", query, err)
	}
	return rows
}

// flip moves account index to mode through ReplaceMailSource (Swift's harness.persist).
func (h *harness) flip(index int, mode string) {
	h.t.Helper()
	account := h.accounts[index]
	generation := h.rows(`SELECT generation FROM account_mail_sources WHERE account_id = ?`, account)[0]["generation"].(int64)
	source := sqlite.AccountMailSource{AccountID: account, Generation: generation + 1}
	if mode == "direct" {
		source.Kind = "direct"
	} else {
		node, logical, provider := h.nodeID, h.logical(index), fmt.Sprintf("imap:user%d@example.test", index)
		source.Kind, source.Mode, source.NodeID, source.LogicalMailboxID, source.ProviderIdentity = "node_backed", &mode, &node, &logical, &provider
	}
	raw, err := sqlite.MirrorOp("ReplaceMailSource", sqlite.ReplaceMailSourceOp{Source: source, ExpectedGeneration: generation})
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.db.ApplyOps(h.ctx, sqlite.FamilyJournal, []json.RawMessage{raw}, h.clock.Now); err != nil {
		h.t.Fatalf("flip %s to %s: %v", account, mode, err)
	}
}

// commitObservation is a mirror-pass-v1 commits entry.
func commitObservation(c Commit) map[string]any {
	notification := map[string]any{}
	switch c.Notification.Kind {
	case "establishWatermark":
		notification["kind"] = "watermark"
	case "candidate":
		notification["kind"] = "candidate"
		if c.Notification.ProviderArrivalAt != nil {
			notification["arrivalSeconds"] = int64(math.Round(*c.Notification.ProviderArrivalAt - seconds(nodetest.Epoch)))
		} else {
			notification["arrivalSeconds"] = nil
		}
	default:
		notification["kind"] = c.Notification.Kind
	}
	var threadID any = c.ThreadID
	var inReplyTo any
	if c.InReplyTo != nil {
		inReplyTo = *c.InReplyTo
	}
	references := c.References
	if references == nil {
		references = []string{}
	}
	return map[string]any{"node": c.NodeMessageID, "notification": notification, "hydration": c.Hydration,
		"threadID": threadID, "inReplyTo": inReplyTo, "references": references}
}

// mirrorState is the mirror the store holds (the Swift driver's mirrorState).
func (h *harness) mirrorState(pinWire, pinConversationKeys bool) map[string]any {
	rows := h.rows(`SELECT id, rfc_message_id, mailbox_path, is_seen, is_deleted, labels_json, subject, conversation_key FROM messages`)
	sort.Slice(rows, func(i, j int) bool {
		left, right := stringOf(rows[i]["rfc_message_id"]), stringOf(rows[j]["rfc_message_id"])
		if left != right {
			return left < right
		}
		return stringOf(rows[i]["id"]) < stringOf(rows[j]["id"])
	})
	messages := []any{}
	for _, row := range rows {
		id := stringOf(row["id"])
		memberships := []any{}
		for _, m := range h.rows(`SELECT mailbox_path, uid_validity, uid FROM mailbox_messages WHERE message_id = ? ORDER BY mailbox_path, uid_validity, uid`, id) {
			memberships = append(memberships, fmt.Sprintf("%s|%d|%d", stringOf(m["mailbox_path"]), m["uid_validity"], m["uid"]))
		}
		var node any
		if link := h.rows(`SELECT MIN(node_message_id) AS node FROM node_mirror_message_links WHERE message_id = ?`, id); len(link) > 0 && link[0]["node"] != nil {
			node = stringOf(link[0]["node"])
		}
		var labels []string
		_ = json.Unmarshal([]byte(stringOf(row["labels_json"])), &labels)
		sort.Strings(labels)
		labelList := []any{}
		for _, label := range labels {
			labelList = append(labelList, label)
		}
		var rfc any
		if row["rfc_message_id"] != nil {
			rfc = stringOf(row["rfc_message_id"])
		}
		message := map[string]any{"memberships": memberships, "rfcMessageID": rfc, "node": node,
			"mailboxPath": stringOf(row["mailbox_path"]), "seen": row["is_seen"].(int64) != 0, "deleted": row["is_deleted"].(int64) != 0,
			"labels": labelList, "subject": stringOf(row["subject"])}
		if pinConversationKeys {
			var key any
			if row["conversation_key"] != nil {
				key = stringOf(row["conversation_key"])
			}
			message["conversationKey"] = key
		}
		messages = append(messages, message)
	}
	bootstraps := []any{}
	for _, account := range h.accounts {
		row, err := h.db.NodeMirrorBootstrap(h.ctx, account)
		if err != nil {
			h.t.Fatal(err)
		}
		if row == nil {
			bootstraps = append(bootstraps, nil)
			continue
		}
		state := row.ReconcileState
		if state == "awaiting_baseline" {
			state = "awaitingBaseline" // Swift's case name
		}
		bootstraps = append(bootstraps, map[string]any{"complete": row.Complete, "reconcileState": state})
	}
	cursor, err := h.db.NodeMirrorCursor(h.ctx, h.nodeID)
	if err != nil {
		h.t.Fatal(err)
	}
	state := map[string]any{"messages": messages, "bootstrap": bootstraps, "cursor": cursor != nil}
	if pinWire {
		if cursor == nil {
			state["cursorValue"] = nil
		} else {
			state["cursorValue"] = map[string]any{"deltaCursor": cursor.DeltaCursor, "revision": cursor.Revision, "complete": cursor.Complete}
		}
	}
	return state
}

// requests drains the Node's arrivals as the vectors' requests and (pinWire) bodies.
func (h *harness) requests() ([]any, []any) {
	requests, bodies := []any{}, []any{}
	for _, arrival := range h.node.Arrivals() {
		requests = append(requests, arrival.Request())
		if len(arrival.Body) > 0 {
			var body any
			if err := json.Unmarshal(arrival.Body, &body); err != nil {
				h.t.Fatalf("request body %s: %v", arrival.Body, err)
			}
			bodies = append(bodies, map[string]any{"request": arrival.Request(), "body": body})
		}
	}
	h.node.ClearRequests()
	return requests, bodies
}

func stringOf(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case []byte:
		return string(v)
	case nil:
		return ""
	}
	return fmt.Sprint(value)
}

// errorName names an error as the vectors do.
func errorName(err error) string {
	if e, ok := err.(*ClientError); ok {
		return e.Name()
	}
	var clientErr *ClientError
	if asClient(err, &clientErr) {
		return clientErr.Name()
	}
	if reason, ok := sqlite.AsRefusal(err); ok {
		return "store." + string(reason)
	}
	return fmt.Sprintf("%T: %v", err, err)
}

func asClient(err error, target **ClientError) bool {
	for err != nil {
		if e, ok := err.(*ClientError); ok {
			*target = e
			return true
		}
		unwrapper, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = unwrapper.Unwrap()
	}
	return false
}

// sameJSON compares want (raw JSON) with got after a JSON round trip; it returns both as indented text when they
// differ.
func sameJSON(t *testing.T, want json.RawMessage, got any) (bool, string, string) {
	t.Helper()
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var left, right any
	if err := json.Unmarshal(want, &left); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &right); err != nil {
		t.Fatal(err)
	}
	if reflect.DeepEqual(left, right) {
		return true, "", ""
	}
	var wantText, gotText bytes.Buffer
	_ = json.Indent(&wantText, want, "", " ")
	_ = json.Indent(&gotText, encoded, "", " ")
	return false, wantText.String(), gotText.String()
}

var _ = time.Second
