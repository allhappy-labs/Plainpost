package store

import (
	"context"
	"errors"
	"slices"
)

// Reads are the store's read queries the core serves through `call` (phase 4 plan, "InboxProjectionSource in
// phase 4"): mailbox lists and counts, a conversation and its attachments, unread counts, mailboxes and mail
// sources, and the change log. Each mirrors the Swift `SQLiteMailStore` method named in its comment, row for
// row, so `CoreInboxProjectionSource` (P4-e1) can replace the GRDB read without the UI noticing.
//
// What stays with the host: account rows (the app DB keeps `accounts`, so a Sent list takes each account's Sent
// folder as an argument), and the app-DB definitions a read takes as its triage context (the reminder returns, the
// Inbox split tabs).
type Reads interface {
	// MailboxPage is one page of a mailbox list, newest first (`mailboxListMessages`, `folderListMessages`,
	// `flaggedListMessages`, `sentMailboxListMessages`, `doneListMessages`, by Kind).
	MailboxPage(ctx context.Context, query MailboxQuery) ([]MailboxListMessage, error)
	// MailboxCount is the size of a ListMailbox or ListSent list (`mailboxListMessageCount`,
	// `sentMailboxListMessageCount`); Limit is ignored.
	MailboxCount(ctx context.Context, query MailboxQuery) (int, error)
	// UnreadConversationCount is the number of a mailbox list's conversations with an unread message
	// (`mailboxUnreadConversationCounts`).
	UnreadConversationCount(ctx context.Context, path string, accounts AccountFilter, query string) (int, error)
	// FolderUnreadCounts is one account's unread messages per folder, with a Sync Node account's server counts
	// applied (`folderUnreadCounts`).
	FolderUnreadCounts(ctx context.Context, accountID string) (map[string]int, error)
	// FolderPaths is the folders FolderUnreadCounts lists, without the counts, sorted.
	FolderPaths(ctx context.Context, accountID string) ([]string, error)

	// ThreadDetail is the conversation that holds messageID, oldest first, as a reader opens it
	// (Swift's `completeConversation`, P4's GRDB projection source until P5-r2); nothing when the message isn't stored or belongs to
	// an account scope doesn't cover.
	ThreadDetail(ctx context.Context, messageID string, scope AccountFilter) ([]MessageSummary, error)
	// MessageSummary is one message with its body (`messageSummary(id:)`), nil when it isn't stored.
	MessageSummary(ctx context.Context, id string) (*MessageSummary, error)
	// MessageSummaries are the given messages, oldest first (`messageSummaries(ids:)`).
	MessageSummaries(ctx context.Context, ids []string) ([]MessageSummary, error)
	// ThreadMessages are a thread's live messages in one account, oldest first
	// (`messageSummaries(threadID:accountID:)`).
	ThreadMessages(ctx context.Context, threadID, accountID string) ([]MessageSummary, error)
	// LegacyInboxConversationMessageIDs are an account's live Inbox messages whose subject normalizes to
	// normalizedSubject (`legacyInboxConversationMessageIDs`).
	LegacyInboxConversationMessageIDs(ctx context.Context, accountID, normalizedSubject string) ([]string, error)
	// MessageAccountID is the account that holds a message: a membership's, else its thread's
	// (`accountID(forMessageID:)`).
	MessageAccountID(ctx context.Context, id string) (string, bool, error)
	// Thread is one thread row (`thread(id:)`), nil when it isn't stored.
	Thread(ctx context.Context, id string) (*Thread, error)
	// MessageAttachments are a message's stored attachments, in order (`incomingMessageAttachmentMetadata`).
	// A collection that fails Swift's checks is ErrInvalidAttachments.
	MessageAttachments(ctx context.Context, messageID string) ([]AttachmentMetadata, error)

	// Mailboxes are up to limit mailboxes of the accounts, by id (`mailboxes(limit:accountFilter:)`).
	Mailboxes(ctx context.Context, accounts AccountFilter, limit int) ([]Mailbox, error)
	// MailSources are the accounts the core holds mail sources for, by account id (the core's side of
	// `readAccounts` and `mailSource(accountID:)`: account rows stay in the app DB).
	MailSources(ctx context.Context) ([]MailSource, error)

	// ChangesSince are the change log's entries after seq, oldest first, at most limit (decision 10).
	ChangesSince(ctx context.Context, seq int64, limit int) ([]Change, error)
	// ChangeSetSince is the change log's entries after seq, at most limit, reduced to what they changed by ID
	// (client-runtime B1).
	ChangeSetSince(ctx context.Context, seq int64, limit int) (ChangeSet, error)
}

