package mirror

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Mirror mirrors one Sync Node's mail into the core store for every account that is Node-backed in node mode for
// that Node (a port of NodeMailMirror.swift). The store stays the UI's source; the Node is upstream. Every write is
// a FamilyMirror op that re-checks, inside its transaction, that the account is still Node-backed for this Node and
// logical mailbox, so a Direct or fallback account is never written and a flip mid-pass stops the pass
// (mirrorScopeChanged).
//
// Delta and snapshot pages commit through ApplyMirrorPage (decision 20): one transaction per page, one rethread step
// per page, and a message the store refuses for its identity alone is counted and left for a later pass while the rest
// of the page commits. Any other refusal of a record stops the pass (Swift's commit catches only
// messageIdentityMismatch), so the cursor stays and the next pass meets the record again.
//
// Pass, Hydrate, MirrorSearchHits and SeedCursor never overlap.
type Mirror struct {
	store    *sqlite.DB
	nodeID   string
	pageSize int
	clock    nodeclient.Clock
	limits     Limits
	jitter     func() float64
	window     func(accountID string) (int, bool)
	windowDays func(accountID string) (int, bool)
	// windowed: the device keeps a window of its accounts' mail (Config.Window or Config.WindowDays set), so it may
	// keep less than the Node has and fetch the older mail when the window grows (backfill.go). An account it keeps
	// whole on such a device (both false) is fetched whole.
	windowed bool
	observe  func(Commit)
	// applyPage is the store's ApplyMirrorPage (tests wrap it to feed the store a record it refuses).
	applyPage func(ctx context.Context, ops []json.RawMessage, options sqlite.MirrorPageOptions) ([]sqlite.OpOutcome, error)

	mu sync.Mutex // the pass lane
	// client is the reader the lane's work uses (read and written under mu); a lane step adopts latest first.
	client *Client
	// latest is the client Use handed over last (under clientMu), so Use and WaitForChange never wait for a pass.
	clientMu sync.Mutex
	latest   *Client
	adopted  bool
	// unreadCountsSupported: nil until asked, or after the ask failed (ask again next pass).
	unreadCountsSupported *bool
	// unreadCountsAskedAt is when a Node last said it has no unread counts route.
	unreadCountsAskedAt time.Time
	// applied, when set, is told each single op the mirror applies (a test counts an idle pass's writes).
	applied func(kind string)
	// unreadCleared are the accounts whose stored Node counts this mirror cleared: an idle pass doesn't clear
	// them again (MR-P4).
	unreadCleared map[string]bool
}

// unreadCountsRecheck is how often a Node that had no unread counts route is asked again (it may be upgraded).
const unreadCountsRecheck = 10 * time.Minute

// Limits are the mirror's bounds (NodeMailMirror.Limits).
type Limits struct {
	MaximumPagesPerPass      int
	CoordinateBatch          int
	AttachmentBytes          int
	AggregateAttachmentBytes int
	AttachmentCount          int
	// AuditRetryDelay is how long an ID an audit can't resolve waits before it is asked again.
	AuditRetryDelay time.Duration
}

// DefaultLimits are NodeMailMirror.Limits().
func DefaultLimits() Limits {
	return Limits{MaximumPagesPerPass: 20, CoordinateBatch: 200, AttachmentBytes: 50 << 20,
		AggregateAttachmentBytes: 100 << 20, AttachmentCount: 256, AuditRetryDelay: time.Hour}
}

// HeldMailDateSlack is how far a message's Node arrival and its local date may differ (heldMailDateSlack).
const HeldMailDateSlack = 24 * time.Hour

// Config configures a Mirror.
type Config struct {
	Store  *sqlite.DB
	NodeID string
	Client *Client
	// PageSize is clamped to 1…200; 0 is 50.
	PageSize int
	Clock    nodeclient.Clock
	// Window is how many of an account's newest messages to keep (the iPhone's recent-mail window); false mirrors
	// the whole history (the Mac). Nil is no window.
	Window func(accountID string) (int, bool)
	// WindowDays, when set and returning ok for an account, overrides Window with a time-based cutoff
	// (now - days*24h) for bootstrap, backfill, and delta window checks.
	WindowDays func(accountID string) (int, bool)
	// Jitter is the retry draw, clamped to [0.5, 1] (nil: random).
	Jitter func() float64
	// Limits zero is DefaultLimits.
	Limits Limits
	// Observe sees each message commit the mirror hands the store, in order (the vectors' commits).
	Observe func(Commit)
}

// Commit is one message commit as the mirror handed it to the store.
type Commit struct {
	NodeMessageID string
	Notification  sqlite.IncomingNotificationDisposition
	Hydration     string
	ThreadID      string
	InReplyTo     *string
	References    []string
}

// New makes a Mirror.
func New(config Config) *Mirror {
	pageSize := config.PageSize
	if pageSize == 0 {
		pageSize = 50
	}
	limits := config.Limits
	if limits == (Limits{}) {
		limits = DefaultLimits()
	}
	jitter := config.Jitter
	if jitter == nil {
		jitter = func() float64 { return 0.5 + rand.Float64()*0.5 }
	}
	window := config.Window
	windowDays := config.WindowDays
	windowed := window != nil || windowDays != nil
	if window == nil {
		window = func(string) (int, bool) { return 0, false }
	}
	if windowDays == nil {
		windowDays = func(string) (int, bool) { return 0, false }
	}
	m := &Mirror{store: config.Store, nodeID: strings.ToLower(config.NodeID), pageSize: min(max(pageSize, 1), 200),
		clock: config.Clock, limits: limits, jitter: jitter, window: window, windowDays: windowDays, windowed: windowed, observe: config.Observe, client: config.Client, latest: config.Client, adopted: true}
	if config.Store != nil {
		m.applyPage = config.Store.ApplyMirrorPage
	}
	return m
}

// windowCutoff returns the time cutoff (now - days) when accountID uses a time-based Keep on this device window.
func (m *Mirror) windowCutoff(accountID string) (time.Time, bool) {
	if days, ok := m.windowDays(accountID); ok && days > 0 {
		return m.clock.Now().UTC().AddDate(0, 0, -days), true
	}
	return time.Time{}, false
}

// isWindowed reports whether accountID currently keeps a bounded window (time-based or count-based).
func (m *Mirror) isWindowed(accountID string) bool {
	if _, ok := m.windowCutoff(accountID); ok {
		return true
	}
	_, ok := m.window(accountID)
	return ok
}

// messageWindowTime returns a message's timestamp for time-window splitting: ReceivedAt (the snapshot's own
// monotonic arrival order) first so a bad or old Date: header (e.g. 1970 spam or broken sender clock) never
// stops bootstrap early, falling back to SentAt only when ReceivedAt cannot be parsed.
func messageWindowTime(message mailmode.Message) (time.Time, bool) {
	if at, ok := parseDate(message.ReceivedAt); ok {
		return at, true
	}
	if message.SentAt != nil {
		if at, ok := parseDate(*message.SentAt); ok {
			return at, true
		}
	}
	return time.Time{}, false
}

// splitByCutoff splits newest-first snapshot messages at the first message older than cutoff.
func splitByCutoff(messages []mailmode.Message, cutoff time.Time) (keep, older []mailmode.Message, hitCutoff bool) {
	for i, message := range messages {
		if at, ok := messageWindowTime(message); ok && at.Before(cutoff) {
			return messages[:i], messages[i:], true
		}
	}
	return messages, nil, false
}

// NodeID is the mirror's Node (lower case).
func (m *Mirror) NodeID() string { return m.nodeID }

// Use hands the mirror the lane's current client; the unread-count support is asked again.
// The next lane step uses it.
func (m *Mirror) Use(client *Client) {
	m.clientMu.Lock()
	defer m.clientMu.Unlock()
	m.latest, m.adopted = client, false
}

// currentClient is the client Use handed over last.
func (m *Mirror) currentClient() *Client {
	m.clientMu.Lock()
	defer m.clientMu.Unlock()
	return m.latest
}

// lock enters the pass lane and adopts the client Use handed over since the last step (asking the unread-count
// support again for a new one).
func (m *Mirror) lock() {
	m.mu.Lock()
	m.clientMu.Lock()
	defer m.clientMu.Unlock()
	if !m.adopted {
		if m.client != m.latest {
			// The same Node: the new client keeps what the last capability read said (calendar flags), and so
			// does the mirror (the unread counts' route). The loop hands over a new client for every pass, so
			// asking again for each was a request per pass (MR-P4); a Node without the route is asked again
			// every unreadCountsRecheck instead.
			m.latest.inheritFeatures(m.client)
		}
		m.client, m.adopted = m.latest, true
	}
}

// PassResult is NodeMailMirror.PassResult.
type PassResult struct {
	Committed    int
	Removed      int
	Bootstrapped bool
	// Changed: the pass wrote something the app shows, which the store's change log recorded. It covers what
	// Committed and Removed don't count: a message an audit moved between folders (a Gmail archive on another
	// device arrives as a removal without a message ID), and a changed unread count (MR-4).
	Changed bool
	// Complete: every account of the Node is bootstrapped and the pass didn't stop at its page budget.
	Complete bool
	// HasMore: the pass stopped at its page budget; run another one now. Work only a later change can unblock never
	// sets it.
	HasMore bool
	// IdentityMismatches: records skipped because a stable key holds a message with another RFC Message-ID.
	IdentityMismatches int
	// CoordinateConflicts: IDs that still conflicted at batch size 1.
	CoordinateConflicts int
	// Skipped: IDs without coordinates or messages right now (retried later, never removed).
	Skipped int
	// CalendarMail: the new messages this pass committed that carry a calendar part (decision 9's trigger), in
	// commit order.
	CalendarMail []CalendarMail
}

