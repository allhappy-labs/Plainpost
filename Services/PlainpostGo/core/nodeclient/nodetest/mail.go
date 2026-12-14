package nodetest

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/convkey"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The README's logical mailboxes: A (32 × 0x11), B (32 × 0x22) and foreign (32 × 0x33).
var (
	AccountA       = logical(0x11)
	AccountB       = logical(0x22)
	ForeignAccount = logical(0x33)
)

func logical(fill byte) identity.LogicalMailboxID {
	id, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{fill}, 32))
	return id
}

// CursorReserveBytes is what the Node reserves in a page for its continuation cursor.
const CursorReserveBytes = 4

// Membership is one mirror coordinate of a message.
type Membership struct {
	Logical     identity.LogicalMailboxID
	Path        string
	UIDValidity uint32
	UID         uint32
	Flags       []string
}

// StoredAttachment is an attachment's metadata and bytes.
type StoredAttachment struct {
	Metadata Attachment
	Bytes    []byte
}

// MessageSpec is AddMessage's input (the Swift fake's addMessage arguments). Zero values take the Swift
// defaults: account A, subject "Hello", sender@example.test, the Node clock's now, "Body text",
// published, thread "t-<id>".
type MessageSpec struct {
	ID           string
	RFCMessageID *string
	Memberships  []Membership // Logical defaults to the message's account
	Logical      *identity.LogicalMailboxID
	Subject      string
	From         string
	ReceivedAt   time.Time
	// SentAt is the message's Date (sentAt); nil: its arrival (ReceivedAt).
	SentAt *time.Time
	Text   string
	HTML   *string
	// OmitBodiesInPages: snapshot and delta pages omit the bodies; the message route returns them.
	OmitBodiesInPages  bool
	Attachments        []StoredAttachment
	ForeignMemberships []Membership
	Unpublished        bool
	InReplyTo          string
	References         []string
	ThreadID           string
	// CalendarPart: the message has a calendar part the Node recorded (an inline text/calendar leaf needs no
	// attachment); a delta read with calendarFlags marks its upserts hasCalendarPart.
	CalendarPart bool
	// ConversationKey is the key the Node sends (node_messages.conversation_key); "" computes it as the Node does
	// at ingest, from the message's headers (NodeConversationKey).
	ConversationKey string
}

// NodeAccountID is the account the scripted Node keys a local conversation key with (its node_messages.account_id).
const NodeAccountID = "00112233-4455-6677-8899-aabbccddeeff"

// NodeConversationKey is the key the Node computes at ingest from a message's own headers (conversation-key-v1):
// Message-ID, In-Reply-To, References, the Date (sentAt), the first From and the subject; a local key hashes the
// Node's account and the Node message ID.
func NodeConversationKey(rfcMessageID *string, message Message) string {
	m := convkey.Message{InReplyTo: message.InReplyTo, References: message.References, Subject: message.Subject,
		AccountID: NodeAccountID, ProviderStableID: message.ID}
	if rfcMessageID != nil {
		m.MessageID = *rfcMessageID
	}
	if message.SentAt != nil {
		if at, err := time.Parse(time.RFC3339, *message.SentAt); err == nil {
			m.Date = at
		}
	}
	if len(message.From) > 0 {
		m.From = message.From[0].Mailbox
	}
	key, err := convkey.Key(m)
	if err != nil {
		panic(err) // a scripted message always has a Node message ID
	}
	return key
}

type storedMessage struct {
	message           Message
	logical           identity.LogicalMailboxID
	rfcMessageID      *string
	memberships       []Membership
	attachments       []StoredAttachment
	omitBodiesInPages bool
	coordinatesHidden bool
	unfittable        bool
	calendarPart      bool
}

type sequencedChange struct {
	sequence int
	change   changeWire
}

type mailState struct {
	mu       sync.Mutex
	messages map[string]*storedMessage
	changes  []sequencedChange
	sequence int
	listed   []identity.LogicalMailboxID
	// removed and unavailable are the accounts the catalog names without describing.
	removed, unavailable []identity.LogicalMailboxID
	heads                map[identity.LogicalMailboxID]int
	listingEpochs        map[identity.LogicalMailboxID]uint64
	staleDelta           int
	staleDeltaAt         map[int]bool
	// resets are the accounts a delta read from before their sequence names in resetAccounts (#84): their changes
	// up to it are left out, as the Node leaves out an account whose scope changed since the cursor. Like the Node,
	// a read from the same cursor names them again.
	resets    []accountReset
	staleHeld int
	// cursorLimits is the limits each delta cursor this Node answered was minted with: like the Node, a cursor
	// read with another limit is stale (internal/node/clientapi binds every delta cursor to its limit).
	cursorLimits    map[string]map[uint16]bool
	continuedDeltas int
	staleSnapshot   int
	staleByAccount  map[identity.LogicalMailboxID]int
	byteBudget      *int
	served          []string
	snapshotCalls   int
	conflicting     map[string]bool
	// cutAttachments are the attachment IDs whose download ends part way (CutAttachment).
	cutAttachments map[string]bool
	servesMailMode bool
	hosted         *HostedStatus
	deltaWait      bool
	refusesWait    bool
	// deltaCalendar lists mail_deltas_calendar.v1 and honors calendarFlags; calendarRequests counts the delta
	// reads that asked for them.
	deltaCalendar    bool
	calendarRequests int
	held             int
	maxHeld          int
	waitRequests     int
	unreadCounts     *UnreadCounts
	unreadFailures   int
	// mailboxPages lists mail_mailbox_pages.v1 and serves POST /v1/mail/mailbox-page (mailbox_page.go).
	mailboxPages     bool
	mailboxPageCalls int
	// viewPages lists mail_view_pages.v1 and serves POST /v1/mail/view-page (view_page.go).
	viewPages       bool
	viewPageCalls   int
	changed         chan struct{}
	onSnapshot      func(call int)
	afterSnapshot   func(identity.LogicalMailboxID, string)
	onStaleSnapshot func(identity.LogicalMailboxID, int)
	// P6-sw's switcher tests: extra features, per-account listing details.
	features []string
	listings map[identity.LogicalMailboxID]AccountListing
}