// ErrInvalidAttachments: a message's stored attachment rows break Swift's invariants (ordinals, part paths,
// names, sizes, digests); Swift throws "Stored incoming attachment collection is invalid." for the same rows.
var ErrInvalidAttachments = errors.New("core store: stored incoming attachment collection is invalid")

// AccountFilter says which accounts a read covers (Swift `MailboxAccountFilter`): every account, or a set of
// them. The zero value is the empty set, which reads nothing.
type AccountFilter struct {
	All bool     `json:"all,omitempty"`
	IDs []string `json:"ids,omitempty"`
}

// AllAccounts reads every account.
func AllAccounts() AccountFilter { return AccountFilter{All: true} }

// OnlyAccounts reads the given accounts.
func OnlyAccounts(ids ...string) AccountFilter { return AccountFilter{IDs: ids} }

// Covers reports whether the filter reads accountID.
func (f AccountFilter) Covers(accountID string) bool {
	return f.All || slices.Contains(f.IDs, accountID)
}

// ListKind picks a mailbox list.
type ListKind int

const (
	// ListMailbox is a path's messages across the filtered accounts, with an optional LIKE search
	// (`mailboxListMessages`). The Inbox leaves out what a Skip Inbox or Move to Junk rule holds.
	ListMailbox ListKind = iota + 1
	// ListFolder is one account's folder (`folderListMessages`).
	ListFolder
	// ListFlagged is the starred messages of the filtered accounts (`flaggedListMessages`).
	ListFlagged
	// ListSent is the Direct accounts' Sent folders (`sentMailboxListMessages`).
	ListSent
	// ListDone is the archived conversations (`doneListMessages`).
	ListDone
	// ListLabel is a label's conversations outside Trash and Spam (`labelListMessages`, P5-r2).
	ListLabel
	// ListMuted is the conversations naming a muted root (`messagesInThreads`, P5-r2).
	ListMuted
	// ListContact is the Contact pane's conversations with a person (`conversationsWith`, P5-r2).
	ListContact
	// ListSmartInbox is every live message by id, without its account (`smartInboxListMessages`, P5-r2).
	ListSmartInbox
)

// MailboxQuery is a mailbox list request; the fields a Kind reads are listed on it.
type MailboxQuery struct {
	Kind ListKind `json:"kind"`
	// Path: ListMailbox, ListFolder.
	Path string `json:"path,omitempty"`
	// AccountID: ListFolder.
	AccountID string `json:"accountID,omitempty"`
	// Accounts: ListMailbox, ListFlagged, ListSent.
	Accounts AccountFilter `json:"accounts"`
	// Query is the list search: ListMailbox, ListSent. Blank means none.
	Query string `json:"query,omitempty"`
	// SentMailboxes: ListSent; each account's configured Sent folder (`accounts.sent_mailbox`, which stays in
	// the app DB). Accounts.All means every account listed here.
	SentMailboxes []SentMailbox `json:"sentMailboxes,omitempty"`
	// Done: ListDone.
	Done []DonePaths `json:"done,omitempty"`
	// LabelID: ListLabel.
	LabelID string `json:"labelID,omitempty"`
	// Roots: ListMuted; each a muted thread's root as MailRule.normalizedMessageID writes it.
	Roots []string `json:"roots,omitempty"`
	// AccountRoots: ListMuted instead of Roots; each account's roots find only that account's mail (the entries of
	// accounts Accounts covers).
	AccountRoots []AccountRoots `json:"accountRoots,omitempty"`
	// Address and OwnAddresses: ListContact; the host normalizes them.
	Address      string   `json:"address,omitempty"`
	OwnAddresses []string `json:"ownAddresses,omitempty"`
	// ExcludedPaths: ListFlagged; a message whose own path is one of its account's paths here (ASCII
	// case-insensitively) is left out: the Starred mailbox's Trash and Junk, as the host judges folder roles.
	ExcludedPaths []AccountPaths `json:"excludedPaths,omitempty"`
	// UnreadOnly: the host shows only the list's unread rows (core-api-v1 mailboxQuery.unreadOnly). The rows are the
	// same; a folder-backed list's older mail is then each account-folder's unread mail (sqlite.ListFolders).
	UnreadOnly bool `json:"unreadOnly,omitempty"`
	// Limit is the page size; below 1 counts as 1.
	Limit int `json:"limit"`
}

// AccountPaths are one account's folder paths (MailboxQuery.ExcludedPaths).
type AccountPaths struct {
	AccountID string   `json:"accountID"`
	Paths     []string `json:"paths"`
}

// AccountRoots are one account's muted threads' roots (MailboxQuery.AccountRoots).
type AccountRoots struct {
	AccountID string   `json:"accountID"`
	Roots     []string `json:"roots"`
}