// CalendarMail is a message a pass committed as new mail (a fresh arrival the store inserted, never an update of one
// it holds, a bootstrap's old mail or a search hit) with a calendar part: the delta page marked its upsert
// hasCalendarPart (an inline or attached text/calendar leaf), or its Node attachments include a text/calendar or
// application/ics part.
type CalendarMail struct {
	AccountID string
	MessageID string
}

type tally struct {
	committed, removed    int
	bootstrapped, hasMore bool
	// snapshotPages is how many snapshot pages this pass asked for.
	snapshotPages                                    int
	identityMismatches, coordinateConflicts, skipped int
	// reseeded: a delta page named an account this device mirrors to snapshot again (resetAccounts), and its
	// bootstrap was reopened.
	reseeded     bool
	calendarMail []CalendarMail
}

// refusedOp handles one record the store refused in a page, as Swift's commit(_:) and reconcileLinks do: a key that
// changed hands since it was verified is counted as an identity mismatch and the record is left for a later pass;
// any other refusal (an invalid mirror payload, an op the store couldn't decode) is returned and stops the pass.
// The page's other ops have committed by then (decision 20: one transaction per page) and are re-applied as no-ops
// when the next pass meets the page again; the cursor isn't saved, as in Swift.
func (t *tally) refusedOp(err error) error {
	if reason, ok := sqlite.AsRefusal(err); ok && reason == sqlite.RefusalMessageIdentityMismatch {
		t.identityMismatches++
		return nil
	}
	return err
}

var errStaleDeltaCursor = errors.New("mirror: stale delta cursor")

// Pass runs one bounded pass for every Node-backed account of this Node.
func (m *Mirror) Pass(ctx context.Context) (PassResult, error) {
	m.lock()
	defer m.mu.Unlock()
	before := m.ChangeSeq(ctx)
	result, err := m.pass(ctx)
	// Even a failed pass may have committed pages.
	result.Changed = m.ChangeSeq(context.WithoutCancel(ctx)) > before
	return result, err
}

// ChangeSeq is the store's change log position (0 when it can't be read). A mirror write the app must hear about
// logs a change, whether or not the pass counts it as a commit or a removal.
func (m *Mirror) ChangeSeq(ctx context.Context) int64 {
	seq, err := m.store.LastChangeSeq(ctx)
	if err != nil {
		return 0
	}
	return seq
}

// Hydrate fetches omitted bodies and attachment payloads for at most limit mirrored messages; it returns how many
// were hydrated.
func (m *Mirror) Hydrate(ctx context.Context, limit int) (int, error) {
	m.lock()
	defer m.mu.Unlock()
	return m.hydrate(ctx, limit)
}

// MirrorSearchHits mirrors the Node messages of accountID this device doesn't hold yet, in the pass lane, outside
// the recent window and without notifying, and answers the local message of each one it holds afterwards. An
// account not in node mode on this Node mirrors nothing.
func (m *Mirror) MirrorSearchHits(ctx context.Context, nodeMessageIDs []string, accountID string) (map[string]string, error) {
	m.lock()
	defer m.mu.Unlock()
	return m.mirrorHits(ctx, nodeMessageIDs, accountID)
}

// SeedCursor is the handover step, run before the flip: it (re)opens the account's bootstrap for its target
// binding on this Node and captures the Node's delta cursor only if there is none. It writes no mail.
func (m *Mirror) SeedCursor(ctx context.Context, accountID, logicalMailboxID string) error {
	m.lock()
	defer m.mu.Unlock()
	logical, err := mailmode.DecodeLogicalMailboxIDV1(logicalMailboxID)
	if err != nil {
		return err
	}
	scope := sqlite.NodeMirrorScope{AccountID: accountID, NodeID: m.nodeID, LogicalMailboxID: logicalKey(logical)}
	if _, err := m.apply(ctx, "SeedNodeMirrorAccount", sqlite.SeedNodeMirrorAccountOp{Scope: scope, AccountExists: true}); err != nil {
		return err
	}
	cursor, err := m.store.NodeMirrorCursor(ctx, m.nodeID)
	if err != nil {
		return err
	}
	if cursor == nil {
		_, err := m.captureCursor(ctx)
		return err
	}
	if cursor.Complete {
		updated := *cursor
		updated.Complete = false
		return m.saveCursor(ctx, updated, cursor)
	}
	return nil
}

// ChangeWait is what a long-poll for the Node's next mail change found.
type ChangeWait string

const (
	// ChangeWaitChanged: the Node has changes after the stored cursor (or there is none yet): run a pass.
	ChangeWaitChanged ChangeWait = "changed"
	// ChangeWaitQuiet: the wait ended with nothing new.
	ChangeWaitQuiet ChangeWait = "quiet"
	// ChangeWaitYielded: another request of the session took the lane; nothing was read.
	ChangeWaitYielded ChangeWait = "yielded"
	// ChangeWaitRefused: the Node refused the wait (an older Node): it was read without one.
	ChangeWaitRefused ChangeWait = "refused"
	// ChangeWaitStale: the Node answered the held read stale_cursor. The pass recovers a cursor that really went
	// stale (a baseline commit, a rebuilt Node), but the loop backs off first: the pass just before the read
	// succeeded on this same cursor, so a Node that keeps refusing it must not turn the loop into back-to-back passes.
	ChangeWaitStale ChangeWait = "stale"
)

// WaitForChange asks the Node to hold a delta read after the stored cursor until a mail change commits or
// waitMilliseconds pass. It reads and writes nothing locally: the pass that follows reads the deltas again from the
// cursor the last pass left, so no change is skipped. It runs outside the pass lane.
func (m *Mirror) WaitForChange(ctx context.Context, waitMilliseconds int) (ChangeWait, error) {
	cursor, err := m.store.NodeMirrorCursor(ctx, m.nodeID)
	if err != nil {
		return "", err
	}
	// An incomplete cursor still waits. The loop only asks after a caught-up pass, so what is missing is a bootstrap
	// that pass could not move: an account the Node doesn't list, a snapshot waiting for its retry time, a snapshot
	// that went stale twice. Answering "changed" for those ran pass after pass with no delay (MR-1). The loop runs a
	// pass at least every tick, which retries them.
	if cursor == nil || cursor.DeltaCursor == "" {
		return ChangeWaitChanged, nil
	}
	client := m.currentClient()
	// The Node binds a delta cursor to the limit it was minted with and answers any other limit stale_cursor before
	// it holds anything, so the held read asks with the page size the pass minted the cursor at. The page is only
	// checked for emptiness; the pass reads it again (ENG-1).
	page, err := client.MailDeltasWaiting(ctx, cursor.DeltaCursor, m.pageSize, waitMilliseconds)
	switch {
	case err == nil:
	case IsKind(err, ErrorCancelledAfterDispatch) || errors.Is(err, context.Canceled):
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return ChangeWaitYielded, nil
	case IsProblem(err, ProblemStaleCursor):
		// A baseline commit or a rebuilt Node: the pass recovers it, after the loop's back-off.
		return ChangeWaitStale, nil
	default:
		return "", err
	}
	// An account to snapshot again (resetAccounts, #84) is a change: the pass reopens its bootstrap.
	changed := len(page.Changes) != 0 || len(page.ResetAccounts) != 0
	if client.WaitRefused() {
		if !changed {
			return ChangeWaitRefused, nil
		}
		return ChangeWaitChanged, nil
	}
	if !changed {
		return ChangeWaitQuiet, nil
	}
	return ChangeWaitChanged, nil
}

// SupportsChangeWait is whether this mirror's Node holds delta reads; an error means it can't be told now.
func (m *Mirror) SupportsChangeWait(ctx context.Context) (bool, error) {
	return m.currentClient().SupportsMailDeltasWait(ctx)
}

// MARK: - Pass

func (m *Mirror) pass(ctx context.Context) (result PassResult, passErr error) {
	// Swift's pass starts with requireNodeMirrorSchema(): without the mirror tables, no Node request.
	if err := m.store.RequireNodeMirrorSchema(ctx); err != nil {
		return PassResult{}, err
	}
	accounts, err := m.nodeAccounts(ctx)
	if err != nil {
		return PassResult{}, err
	}
	if len(accounts) == 0 {
		return PassResult{Complete: true}, nil
	}
	if err := m.prepareBootstrapRows(ctx, accounts); err != nil {
		return PassResult{}, err
	}
	// The existing-rows thread pass of an account that joined with rows not under its rule yet, in batches of
	// their own (SW-P1). The store would otherwise run it whole inside the account's first commit of this pass.
	// An account whose source changes under it is left to the next pass.
	for _, scope := range sortedScopes(accounts) {
		if _, err := m.store.ThreadStoredMail(ctx, scope.AccountID); err != nil && !errors.Is(err, sqlite.ErrSourceChanged) {
			return PassResult{}, err
		}
	}
	var t tally
	// Pages commit independently. Even if a later read fails, callers must hear about
	// inserted mail now: replaying the page cannot report it as newly inserted again.
	defer func() {
		if passErr != nil {
			result.Committed, result.Removed = t.committed, t.removed
			result.CalendarMail = t.calendarMail
		}
	}()
	if err := m.passBody(ctx, accounts, &t); errors.Is(err, errStaleDeltaCursor) {
		// A stale cursor or a rebuilt Node: re-mirror everything by stable key. Existing rows resolve to their IDs,
		// so nothing is duplicated and nothing notifies again.
		if _, err := m.apply(ctx, "ResetNodeMirror", sqlite.ResetNodeMirrorOp{NodeID: m.nodeID}); err != nil {
			return PassResult{}, err
		}
		if err := m.passBody(ctx, accounts, &t); errors.Is(err, errStaleDeltaCursor) {
			// Stale again straight after a fresh bootstrap: back off.
			if _, err := m.apply(ctx, "ResetNodeMirror", sqlite.ResetNodeMirrorOp{NodeID: m.nodeID}); err != nil {
				return PassResult{}, err
			}
			return PassResult{}, problemError(ProblemStaleCursor, "")
		} else if err != nil {
			return PassResult{}, err
		}
	} else if err != nil {
		return PassResult{}, err
	}
	m.refreshUnreadCounts(ctx, accounts)
	cursor, err := m.store.NodeMirrorCursor(ctx, m.nodeID)
	if err != nil {
		return PassResult{}, err
	}
	return PassResult{
		Committed: t.committed, Removed: t.removed, Bootstrapped: t.bootstrapped,
		Complete: cursor != nil && cursor.Complete && !t.hasMore, HasMore: t.hasMore,
		IdentityMismatches: t.identityMismatches, CoordinateConflicts: t.coordinateConflicts, Skipped: t.skipped,
		CalendarMail: t.calendarMail,
	}, nil
}