// AccountListing is how /v1/mail/accounts lists one account (zero fields keep the defaults: user<n>@example.test,
// gmail, ready).
type AccountListing struct {
	ProviderIdentity string
	ProviderKind     string
	State            string
	// UnownedDrafts lists the Drafts folder without its logical mailbox (null): a catalog the wire reads and the
	// switcher's admission refuses.
	UnownedDrafts bool
}

// SetFeatures adds features /v1/capabilities lists (snooze.v1 for the switcher's hand-off).
func (n *Node) SetFeatures(features ...string) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.features = append([]string(nil), features...)
}

// SetAccountListing sets how /v1/mail/accounts lists logical.
func (n *Node) SetAccountListing(logical identity.LogicalMailboxID, listing AccountListing) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.listings[logical] = listing
}

func (s *mailState) init() {
	s.messages = map[string]*storedMessage{}
	s.listed = []identity.LogicalMailboxID{AccountA, AccountB}
	s.heads = map[identity.LogicalMailboxID]int{}
	s.listingEpochs = map[identity.LogicalMailboxID]uint64{}
	s.staleDeltaAt = map[int]bool{}
	s.cursorLimits = map[string]map[uint16]bool{}
	s.staleByAccount = map[identity.LogicalMailboxID]int{}
	s.conflicting = map[string]bool{}
	s.listings = map[identity.LogicalMailboxID]AccountListing{}
	s.servesMailMode = true
	s.changed = make(chan struct{})
}

// wake ends every held delta read's wait (a change, or the Node closing).
func (s *mailState) wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wakeLocked()
}

func (s *mailState) wakeLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *mailState) appendLocked(kind string, logical identity.LogicalMailboxID, messageID, threadID *string) {
	s.sequence++
	s.heads[logical]++
	s.changes = append(s.changes, sequencedChange{sequence: s.sequence, change: changeWire{Kind: kind,
		LogicalMailboxID: identity.EncodeLogicalMailboxID(logical), MessageID: messageID, ThreadID: threadID}})
	s.wakeLocked()
}

func ptr[T any](value T) *T { return &value }

// Timestamp is the wire's second-precision UTC timestamp.
func Timestamp(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05Z") }

// AddMessage stores a message and, unless Unpublished, publishes an upsert.
func (n *Node) AddMessage(spec MessageSpec) {
	logical := AccountA
	if spec.Logical != nil {
		logical = *spec.Logical
	}
	thread := spec.ThreadID
	if thread == "" {
		thread = "t-" + spec.ID
	}
	subject, from, text := spec.Subject, spec.From, spec.Text
	if subject == "" {
		subject = "Hello"
	}
	if from == "" {
		from = "sender@example.test"
	}
	if text == "" {
		text = "Body text"
	}
	received := spec.ReceivedAt
	if received.IsZero() {
		received = n.clock.Now()
	}
	html := Body{State: BodyAbsent}
	if spec.HTML != nil {
		html = Body{State: BodyComplete, Value: ptr(*spec.HTML)}
	}
	inReplyTo := []string{}
	if spec.InReplyTo != "" {
		inReplyTo = []string{spec.InReplyTo}
	}
	references := append([]string{}, spec.References...)
	attachments := make([]Attachment, 0, len(spec.Attachments))
	for _, attachment := range spec.Attachments {
		attachments = append(attachments, attachment.Metadata)
	}
	timestamp := Timestamp(received)
	message := Message{Attachments: attachments, BCC: []Address{}, CC: []Address{}, Flags: []string{},
		From: []Address{{DisplayName: "Sender", Mailbox: from}}, HTMLBody: html, ID: spec.ID, InReplyTo: inReplyTo,
		Labels: []string{}, ReceivedAt: timestamp, References: references, ReplyTo: []Address{}, SentAt: ptr(timestamp),
		Subject: subject, TextBody: Body{State: BodyComplete, Value: ptr(text)}, ThreadID: thread,
		To: []Address{{DisplayName: "", Mailbox: "me@example.test"}}}
	if spec.SentAt != nil {
		message.SentAt = ptr(Timestamp(*spec.SentAt))
	}
	message.ConversationKey = spec.ConversationKey
	if message.ConversationKey == "" {
		message.ConversationKey = NodeConversationKey(spec.RFCMessageID, message)
	}
	stored := &storedMessage{message: message, logical: logical, rfcMessageID: spec.RFCMessageID,
		attachments: spec.Attachments, omitBodiesInPages: spec.OmitBodiesInPages, calendarPart: spec.CalendarPart}
	stored.memberships = ownMemberships(logical, spec.Memberships)
	for _, foreign := range spec.ForeignMemberships {
		stored.memberships = append(stored.memberships, Membership{Logical: foreign.Logical, Path: foreign.Path,
			UIDValidity: foreign.UIDValidity, UID: foreign.UID, Flags: []string{}})
	}
	s := &n.mail
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages[spec.ID] = stored
	if spec.Unpublished {
		s.heads[logical]++
		return
	}
	s.appendLocked("upsert", logical, ptr(spec.ID), ptr(thread))
}

func ownMemberships(logical identity.LogicalMailboxID, memberships []Membership) []Membership {
	out := make([]Membership, 0, len(memberships))
	for _, membership := range memberships {
		flags := append([]string{}, membership.Flags...)
		sort.Strings(flags)
		out = append(out, Membership{Logical: logical, Path: membership.Path, UIDValidity: membership.UIDValidity, UID: membership.UID, Flags: flags})
	}
	return out
}

// SetMemberships replaces a message's memberships and, if publish, publishes an upsert.
func (n *Node) SetMemberships(id string, memberships []Membership, publish bool) {
	s := &n.mail
	s.mu.Lock()
	defer s.mu.Unlock()
	stored := s.messages[id]
	if stored == nil {
		return
	}
	stored.memberships = ownMemberships(stored.logical, memberships)
	if publish {
		s.appendLocked("upsert", stored.logical, ptr(id), ptr("t-"+id))
	} else {
		s.heads[stored.logical]++
	}
}

// MakeUnfittable makes a message too large for any page: the snapshot answers conflict at it.
func (n *Node) MakeUnfittable(id string, value bool) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	if stored := n.mail.messages[id]; stored != nil {
		stored.unfittable = value
	}
}

// HideCoordinates serves the message without addressable coordinates.
func (n *Node) HideCoordinates(id string, hidden bool) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	if stored := n.mail.messages[id]; stored != nil {
		stored.coordinatesHidden = hidden
	}
}

