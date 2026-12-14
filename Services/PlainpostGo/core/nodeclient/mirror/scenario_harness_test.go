package mirror

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	mailidentity "github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// scenario is the Go side of the Swift NodeMailMirrorHarness: the core store with Direct accounts acc-0… (account i
// is bound to logical mailbox AccountLogical(i) when flipped), the scripted Node, and a Mirror over the lane's
// session. Swift's single "acc-gmail" is account 0 and harness.addAccount's second account is account 1 (logical B).
type scenario struct {
	*harness
	mirror *Mirror
	config Config
	// window is a windowed scenario's current window (setWindow).
	window *int
}

type scenarioOptions struct {
	accounts int // default 1
	pageSize int // default 50
	limits   *Limits
	window   *int
}

// The Swift harness clock starts at Date(); the Go one at a fixed instant near the scenarios' 1_800_000_000 dates.
var scenarioStart = time.Unix(1_800_000_000, 0).UTC()

func newScenario(t *testing.T, options scenarioOptions) *scenario {
	t.Helper()
	accounts := options.accounts
	if accounts == 0 {
		accounts = 1
	}
	h := newHarness(t, make([]string, accounts))
	h.clock.Advance(scenarioStart.Sub(h.clock.Now()))
	pageSize := options.pageSize
	if pageSize == 0 {
		pageSize = 50
	}
	config := Config{Store: h.db, NodeID: h.nodeID, Client: NewClient(h.session), PageSize: pageSize, Clock: h.clock,
		Jitter: func() float64 { return 1 }}
	if options.limits != nil {
		config.Limits = *options.limits
	}
	s := &scenario{harness: h}
	if options.window != nil {
		limit := *options.window
		s.window = &limit
		config.Window = func(string) (int, bool) {
			if s.window == nil {
				return 0, false
			}
			return *s.window, true
		}
	}
	s.mirror, s.config = New(config), config
	return s
}

// setWindow changes a windowed scenario's window (Keep on this device); nil keeps the account whole.
func (s *scenario) setWindow(limit *int) {
	s.t.Helper()
	if s.config.Window == nil {
		s.t.Fatal("setWindow needs a windowed scenario")
	}
	s.window = limit
}

func intPtr(v int) *int { return &v }

func limitsWith(edit func(*Limits)) *Limits {
	limits := DefaultLimits()
	edit(&limits)
	return &limits
}

// MARK: - Node fixtures

func rfc(value string) *string { return &value }

func mb(path string, uidValidity, uid uint32, flags ...string) nodetest.Membership {
	return nodetest.Membership{Path: path, UIDValidity: uidValidity, UID: uid, Flags: flags}
}

// add is the Swift fake's addMessage(nodeID:rfcMessageID:memberships:) on account A.
func (s *scenario) add(id string, rfcMessageID *string, memberships ...nodetest.Membership) {
	s.node.AddMessage(nodetest.MessageSpec{ID: id, RFCMessageID: rfcMessageID, Memberships: memberships})
}

// addOn is addMessage on account index's logical mailbox.
func (s *scenario) addOn(index int, id string, rfcMessageID *string, memberships ...nodetest.Membership) {
	logical := nodetest.AccountLogical(index)
	s.node.AddMessage(nodetest.MessageSpec{ID: id, RFCMessageID: rfcMessageID, Memberships: memberships, Logical: &logical})
}

func (s *scenario) addSpec(spec nodetest.MessageSpec) { s.node.AddMessage(spec) }

func logicalOf(index int) *identity.LogicalMailboxID {
	logical := nodetest.AccountLogical(index)
	return &logical
}

// count is the Swift fake's count(_:) over "<METHOD> <path>".
func (s *scenario) count(prefix string) int {
	n := 0
	for _, request := range s.node.Requests() {
		if strings.HasPrefix(request, prefix) {
			n++
		}
	}
	return n
}

func (s *scenario) anyRequest(match func(string) bool) bool {
	return slices.ContainsFunc(s.node.Requests(), match)
}

func (s *scenario) served(id string) int {
	n := 0
	for _, served := range s.node.SnapshotServed() {
		if served == id {
			n++
		}
	}
	return n
}

// MARK: - Mode flips

func (s *scenario) flipToNode(index int) { s.flip(index, "node") }
func (s *scenario) flipToDirect(index int) {
	s.flip(index, "direct")
}
func (s *scenario) setMode(index int, mode string) { s.flip(index, mode) }

