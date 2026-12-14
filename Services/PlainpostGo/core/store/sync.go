package store

// The device sync engine's writes (core/engine/device; phase 4 plan, P4-c). The engine turns a provider page into
// these values (identity, classification, preview and body text are decided before the store sees them; the thread
// is the store's, since the header rule reads the stored set, Spec A phase 5, decision 10), and the store writes each
// page in one transaction with the same SQL Swift's SQLiteMailStore runs for the same import
// (commitIncomingMessage, applyMessageStates, reconcileMailboxState, recordMailboxGeneration), plus the change log.

// Change kinds the sync writes to core_changes (decisions 9 and 10). Swift replays them: they replace the app
// triggers on messages and mailbox_messages, and feed its notifications.
const (
	// ChangeMailboxChanged: messages a sync page added or changed (ids are message ids).
	ChangeMailboxChanged = "mailboxChanged"
	// ChangeRemoved: messages that lost a membership to an expunge or a UIDVALIDITY change (message ids).
	ChangeRemoved = "removed"
	// ChangeSoftDeleted: messages set is_deleted = 1 (auto_drafts_message_deleted,
	// message_translations_delete_on_soft_delete).
	ChangeSoftDeleted = "softDeleted"
	// ChangeRethreaded: a stored message whose thread_id changed (auto_drafts_message_rethreaded). The header rule's
	// moves (phase 5, decision 10) log one per message, with its {message, from, to} as the change's detail.
	ChangeRethreaded = "rethreaded"
	// ChangeThreadsGainedMessage: live messages inserted (auto_drafts_newer_message).
	ChangeThreadsGainedMessage = "threadsGainedMessage"
	// ChangeNewMail: Inbox arrivals inside the alert window (the Mac's mac_new_mail_events candidates).
	ChangeNewMail = "newMail"
	// ChangeNewMailSuppressed: the ChangeNewMail messages a rule silenced (suppressNotification).
	ChangeNewMailSuppressed = "newMailSuppressed"
)

// SyncMailbox is one listed mailbox (Swift `Mailbox` after `IMAPSyncService.accountMailboxes`).
type SyncMailbox struct {
	ID         string
	AccountID  string
	Name       string
	Path       string
	SpecialUse *string
	Selectable bool
}

// MailboxGeneration is Swift's MailboxGenerationStatus.
type MailboxGeneration string

const (
	GenerationInitial   MailboxGeneration = "initialBaseline"
	GenerationUnchanged MailboxGeneration = "unchanged"
	GenerationReplaced  MailboxGeneration = "replacedBaseline"
)

// MailboxSyncCursor is what the engine keeps per account mailbox between passes (core_sync_cursors).
type MailboxSyncCursor struct {
	UIDValidity uint32
	Cursor      string
	// Floor: UIDs at or below it are left for a historical sync (provider.SyncRequest.Floor).
	Floor uint32
	// HistoryComplete: the history below the floor has been read (a historical sync finished).
	HistoryComplete bool
	// Baseline: the first sync is still paging (its later pages carry the cursor in baseline mode).
	Baseline bool
}

// IncomingMessage is one message a sync page read in full, as Swift's commitIncomingMessage stores it.
type IncomingMessage struct {
	UID uint32
	// The canonical row (messages). Its thread is the store's (the header rule over the stored set).
	ID                  string
	FromEmail           string
	FromDisplayName     *string
	Subject             string
	Preview             string
	BodyText            string
	BodyHTML            *string
	SmartCategory       string
	IsSeen              bool
	SentAt              *float64
	RFCMessageID        *string
	InReplyTo           *string
	References          []string
	ReplyTo             *string
	To, CC, BCC         []string
	ListUnsubscribeJSON *string
	// AutoSubmitted is machine mail that answers nobody (classify.AutoSubmitted), stored as
	// messages.auto_submitted: a local snooze's reply wake ignores it (CAL-7).
	AutoSubmitted bool
	// The thread row (cacheThread): its normalized subject and the participants this message adds.
	ThreadSubject string
	Participants  []string
	// ProviderThreadID is the provider's thread ID (Gmail's X-GM-THRID; "" for none), stored as
	// messages.provider_thread_id; a Direct account's thread follows it (Spec A phase 5, decision 10).
	ProviderThreadID string
	// ConversationKey is the message's conversation key (convkey.Key) from the provider's headers as read, stored as
	// messages.conversation_key; "" leaves it to the store, which keys the headers it stores.
	ConversationKey string
	// The membership: the server's flags (each trimmed and lowercased, as applyRemoteMessageStates keeps them)
	// and INTERNALDATE (Unix seconds).
	Flags        []string
	InternalDate *float64
	// Attachments in order (incoming_message_attachments).
	Attachments []IncomingAttachment
	// SearchIdentifiers are the Message-ID, In-Reply-To and References (the search projection's identifiers).
	SearchIdentifiers []string
	// Rule is what a mail rule sees of the message.
	RuleFrom string
}