// Touch publishes an upsert without changing the message.
func (n *Node) Touch(id string) {
	s := &n.mail
	s.mu.Lock()
	defer s.mu.Unlock()
	if stored := s.messages[id]; stored != nil {
		s.appendLocked("upsert", stored.logical, ptr(id), ptr("t-"+id))
	}
}

// SetFlags replaces the flags of a message's membership at path and publishes the change a Node publishes for a flag
// update: an upsert that says it changed flags alone.
func (n *Node) SetFlags(id, path string, flags ...string) {
	s := &n.mail
	s.mu.Lock()
	defer s.mu.Unlock()
	stored := s.messages[id]
	if stored == nil {
		return
	}
	for index := range stored.memberships {
		if stored.memberships[index].Path == path {
			stored.memberships[index].Flags = append([]string{}, flags...)
			sort.Strings(stored.memberships[index].Flags)
		}
	}
	s.appendLocked("upsert", stored.logical, ptr(id), ptr("t-"+id))
	s.changes[len(s.changes)-1].change.FlagsOnly = true
}

// RemoveMembershipNamed drops one membership and publishes the removal a Node publishes now: it names the message.
func (n *Node) RemoveMembershipNamed(id, path string) {
	s := &n.mail
	s.mu.Lock()
	defer s.mu.Unlock()
	stored := s.messages[id]
	if stored == nil {
		return
	}
	kept := stored.memberships[:0]
	for _, membership := range stored.memberships {
		if membership.Path != path {
			kept = append(kept, membership)
		}
	}
	stored.memberships = kept
	s.appendLocked("membership_removed", stored.logical, ptr(id), nil)
}

// RemoveMembership drops one membership and publishes a removal that names no message, as a Node did before it
// named them (its change log may still hold such rows): the device audits the account.
func (n *Node) RemoveMembership(id, path string) {
	s := &n.mail
	s.mu.Lock()
	defer s.mu.Unlock()
	stored := s.messages[id]
	if stored == nil {
		return
	}
	kept := stored.memberships[:0]
	for _, membership := range stored.memberships {
		if membership.Path != path {
			kept = append(kept, membership)
		}
	}
	stored.memberships = kept
	s.appendLocked("membership_removed", stored.logical, nil, nil)
}

// Tombstone removes a message and publishes its tombstone.
func (n *Node) Tombstone(id string) {
	s := &n.mail
	s.mu.Lock()
	defer s.mu.Unlock()
	stored := s.messages[id]
	if stored == nil {
		return
	}
	delete(s.messages, id)
	s.appendLocked("tombstoned", stored.logical, ptr(id), nil)
}

// EpochReset publishes a UIDVALIDITY change for logical.
func (n *Node) EpochReset(logical identity.LogicalMailboxID) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.appendLocked("epoch_reset", logical, nil, nil)
}

// BaselineComplete publishes logical's baseline completion.
func (n *Node) BaselineComplete(logical identity.LogicalMailboxID) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.appendLocked("baseline_complete", logical, nil, nil)
}

// ResetAccount makes the next continued delta read name logical in resetAccounts and leave out its changes so far,
// as the Node does once an account joins the cursor's scope or its folders change (issue #84). A client whose
// handshake doesn't name delta_account_reset.v1 is answered stale_cursor instead, as the Node answers it.
func (n *Node) ResetAccount(logical identity.LogicalMailboxID) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.sequence++
	n.mail.resets = append(n.mail.resets, accountReset{logical: logical, sequence: n.mail.sequence})
	n.mail.wakeLocked()
}

type accountReset struct {
	logical  identity.LogicalMailboxID
	sequence int
}

// resetsAfterLocked are the resets a read from start names: the accounts and the last reset's sequence.
func (s *mailState) resetsAfterLocked(start int) (map[identity.LogicalMailboxID]int, int) {
	named, last := map[identity.LogicalMailboxID]int{}, 0
	for _, reset := range s.resets {
		if reset.sequence > start {
			named[reset.logical] = max(named[reset.logical], reset.sequence)
			last = max(last, reset.sequence)
		}
	}
	return named, last
}

// FailNextDeltaWithStaleCursor answers the next continued delta read stale_cursor.
func (n *Node) FailNextDeltaWithStaleCursor() {
	n.mail.mu.Lock()
	n.mail.staleDelta++
	n.mail.mu.Unlock()
}

// FailNextHeldDeltasWithStaleCursor answers the next times held delta reads stale_cursor before holding them.
func (n *Node) FailNextHeldDeltasWithStaleCursor(times int) {
	n.mail.mu.Lock()
	n.mail.staleHeld += times
	n.mail.mu.Unlock()
}

// FailNextSnapshotWithStaleCursor answers the next continued snapshot read stale_cursor.
func (n *Node) FailNextSnapshotWithStaleCursor() {
	n.mail.mu.Lock()
	n.mail.staleSnapshot++
	n.mail.mu.Unlock()
}

// FailDeltaWithStaleCursorOnContinuedRequest makes the nth continued delta read from now stale.
func (n *Node) FailDeltaWithStaleCursorOnContinuedRequest(nth int) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.staleDeltaAt[n.mail.continuedDeltas+nth] = true
}

// FailSnapshotsWithStaleCursor makes logical's next times continued snapshot reads stale.
func (n *Node) FailSnapshotsWithStaleCursor(logical identity.LogicalMailboxID, times int) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.staleByAccount[logical] += times
}

// SetSnapshotByteBudget caps a page's text bodies (the Node's 1 MiB family cap); nil is no cap.
func (n *Node) SetSnapshotByteBudget(bytes *int) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.byteBudget = bytes
}

// SnapshotServed is every message ID a snapshot page served, in order.
func (n *Node) SnapshotServed() []string {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	return append([]string(nil), n.mail.served...)
}

// OnSnapshot runs before each snapshot page is built, with the 1-based call number.
func (n *Node) OnSnapshot(hook func(call int)) {
	n.mail.mu.Lock()
	n.mail.onSnapshot = hook
	n.mail.mu.Unlock()
}

// OnAfterSnapshot runs after each page is built, with its account and next cursor.
func (n *Node) OnAfterSnapshot(hook func(identity.LogicalMailboxID, string)) {
	n.mail.mu.Lock()
	n.mail.afterSnapshot = hook
	n.mail.mu.Unlock()
}