// passBody: deltas, and the audits they ask for, go first, so the changes of messages already mirrored never wait
// behind a long re-bootstrap. The deltas then run again, so a sweep only follows a complete snapshot with every change
// since its replay start applied.
func (m *Mirror) passBody(ctx context.Context, accounts map[string]sqlite.NodeMirrorScope, t *tally) error {
	stored, err := m.store.NodeMirrorCursor(ctx, m.nodeID)
	if err != nil {
		return err
	}
	var cursor sqlite.NodeMirrorCursor
	if stored != nil {
		cursor = *stored
	} else if cursor, err = m.captureCursor(ctx); err != nil {
		return err
	}
	if cursor, err = m.applyDeltas(ctx, accounts, cursor, t); err != nil {
		return err
	}
	if err := m.audit(ctx, accounts, t); err != nil {
		return err
	}
	if err := m.retryAudits(ctx, accounts, t); err != nil {
		return err
	}
	if err := m.bootstrap(ctx, accounts, t); err != nil {
		return err
	}
	allComplete := true
	for _, scope := range sortedScopes(accounts) {
		row, err := m.store.NodeMirrorBootstrap(ctx, scope.AccountID)
		if err != nil {
			return err
		}
		if row == nil || !row.Complete {
			allComplete = false
			break
		}
	}
	if cursor.Complete != allComplete {
		updated := cursor
		updated.Complete = allComplete
		if err := m.saveCursor(ctx, updated, &cursor); err != nil {
			return err
		}
		cursor = updated
	}
	if t.hasMore {
		return nil
	}
	// The deltas are read again only after a snapshot was read in this pass: they are the changes that landed
	// while it was. With no snapshot read, the read above already brought the mirror to the Node's head, and a
	// second one was a request and a cursor write on every idle pass (MR-P4).
	if t.snapshotPages > 0 {
		t.reseeded = false
		if _, err := m.applyDeltas(ctx, accounts, cursor, t); err != nil {
			return err
		}
		if t.reseeded {
			// An account reopened after this pass's bootstrap: the next pass snapshots it, before any sweep.
			t.hasMore = true
		}
	}
	if !t.hasMore {
		// Deltas since the replay start are applied, so a message the fresh snapshot missed but that still exists
		// was re-upserted.
		if err := m.sweep(ctx, accounts, t); err != nil {
			return err
		}
	}
	return m.audit(ctx, accounts, t)
}

// refreshUnreadCounts: an account with a window holds only some of its unread mail, so its folders show the Node's
// count, and its Inbox the Node's unread conversations when the Node counts them; an account that mirrors its whole
// history counts its own rows. Best effort: a Node without the route, or a
// failed read, never fails the pass, and a failed read keeps the counts stored before.
func (m *Mirror) refreshUnreadCounts(ctx context.Context, accounts map[string]sqlite.NodeMirrorScope) {
	var windowed []sqlite.NodeMirrorScope
	for _, scope := range sortedScopes(accounts) {
		if !m.isWindowed(scope.AccountID) {
			// Cleared once: nothing stores counts for an account without a window.
			if !m.unreadCleared[scope.AccountID] {
				if _, err := m.apply(ctx, "ClearNodeMirrorUnreadCounts", sqlite.ClearNodeMirrorUnreadCountsOp{AccountID: scope.AccountID}); err == nil {
					if m.unreadCleared == nil {
						m.unreadCleared = map[string]bool{}
					}
					m.unreadCleared[scope.AccountID] = true
				}
			}
		} else {
			delete(m.unreadCleared, scope.AccountID)
			windowed = append(windowed, scope)
		}
	}
	if len(windowed) == 0 || ctx.Err() != nil {
		return
	}
	if known := m.unreadCountsSupported; known != nil && !*known && m.clock.Now().Sub(m.unreadCountsAskedAt) >= unreadCountsRecheck {
		m.unreadCountsSupported = nil
	}
	if m.unreadCountsSupported == nil {
		if supported, err := m.client.SupportsMailUnreadCounts(ctx); err == nil {
			m.unreadCountsSupported, m.unreadCountsAskedAt = &supported, m.clock.Now()
		}
	}
	if m.unreadCountsSupported == nil {
		return
	}
	var counts *mailmode.MailUnreadCounts
	if *m.unreadCountsSupported {
		value, err := m.client.MailUnreadCounts(ctx)
		switch {
		case IsKind(err, ErrorNotFound):
			no := false
			m.unreadCountsSupported = &no
		case err != nil:
			return
		default:
			counts = &value
		}
	}
	byLogical := map[string]mailmode.AccountUnreadCounts{}
	if counts != nil {
		for _, account := range counts.Accounts {
			byLogical[logicalKey(account.LogicalMailboxID)] = account
		}
	}
	for _, scope := range windowed {
		account, ok := byLogical[scope.LogicalMailboxID]
		if !ok {
			// An older Node, or an account it doesn't count: local counts.
			_, _ = m.apply(ctx, "ClearNodeMirrorUnreadCounts", sqlite.ClearNodeMirrorUnreadCountsOp{AccountID: scope.AccountID})
			continue
		}
		list := make([]sqlite.NodeMirrorUnreadCount, 0, len(account.Mailboxes))
		for _, mailbox := range account.Mailboxes {
			count := sqlite.NodeMirrorUnreadCount{MailboxPath: mailboxPathKey(mailbox.MailboxPath),
				Unread: int(min(mailbox.Unread, uint64(1<<53))), Inbox: mailbox.Inbox}
			if conversations := mailbox.UnreadConversations; conversations != nil && mailbox.Inbox {
				// The Inbox counts conversations (the scroll-past-window design, decision 5).
				value := int(min(*conversations, uint64(1<<53)))
				count.Conversations = &value
			}
			list = append(list, count)
		}
		_, _ = m.apply(ctx, "SaveNodeMirrorUnreadCounts", sqlite.SaveNodeMirrorUnreadCountsOp{Counts: list, Scope: scope,
			ReadAt: seconds(m.clock.Now())})
	}
}

func (m *Mirror) sweep(ctx context.Context, accounts map[string]sqlite.NodeMirrorScope, t *tally) error {
	for _, scope := range sortedScopes(accounts) {
		row, err := m.store.NodeMirrorBootstrap(ctx, scope.AccountID)
		if err != nil {
			return err
		}
		if row == nil || !row.Complete || !row.SweepPending {
			continue
		}
		raw, err := m.apply(ctx, "SweepUnlistedMirroredMessages", sqlite.SweepUnlistedMirroredMessagesOp{Scope: scope})
		if err != nil {
			return err
		}
		var result sqlite.SweepUnlistedMirroredMessagesResult
		if err := json.Unmarshal(raw, &result); err != nil {
			return err
		}
		t.removed += result.Removed
	}
	return nil
}

func (m *Mirror) captureCursor(ctx context.Context) (sqlite.NodeMirrorCursor, error) {
	page, err := m.client.MailDeltas(ctx, "", m.pageSize)
	if err != nil {
		return sqlite.NodeMirrorCursor{}, err
	}
	cursor := sqlite.NodeMirrorCursor{NodeID: m.nodeID, DeltaCursor: page.NextCursor, Revision: page.Revision}
	if err := m.saveCursor(ctx, cursor, nil); err != nil {
		return sqlite.NodeMirrorCursor{}, err
	}
	return cursor, nil
}

func (m *Mirror) saveCursor(ctx context.Context, cursor sqlite.NodeMirrorCursor, expected *sqlite.NodeMirrorCursor) error {
	_, err := m.apply(ctx, "SaveNodeMirrorCursor", sqlite.SaveNodeMirrorCursorOp{Cursor: cursor, Expected: expected})
	return err
}

// nodeAccounts are this Node's accounts in node mode, by logical mailbox.
func (m *Mirror) nodeAccounts(ctx context.Context) (map[string]sqlite.NodeMirrorScope, error) {
	scopes, err := m.store.NodeModeMirrorScopes(ctx)
	if err != nil {
		return nil, err
	}
	accounts := map[string]sqlite.NodeMirrorScope{}
	for _, scope := range scopes {
		if scope.NodeID == m.nodeID {
			accounts[scope.LogicalMailboxID] = scope
		}
	}
	return accounts, nil
}

func sortedScopes(accounts map[string]sqlite.NodeMirrorScope) []sqlite.NodeMirrorScope {
	list := make([]sqlite.NodeMirrorScope, 0, len(accounts))
	for _, scope := range accounts {
		list = append(list, scope)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].AccountID < list[j].AccountID })
	return list
}