// SentMailbox is an account's configured Sent folder.
type SentMailbox struct {
	AccountID string `json:"accountID"`
	Path      string `json:"path"`
}

// DonePaths are the folders the Done view reads for one account (Swift `DoneMailboxPaths`).
type DonePaths struct {
	AccountID string   `json:"accountID"`
	Archive   string   `json:"archive"`
	Excluded  []string `json:"excluded"`
	Sent      *string  `json:"sent"`
}

// MailboxListMessage is one row of a mailbox list (Swift `MailboxListMessage`). Times are seconds since 1970.
type MailboxListMessage struct {
	ID                  string   `json:"id"`
	ThreadID            *string  `json:"threadID"`
	From                string   `json:"from"`
	FromDisplayName     *string  `json:"fromDisplayName"`
	Subject             string   `json:"subject"`
	Preview             string   `json:"preview"`
	SmartCategory       string   `json:"smartCategory"`
	SmartPriority       string   `json:"smartPriority"`
	SmartRequiresAction bool     `json:"smartRequiresAction"`
	SmartConfidence     *float64 `json:"smartConfidence"`
	Labels              []string `json:"labels"`
	IsSeen              bool     `json:"isSeen"`
	IsFlagged           bool     `json:"isFlagged"`
	MailboxPath         string   `json:"mailboxPath"`
	IsDeleted           bool     `json:"isDeleted"`
	SentAt              *float64 `json:"sentAt"`
	AccountID           *string  `json:"accountID"`
	// ReturnedReminderAt is the reminder chip, set only by a read given a triage context (P5-T1).
	ReturnedReminderAt *float64 `json:"returnedReminderAt,omitempty"`
}

// MessageSummary is one message with its body (Swift `MessageSummary` as `decodeMessage` reads it). Bcc is read
// only by MessageSummary (Swift's other summary queries don't select it).
type MessageSummary struct {
	ID              string           `json:"id"`
	ThreadID        *string          `json:"threadID"`
	From            string           `json:"from"`
	FromDisplayName *string          `json:"fromDisplayName"`
	Subject         string           `json:"subject"`
	Preview         string           `json:"preview"`
	Body            string           `json:"body"`
	BodyHTML        *string          `json:"bodyHTML"`
	SmartCategory   string           `json:"smartCategory"`
	Labels          []string         `json:"labels"`
	IsSeen          bool             `json:"isSeen"`
	IsFlagged       bool             `json:"isFlagged"`
	Bcc             []string         `json:"bcc"`
	ListUnsubscribe *ListUnsubscribe `json:"listUnsubscribe"`
	MailboxPath     string           `json:"mailboxPath"`
	IsDeleted       bool             `json:"isDeleted"`
	SentAt          *float64         `json:"sentAt"`
	RFCMessageID    *string          `json:"rfcMessageID"`
	InReplyTo       *string          `json:"inReplyTo"`
	References      []string         `json:"references"`
	ReplyTo         *string          `json:"replyTo"`
	To              []string         `json:"to"`
	Cc              []string         `json:"cc"`
	// ConversationKey is messages.conversation_key (conversation-key-v1), nil when the row has none.
	ConversationKey *string `json:"conversationKey,omitempty"`
}

// ListUnsubscribe is a message's List-Unsubscribe links (Swift `ListUnsubscribe`).
type ListUnsubscribe struct {
	HTTPSURL *string `json:"httpsURL"`
	Mailto   *string `json:"mailto"`
	OneClick bool    `json:"oneClick"`
}

// Thread is a thread row (Swift `MailThread`).
type Thread struct {
	ID                string   `json:"id"`
	AccountID         string   `json:"accountID"`
	SubjectNormalized string   `json:"subjectNormalized"`
	ParticipantEmails []string `json:"participantEmails"`
}

// AttachmentMetadata is one stored attachment of a message (Swift `SQLiteIncomingAttachmentMetadata`).
type AttachmentMetadata struct {
	PartPath  string  `json:"partPath"`
	Filename  string  `json:"filename"`
	MIMEType  *string `json:"mimeType"`
	ByteCount int64   `json:"byteCount"`
	SHA256    string  `json:"sha256"`
	ContentID *string `json:"contentID"`
	// Pending: the part's bytes are not on the device (issue #60): the sync left a part this large for when it is
	// opened. ByteCount is then the size the server declares, SHA256 is empty, and DownloadAttachments fetches it.
	Pending bool `json:"pending,omitempty"`
}

// Mailbox is a mailbox row (Swift `Mailbox`).
type Mailbox struct {
	ID           string  `json:"id"`
	AccountID    string  `json:"accountID"`
	Name         string  `json:"name"`
	Path         string  `json:"path"`
	SpecialUse   *string `json:"specialUse"`
	IsSelectable bool    `json:"isSelectable"`
}