// OnStaleSnapshot runs after a forced stale snapshot answer with the account and the answers left.
func (n *Node) OnStaleSnapshot(hook func(identity.LogicalMailboxID, int)) {
	n.mail.mu.Lock()
	n.mail.onStaleSnapshot = hook
	n.mail.mu.Unlock()
}

// SetConflicting makes a coordinates request naming any of ids answer conflict.
func (n *Node) SetConflicting(ids ...string) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.conflicting = map[string]bool{}
	for _, id := range ids {
		n.mail.conflicting[id] = true
	}
}

// SetListedAccounts is the accounts /v1/mail/accounts lists, in order (the first is primary).
func (n *Node) SetListedAccounts(accounts ...identity.LogicalMailboxID) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.listed = append([]identity.LogicalMailboxID(nil), accounts...)
}

// SetNamedAccounts is the accounts /v1/mail/accounts names without describing: removed from the Node, and held but
// not describable. A Node before those members names none (the default).
func (n *Node) SetNamedAccounts(removed, unavailable []identity.LogicalMailboxID) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.removed = append([]identity.LogicalMailboxID(nil), removed...)
	n.mail.unavailable = append([]identity.LogicalMailboxID(nil), unavailable...)
}

// SetListingEpoch is the authority epoch the listing reports for logical (1 by default).
func (n *Node) SetListingEpoch(logical identity.LogicalMailboxID, epoch uint64) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.listingEpochs[logical] = epoch
}

// SetServesMailMode: while false /v1/mail/capabilities is 404 (a Node before mail mode).
func (n *Node) SetServesMailMode(value bool) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.servesMailMode = value
}

// SetStatusHosted is the hosted state /v1/status lists (nil: a self-hosted Node).
func (n *Node) SetStatusHosted(hosted *HostedStatus) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.hosted = hosted
}

// CutAttachment makes the download of attachment id end part way, after its head.
func (n *Node) CutAttachment(id string) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	if n.mail.cutAttachments == nil {
		n.mail.cutAttachments = map[string]bool{}
	}
	n.mail.cutAttachments[id] = true
}

// SetDeltaWait lists mail_deltas_wait.v1 and holds a continued delta read with waitMilliseconds while its
// page is empty. Off: the field is refused (400), as an older Node.
func (n *Node) SetDeltaWait(value bool) {
	n.mail.mu.Lock()
	n.mail.deltaWait = value
	n.mail.mu.Unlock()
}

// SetDeltaCalendar lists mail_deltas_calendar.v1 and marks the upserts of CalendarPart messages for a delta read
// with calendarFlags. Off: the member is refused (400), as an older Node.
func (n *Node) SetDeltaCalendar(value bool) {
	n.mail.mu.Lock()
	n.mail.deltaCalendar = value
	n.mail.mu.Unlock()
}

// CalendarFlagRequests is how many delta reads asked for calendar flags.
func (n *Node) CalendarFlagRequests() int {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	return n.mail.calendarRequests
}

// SetRefusesDeltaWaitField advertises the capability but refuses the field (a Node mid-upgrade).
func (n *Node) SetRefusesDeltaWaitField(value bool) {
	n.mail.mu.Lock()
	n.mail.refusesWait = value
	n.mail.mu.Unlock()
}

// HeldDeltaReads is the number of delta reads held now; MaxHeldDeltaReads the most at once;
// DeltaWaitRequests the reads that asked to wait.
// SnapshotCalls is how many snapshot reads the Node has served.
func (n *Node) SnapshotCalls() int {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	return n.mail.snapshotCalls
}

func (n *Node) HeldDeltaReads() int {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	return n.mail.held
}

func (n *Node) MaxHeldDeltaReads() int {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	return n.mail.maxHeld
}

func (n *Node) DeltaWaitRequests() int {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	return n.mail.waitRequests
}

// UnreadCounts is /v1/mail/unread-counts' answer.
type UnreadCounts struct{ Accounts []AccountUnreadCounts }

// AccountUnreadCounts is one account's mailboxes.
type AccountUnreadCounts struct {
	Logical   identity.LogicalMailboxID
	Mailboxes []MailboxUnreadCount
}

// MailboxUnreadCount is one mailbox's unread count; Conversations is an inbox's unread conversations.
type MailboxUnreadCount struct {
	Path          string
	Inbox         bool
	Unread        uint64
	Conversations *uint64
}

// carriesConversations reports whether any mailbox of counts has its unread conversations: a Node that counts them.
func (counts *UnreadCounts) carriesConversations() bool {
	if counts == nil {
		return false
	}
	for _, account := range counts.Accounts {
		for _, mailbox := range account.Mailboxes {
			if mailbox.Conversations != nil {
				return true
			}
		}
	}
	return false
}

// SetUnreadCounts lists mail_unread_counts.v1 and answers the route; nil is a Node without it. Counts that carry a
// mailbox's conversations list mail_unread_conversations.v1 too, and answer GET /v1/mail/unread-counts/conversations
// (the plain route leaves the conversations out).
func (n *Node) SetUnreadCounts(counts *UnreadCounts) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.unreadCounts = counts
}

// FailUnreadCounts answers the next times unread count reads unavailable.
func (n *Node) FailUnreadCounts(times int) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.unreadFailures = times
}

func (n *Node) serveStatus(writer http.ResponseWriter, request *http.Request) {
	if !requireMethod(writer, request, http.MethodGet) {
		return
	}
	n.mail.mu.Lock()
	hosted := n.mail.hosted
	n.mail.mu.Unlock()
	writeJSON(writer, canonicalJSON(statusResultWire{Kind: "node-sync.status-result.v1", Revision: "1", State: "ready",
		Version: "unknown", Reachability: "unknown", SyncLag: "unknown", Storage: "unknown", Assignments: []discoveredMailboxWire{},
		Backup: "unknown", Endpoint: "unknown", UpdateStatus: "unknown", Hosted: hosted}))
}