// prepareBootstrapRows: reconnect after fallback happens one account at a time. A pass while an account of this
// Node is out of node mode moves the shared delta cursor past its changes, so the account is flagged before the
// pass and, back in node mode, re-seeded (a full re-snapshot with a sweep) before any delta is applied to it.
func (m *Mirror) prepareBootstrapRows(ctx context.Context, accounts map[string]sqlite.NodeMirrorScope) error {
	scopes := sortedScopes(accounts)
	mirrored := make([]string, 0, len(scopes))
	for _, scope := range accounts {
		mirrored = append(mirrored, scope.AccountID)
	}
	// Applied only when it has a row to mark: an idle pass reads that there is none instead of taking the
	// writer for an update of nothing (MR-P4). The read is of the store as it is now, so an account seeded
	// while it is still outside the mirror is marked by the next pass, as before.
	unmarked, err := m.store.NodeMirrorHasUnmarkedExcluded(ctx, m.nodeID, mirrored)
	if err != nil {
		return err
	}
	if unmarked {
		if _, err := m.apply(ctx, "MarkNodeMirrorAccountsExcluded", sqlite.MarkNodeMirrorAccountsExcludedOp{NodeID: m.nodeID, Mirrored: mirrored}); err != nil {
			return err
		}
	}
	for _, scope := range scopes {
		row, err := m.store.NodeMirrorBootstrap(ctx, scope.AccountID)
		if err != nil {
			return err
		}
		switch {
		case row == nil:
			fresh := sqlite.NodeMirrorAccountBootstrap{AccountID: scope.AccountID, NodeID: scope.NodeID,
				LogicalMailboxID: scope.LogicalMailboxID, ReconcileState: "none"}
			_, err = m.apply(ctx, "SaveNodeMirrorAccountBootstrap", sqlite.SaveNodeMirrorAccountBootstrapOp{Bootstrap: fresh, AccountExists: true})
		case bootstrapScope(*row) != scope:
			_, err = m.apply(ctx, "RebindNodeMirrorAccount", sqlite.RebindNodeMirrorAccountOp{Scope: scope, AccountExists: true})
		case row.NeedsReseed:
			_, err = m.apply(ctx, "SeedNodeMirrorAccount", sqlite.SeedNodeMirrorAccountOp{Scope: scope, AccountExists: true})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func bootstrapScope(row sqlite.NodeMirrorAccountBootstrap) sqlite.NodeMirrorScope {
	return sqlite.NodeMirrorScope{AccountID: row.AccountID, NodeID: row.NodeID, LogicalMailboxID: row.LogicalMailboxID}
}

func (m *Mirror) saveBootstrap(ctx context.Context, row sqlite.NodeMirrorAccountBootstrap) error {
	_, err := m.apply(ctx, "SaveNodeMirrorAccountBootstrap", sqlite.SaveNodeMirrorAccountBootstrapOp{Bootstrap: row, AccountExists: true})
	return err
}

// mayStillLink: whether a pass may still link a message of the account to its Node copy: its bootstrap under this
// binding hasn't reached every snapshot page that could hold it.
func mayStillLink(row *sqlite.NodeMirrorAccountBootstrap, scope sqlite.NodeMirrorScope) bool {
	if row == nil || bootstrapScope(*row) != scope {
		return true
	}
	return !row.Complete || row.SnapshotCursor != "" || row.NeedsReseed
}

func (m *Mirror) bootstrap(ctx context.Context, accounts map[string]sqlite.NodeMirrorScope, t *tally) error {
	var pending []sqlite.NodeMirrorAccountBootstrap
	var backfills []backfillJob
	now := seconds(m.clock.Now())
	for _, scope := range sortedScopes(accounts) {
		row, err := m.store.NodeMirrorBootstrap(ctx, scope.AccountID)
		if err != nil {
			return err
		}
		if row == nil {
			continue
		}
		if !mayStillLink(row, scope) {
			// A snapshot an earlier build finished recorded no window floor: estimate it, so the account's folders
			// can page their older mail (paging.go).
			if err := m.estimateWindowFloor(ctx, *row); err != nil {
				return err
			}
			// A finished bootstrap may still owe older mail: the window grew since it stopped (#105).
			if row.SnapshotRetryAt != nil && *row.SnapshotRetryAt > now {
				continue
			}
			job, ok, err := m.backfillJob(ctx, *row)
			if err != nil {
				return err
			}
			if ok {
				backfills = append(backfills, job)
			}
			continue
		}
		// An earlier build ended a windowed snapshot at the window, keeping its next cursor: it goes on from there.
		next := *row
		next.Complete = false
		// A snapshot the Node refused waits for its retry time.
		if next.SnapshotRetryAt != nil && *next.SnapshotRetryAt > now {
			continue
		}
		pending = append(pending, next)
	}
	if len(pending) == 0 && len(backfills) == 0 {
		return nil
	}
	// Only accounts the Node lists can be snapshotted; the rest wait.
	listedResult, err := m.client.MailAccounts(ctx)
	if err != nil {
		return err
	}
	listed := map[string]bool{}
	for _, account := range listedResult.Accounts {
		listed[logicalKey(account.LogicalMailboxID)] = true
	}
	pages := 0
	for _, row := range pending {
		if !listed[row.LogicalMailboxID] {
			continue
		}
		logical, err := mailmode.DecodeLogicalMailboxIDV1(row.LogicalMailboxID)
		if err != nil {
			return err
		}
		// Where the window stopped this snapshot (backfill.go): written once, by the first page it leaves mail of.
		position, err := m.backfillPosition(ctx, row)
		if err != nil {
			return err
		}
		restarted := false
	snapshot:
		for !row.Complete {
			if pages >= m.limits.MaximumPagesPerPass {
				t.hasMore = true
				return nil
			}
			if row.SnapshotCursor == "" && m.windowed {
				// A snapshot from the newest message: a position an earlier snapshot left means nothing to it.
				if err := m.store.SaveNodeMirrorBackfill(ctx, row.AccountID, nil); err != nil {
					return err
				}
				if err := m.dropPaging(ctx, row.AccountID); err != nil {
					return err
				}
				position = nil
			}
			pages++
			t.snapshotPages++
			after := row.SnapshotCursor
			page, err := m.client.MailSnapshot(ctx, mailmode.AccountSnapshotRequest{After: after,
				Limit: uint16(m.pageSize), LogicalMailboxID: logical})
			switch {
			case IsProblem(err, ProblemStaleCursor):
				if restarted {
					// Stale again: leave this account and go on with the others and the deltas.
					break snapshot
				}
				// Restart this account's snapshot; the delta cursor stays.
				restarted = true
				row.SnapshotCursor, row.Complete = "", false
				if err := m.saveBootstrap(ctx, row); err != nil {
					return err
				}
				continue
			case IsProblem(err, ProblemUnavailable):
				// The Node holds this account's snapshot back: its first import, or the import of a folder it
				// just gained, is not done (the delta page lists it as waiting). That is this account's state,
				// not a failed pass: returning it stopped the bootstrap and the deltas of every other account on
				// the Node for as long as the import took (NA-1). The account stays incomplete and the next pass
				// asks again; the others go on.
				t.skipped++
				break snapshot
			case IsKind(err, ErrorConflict):
				// The Node can't page past a message that fits no page: leave this account incomplete, retry it
				// slowly, and go on with the others and the deltas.
				t.skipped++
				retry := seconds(m.clock.Now()) + m.limits.AuditRetryDelay.Seconds()*m.clampedJitter()
				row.SnapshotRetryAt = &retry
				if err := m.saveBootstrap(ctx, row); err != nil {
					return err
				}
				break snapshot
			case err != nil:
				return err
			}
			// First bootstrap: establish the watermark, since the whole history arrives now. A re-bootstrap of an
			// account that completed before may carry mail that arrived while the device wasn't following: a
			// candidate (the store notifies only a fresh new message).
			reBootstrap := row.EverComplete
			messages := page.Messages
			var adopted []mailmode.Message
			windowFull := false
			var cutoffReached *float64
			if cutoff, ok := m.windowCutoff(row.AccountID); ok {
				messages, adopted, windowFull = splitByCutoff(messages, cutoff)
				if windowFull {
					sec := seconds(cutoff)
					cutoffReached = &sec
				}
			} else if limit, ok := m.window(row.AccountID); ok {
				listedCount, err := m.store.NodeMirrorListedCount(ctx, row.AccountID)
				if err != nil {
					return err
				}
				room := max(limit-listedCount, 0)
				windowFull = len(messages) >= room
				if room < len(messages) {
					adopted = messages[room:]
					messages = messages[:room]
				}
			}
			notification := func(message mailmode.Message) sqlite.IncomingNotificationDisposition {
				if reBootstrap {
					return candidate(message)
				}
				return sqlite.IncomingNotificationDisposition{Kind: "establishWatermark"}
			}
			listedIDs := make([]string, 0, len(page.Messages))
			for _, message := range append(append([]mailmode.Message{}, messages...), adopted...) {
				listedIDs = append(listedIDs, message.ID)
			}
			if err := m.commitPage(ctx, bootstrapScope(row), t, listedIDs, nil,
				commitGroup{messages: messages, notification: notification},
				commitGroup{messages: adopted, adoptOnly: true, notification: notification}); err != nil {
				return err
			}
			// The page's window part moves the window's floor (paging.go), which paging older mail starts from.
			if err := m.extendWindowFloor(ctx, row.AccountID, messages); err != nil {
				return err
			}
			if len(adopted) > 0 && position == nil && m.windowed {
				// The window is full part way through this page: a larger window goes on from the page's start, so
				// the mail it left is read again (what the device holds of the page is skipped).
				if position, err = m.saveBackfill(ctx, row, after, false, cutoffReached); err != nil {
					return err
				}
			}
			// The Node sets a next cursor only while pages remain. A full window ends the snapshot once no unlinked
			// message the device holds can be on a later page.
			done := page.NextCursor == ""
			if !done && windowFull {
				beyond, err := m.mayHoldUnlinkedBeyond(ctx, page, row.AccountID)
				if err != nil {
					return err
				}
				done = !beyond
			}
			if done && position == nil && m.windowed {
				// Every page was taken whole: a larger window goes on after the last one, or has nothing older.
				if position, err = m.saveBackfill(ctx, row, page.NextCursor, page.NextCursor == "", cutoffReached); err != nil {
					return err
				}
			}
			// A finished snapshot keeps no cursor.
			if done {
				row.SnapshotCursor = ""
			} else {
				row.SnapshotCursor = page.NextCursor
			}
			row.Complete = done
			row.SnapshotRetryAt = nil
			if err := m.saveBootstrap(ctx, row); err != nil {
				return err
			}
			t.bootstrapped = true
		}
	}
	for _, job := range backfills {
		if !listed[job.row.LogicalMailboxID] {
			continue
		}
		stop, err := m.backfill(ctx, job, &pages, t)
		if err != nil || stop {
			return err
		}
	}
	return nil
}

func (m *Mirror) clampedJitter() float64 { return min(max(m.jitter(), 0.5), 1) }

// candidateKind is a fresh arrival's notification disposition.
const candidateKind = "candidate"

// candidate is a fresh arrival's disposition with its provider arrival.
func candidate(message mailmode.Message) sqlite.IncomingNotificationDisposition {
	disposition := sqlite.IncomingNotificationDisposition{Kind: candidateKind}
	if at, ok := parseDate(message.ReceivedAt); ok {
		value := seconds(at)
		disposition.ProviderArrivalAt = &value
	}
	return disposition
}

// mayHoldUnlinkedBeyond: whether a later snapshot page may still hold a message the device has but the mirror
// hasn't linked: one dated at or before this page's oldest (within HeldMailDateSlack), or undated.
func (m *Mirror) mayHoldUnlinkedBeyond(ctx context.Context, page mailmode.SnapshotPage, accountID string) (bool, error) {
	var oldest *time.Time
	for _, message := range page.Messages {
		at, ok := parseDate(message.ReceivedAt)
		if !ok {
			return true, nil
		}
		if oldest == nil || at.Before(*oldest) {
			oldest = &at
		}
	}
	if oldest == nil {
		return true, nil
	}
	return m.store.NodeMirrorHasUnlinkedMessage(ctx, accountID, seconds(oldest.Add(HeldMailDateSlack)))
}

// applyDeltas applies delta pages from start; it returns the cursor it saved last.
func (m *Mirror) applyDeltas(ctx context.Context, accounts map[string]sqlite.NodeMirrorScope, start sqlite.NodeMirrorCursor, t *tally) (sqlite.NodeMirrorCursor, error) {
	cursor := start
	for pages := 0; ; pages++ {
		if pages >= m.limits.MaximumPagesPerPass {
			t.hasMore = true
			return cursor, nil
		}
		page, err := m.client.MailDeltas(ctx, cursor.DeltaCursor, m.pageSize)
		if IsProblem(err, ProblemStaleCursor) {
			return cursor, errStaleDeltaCursor
		}
		if err != nil {
			return cursor, err
		}
		if err := m.applyChanges(ctx, page.Changes, accounts, t); err != nil {
			return cursor, err
		}
		if err := m.reseed(ctx, page.ResetAccounts, accounts, t); err != nil {
			return cursor, err
		}
		// Only after every change of the page is committed.
		next := sqlite.NodeMirrorCursor{NodeID: m.nodeID, DeltaCursor: page.NextCursor, Revision: page.Revision, Complete: cursor.Complete}
		// A quiet page answers the cursor it was asked from: nothing to save.
		if next != cursor {
			if err := m.saveCursor(ctx, next, &cursor); err != nil {
				return cursor, err
			}
			cursor = next
		}
		if len(page.Changes) < m.pageSize {
			return cursor, nil
		}
	}
}

// reseed reopens the bootstrap of each account a delta page names to snapshot again (resetAccounts; issue #84, NA-1):
// an account that joined the cursor's scope, or whose folders or incarnation changed. The page left out its changes,
// so it is snapshotted again on its own, under a new generation with a sweep pending, the way a reconnect after
// fallback re-seeds one account; the delta cursor goes on for the others. It runs before the page's cursor is saved:
// a pass that stops in between reads the page again and reopens it again, which changes nothing. An account this
// device doesn't mirror is left alone: its bootstrap starts when it is added.
func (m *Mirror) reseed(ctx context.Context, reset []identity.LogicalMailboxID, accounts map[string]sqlite.NodeMirrorScope, t *tally) error {
	for _, logical := range reset {
		scope, ok := accounts[logicalKey(logical)]
		if !ok {
			continue
		}
		if _, err := m.apply(ctx, "SeedNodeMirrorAccount", sqlite.SeedNodeMirrorAccountOp{Scope: scope, AccountExists: true}); err != nil {
			return err
		}
		t.reseeded = true
	}
	return nil
}

func (m *Mirror) applyChanges(ctx context.Context, changes []mailmode.Change, accounts map[string]sqlite.NodeMirrorScope, t *tally) error {
	lastKind := map[string]map[string]string{}
	// calendar[key][id]: the Node marked an upsert of the message as carrying a calendar part (calendarFlags).
	calendar := map[string]map[string]bool{}
	order := map[string][]string{}
	states := map[string]string{}
	// whole[key][id]: a change of the message in this page is more than a change of its flags, so it is read whole.
	// A message with only flags-only upserts is re-coordinated instead (MR-P3).
	whole := map[string]map[string]bool{}
	// named[key]: the messages this page's removals name, in order. Each is re-coordinated alone. A removal that
	// names none asks for an audit of the account, as every removal used to (MR-P1).
	named := map[string][]string{}
	for _, change := range changes {
		// A change of a logical mailbox no local account mirrors is ignored.
		key := logicalKey(change.LogicalMailboxID)
		scope, ok := accounts[key]
		if !ok {
			continue
		}
		switch change.Kind {
		case "upsert", "tombstoned":
			if change.MessageID == nil {
				continue
			}
			id := *change.MessageID
			if lastKind[key] == nil {
				lastKind[key] = map[string]string{}
			}
			if _, seen := lastKind[key][id]; !seen {
				order[key] = append(order[key], id)
			}
			lastKind[key][id] = change.Kind
			if change.Kind != "upsert" || !change.FlagsOnly {
				if whole[key] == nil {
					whole[key] = map[string]bool{}
				}
				whole[key][id] = true
			}
			if change.HasCalendarPart {
				if calendar[key] == nil {
					calendar[key] = map[string]bool{}
				}
				calendar[key][id] = true
			}
		case "membership_removed", "epoch_reset", "baseline_complete":
			if change.Kind == "membership_removed" && change.MessageID != nil {
				named[key] = append(named[key], *change.MessageID)
				continue
			}
			current, ok := states[key]
			if !ok {
				row, err := m.store.NodeMirrorBootstrap(ctx, scope.AccountID)
				if err != nil {
					return err
				}
				current = "none"
				if row != nil {
					current = row.ReconcileState
				}
			}
			states[key] = reconcileState(change.Kind, current)
		}
	}
	keys := make([]string, 0, len(order))
	for key := range order {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		scope := accounts[key]
		ids, kinds := order[key], lastKind[key]
		// A re-bootstrap (re-seed, reset) still notifies fresh arrivals: only an account that never completed a
		// bootstrap establishes its watermark.
		row, err := m.store.NodeMirrorBootstrap(ctx, scope.AccountID)
		if err != nil {
			return err
		}
		fresh := row != nil && row.EverComplete
		// While the account waits for a new baseline its new epoch has no coordinates, and their absence must not
		// remove rows: nothing is re-coordinated, and a flag change is read whole as before.
		awaiting := awaitingBaseline(states, key, row)
		var upserts, tombstones, flagged, read []string
		for _, id := range ids {
			switch {
			case kinds[id] != "upsert":
				tombstones = append(tombstones, id)
			case awaiting || whole[key][id]:
				upserts, read = append(upserts, id), append(read, id)
			default:
				upserts, flagged = append(upserts, id), append(flagged, id)
			}
		}
		if len(flagged) > 0 {
			// One coordinates read for the page's flag changes, not a whole message each. A message the device
			// has not linked has nothing to set flags on: it is read whole.
			unlinked, err := m.recoordinate(ctx, flagged, scope, t)
			if err != nil {
				return err
			}
			read = append(read, unlinked...)
		}
		// Existing on the Node: a pending sweep must keep them even when their commit was skipped.
		if err := m.upsert(ctx, read, scope, fresh, true, upserts, tombstones, calendar[key], t); err != nil {
			return err
		}
	}
	removalKeys := make([]string, 0, len(named))
	for key := range named {
		removalKeys = append(removalKeys, key)
	}
	sort.Strings(removalKeys)
	for _, key := range removalKeys {
		scope := accounts[key]
		row, err := m.store.NodeMirrorBootstrap(ctx, scope.AccountID)
		if err != nil {
			return err
		}
		if awaitingBaseline(states, key, row) {
			continue
		}
		// A message this page also upserted or tombstoned is already what the Node has.
		var ids []string
		seen := map[string]bool{}
		for _, id := range named[key] {
			if _, handled := lastKind[key][id]; !handled && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			continue
		}
		if err := m.reconcileLinks(ctx, ids, scope, t); err != nil {
			return err
		}
	}
	stateKeys := make([]string, 0, len(states))
	for key := range states {
		stateKeys = append(stateKeys, key)
	}
	sort.Strings(stateKeys)
	for _, key := range stateKeys {
		scope := accounts[key]
		row, err := m.store.NodeMirrorBootstrap(ctx, scope.AccountID)
		if err != nil {
			return err
		}
		if row == nil || row.ReconcileState == states[key] {
			continue
		}
		next := *row
		next.ReconcileState = states[key]
		if err := m.saveBootstrap(ctx, next); err != nil {
			return err
		}
	}
	return nil
}

// awaitingBaseline reports whether the account of key waits for a new baseline: by this page's own changes when it
// has any that say, else by its stored state.
func awaitingBaseline(states map[string]string, key string, row *sqlite.NodeMirrorAccountBootstrap) bool {
	if state, ok := states[key]; ok {
		return state == "awaiting_baseline"
	}
	return row != nil && row.ReconcileState == "awaiting_baseline"
}

// reconcileState: membership_removed and epoch_reset name no message. A removal asks for an audit of the account's
// links; an epoch reset defers it until the new baseline completes (until then the new epoch has no coordinates and
// omission must not remove rows).
func reconcileState(kind, current string) string {
	switch kind {
	case "epoch_reset":
		return "awaiting_baseline"
	case "baseline_complete":
		if current == "awaiting_baseline" {
			return "audit"
		}
		return current
	case "membership_removed":
		if current == "awaiting_baseline" {
			return current
		}
		return "audit"
	}
	return current
}

// upsert fetches each message and commits them, with listed marked listed and tombstones removed, as one page.
// applyWindow false: search hits, mirrored whatever their age and never notifying. calendar names the messages the
// Node marked as carrying a calendar part.
func (m *Mirror) upsert(ctx context.Context, ids []string, scope sqlite.NodeMirrorScope, fresh, applyWindow bool,
	listed, tombstones []string, calendar map[string]bool, t *tally) error {
	messages := []mailmode.Message{}
	var unreadable []string
	for _, id := range ids {
		message, err := m.client.MailMessage(ctx, id, scope.LogicalMailboxID)
		if IsKind(err, ErrorNotFound) || IsKind(err, ErrorConflict) {
			// Gone, not addressable or not representable right now; a later change says which.
			t.skipped++
			continue
		}
		if IsKind(err, ErrorInvalidResponse) || IsProblem(err, ProblemInvalidRequest) {
			// One message this device can't read (a field a newer Node added, a record it refuses). It is that
			// message's failure, as hydration treats it: returning it stopped the pass before the cursor was
			// saved, the same page failed on every pass, and every account of the Node stopped mirroring (MR-6).
			// The message is skipped and, when the device holds it, re-read at the audit retry.
			t.skipped++
			unreadable = append(unreadable, id)
			continue
		}
		if err != nil {
			return err
		}
		messages = append(messages, message)
	}
	if err := m.scheduleAuditRetry(ctx, scope, unreadable); err != nil {
		return err
	}
	var notification func(mailmode.Message) sqlite.IncomingNotificationDisposition
	if !applyWindow {
		// A search hit is old mail the user looked for, not an arrival.
		notification = func(mailmode.Message) sqlite.IncomingNotificationDisposition {
			return sqlite.IncomingNotificationDisposition{Kind: "ineligible"}
		}
	} else {
		var err error
		if messages, err = m.withinWindow(ctx, messages, scope); err != nil {
			return err
		}
		// Only a fresh arrival after the account's bootstrap may notify; the store lets only an INBOX membership of
		// a new message do so.
		notification = func(message mailmode.Message) sqlite.IncomingNotificationDisposition {
			if fresh {
				return candidate(message)
			}
			return sqlite.IncomingNotificationDisposition{Kind: "establishWatermark"}
		}
	}
	return m.commitPage(ctx, scope, t, listed, tombstones, commitGroup{messages: messages, notification: notification, arrivals: fresh && applyWindow, calendar: calendar})
}

// withinWindow: a change never pulls in a message older than a full window. Messages already mirrored always
// update.
func (m *Mirror) withinWindow(ctx context.Context, messages []mailmode.Message, scope sqlite.NodeMirrorScope) ([]mailmode.Message, error) {
	if len(messages) == 0 {
		return messages, nil
	}
	if cutoff, ok := m.windowCutoff(scope.AccountID); ok {
		kept := []mailmode.Message{}
		for _, message := range messages {
			linked, err := m.store.NodeMirrorLinkedMessage(ctx, scope.AccountID, message.ID)
			if err != nil {
				return nil, err
			}
			if linked != "" {
				kept = append(kept, message)
				continue
			}
			if at, ok := messageWindowTime(message); !ok || !at.Before(cutoff) {
				kept = append(kept, message)
			}
		}
		return kept, nil
	}
	limit, ok := m.window(scope.AccountID)
	if !ok {
		return messages, nil
	}
	count, floor, err := m.store.NodeMirrorWindow(ctx, scope.AccountID)
	if err != nil {
		return nil, err
	}
	if count < limit || floor == nil {
		return messages, nil
	}
	kept := []mailmode.Message{}
	for _, message := range messages {
		linked, err := m.store.NodeMirrorLinkedMessage(ctx, scope.AccountID, message.ID)
		if err != nil {
			return nil, err
		}
		if linked != "" {
			kept = append(kept, message)
			continue
		}
		var sent *time.Time
		if message.SentAt != nil {
			if at, ok := parseDate(*message.SentAt); ok {
				sent = &at
			}
		}
		if sent == nil || seconds(*sent) >= *floor {
			kept = append(kept, message)
		}
	}
	return kept, nil
}

// auditRetryOp schedules the audit retry of Node messages a pass could not apply; it only reaches messages the device
// already holds (their links).
func (m *Mirror) auditRetryOp(scope sqlite.NodeMirrorScope, nodeMessageIDs []string) sqlite.ScheduleMirrorAuditRetryOp {
	return sqlite.ScheduleMirrorAuditRetryOp{AccountID: scope.AccountID, NodeMessageIDs: nodeMessageIDs,
		At: seconds(m.clock.Now()) + m.limits.AuditRetryDelay.Seconds()*m.clampedJitter()}
}

func (m *Mirror) scheduleAuditRetry(ctx context.Context, scope sqlite.NodeMirrorScope, nodeMessageIDs []string) error {
	if len(nodeMessageIDs) == 0 {
		return nil
	}
	_, err := m.apply(ctx, "ScheduleMirrorAuditRetry", m.auditRetryOp(scope, nodeMessageIDs))
	return err
}

// commitGroup is messages to commit with one notification rule; adoptOnly commits only messages that resolve to a
// message the device already holds in the account.
type commitGroup struct {
	messages     []mailmode.Message
	adoptOnly    bool
	notification func(mailmode.Message) sqlite.IncomingNotificationDisposition
	// arrivals: a delta's changes, whose fresh new messages are new mail (CalendarMail); a snapshot page's never are.
	arrivals bool
	// calendar: Node message IDs the delta page marked hasCalendarPart (nil from a Node that doesn't mark them).
	calendar map[string]bool
}

// commitPage resolves coordinates for every group's messages and commits the page in one transaction
// (ApplyMirrorPage): each message's CommitMirroredMessage, then listed marked listed, then each tombstone's removal.
// A commit the store refuses for its identity alone is counted and left out; the rest commit. Any other refusal
// stops the pass (refusedOp).
func (m *Mirror) commitPage(ctx context.Context, scope sqlite.NodeMirrorScope, t *tally, listed, tombstones []string, groups ...commitGroup) error {
	return m.commitPageWith(ctx, sqlite.MirrorPageOptions{}, scope, t, listed, tombstones, groups...)
}

// commitPageWith is commitPage with the page's options (its clock is the mirror's).
func (m *Mirror) commitPageWith(ctx context.Context, options sqlite.MirrorPageOptions, scope sqlite.NodeMirrorScope, t *tally,
	listed, tombstones []string, groups ...commitGroup) error {
	var ops []json.RawMessage
	type opKind int
	const (
		commitOp opKind = iota
		otherOp
		removeOp
	)
	var kinds []opKind
	// calendar[i]: ops[i] commits a fresh arrival with a calendar part (its local message ID; "" otherwise).
	var calendar []string
	// retries: Node messages whose coordinates still conflicted, re-read at the audit retry.
	var retries []string
	for _, group := range groups {
		if len(group.messages) == 0 {
			continue
		}
		// Each group reads its coordinates as Swift's commit(_:) call did (one read per call).
		ids := make([]string, 0, len(group.messages))
		for _, message := range group.messages {
			ids = append(ids, message.ID)
		}
		records, conflicted, err := m.coordinates(ctx, ids, t)
		if err != nil {
			return err
		}
		for _, message := range group.messages {
			record, ok := records[message.ID]
			if !ok {
				if !conflicted[message.ID] {
					t.skipped++
				} else {
					// The cursor moves past this change: without a retry it was lost until the message changed
					// again (MR-6). The audit's own conflicts already get one (reconcileLinks).
					retries = append(retries, message.ID)
				}
				continue
			}
			list := memberships(record, scope)
			if len(list) == 0 {
				t.skipped++
				continue
			}
			target, kept, ok, err := m.resolveTarget(ctx, record, scope, list, t)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			if group.adoptOnly {
				account, err := m.store.MessageAccount(ctx, target)
				if err != nil {
					return err
				}
				if account != scope.AccountID {
					continue
				}
			}
			c := mapContent(message, target, record.RFCMessageID, kept)
			// The Node's key, computed at ingest from every header it stored (the conversation-state design, D7).
			c.message.ConversationKey = message.ConversationKey
			notification := group.notification(message)
			op := sqlite.CommitMirroredMessageOp{Message: c.message, Metadata: c.metadata, Scope: scope, NodeMessageID: message.ID,
				Memberships: kept, Notification: notification, PreserveExistingBodies: c.preserveExistingBodies,
				Hydration: c.hydration, NodeAttachmentIDs: c.attachmentIDs, ListUnsubscribe: c.listUnsubscribe}
			if c.providerThreadID != "" {
				thread := c.providerThreadID
				op.ProviderThreadID = &thread
			}
			if m.observe != nil {
				m.observe(Commit{NodeMessageID: message.ID, Notification: notification, Hydration: c.hydration,
					ThreadID: c.providerThreadID, InReplyTo: c.message.InReplyTo, References: c.message.References})
			}
			raw, err := sqlite.MirrorOp("CommitMirroredMessage", op)
			if err != nil {
				return err
			}
			ops = append(ops, raw)
			kinds = append(kinds, commitOp)
			arrival := ""
			if group.arrivals && notification.Kind == candidateKind && (group.calendar[message.ID] || hasCalendarPart(message)) {
				arrival = c.message.ID
			}
			calendar = append(calendar, arrival)
		}
	}
	if len(listed) > 0 {
		raw, err := sqlite.MirrorOp("MarkNodeMirrorLinksListed", sqlite.MarkNodeMirrorLinksListedOp{AccountID: scope.AccountID, NodeMessageIDs: listed})
		if err != nil {
			return err
		}
		ops = append(ops, raw)
		kinds = append(kinds, otherOp)
		calendar = append(calendar, "")
	}
	if len(retries) > 0 {
		raw, err := sqlite.MirrorOp("ScheduleMirrorAuditRetry", m.auditRetryOp(scope, retries))
		if err != nil {
			return err
		}
		ops = append(ops, raw)
		kinds = append(kinds, otherOp)
		calendar = append(calendar, "")
	}
	for _, id := range tombstones {
		raw, err := sqlite.MirrorOp("RemoveMirroredMessage", sqlite.RemoveMirroredMessageOp{NodeMessageID: id, Scope: scope})
		if err != nil {
			return err
		}
		ops = append(ops, raw)
		kinds = append(kinds, removeOp)
		calendar = append(calendar, "")
	}
	if len(ops) == 0 {
		return nil
	}
	options.Now = m.clock.Now
	outcomes, err := m.applyPage(ctx, ops, options)
	if err != nil {
		return err
	}
	for index, outcome := range outcomes {
		switch kinds[index] {
		case commitOp:
			if outcome.Err != nil {
				// A key changed hands since it was verified: never overwrite; a later pass retries it. Any other
				// refusal stops the pass.
				if err := t.refusedOp(outcome.Err); err != nil {
					return err
				}
				continue
			}
			t.committed++
			if calendar[index] != "" {
				var result sqlite.CommitMirroredMessageResult
				if err := json.Unmarshal(outcome.Result, &result); err != nil {
					return err
				}
				// Only mail the store inserted is new: a re-commit (a flag change, a move) of a message it holds isn't.
				if result.InsertedCanonicalMessage {
					t.calendarMail = append(t.calendarMail, CalendarMail{AccountID: scope.AccountID, MessageID: calendar[index]})
				}
			}
		case removeOp:
			var result sqlite.BoolResult
			if err := json.Unmarshal(outcome.Result, &result); err != nil {
				return err
			}
			if result.Value {
				t.removed++
			}
		}
	}
	return nil
}

// resolveTarget is the local message a Node message resolves to and the memberships it may take. A key holding a
// message with another RFC Message-ID skips the whole record. Otherwise the linked message wins, then the message
// already at one of its keys (the lowest), then direct sync's computed ID; a key held by a different local message
// is left to it.
func (m *Mirror) resolveTarget(ctx context.Context, record mailmode.MirrorCoordinate, scope sqlite.NodeMirrorScope,
	list []sqlite.MirroredMembership, t *tally) (string, []sqlite.MirroredMembership, bool, error) {
	existing := map[sqlite.StableMessageKey]string{}
	for _, membership := range list {
		id, err := m.store.VerifyStableMessageKey(ctx, membership.Key, record.RFCMessageID)
		if reason, ok := sqlite.AsRefusal(err); ok && reason == sqlite.RefusalMessageIdentityMismatch {
			t.identityMismatches++
			return "", nil, false, nil
		}
		if err != nil {
			return "", nil, false, err
		}
		if id != "" {
			existing[membership.Key] = id
		}
	}
	target, err := m.store.NodeMirrorLinkedMessage(ctx, scope.AccountID, record.MessageID)
	if err != nil {
		return "", nil, false, err
	}
	if target == "" {
		sorted := append([]sqlite.MirroredMembership{}, list...)
		sort.SliceStable(sorted, func(i, j int) bool { return keyLess(sorted[i].Key, sorted[j].Key) })
		for _, membership := range sorted {
			if id, ok := existing[membership.Key]; ok {
				target = id
				break
			}
		}
	}
	if target == "" {
		target = computedMessageID(scope.AccountID, record.RFCMessageID, list)
	}
	if target == "" {
		return "", nil, false, nil
	}
	kept := []sqlite.MirroredMembership{}
	for _, membership := range list {
		if id, ok := existing[membership.Key]; !ok || id == target {
			kept = append(kept, membership)
		}
	}
	if len(kept) == 0 {
		t.identityMismatches++
		return "", nil, false, nil
	}
	return target, kept, true, nil
}

// coordinates reads coordinates in batches of up to CoordinateBatch, halving on conflict. An ID that still
// conflicts alone is skipped, counted and retried on a later pass.
func (m *Mirror) coordinates(ctx context.Context, ids []string, t *tally) (map[string]mailmode.MirrorCoordinate, map[string]bool, error) {
	seen := map[string]bool{}
	unique := []string{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	sort.Slice(unique, func(i, j int) bool { return bytes.Compare([]byte(unique[i]), []byte(unique[j])) < 0 })
	var batches [][]string
	for start := 0; start < len(unique); start += m.limits.CoordinateBatch {
		batches = append(batches, unique[start:min(start+m.limits.CoordinateBatch, len(unique))])
	}
	records := map[string]mailmode.MirrorCoordinate{}
	conflicted := map[string]bool{}
	for len(batches) > 0 {
		batch := batches[0]
		batches = batches[1:]
		result, err := m.client.MirrorCoordinates(ctx, batch)
		if IsKind(err, ErrorConflict) {
			if len(batch) == 1 {
				t.coordinateConflicts++
				conflicted[batch[0]] = true
			} else {
				middle := len(batch) / 2
				batches = append([][]string{batch[:middle], batch[middle:]}, batches...)
			}
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		requested := map[string]bool{}
		for _, id := range batch {
			requested[id] = true
		}
		for _, record := range result.Records {
			if requested[record.MessageID] {
				records[record.MessageID] = record
			}
		}
	}
	return records, conflicted, nil
}

// audit re-coordinates the linked messages of accounts whose removals or completed epoch baseline asked for it. A
// linked message the Node no longer lists with a membership in the account was removed there.
func (m *Mirror) audit(ctx context.Context, accounts map[string]sqlite.NodeMirrorScope, t *tally) error {
	for _, scope := range sortedScopes(accounts) {
		row, err := m.store.NodeMirrorBootstrap(ctx, scope.AccountID)
		if err != nil {
			return err
		}
		if row == nil || row.ReconcileState != "audit" {
			continue
		}
		after := ""
		for {
			ids, err := m.store.MirroredNodeMessageIDs(ctx, scope.AccountID, after, m.limits.CoordinateBatch)
			if err != nil {
				return err
			}
			if len(ids) == 0 {
				break
			}
			if err := m.reconcileLinks(ctx, ids, scope, t); err != nil {
				return err
			}
			after = ids[len(ids)-1]
		}
		// IDs that still conflict were scheduled for a slow retry; the audit itself is done.
		current, err := m.store.NodeMirrorBootstrap(ctx, scope.AccountID)
		if err != nil {
			return err
		}
		if current == nil || current.ReconcileState != "audit" {
			continue
		}
		next := *current
		next.ReconcileState = "none"
		if err := m.saveBootstrap(ctx, next); err != nil {
			return err
		}
	}
	return nil
}

// retryAudits re-coordinates links an earlier audit couldn't resolve, once their retry time passed.
func (m *Mirror) retryAudits(ctx context.Context, accounts map[string]sqlite.NodeMirrorScope, t *tally) error {
	for _, scope := range sortedScopes(accounts) {
		row, err := m.store.NodeMirrorBootstrap(ctx, scope.AccountID)
		if err != nil {
			return err
		}
		if row == nil || row.ReconcileState == "awaiting_baseline" {
			continue
		}
		due, err := m.store.DueMirrorAuditRetries(ctx, scope.AccountID, seconds(m.clock.Now()), m.limits.CoordinateBatch)
		if err != nil {
			return err
		}
		if len(due) > 0 {
			if err := m.reconcileLinks(ctx, due, scope, t); err != nil {
				return err
			}
		}
	}
	return nil
}

// reconcileLinks re-coordinates linked messages: memberships are synced, and a message without a membership in the
// account is removed. An ID that still conflicts is retried after AuditRetryDelay (jittered).
func (m *Mirror) reconcileLinks(ctx context.Context, ids []string, scope sqlite.NodeMirrorScope, t *tally) error {
	_, err := m.recoordinate(ctx, ids, scope, t)
	return err
}

// recoordinate is reconcileLinks that also says which of ids the device has not linked: a message whose
// memberships the Node gave and the device holds no copy of.
func (m *Mirror) recoordinate(ctx context.Context, ids []string, scope sqlite.NodeMirrorScope, t *tally) ([]string, error) {
	var unlinked []string
	records, conflicted, err := m.coordinates(ctx, ids, t)
	if err != nil {
		return nil, err
	}
	var ops []json.RawMessage
	var removes []bool
	// synced[index] is the message whose memberships ops[index] sets; empty for any other op.
	var synced []string
	for _, id := range ids {
		if conflicted[id] {
			continue
		}
		var list []sqlite.MirroredMembership
		if record, ok := records[id]; ok {
			list = memberships(record, scope)
		}
		var raw json.RawMessage
		if len(list) == 0 {
			raw, err = sqlite.MirrorOp("RemoveMirroredMessage", sqlite.RemoveMirroredMessageOp{NodeMessageID: id, Scope: scope})
		} else {
			raw, err = sqlite.MirrorOp("SyncMirroredMemberships", sqlite.SyncMirroredMembershipsOp{Scope: scope, NodeMessageID: id, Memberships: list})
		}
		if err != nil {
			return nil, err
		}
		ops = append(ops, raw)
		removes = append(removes, len(list) == 0)
		if len(list) == 0 {
			synced = append(synced, "")
		} else {
			synced = append(synced, id)
		}
	}
	var retry []string
	for _, id := range ids {
		if conflicted[id] {
			retry = append(retry, id)
		}
	}
	if len(retry) > 0 {
		raw, err := sqlite.MirrorOp("ScheduleMirrorAuditRetry", m.auditRetryOp(scope, retry))
		if err != nil {
			return nil, err
		}
		ops = append(ops, raw)
		removes = append(removes, false)
		synced = append(synced, "")
	}
	if len(ops) == 0 {
		return nil, nil
	}
	outcomes, err := m.applyPage(ctx, ops, sqlite.MirrorPageOptions{Now: m.clock.Now})
	if err != nil {
		return nil, err
	}
	for index, outcome := range outcomes {
		if outcome.Err != nil {
			if err := t.refusedOp(outcome.Err); err != nil {
				return nil, err
			}
			continue
		}
		if !removes[index] && synced[index] == "" {
			continue
		}
		var result sqlite.BoolResult
		if err := json.Unmarshal(outcome.Result, &result); err != nil {
			return nil, err
		}
		switch {
		case removes[index] && result.Value:
			t.removed++
		case synced[index] != "" && !result.Value:
			unlinked = append(unlinked, synced[index])
		}
	}
	return unlinked, nil
}

// MARK: - Hydration

func (m *Mirror) hydrate(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	if err := m.store.RequireNodeMirrorSchema(ctx); err != nil {
		return 0, err
	}
	accounts, err := m.nodeAccounts(ctx)
	if err != nil {
		return 0, err
	}
	remaining, hydrated := limit, 0
	for _, scope := range sortedScopes(accounts) {
		if remaining <= 0 {
			break
		}
		items, err := m.store.PendingMirrorHydration(ctx, scope.AccountID, remaining, seconds(m.clock.Now()))
		if err != nil {
			return hydrated, err
		}
		for _, item := range items {
			remaining--
			op, err := m.hydrateOne(ctx, item, scope)
			if err != nil && isMessageLevelFailure(err) {
				_, err = m.apply(ctx, "FailMirrorHydration", sqlite.FailMirrorHydrationOp{MessageID: item.MessageID, Scope: scope,
					Now: seconds(m.clock.Now()), Jitter: m.jitter()})
				if err != nil {
					return hydrated, err
				}
				continue
			}
			if err != nil {
				return hydrated, err
			}
			if m.applied != nil {
				m.applied("CompleteMirrorHydration")
			}
			// Typed, not through the op's JSON: the attachment bytes are handed over as they are (MR-P2).
			if err := m.store.CompleteMirrorHydration(ctx, op, m.clock.Now); err != nil {
				if isMessageLevelFailure(err) {
					if _, err := m.apply(ctx, "FailMirrorHydration", sqlite.FailMirrorHydrationOp{MessageID: item.MessageID, Scope: scope,
						Now: seconds(m.clock.Now()), Jitter: m.jitter()}); err != nil {
						return hydrated, err
					}
					continue
				}
				return hydrated, err
			}
			hydrated++
		}
	}
	return hydrated, nil
}

func (m *Mirror) hydrateOne(ctx context.Context, item sqlite.NodeMirrorHydrationItem, scope sqlite.NodeMirrorScope) (sqlite.CompleteMirrorHydrationOp, error) {
	message, err := m.client.MailMessage(ctx, item.NodeMessageID, scope.LogicalMailboxID)
	if err != nil {
		return sqlite.CompleteMirrorHydrationOp{}, err
	}
	attachments, err := m.download(ctx, message.Attachments, scope.LogicalMailboxID)
	if err != nil {
		return sqlite.CompleteMirrorHydrationOp{}, err
	}
	op := sqlite.CompleteMirrorHydrationOp{MessageID: item.MessageID, Scope: scope, Attachments: attachments}
	if message.TextBody.State == mailmode.BodyComplete {
		op.TextBody = message.TextBody.Value
	}
	if message.HTMLBody.State == mailmode.BodyComplete {
		op.HTMLBody = message.HTMLBody.Value
	}
	return op, nil
}

// download fetches payloads within the per-attachment and aggregate bounds; an attachment beyond them keeps only its
// metadata and is fetched on demand.
func (m *Mirror) download(ctx context.Context, attachments []mailmode.Attachment, logical string) ([]sqlite.MirrorHydrationAttachment, error) {
	payloads := []sqlite.MirrorHydrationAttachment{}
	total := 0
	for index, attachment := range attachments {
		if index >= m.limits.AttachmentCount {
			break
		}
		size, err := strconv.Atoi(attachment.Size)
		if err != nil || size > m.limits.AttachmentBytes || size > m.limits.AggregateAttachmentBytes-total {
			continue
		}
		// A listing's size is what the provider declared; the download states the size of the bytes it sends, so
		// it is read up to the bounds left and checked against what the answer declared.
		left := int64(min(m.limits.AttachmentBytes, m.limits.AggregateAttachmentBytes-total))
		// Sized for what the listing declared (within the bounds checked above): a buffer left to grow copied
		// the payload again at each doubling and ended up to twice its size (MR-P2).
		var data bytes.Buffer
		data.Grow(size)
		written, declared, err := m.client.MailAttachment(ctx, attachment.ID, logical, &data, left)
		if err != nil {
			if errors.Is(err, ErrAttachmentOverLimit) {
				// The download states (or, without a length, sends) more than the bounds left: metadata only, as
				// Swift's download skips an attachment whose stated size is past its bounds. The message still
				// hydrates; the attachment is fetched on demand.
				continue
			}
			if IsKind(err, ErrorTransportAfterDispatch) && ctx.Err() == nil {
				// The Node answered and the bytes stopped part way: a stalled or too slow download. The same
				// again: metadata only, fetched on demand. Returning the error failed the whole hydration run on
				// every cycle, with this message first in line each time (MR-5). A Node that can't be reached at
				// all fails before dispatch and still ends the run.
				continue
			}
			return nil, err
		}
		expected := int64(size)
		if declared >= 0 {
			expected = declared
		}
		if written != expected {
			return nil, invalidResponse(fmt.Errorf("attachment %d of %d bytes", written, expected))
		}
		total += int(written)
		sum := sha256.Sum256(data.Bytes())
		var mime *string
		if value := device.CanonicalMIMEType(attachment.MIME); value != "" {
			mime = &value
		}
		payloads = append(payloads, sqlite.MirrorHydrationAttachment{PartPath: strconv.Itoa(index + 1),
			Filename: device.SafeDisplayFilename(attachment.Filename), MIMEType: mime, ByteCount: int(written),
			SHA256: hex.EncodeToString(sum[:]), Data: data.Bytes()})
	}
	return payloads, nil
}

// isMessageLevelFailure: failures of one message a later pass retries without stopping the others. Transport,
// admission and store errors stop the pass, and so does an answer that asks for a newer app (IsUpdateRequired).
func isMessageLevelFailure(err error) bool {
	if IsUpdateRequired(err) {
		return false
	}
	if IsKind(err, ErrorNotFound) || IsKind(err, ErrorInvalidResponse) || IsKind(err, ErrorConflict) || IsProblem(err, ProblemInvalidRequest) {
		return true
	}
	reason, ok := sqlite.AsRefusal(err)
	return ok && reason == sqlite.RefusalInvalidMirrorPayload
}

// MARK: - Search hits

func (m *Mirror) mirrorHits(ctx context.Context, nodeMessageIDs []string, accountID string) (map[string]string, error) {
	if err := m.store.RequireNodeMirrorSchema(ctx); err != nil {
		return nil, err
	}
	accounts, err := m.nodeAccounts(ctx)
	if err != nil {
		return nil, err
	}
	var scope *sqlite.NodeMirrorScope
	for _, candidate := range accounts {
		if candidate.AccountID == accountID {
			value := candidate
			scope = &value
		}
	}
	mapped := map[string]string{}
	if scope == nil {
		return mapped, nil
	}
	seen := map[string]bool{}
	var ids, missing []string
	for _, id := range nodeMessageIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
		linked, err := m.store.NodeMirrorLinkedMessage(ctx, accountID, id)
		if err != nil {
			return nil, err
		}
		if linked == "" {
			missing = append(missing, id)
		}
	}
	var t tally
	if err := m.upsert(ctx, missing, *scope, false, false, nil, nil, nil, &t); err != nil {
		return nil, err
	}
	var listed []string
	for _, id := range ids {
		linked, err := m.store.NodeMirrorLinkedMessage(ctx, accountID, id)
		if err != nil {
			return nil, err
		}
		if linked != "" {
			mapped[id] = linked
		}
	}
	for _, id := range missing {
		if mapped[id] != "" {
			listed = append(listed, id)
		}
	}
	// Existing on the Node: a pending sweep must keep the ones just mirrored.
	if _, err := m.apply(ctx, "MarkNodeMirrorLinksListed", sqlite.MarkNodeMirrorLinksListedOp{AccountID: accountID, NodeMessageIDs: nonNil(listed)}); err != nil {
		return nil, err
	}
	return mapped, nil
}

func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

// apply runs one op in its own transaction (Swift's one writer call per transaction).
func (m *Mirror) apply(ctx context.Context, kind string, op any) (json.RawMessage, error) {
	raw, err := sqlite.MirrorOp(kind, op)
	if err != nil {
		return nil, err
	}
	if m.applied != nil {
		m.applied(kind)
	}
	results, err := m.store.ApplyOps(ctx, sqlite.FamilyMirror, []json.RawMessage{raw}, m.clock.Now)
	if err != nil {
		return nil, err
	}
	return results[0], nil
}