// MARK: - Mirror calls

func (s *scenario) pass() PassResult {
	s.t.Helper()
	result, err := s.mirror.Pass(s.ctx)
	if err != nil {
		s.t.Fatalf("pass: %v", err)
	}
	return result
}

func (s *scenario) hydrate(limit int) int {
	s.t.Helper()
	hydrated, err := s.mirror.Hydrate(s.ctx, limit)
	if err != nil {
		s.t.Fatalf("hydrate: %v", err)
	}
	return hydrated
}

func (s *scenario) seed(index int) {
	s.t.Helper()
	if err := s.mirror.SeedCursor(s.ctx, s.accounts[index], s.logical(index)); err != nil {
		s.t.Fatalf("seed: %v", err)
	}
}

func (s *scenario) untilBootstrapped(index int) {
	s.t.Helper()
	for passes := 0; passes < 20; passes++ {
		s.pass()
		if row := s.bootstrap(index); row != nil && row.Complete {
			return
		}
	}
}

// passAsync runs a pass on its own goroutine with a cancellable context.
func (s *scenario) passAsync() (cancel context.CancelFunc, result <-chan error) {
	ctx, cancel := context.WithCancel(s.ctx)
	done := make(chan error, 1)
	go func() {
		_, err := s.mirror.Pass(ctx)
		done <- err
	}()
	return cancel, done
}

func waitGate(t *testing.T, gate *nodetest.Gate) {
	t.Helper()
	select {
	case <-gate.Arrived():
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the held request")
	}
}

func receive(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the pass")
	}
	return nil
}