func (n *Node) serveCapabilities(writer http.ResponseWriter, request *http.Request) {
	if !requireMethod(writer, request, http.MethodGet) {
		return
	}
	n.mail.mu.Lock()
	var features []string
	if n.mail.deltaWait {
		features = append(features, FeatureMailDeltasWait)
	}
	if n.mail.deltaCalendar {
		features = append(features, FeatureMailDeltasCalendar)
	}
	if n.mail.unreadCounts != nil {
		features = append(features, FeatureMailUnreadCounts)
	}
	if n.mail.unreadCounts.carriesConversations() {
		features = append(features, FeatureMailUnreadConversations)
	}
	if n.mail.mailboxPages {
		features = append(features, FeatureMailMailboxPages)
	}
	if n.mail.viewPages {
		features = append(features, FeatureMailViewPages)
	}
	features = append(features, n.mail.features...)
	n.mail.mu.Unlock()
	if len(features) == 0 {
		// The Swift fake's older Node: no /v1/capabilities at all.
		writeStatus(writer, http.StatusNotFound, nil, nil)
		return
	}
	sort.Strings(features)
	writeJSON(writer, canonicalJSON(capabilitiesWire{Features: features, Kind: "node-sync.capabilities.v1"}))
}

func (n *Node) serveMail(writer http.ResponseWriter, request *http.Request, body []byte) {
	path := request.URL.Path
	switch {
	case path == "/v1/mail/capabilities":
		if !requireMethod(writer, request, http.MethodGet) {
			return
		}
		n.mail.mu.Lock()
		serves := n.mail.servesMailMode
		n.mail.mu.Unlock()
		if !serves {
			writeStatus(writer, http.StatusNotFound, nil, nil)
			return
		}
		writeJSON(writer, canonicalJSON(mailCapabilitiesWire{GoogleImport: true, IMAPImport: true,
			Kind: "node-sync.mail-capabilities.v1", MirrorCoordinates: true, MultiAccount: true, Version: "1"}))
	case path == "/v1/mail/accounts":
		if requireMethod(writer, request, http.MethodGet) {
			writeJSON(writer, n.accounts())
		}
	case path == "/v1/mail/unread-counts", path == "/v1/mail/unread-counts/conversations":
		if requireMethod(writer, request, http.MethodGet) {
			n.serveUnreadCounts(writer, path == "/v1/mail/unread-counts/conversations")
		}
	case path == "/v1/mail/deltas":
		if requireMethod(writer, request, http.MethodPost) {
			n.serveDeltas(writer, request, body)
		}
	case path == "/v1/mail/snapshot":
		if requireMethod(writer, request, http.MethodPost) {
			n.serveSnapshot(writer, body)
		}
	case path == "/v1/mail/mirror/coordinates":
		if requireMethod(writer, request, http.MethodPost) {
			n.serveCoordinates(writer, body)
		}
	case path == "/v1/mail/mailbox-page":
		if requireMethod(writer, request, http.MethodPost) {
			n.serveMailboxPage(writer, body)
		}
	case path == "/v1/mail/view-page":
		if requireMethod(writer, request, http.MethodPost) {
			n.serveViewPage(writer, body)
		}
	case strings.HasPrefix(path, "/v1/mail/messages/"):
		if requireMethod(writer, request, http.MethodGet) {
			n.serveMessage(writer, path)
		}
	case strings.HasPrefix(path, "/v1/mail/attachments/"):
		if requireMethod(writer, request, http.MethodGet) {
			n.serveAttachment(writer, path)
		}
	default:
		writeStatus(writer, http.StatusNotFound, nil, nil)
	}
}

func (n *Node) accounts() []byte {
	s := &n.mail
	s.mu.Lock()
	defer s.mu.Unlock()
	accounts := make([]mailAccountWire, 0, len(s.listed))
	for index, logical := range s.listed {
		encoded := identity.EncodeLogicalMailboxID(logical)
		epoch := s.listingEpochs[logical]
		if epoch == 0 {
			epoch = 1
		}
		epochText := strconv.FormatUint(epoch, 10)
		listing := s.listings[logical]
		if listing.ProviderIdentity == "" {
			listing.ProviderIdentity = "user" + strconv.Itoa(index) + "@example.test"
		}
		if listing.ProviderKind == "" {
			listing.ProviderKind = "gmail"
		}
		if listing.State == "" {
			listing.State = "ready"
		}
		drafts := ptr(encoded)
		if listing.UnownedDrafts {
			drafts = nil
		}
		accounts = append(accounts, mailAccountWire{Assignments: []discoveredMailboxWire{
			{DisplayName: "Inbox", LogicalMailboxID: ptr(encoded), MailboxHandle: "INBOX", Role: "inbox", AuthorityEpoch: epochText},
			{DisplayName: "Drafts", LogicalMailboxID: drafts, MailboxHandle: "Drafts", Role: "drafts", AuthorityEpoch: epochText},
		}, LogicalMailboxID: encoded, Primary: index == 0, ProviderIdentity: listing.ProviderIdentity,
			ProviderKind: listing.ProviderKind, State: listing.State})
	}
	primary := "available"
	if len(accounts) == 0 {
		primary = "none"
	}
	named := func(list []identity.LogicalMailboxID) []string {
		sorted := append([]identity.LogicalMailboxID(nil), list...)
		slices.SortFunc(sorted, func(a, b identity.LogicalMailboxID) int { return bytes.Compare(a[:], b[:]) })
		out := make([]string, 0, len(sorted))
		for _, logical := range sorted {
			out = append(out, identity.EncodeLogicalMailboxID(logical))
		}
		return out
	}
	return canonicalJSON(mailAccountsResultWire{Accounts: accounts, Kind: "node-sync.mail-accounts-result.v1", PrimaryState: primary,
		Removed: named(s.removed), Unavailable: named(s.unavailable)})
}

func (n *Node) serveUnreadCounts(writer http.ResponseWriter, conversations bool) {
	s := &n.mail
	s.mu.Lock()
	counts := s.unreadCounts
	if conversations && !counts.carriesConversations() {
		counts = nil
	}
	fail := s.unreadFailures > 0
	if fail {
		s.unreadFailures--
	}
	s.mu.Unlock()
	if fail {
		writeProblem(writer, ProblemUnavailable, "")
		return
	}
	if counts == nil {
		writeStatus(writer, http.StatusNotFound, nil, nil)
		return
	}
	wire := mailUnreadCountsWire{Accounts: []accountUnreadCountsWire{}, Kind: "node-sync.mail-unread-counts.v1"}
	for _, account := range counts.Accounts {
		item := accountUnreadCountsWire{LogicalMailboxID: identity.EncodeLogicalMailboxID(account.Logical), Mailboxes: []mailboxUnreadCountWire{}}
		for _, mailbox := range account.Mailboxes {
			wire := mailboxUnreadCountWire{Inbox: mailbox.Inbox, MailboxPath: mailbox.Path,
				Unread: strconv.FormatUint(mailbox.Unread, 10)}
			if conversations && mailbox.Conversations != nil {
				text := strconv.FormatUint(*mailbox.Conversations, 10)
				wire.UnreadConversations = &text
			}
			item.Mailboxes = append(item.Mailboxes, wire)
		}
		wire.Accounts = append(wire.Accounts, item)
	}
	writeJSON(writer, canonicalJSON(wire))
}