// IncomingAttachment is one stored attachment (Swift IncomingMessageAttachmentPayload).
type IncomingAttachment struct {
	PartPath  string
	Filename  string
	MIMEType  *string
	ContentID *string
	Payload   []byte
	SHA256    string
	// DeclaredBytes, above zero, is a part the sync did not download (issue #60: a part over
	// device.LazyAttachmentBytes arrives when it is opened): its decoded size as the server declares it. Payload
	// and SHA256 are empty, and the row is stored without bytes until DownloadAttachments fills it. A copy of
	// the message synced again keeps bytes an earlier download stored.
	DeclaredBytes int64
}

// Pending reports a part the sync left for later.
func (a IncomingAttachment) Pending() bool { return a.DeclaredBytes > 0 && len(a.Payload) == 0 }

// FlagUpdate is a message's current server flags (lowercased) by UID.
type FlagUpdate struct {
	UID   uint32
	Flags []string
}

// NotificationDisposition is Swift's IncomingNotificationDisposition for a page.
type NotificationDisposition int

const (
	// NotifyNever: not the Inbox, or not a steady-state sync of an unchanged generation.
	NotifyNever NotificationDisposition = iota
	// NotifyCandidate: a new Inbox arrival inside the alert window raises NewMail.
	NotifyCandidate
)

// SyncPageCommit is one provider page's writes for one account mailbox.
type SyncPageCommit struct {
	AccountID   string
	MailboxPath string
	UIDValidity uint32
	Messages    []IncomingMessage
	Flags       []FlagUpdate
	Removed     []uint32
	// Skipped are UIDs the page read and didn't store (verification mail): the cursor remembers them, and
	// MembershipUIDs counts them as held, so a membership check doesn't read them again. Removed drops them.
	Skipped []uint32
	// Cursor is the provider cursor after the page (saved with the page).
	Cursor MailboxSyncCursor
	// Progress is mailbox_sync_state's progress columns (recordMailboxSyncProgress).
	// Phase "" leaves the progress as it is. The downloaded count is the generation's memberships after the
	// page; Remaining is what the sweep still has to read (estimated_total = downloaded + Remaining).
	Phase     string
	Remaining int
	Complete  bool
	// BaselineComplete marks the generation's baseline complete (markMailboxBaselineComplete).
	BaselineComplete bool
	UIDNext          uint32
	HighestModSeq    uint64

	// Notification and rules: the page's disposition, the alert window, now (Unix seconds), and the account's
	// enabled Direct rules (core/policy/rules records, already validated). RulesApply is false for an account
	// whose rules run elsewhere.
	Notification  NotificationDisposition
	AlertWindow   float64
	Now           float64
	Rules         []RuleDefinition
	RulesApply    bool
	JunkAvailable bool

	// Older marks a page read below the mailbox's floor (scroll past the window, provider.SyncOlder): the store
	// records it in the mailbox's paging state (sqlite direct_older_mail.go).
	Older *OlderPage
	// SparseHits marks on-demand sparse message downloads (such as Direct IMAP server search hits below the
	// floor): writes the messages and updates paging bookkeeping without overwriting core_sync_cursors,
	// mailbox_sync_state, or clearing older-mail failures.
	SparseHits bool
}

// OlderPage is what an older page's commit records: WindowFloor, the mailbox's floor before the page (the first
// older page's is kept: the window's own floor). A view's page (View, sqlite.AccountFolder.View) keeps the mailbox's
// floor (the commit's cursor is the one it had) and records the view's own: ViewFloor, 0 when the view is whole.
// WidenWindow marks a window-widening backfill page (Keep on this device increased): mail brought in belongs to
// the user's chosen window rather than user-paged copies, so WindowFloor is lowered (or kept at 0 if never paged).
type OlderPage struct {
	WindowFloor uint32
	View        string
	ViewFloor   uint32
	WidenWindow bool
}

// RuleDefinition is one enabled rule as the sync applies it: its ID, the label IDs it assigns, and its
// evaluation is done by Evaluate.
type RuleDefinition struct {
	ID       string
	LabelIDs []string
}

// RuleOutcome is what the rules decided for one message: the union of actions (D9 applied) and the matching
// rule IDs, sorted, that this device records (none for an account whose rules aren't this device's to run, CR-9),
// and whether the message's alert is silenced (Silence: also when nothing is recorded; a Suppress Notification
// action recorded silences it too).
type RuleOutcome struct {
	Actions        []string
	MatchedRuleIDs []string
	Silence        bool
}

// RuleEvaluator evaluates the account's rules against one message the page added to the Inbox.
type RuleEvaluator func(message IncomingMessage) RuleOutcome

// SyncPageResult is what a committed page did.
type SyncPageResult struct {
	// InsertedMessages are the canonical messages the page created.
	InsertedMessages []string
	// NewInbox are the messages the page added to the Inbox that weren't there before (rule candidates).
	NewInbox []string
	// NewMail and Suppressed are the page's alert candidates and the ones a rule silenced.
	NewMail    []string
	Suppressed []string
	// Changed are the messages the page touched.
	Changed []string
	// SoftDeleted are the messages the page erased (no mailbox holds them any more).
	SoftDeleted []string
	// LastSeq is the last core_changes seq the page wrote (0 when it wrote none).
	LastSeq int64
}