// waitUntil polls cond (goroutine progress only: the mirror's time is the injected clock).
func waitUntil(t testing.TB, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for condition")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// MARK: - Store reads

// linked is Swift's store.messageID(forNodeMessageID:accountID:) ("" for none).
func (s *scenario) linked(index int, nodeMessageID string) string {
	s.t.Helper()
	return s.linkedIn(s.accounts[index], nodeMessageID)
}

func (s *scenario) linkedIn(account, nodeMessageID string) string {
	s.t.Helper()
	id, err := s.db.NodeMirrorLinkedMessage(s.ctx, account, nodeMessageID)
	if err != nil {
		s.t.Fatal(err)
	}
	return id
}

func (s *scenario) mustLinked(index int, nodeMessageID string) string {
	s.t.Helper()
	id := s.linked(index, nodeMessageID)
	if id == "" {
		s.t.Fatalf("%s is not linked on %s", nodeMessageID, s.accounts[index])
	}
	return id
}

func (s *scenario) messageCount() int {
	s.t.Helper()
	return int(s.rows(`SELECT COUNT(*) AS n FROM messages`)[0]["n"].(int64))
}

// message is the messages row of id (nil when there is none).
func (s *scenario) message(id string) map[string]any {
	s.t.Helper()
	rows := s.rows(`SELECT * FROM `+sqlite.MessagesWithBodies+` WHERE id = ?`, id)
	if len(rows) == 0 {
		return nil
	}
	return rows[0]
}

func (s *scenario) seen(id string) bool    { return s.flag(id, "is_seen") }
func (s *scenario) deleted(id string) bool { return s.flag(id, "is_deleted") }
func (s *scenario) flag(id, column string) bool {
	s.t.Helper()
	row := s.message(id)
	if row == nil {
		s.t.Fatalf("no message %s", id)
	}
	return row[column].(int64) != 0
}

func (s *scenario) body(id string) string {
	s.t.Helper()
	row := s.message(id)
	if row == nil {
		s.t.Fatalf("no message %s", id)
	}
	return stringOf(row["body_text"])
}

func (s *scenario) rfcIDs() []string {
	s.t.Helper()
	ids := []string{}
	for _, row := range s.rows(`SELECT rfc_message_id FROM messages WHERE rfc_message_id IS NOT NULL ORDER BY rfc_message_id`) {
		ids = append(ids, stringOf(row["rfc_message_id"]))
	}
	return ids
}

func (s *scenario) messageIDs(index int) []string {
	s.t.Helper()
	ids := []string{}
	for _, row := range s.rows(`SELECT id FROM messages WHERE account_id = ? ORDER BY id`, s.accounts[index]) {
		ids = append(ids, stringOf(row["id"]))
	}
	return ids
}

func (s *scenario) accountOf(id string) string {
	s.t.Helper()
	account, err := s.db.MessageAccount(s.ctx, id)
	if err != nil {
		s.t.Fatal(err)
	}
	return account
}

// memberships is the Swift harness's memberships(_:): "path|uidValidity|uid".
func (s *scenario) memberships(id string) []string {
	s.t.Helper()
	out := []string{}
	for _, m := range s.rows(`SELECT mailbox_path, uid_validity, uid FROM mailbox_messages WHERE message_id = ? ORDER BY mailbox_path, uid_validity, uid`, id) {
		out = append(out, fmt.Sprintf("%s|%d|%d", stringOf(m["mailbox_path"]), m["uid_validity"], m["uid"]))
	}
	return out
}

func (s *scenario) bootstrap(index int) *sqlite.NodeMirrorAccountBootstrap {
	s.t.Helper()
	row, err := s.db.NodeMirrorBootstrap(s.ctx, s.accounts[index])
	if err != nil {
		s.t.Fatal(err)
	}
	return row
}

func (s *scenario) mustBootstrap(index int) sqlite.NodeMirrorAccountBootstrap {
	s.t.Helper()
	row := s.bootstrap(index)
	if row == nil {
		s.t.Fatalf("no bootstrap row for %s", s.accounts[index])
	}
	return *row
}

func (s *scenario) cursor() *sqlite.NodeMirrorCursor {
	s.t.Helper()
	cursor, err := s.db.NodeMirrorCursor(s.ctx, s.nodeID)
	if err != nil {
		s.t.Fatal(err)
	}
	return cursor
}

func (s *scenario) mustCursor() sqlite.NodeMirrorCursor {
	s.t.Helper()
	cursor := s.cursor()
	if cursor == nil {
		s.t.Fatal("no mirror cursor")
	}
	return *cursor
}

func (s *scenario) pendingHydration(index int, limit int) []sqlite.NodeMirrorHydrationItem {
	s.t.Helper()
	items, err := s.db.PendingMirrorHydration(s.ctx, s.accounts[index], limit, seconds(s.clock.Now()))
	if err != nil {
		s.t.Fatal(err)
	}
	return items
}

// attachments are the message's stored attachments (incoming_message_attachments) in order.
func (s *scenario) attachments(id string) (filenames []string, payloads []string) {
	s.t.Helper()
	for _, row := range s.rows(`SELECT filename, CAST(payload AS TEXT) AS payload FROM incoming_message_attachments WHERE message_id = ? ORDER BY ordinal`, id) {
		filenames = append(filenames, stringOf(row["filename"]))
		payloads = append(payloads, stringOf(row["payload"]))
	}
	return filenames, payloads
}

// newMailEvents is the Go side of Swift's macNewMailEvents(accountID:): the core logs a new-mail alert's
// candidates as core_changes (Direct sync's newMail, the mirror's mirroredNewMail) instead of writing
// mac_new_mail_events (an app-DB table); the account's message IDs, in log order, each once.
func (s *scenario) newMailEvents(index int) []string {
	s.t.Helper()
	changes, err := s.db.ChangesSince(s.ctx, 0, 100_000)
	if err != nil {
		s.t.Fatal(err)
	}
	ids := []string{}
	for _, change := range changes {
		if change.Kind != store.ChangeNewMail && change.Kind != sqlite.ChangeMirroredNewMail {
			continue
		}
		for _, id := range change.IDs {
			if s.accountOf(id) == s.accounts[index] && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// MARK: - Direct sync fixtures

// commitDirect is the Swift harness's commitDirect: a Direct IMAP sync commit keyed as direct sync keys it, through
// the core's CommitSyncPage. notify commits it as a fresh Inbox candidate (NewMail).
func (s *scenario) commitDirect(index int, rfcMessageID *string, path string, uidValidity, uid uint32, notify bool, sentAt *time.Time) string {
	s.t.Helper()
	account := s.accounts[index]
	var id string
	if rfcMessageID != nil {
		id = mailidentity.CanonicalMessageID(account, *rfcMessageID)
	} else {
		id = mailidentity.LocalMessageID(account, path, int64(uidValidity), int64(uid))
	}
	now := seconds(s.clock.Now())
	var sent *float64
	if sentAt != nil {
		value := seconds(*sentAt)
		sent = &value
	}
	message := store.IncomingMessage{UID: uid, ID: id, FromEmail: "sender@example.test", Subject: "Hello", Preview: "Direct body",
		BodyText: "Direct body", SmartCategory: "personal", SentAt: sent, RFCMessageID: rfcMessageID, ThreadSubject: "Hello",
		InternalDate: &now, RuleFrom: "sender@example.test"}
	if sentAt != nil {
		message.InternalDate = sent
	}
	commit := store.SyncPageCommit{AccountID: account, MailboxPath: path, UIDValidity: uidValidity,
		Messages: []store.IncomingMessage{message}, Cursor: store.MailboxSyncCursor{UIDValidity: uidValidity},
		AlertWindow: 3600, Now: now}
	if notify {
		commit.Notification = store.NotifyCandidate
	}
	if _, err := s.db.CommitSyncPage(s.ctx, commit, nil); err != nil {
		s.t.Fatalf("commitDirect: %v", err)
	}
	return id
}

// MARK: - Assertions

func eq[T comparable](t *testing.T, got, want T, what string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

func sameList[T comparable](t *testing.T, got, want []T, what string) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

func sameSet(t *testing.T, got, want []string, what string) {
	t.Helper()
	g, w := slices.Clone(got), slices.Clone(want)
	slices.Sort(g)
	slices.Sort(w)
	sameList(t, g, w, what)
}

// MARK: - Loop

// loopProbe counts the mirrors a loop makes (Swift's created Counter).
type loopProbe struct {
	mu      sync.Mutex
	created int
}

func (p *loopProbe) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.created
}

// loopOptions are the Swift harness.loop(sessions:created:backoff:makeLimits:pageSize:) arguments.
type loopOptions struct {
	sessions   SessionSource
	probe      *loopProbe
	backoff    Backoff
	limits     *Limits
	pageSize   int
	changeWait time.Duration
	status     func(bool)
	committed  func(nodeID string, accounts []string, calendarMail []CalendarMail)
}

func (s *scenario) sessions() SessionSource {
	return func(context.Context) (string, nodeclient.Session, error) { return s.nodeID, s.session, nil }
}

// newLoop is the Swift harness.loop: tick 3 600 s on the scenario's clock.
func (s *scenario) newLoop(options loopOptions) *Loop {
	sessions := options.sessions
	if sessions == nil {
		sessions = s.sessions()
	}
	probe := options.probe
	if probe == nil {
		probe = &loopProbe{}
	}
	pageSize := options.pageSize
	if pageSize == 0 {
		pageSize = 50
	}
	var limits Limits
	if options.limits != nil {
		limits = *options.limits
	}
	db, clock := s.db, s.clock
	loop := NewLoop(LoopConfig{Store: db, Sessions: sessions, Clock: clock, Tick: time.Hour, Backoff: options.backoff,
		ChangeWait: options.changeWait, StatusChanged: options.status, Committed: options.committed,
		MakeMirror: func(nodeID string, client *Client) *Mirror {
			probe.mu.Lock()
			probe.created++
			probe.mu.Unlock()
			return New(Config{Store: db, NodeID: nodeID, Client: client, Clock: clock, PageSize: pageSize, Limits: limits})
		}})
	s.t.Cleanup(loop.Stop)
	return loop
}

var _ = json.Marshal

// ownedMirror is Swift's loop.ownedMirror(nodeID:).
func ownedMirror(l *Loop, nodeID string) *Mirror {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.mirrors[strings.ToLower(nodeID)]
}

func loopCycles(l *Loop) int {
	cycles, _, _, _ := l.Stats()
	return cycles
}

func loopOutcome(l *Loop) Outcome {
	_, last, _, _ := l.Stats()
	return last
}

// scopeChanged asserts err is the store's mirrorScopeChanged refusal (Swift NodeMailModeStoreError.mirrorScopeChanged).
func scopeChanged(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("the pass must stop")
	}
	if reason, ok := sqlite.AsRefusal(err); !ok || reason != sqlite.RefusalMirrorScopeChanged {
		t.Fatalf("error %v, want mirrorScopeChanged", err)
	}
}

// capability is a Swift fixture's short attachment ID as the Go wire carries it: the Go client only requests a
// well-formed 32-byte base64url capability (mailmode.ValidAttachmentCapability), Swift any path segment.
func capability(id string) string {
	sum := sha256.Sum256([]byte(id))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