// serveDeltas is a delta read, held like the Node holds one with waitMilliseconds: only a continued read
// with an empty page, until a change, the wait on the Node's clock, or the request's end.
func (n *Node) serveDeltas(writer http.ResponseWriter, request *http.Request, body []byte) {
	var w deltaRequestWire
	if !readJSON(writer, body, &w) {
		return
	}
	if w.Kind != "node-sync.delta-request.v1" || w.Limit == 0 || w.Limit > 200 {
		writeProblem(writer, ProblemInvalidRequest, "")
		return
	}
	s := &n.mail
	if w.CalendarFlags {
		s.mu.Lock()
		s.calendarRequests++
		supported := s.deltaCalendar
		s.mu.Unlock()
		if !supported {
			writeProblem(writer, ProblemInvalidRequest, "")
			return
		}
	}
	if w.WaitMilliseconds > 0 {
		s.mu.Lock()
		s.waitRequests++
		supported := s.deltaWait && !s.refusesWait
		s.mu.Unlock()
		if !supported {
			writeProblem(writer, ProblemInvalidRequest, "")
			return
		}
		if w.After != "" {
			s.mu.Lock()
			// The Node checks the cursor before it holds anything.
			stale := !s.cursorFitsLimitLocked(w.After, w.Limit)
			if !stale && s.staleHeld > 0 {
				s.staleHeld--
				stale = true
			}
			s.mu.Unlock()
			if stale {
				writeProblem(writer, ProblemStaleCursor, "")
				return
			}
			start, _ := strconv.Atoi(strings.TrimPrefix(w.After, "d:"))
			timer := n.clock.NewTimer(time.Duration(w.WaitMilliseconds) * time.Millisecond)
			defer timer.Stop()
			s.mu.Lock()
			s.held++
			s.maxHeld = max(s.maxHeld, s.held)
			s.mu.Unlock()
			defer func() { s.mu.Lock(); s.held--; s.mu.Unlock() }()
			for {
				s.mu.Lock()
				named, _ := s.resetsAfterLocked(start)
				ready := s.hasChangeAfterLocked(start) || len(named) > 0
				changed := s.changed
				s.mu.Unlock()
				if ready || n.isClosed() {
					break
				}
				select {
				case <-changed:
					continue
				case <-timer.C():
				case <-request.Context().Done():
					panic(http.ErrAbortHandler)
				}
				break
			}
		}
	}
	s.mu.Lock()
	if w.After != "" {
		if !s.cursorFitsLimitLocked(w.After, w.Limit) {
			s.mu.Unlock()
			writeProblem(writer, ProblemStaleCursor, "")
			return
		}
		s.continuedDeltas++
		stale := s.staleDeltaAt[s.continuedDeltas]
		delete(s.staleDeltaAt, s.continuedDeltas)
		if !stale && s.staleDelta > 0 {
			s.staleDelta--
			stale = true
		}
		_, declared := request.Header[handshake.ClientHeader]
		start, _ := strconv.Atoi(strings.TrimPrefix(w.After, "d:"))
		named, _ := s.resetsAfterLocked(start)
		if len(named) > 0 && declared && !strings.Contains(" "+request.Header.Get(handshake.FeaturesHeader)+" ", " "+handshake.DeltaAccountReset+" ") {
			// The whole-scope cursor of a client that doesn't read resets: every account starts over. (A request
			// without a handshake, a test's bare sender, is served as this core is.)
			stale = true
		}
		if stale {
			s.mu.Unlock()
			writeProblem(writer, ProblemStaleCursor, "")
			return
		}
	}
	revision := strconv.Itoa(s.sequence + 1)
	page := mailDeltaPageWire{Changes: []changeWire{}, Kind: "node-sync.mail-delta-page.v1", Revision: revision, WaitingAccounts: []string{}}
	if w.After == "" {
		page.NextCursor = "d:" + strconv.Itoa(s.sequence)
	} else {
		start, _ := strconv.Atoi(strings.TrimPrefix(w.After, "d:"))
		last := start
		named, lastReset := s.resetsAfterLocked(start)
		reset := map[string]int{}
		accounts := make([]identity.LogicalMailboxID, 0, len(named))
		for logical := range named {
			accounts = append(accounts, logical)
		}
		sort.Slice(accounts, func(i, j int) bool { return bytes.Compare(accounts[i][:], accounts[j][:]) < 0 })
		for _, logical := range accounts {
			encoded := identity.EncodeLogicalMailboxID(logical)
			page.ResetAccounts = append(page.ResetAccounts, encoded)
			reset[encoded] = named[logical]
		}
		full := false
		for _, change := range s.changes {
			if change.sequence > start && len(page.Changes) < int(w.Limit) && change.sequence <= reset[change.change.LogicalMailboxID] {
				// Left out with its account; the cursor still moves past it.
				last = change.sequence
				continue
			}
			if change.sequence > start && len(page.Changes) >= int(w.Limit) {
				full = true
			}
			if change.sequence > start && len(page.Changes) < int(w.Limit) {
				value := change.change
				if w.CalendarFlags && value.Kind == "upsert" && value.MessageID != nil && s.messages[*value.MessageID] != nil {
					value.HasCalendarPart = s.messages[*value.MessageID].calendarPart
				}
				page.Changes = append(page.Changes, value)
				last = change.sequence
			}
		}
		if !full {
			last = max(last, lastReset)
		}
		page.NextCursor = "d:" + strconv.Itoa(last)
	}
	if s.cursorLimits[page.NextCursor] == nil {
		s.cursorLimits[page.NextCursor] = map[uint16]bool{}
	}
	s.cursorLimits[page.NextCursor][w.Limit] = true
	s.mu.Unlock()
	writeJSON(writer, canonicalJSON(page))
}