// MailSource is an account's mail source row (`account_mail_sources`). An account without one reads as Direct
// in Swift (`mailSource(accountID:)`).
type MailSource struct {
	AccountID        string  `json:"accountID"`
	Kind             string  `json:"kind"`
	Mode             *string `json:"mode"`
	NodeID           *string `json:"nodeID"`
	LogicalMailboxID *string `json:"logicalMailboxID"`
	ProviderIdentity *string `json:"providerIdentity"`
	Generation       int64   `json:"generation"`
}

// Change is one entry of the durable change log (`core_changes`, decision 10).
type Change struct {
	Seq     int64    `json:"seq"`
	Kind    string   `json:"kind"`
	IDs     []string `json:"ids"`
	Created float64  `json:"created"`
	// Detail is what the change carries beyond its IDs (nil for most kinds).
	Detail *ChangeDetail `json:"detail,omitempty"`
	// Source is a sourceChanged change's flip (P6-e; nil for the other kinds).
	Source *SourceChange `json:"source,omitempty"`
	// AccountIDs and ThreadIDs are the accounts and threads the change touched, as its transaction saw them, sorted
	// (client-runtime B1; empty: none). Overflow: the change named more than ChangeIDsBound ids, so IDs and
	// ThreadIDs are empty and a reader reloads the kind's scope in full.
	AccountIDs []string `json:"accountIDs,omitempty"`
	ThreadIDs  []string `json:"threadIDs,omitempty"`
	Overflow   bool     `json:"overflow,omitempty"`
}

// ChangeIDsBound is the most ids one change log entry names (client-runtime B1): a change over it logs none and
// overflow (core-api-v1 coreChange ids maxItems).
const ChangeIDsBound = 500

// ChangeSetIDsBound is the most messages, and the most conversations, a ChangeSet names: a set over it names
// neither and unnames the mailbox scope (core-api-v1 changeSetSinceResult messages maxItems).
const ChangeSetIDsBound = 5000

// Change scopes (MailStoreChangeSignal's): what a reader of a ChangeSet reloads in full.
const (
	ScopeMailbox    = "mailbox"
	ScopeAccounts   = "accounts"
	ScopeOperations = "operations"
	ScopeAll        = "all"
)

// ChangeSet is the change log's entries after a seq reduced to what they changed, by ID (client-runtime B1,
// ChangeSetSince): the store as it is when read, not as each entry saw it. Every list is sorted, each ID once.
type ChangeSet struct {
	// ThroughSeq is the last seq read (the asked seq when none was); More: entries after it are left.
	ThroughSeq int64
	More       bool
	// Reset: the log can't go on from the asked seq (entries after it were trimmed, or it is past the log's end).
	Reset bool
	// Unnamed are the scopes that changed without naming what in them did (ScopeMailbox, …): reload in full.
	Unnamed []string
	// Accounts whose account-level state changed (an accounts entry, a source flip).
	Accounts      []string
	Conversations []ChangedConversation
	Messages      []ChangedMessage
	Drafts        []string
	Labels        []string
	// Intents are operation IDs (intentChanged and operations entries).
	Intents []string
	Kinds   []string
	// Entries is how many entries were read; OldestCreated and NewestCreated are the first and last one's commit time.
	Entries                      int
	OldestCreated, NewestCreated float64
}

// ChangedConversation is one thread a change touched: Removed when it holds no live message any more. AccountID is
// the thread's ("" when the thread is gone).
type ChangedConversation struct {
	ThreadID  string
	AccountID string
	Removed   bool
}

// ChangedMessage is one message a mail change named: Removed when gone or soft-deleted. AccountID and ThreadID are
// its row's ("" when gone, or a message with no thread).
type ChangedMessage struct {
	MessageID string
	AccountID string
	ThreadID  string
	Removed   bool
}

// SourceChange is one account source write (phase 6 plan, decision 7), the detail of a sourceChanged change. From
// and To are "direct", "node" or "fallback" (From nil: the account had no source row); Generation is the new one;
// EndDirectWork is set when the account left direct sync, so the host ends its Direct work recorded at an older
// generation.
type SourceChange struct {
	Account       string  `json:"account"`
	From          *string `json:"from,omitempty"`
	To            string  `json:"to"`
	Generation    int64   `json:"generation"`
	EndDirectWork bool    `json:"endDirectWork"`
}

// ChangeDetail is a change's core_changes.detail (Spec A phase 5, decision 10): a rethreaded change's move, message
// from thread From (nil: it had none) to thread To.
type ChangeDetail struct {
	Message string  `json:"message"`
	From    *string `json:"from,omitempty"`
	To      string  `json:"to"`
}