// cursorFitsLimitLocked is whether cursor may be read with limit: a cursor this Node answered only at other
// limits is stale. A cursor it never answered (a test's hand-written "d:0") fits any limit.
func (s *mailState) cursorFitsLimitLocked(cursor string, limit uint16) bool {
	limits := s.cursorLimits[cursor]
	return limits == nil || limits[limit]
}

func (s *mailState) hasChangeAfterLocked(start int) bool {
	for _, change := range s.changes {
		if change.sequence > start {
			return true
		}
	}
	return false
}

func (n *Node) isClosed() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.closed
}

// serveSnapshot pages like the Node: by (receivedAt desc, id asc), pinned to the account's head, trimmed
// to the byte budget with room for the continuation cursor, bodies omitted before a lone oversized
// message is conflict, and a next cursor only while pages remain.
func (n *Node) serveSnapshot(writer http.ResponseWriter, body []byte) {
	var w accountSnapshotRequestWire
	if !readJSON(writer, body, &w) {
		return
	}
	logical, err := identity.ParseLogicalMailboxID(w.LogicalMailboxID)
	if err != nil || w.Kind != "node-sync.account-snapshot-request.v1" || w.Limit == 0 || w.Limit > 200 {
		writeProblem(writer, ProblemInvalidRequest, "")
		return
	}
	s := &n.mail
	s.mu.Lock()
	s.snapshotCalls++
	hook, call := s.onSnapshot, s.snapshotCalls
	s.mu.Unlock()
	if hook != nil {
		hook(call)
	}
	s.mu.Lock()
	if s.staleSnapshot > 0 && w.After != "" {
		s.staleSnapshot--
		s.mu.Unlock()
		writeProblem(writer, ProblemStaleCursor, "")
		return
	}
	if remaining := s.staleByAccount[logical]; w.After != "" && remaining > 0 {
		s.staleByAccount[logical] = remaining - 1
		staleHook := s.onStaleSnapshot
		s.mu.Unlock()
		if staleHook != nil {
			staleHook(logical, remaining-1)
		}
		writeProblem(writer, ProblemStaleCursor, "")
		return
	}
	head := s.heads[logical]
	var boundary *[2]string
	if w.After != "" {
		parts := strings.SplitN(w.After, "|", 3)
		if len(parts) != 3 || parts[0] != strconv.Itoa(head) {
			s.mu.Unlock()
			writeProblem(writer, ProblemStaleCursor, "")
			return
		}
		boundary = &[2]string{parts[1], parts[2]}
	}
	var ordered []*storedMessage
	for _, stored := range s.messages {
		if stored.logical != logical || len(stored.memberships) == 0 {
			continue
		}
		if boundary != nil && !(stored.message.ReceivedAt < boundary[0] || (stored.message.ReceivedAt == boundary[0] && stored.message.ID > boundary[1])) {
			continue
		}
		ordered = append(ordered, stored)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].message.ReceivedAt != ordered[j].message.ReceivedAt {
			return ordered[i].message.ReceivedAt > ordered[j].message.ReceivedAt
		}
		return ordered[i].message.ID < ordered[j].message.ID
	})
	var page []*storedMessage
	var sizes []int
	var omitted []bool
	conflict := false
	for _, stored := range ordered[:min(len(ordered), int(w.Limit))] {
		size := 0
		if text := pageMessage(stored).TextBody.Value; text != nil {
			size = len(*text)
		}
		total := sum(sizes)
		if s.byteBudget != nil && (total+size > *s.byteBudget || stored.unfittable) {
			if len(page) > 0 {
				break
			}
			if stored.unfittable {
				conflict = true
				break
			}
			page, sizes, omitted = append(page, stored), append(sizes, 0), append(omitted, true)
			continue
		}
		if stored.unfittable {
			if len(page) == 0 {
				conflict = true
			}
			break
		}
		page, sizes, omitted = append(page, stored), append(sizes, size), append(omitted, false)
	}
	if !conflict && len(page) == 0 && len(ordered) > 0 {
		conflict = true
	}
	if conflict {
		s.mu.Unlock()
		writeProblem(writer, ProblemConflict, "")
		return
	}
	more := len(page) < len(ordered)
	if more && s.byteBudget != nil {
		for len(page) > 1 && sum(sizes)+CursorReserveBytes > *s.byteBudget {
			page, sizes, omitted = page[:len(page)-1], sizes[:len(sizes)-1], omitted[:len(omitted)-1]
		}
		if sum(sizes)+CursorReserveBytes > *s.byteBudget {
			sizes[0], omitted[0] = 0, true
		}
		more = len(page) < len(ordered)
	}
	messages := make([]Message, len(page))
	for index, stored := range page {
		if omitted[index] {
			messages[index] = omitBodies(stored.message)
		} else {
			messages[index] = pageMessage(stored)
		}
		s.served = append(s.served, stored.message.ID)
	}
	next := ""
	if more {
		last := page[len(page)-1].message
		next = strconv.Itoa(head) + "|" + last.ReceivedAt + "|" + last.ID
	}
	revision := strconv.Itoa(s.sequence + 1)
	after := s.afterSnapshot
	s.mu.Unlock()
	if after != nil {
		after(logical, next)
	}
	writeJSON(writer, canonicalJSON(snapshotPageWire{Kind: "node-sync.snapshot-page.v1", Messages: messages, NextCursor: next, Revision: revision}))
}

func sum(values []int) int {
	total := 0
	for _, value := range values {
		total += value
	}
	return total
}

func pageMessage(stored *storedMessage) Message {
	if stored.omitBodiesInPages {
		return omitBodies(stored.message)
	}
	return stored.message
}

func omitBodies(message Message) Message {
	omitted := Body{State: BodyOmittedOversized}
	if message.HTMLBody.State == BodyComplete {
		message.HTMLBody = omitted
	}
	if message.TextBody.State == BodyComplete {
		message.TextBody = omitted
	}
	return message
}

func (n *Node) serveCoordinates(writer http.ResponseWriter, body []byte) {
	var w mirrorCoordinatesRequestWire
	if !readJSON(writer, body, &w) {
		return
	}
	if w.Kind != "node-sync.mirror-coordinates-request.v1" {
		writeProblem(writer, ProblemInvalidRequest, "")
		return
	}
	s := &n.mail
	s.mu.Lock()
	records := []mirrorCoordinateWire{}
	for _, id := range w.MessageIDs {
		if s.conflicting[id] {
			s.mu.Unlock()
			writeProblem(writer, ProblemConflict, "")
			return
		}
	}
	for _, id := range w.MessageIDs {
		stored := s.messages[id]
		if stored == nil || len(stored.memberships) == 0 || stored.coordinatesHidden {
			continue
		}
		memberships := make([]mirrorMembershipWire, 0, len(stored.memberships))
		for _, membership := range stored.memberships {
			flags := append([]string{}, membership.Flags...)
			memberships = append(memberships, mirrorMembershipWire{Flags: flags, LogicalMailboxID: identity.EncodeLogicalMailboxID(membership.Logical),
				MailboxPath: membership.Path, UID: strconv.FormatUint(uint64(membership.UID), 10), UIDValidity: strconv.FormatUint(uint64(membership.UIDValidity), 10)})
		}
		sort.SliceStable(memberships, func(i, j int) bool {
			return bytes.Compare(coordinateOrderKey(stored.memberships, memberships[i]), coordinateOrderKey(stored.memberships, memberships[j])) < 0
		})
		records = append(records, mirrorCoordinateWire{Memberships: memberships, MessageID: id, RFCMessageID: stored.rfcMessageID})
	}
	s.mu.Unlock()
	writeJSON(writer, canonicalJSON(mirrorCoordinatesResultWire{Kind: "node-sync.mirror-coordinates-result.v1", Records: records}))
}

// coordinateOrderKey is the Node's membership order: the logical mailbox's raw bytes, 0, the path.
func coordinateOrderKey(_ []Membership, membership mirrorMembershipWire) []byte {
	raw, _ := base64.RawURLEncoding.DecodeString(membership.LogicalMailboxID)
	return append(append(raw, 0), membership.MailboxPath...)
}

func (n *Node) serveMessage(writer http.ResponseWriter, path string) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) != 5 {
		writeStatus(writer, http.StatusNotFound, nil, nil)
		return
	}
	logical, err := identity.ParseLogicalMailboxID(parts[3])
	raw, tokenErr := base64.RawURLEncoding.DecodeString(parts[4])
	if err != nil || tokenErr != nil {
		writeStatus(writer, http.StatusNotFound, nil, nil)
		return
	}
	n.mail.mu.Lock()
	stored := n.mail.messages[string(raw)]
	var message Message
	found := stored != nil && stored.logical == logical && len(stored.memberships) > 0
	if found {
		message = stored.message
	}
	n.mail.mu.Unlock()
	if !found {
		writeStatus(writer, http.StatusNotFound, nil, nil)
		return
	}
	writeJSON(writer, canonicalJSON(messageResultWire{Kind: "node-sync.message-result.v1", Message: message}))
}

// MessagePath is the logical-mailbox-scoped message route for id.
func MessagePath(logical identity.LogicalMailboxID, id string) string {
	return "/v1/mail/messages/" + identity.EncodeLogicalMailboxID(logical) + "/" + base64.RawURLEncoding.EncodeToString([]byte(id))
}

// AttachmentPath is the logical-mailbox-scoped attachment route.
func AttachmentPath(logical identity.LogicalMailboxID, attachmentID string) string {
	return "/v1/mail/attachments/" + identity.EncodeLogicalMailboxID(logical) + "/" + attachmentID
}

func (n *Node) serveAttachment(writer http.ResponseWriter, path string) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) != 5 {
		writeStatus(writer, http.StatusNotFound, nil, nil)
		return
	}
	logical, err := identity.ParseLogicalMailboxID(parts[3])
	if err != nil {
		writeStatus(writer, http.StatusNotFound, nil, nil)
		return
	}
	n.mail.mu.Lock()
	var found *StoredAttachment
	ids := make([]string, 0, len(n.mail.messages))
	for id := range n.mail.messages {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		stored := n.mail.messages[id]
		if stored.logical != logical {
			continue
		}
		for index := range stored.attachments {
			if stored.attachments[index].Metadata.ID == parts[4] {
				attachment := stored.attachments[index]
				found = &attachment
				break
			}
		}
		if found != nil {
			break
		}
	}
	cut := found != nil && n.mail.cutAttachments[found.Metadata.ID]
	n.mail.mu.Unlock()
	if found == nil {
		writeStatus(writer, http.StatusNotFound, nil, nil)
		return
	}
	if cut {
		// The head and half the bytes, then the connection ends: what a download that stalls or a Node that goes
		// away part way looks like to the client.
		writer.Header().Set("Content-Type", found.Metadata.MIME)
		writer.Header().Set("Content-Length", strconv.Itoa(len(found.Bytes)))
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write(found.Bytes[:len(found.Bytes)/2])
		if flusher, ok := writer.(http.Flusher); ok {
			flusher.Flush()
		}
		panic(http.ErrAbortHandler)
	}
	writeStatus(writer, http.StatusOK, map[string]string{
		"Content-Type":        found.Metadata.MIME,
		"Content-Length":      strconv.Itoa(len(found.Bytes)),
		"Content-Disposition": "attachment; filename=" + found.Metadata.Filename,
	}, found.Bytes)
}

// DeltaRequestBody is a mail-delta read as the mirror sends it (node-sync.delta-request.v1).
func DeltaRequestBody(after string, limit uint16, waitMilliseconds uint32) []byte {
	return canonicalJSON(deltaRequestWire{After: after, Kind: "node-sync.delta-request.v1", Limit: limit, WaitMilliseconds: waitMilliseconds})
}

// SnapshotRequestBody is an account snapshot read (node-sync.account-snapshot-request.v1).
func SnapshotRequestBody(logical identity.LogicalMailboxID, after string, limit uint16) []byte {
	return canonicalJSON(accountSnapshotRequestWire{After: after, Kind: "node-sync.account-snapshot-request.v1", Limit: limit,
		LogicalMailboxID: identity.EncodeLogicalMailboxID(logical)})
}

// CoordinatesRequestBody is a mirror coordinates read.
func CoordinatesRequestBody(ids ...string) []byte {
	return canonicalJSON(mirrorCoordinatesRequestWire{Kind: "node-sync.mirror-coordinates-request.v1", MessageIDs: append([]string{}, ids...)})
}
