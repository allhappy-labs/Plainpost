// Package provider owns the Sync Node's bounded, provider-authoritative mail seam.
package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/policy/folders"
	"io"
	netmail "net/mail"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
	"github.com/allhappy-labs/plainpost/services/core/provider/netfailure"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var (
	ErrInvalid        = errors.New("provider input is invalid")
	ErrUnsupported    = errors.New("provider operation is unsupported")
	ErrAuthentication = errors.New("provider authentication failed")
	ErrPermission     = errors.New("provider permission denied")
	ErrNotFound       = errors.New("provider object was not found")
	ErrConflict       = errors.New("provider state conflicts")
	ErrRateLimited    = errors.New("provider rate limited")
	ErrUnavailable    = errors.New("provider unavailable")
	ErrProtocol       = errors.New("provider protocol invalid")
	ErrTLS            = errors.New("provider TLS rejected")
	// ErrCertificateRefused is the cause a TagTLS error keeps when this side refused the server's certificate
	// (issue #51): the only cause besides a context's that NewError keeps, and it names nothing about the server.
	ErrCertificateRefused = errors.New("provider certificate refused")
	ErrResourceLimit      = errors.New("provider resource limit exceeded")
	ErrClosed             = errors.New("provider session is closed")
	// ErrMailboxLimit: the tenant already holds as many provider accounts as
	// the Node's PLAINPOST_NODE_MAILBOXES_PER_TENANT allows.
	ErrMailboxLimit = errors.New("tenant mailbox limit reached")
)

// MaxPageChanges bounds every change of one sync page, the flag and label
// updates and removals included; SyncRequest.PageSize bounds only the
// messages a page reads in full.
const MaxPageChanges = 500

const (
	maxTextBytes = 1 << 20
	// MaxMessageBytes bounds one appended or submitted RFC 5322 message: a Node draft is
	// at most mail.MaxDraftRFC5322Bytes, and its APPEND to Drafts, its SMTP submission and
	// its Sent copy carry those exact bytes. imap/wire's APPEND literal bound matches it.
	MaxMessageBytes = mail.MaxDraftRFC5322Bytes
	maxPartBytes    = 50 << 20
	// The transfer-encoded IMAP literal of a part is bounded separately, by its
	// encoding and BODYSTRUCTURE size (runtime.go's partWireMaximum);
	// fetchedPart remains the authority for decoded bytes.
	maxIdentifierBytes = 512
	maxCatalogRows     = 4096
	maxPageChanges     = MaxPageChanges
	// MaxKnownRawIDs bounds the committed membership a reconcile compares
	// with UID SEARCH; it matches the wire's UID SEARCH bound, so every
	// stored member of a mailbox the sync can read takes part.
	MaxKnownRawIDs           = 1 << 21
	maxFlagsOrLabels         = 256
	maxOperationIDBytes      = 512
	maxProviderReference     = 256
	maxRecipients            = 256
	maxRecipientAddressBytes = 320
	maxCursorBytes           = 512
	maxWait                  = 25 * time.Minute
	maxRetryAfter            = 24 * time.Hour
)

type ProviderKind string

const (
	ProviderGmail   ProviderKind = "gmail"
	ProviderICloud  ProviderKind = "icloud"
	ProviderGeneric ProviderKind = "generic"
)

type AuthenticationKind string

const (
	AuthenticationOAuthBearer AuthenticationKind = "oauth_bearer"
	AuthenticationAppPassword AuthenticationKind = "app_password"
	AuthenticationPassword    AuthenticationKind = "password"
)

type TransportSecurity string

const (
	TransportImplicitTLS     TransportSecurity = "implicit_tls"
	TransportSTARTTLS        TransportSecurity = "starttls"
	TransportLoopbackFixture TransportSecurity = "loopback_fixture"
	// TransportOnThisMac is plaintext IMAP to a server on this machine (Proton Mail Bridge on 127.0.0.1), as
	// Swift's PlaintextIMAPClient for a loopback host. Only a device session that sets
	// SessionConfig.AllowLoopbackPlaintext takes it, and only to a loopback host and peer; the Node never does.
	TransportOnThisMac TransportSecurity = "on_this_mac"
)

type SentPolicy string

const (
	SentProviderManaged SentPolicy = "provider_managed"
	SentAppendRequired  SentPolicy = "append_required"
	SentDisabled        SentPolicy = "disabled"
)

type ChangeMode string

const (
	ChangeIdle ChangeMode = "idle"
	ChangePoll ChangeMode = "poll"
)

type MoveMode string

const (
	MoveNative         MoveMode = "native_move"
	MoveCopyUIDExpunge MoveMode = "copy_uid_expunge"
	MoveUnsupported    MoveMode = "unsupported"
)

type DeleteMode string

const (
	DeleteMoveToTrash DeleteMode = "move_to_trash"
	DeleteGmailTrash  DeleteMode = "gmail_trash_label"
	DeleteUnsupported DeleteMode = "unsupported"
)

type LabelMode string

const (
	LabelGmailLabels      LabelMode = "gmail_labels"
	LabelFolderMembership LabelMode = "folder_membership"
)

type AppendMode string

const (
	AppendWithUID     AppendMode = "append_uid"
	AppendWithoutUID  AppendMode = "append_without_uid"
	AppendUnsupported AppendMode = "unsupported"
)

// ProviderSession is intentionally composed only from Plainpost semantic types.
type ProviderSession interface {
	MailAuthority
	ProviderChangeStream
	Capabilities() ProviderCapabilities
	Close() error
}
type MailAuthority interface {
	DiscoverMailboxes(context.Context) (MailboxCatalog, error)
	Synchronize(context.Context, SyncRequest) (SyncPage, error)
	FetchPart(context.Context, PartRequest) (FetchedPart, error)
	Apply(context.Context, Operation) (OperationOutcome, error)
}
type ProviderChangeStream interface {
	WaitForChange(context.Context, ChangeRequest) (ChangeSignal, error)
}

type ProviderCapabilities struct {
	Provider         ProviderKind
	Authentication   AuthenticationKind
	IMAPTransport    TransportSecurity
	SMTPTransport    TransportSecurity
	ChangeMode       ChangeMode
	MoveMode         MoveMode
	DeleteMode       DeleteMode
	LabelMode        LabelMode
	AppendMode       AppendMode
	SentPolicy       SentPolicy
	ConditionalStore bool
	SMTPUTF8         bool
}

func (c ProviderCapabilities) Validate() error {
	if !c.Provider.valid() || !c.Authentication.valid() || !c.IMAPTransport.productionValid() || !c.SMTPTransport.productionValid() || !c.ChangeMode.valid() || !c.MoveMode.valid() || !c.DeleteMode.valid() || !c.LabelMode.valid() || !c.AppendMode.valid() || !c.SentPolicy.valid() {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	return nil
}

type MailboxRef struct {
	Logical  identity.LogicalMailboxID
	Provider mail.ProviderMailbox
	// ExpectedUIDValidity is private mutation-time remote authority supplied
	// from the active durable provider row. It never crosses node-sync wire or
	// becomes durable journal identity: local Provider.Epoch remains that
	// stable recovery coordinate.
	ExpectedUIDValidity uint32
}

func (r MailboxRef) Validate() error {
	if err := r.Provider.Validate(); err != nil {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	return nil
}

// SpecialUse and ProviderMailboxDescriptor are the folder policy's role and mailbox row
// (core/policy/folders), which decides the roles.
type SpecialUse = folders.SpecialUse

const (
	SpecialUseNone    = folders.SpecialUseNone
	SpecialUseInbox   = folders.SpecialUseInbox
	SpecialUseSent    = folders.SpecialUseSent
	SpecialUseDrafts  = folders.SpecialUseDrafts
	SpecialUseTrash   = folders.SpecialUseTrash
	SpecialUseJunk    = folders.SpecialUseJunk
	SpecialUseArchive = folders.SpecialUseArchive
	SpecialUseAll     = folders.SpecialUseAll
)

type ProviderMailboxDescriptor = folders.Mailbox
type MailboxCatalog struct{ Mailboxes []ProviderMailboxDescriptor }

func (c MailboxCatalog) Validate() error {
	if len(c.Mailboxes) > maxCatalogRows {
		return NewError(TagResourceLimit, RetryNever, 0, nil)
	}
	roles := make(map[SpecialUse]struct{})
	ids := make(map[string]struct{}, len(c.Mailboxes))
	for _, row := range c.Mailboxes {
		if !bounded(row.ID, maxIdentifierBytes, true) || !bounded(row.DisplayName, maxIdentifierBytes, false) || !row.SpecialUse.Valid() {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
		if _, exists := ids[row.ID]; exists {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
		ids[row.ID] = struct{}{}
		if row.Selectable && row.SpecialUse != SpecialUseNone {
			if _, exists := roles[row.SpecialUse]; exists {
				return NewError(TagInvalid, RetryNever, 0, nil)
			}
			roles[row.SpecialUse] = struct{}{}
		}
	}
	return nil
}

type ProviderCursor string
type SyncMode string

const (
	SyncBaseline    SyncMode = "baseline"
	SyncIncremental SyncMode = "incremental"
	SyncReconcile   SyncMode = "reconcile"
	// SyncOlder reads one page of a device's windowed mailbox below its Floor (scroll past the window,
	// docs/plans/2026-12-02-scroll-past-window-design.md, decision 3): the PageSize highest UIDs at or below Floor,
	// newest first, each one the caller doesn't hold (Membership) read in full. The page's Floor is the highest UID
	// left below them (0: nothing older is left), its NextCursor the request's Cursor unchanged (the steady state's
	// checkpoint is not this page's to move), HasMore false. It must carry a Cursor, a Floor above 0 and Membership.
	// With OlderSearch it reads the UIDs at or below Floor matching it instead, and its Floor is the highest matching
	// UID left below them.
	SyncOlder SyncMode = "older"
)

type SyncRequest struct {
	Mailbox  MailboxRef
	Cursor   ProviderCursor
	Mode     SyncMode
	PageSize uint16
	// Membership reads the caller's committed membership of the mailbox: its
	// raw IDs in ascending UID order, read from the database rather than from
	// process-local provider state that could advance before a commit. A
	// SyncReconcile and a SyncOlder must carry it, and no other mode may. The provider calls
	// it at most once per page and only when the page needs it: a reconcile
	// of a mailbox whose counts show no change since its last verified page
	// never reads it.
	Membership func(context.Context) ([]string, error)
	// CompareMembership makes a reconcile compare the mailbox's count with
	// the Node's membership even when the cursor's verified observation
	// agrees: the Node changed the mailbox itself and asked for the check.
	CompareMembership bool
	// Newest makes a first sync (SyncBaseline without a cursor) read only the newest Newest messages of the
	// mailbox: the page's Floor is then the UID below them, and nothing at or below it is read. Zero reads
	// the whole mailbox (the Node). A device keeps older mail for a historical sync.
	Newest uint32
	// Since makes a first sync (SyncBaseline without a cursor, Newest == 0) read only messages from Since
	// onward (IMAP UID SEARCH SINCE <dd-Mon-yyyy> UTC), setting Floor to the UID below them; on SyncOlder
	// (without OlderSearch) it backfills older mail below Floor down to Since and sets HasMore while more
	// pages within the date window remain.
	Since *time.Time
	// SweepFlags makes a reconcile of a mailbox without CONDSTORE compare its membership and sweep every
	// message's flags now, whenever its last check was (verifyIntervalWithoutModSeq paces it otherwise). A
	// device's user refresh sets it: Swift read every flag on each. Zero (the Node) keeps the pacing.
	SweepFlags bool
	// Floor is the UID at or below which a steady-state sync never reads a message the caller doesn't hold:
	// mail a device left for a historical sync. Zero (the Node) reads every missing message. A historical
	// sync lowers it, and so does each SyncOlder page. A SyncOlder reads below it.
	Floor uint32
	// OlderSearch makes a SyncOlder read a view's page instead of the mailbox's: the PageSize highest UIDs at or below
	// Floor that match it ("Device views page too"). No other mode may carry it.
	OlderSearch *OlderSearch
}

// OlderSearch is a view a SyncOlder page reads (SyncRequest.OlderSearch): the messages flagged (Flagged), unseen
// (Unseen) and, with HeaderRoots, of those threads: a Message-ID, In-Reply-To or References header containing one of
// them (IMAP HEADER is a substring search, so a root also finds itself in angle brackets). All the criteria given must
// hold; at least one is given, and at most MaxOlderSearchRoots roots. A root that isn't printable ASCII or holds a
// quote or a backslash can't be named in a quoted string and is left out (a page of roots all left out matches
// nothing).
type OlderSearch struct {
	Flagged     bool
	Unseen      bool
	HeaderRoots []string
}

// MaxOlderSearchRoots is the most roots one OlderSearch names (a muted view's bound, mailmode.MaxViewFilterRoots).
const MaxOlderSearchRoots = 256

func (s OlderSearch) valid() bool {
	return (s.Flagged || s.Unseen || len(s.HeaderRoots) > 0) && len(s.HeaderRoots) <= MaxOlderSearchRoots
}

type SyncPage struct {
	Mailbox             MailboxRef
	Changes             []ProviderMessageChange
	NextCursor          ProviderCursor
	HasMore             bool
	ObservedUIDValidity uint32
	EpochReset          bool
	// Remaining counts the messages this sweep still has to read after the
	// page. It only reports progress; HasMore decides whether to continue.
	Remaining uint32
	// Floor is set by the first page of a SyncRequest.Newest baseline that left older mail unread: the
	// highest UID it left. The caller keeps it and passes it as SyncRequest.Floor. A SyncOlder page sets it to
	// the highest UID it left below what it read, 0 when nothing older is left.
	Floor uint32
	// ReconcileNeeded is set by a SyncIncremental page that saw the mailbox hold fewer messages than its last
	// verified count and the new mail explain: something the caller holds was expunged or moved away. An
	// incremental page reads new mail and flags only, so the caller follows it with a SyncReconcile now. Without
	// it a message archived or deleted elsewhere stayed until the next scheduled reconcile, which on a busy
	// mailbox kept being put off (DS-6, NS-4).
	ReconcileNeeded bool
}

type ChangeSignalKind string

const (
	SignalProviderChange      ChangeSignalKind = "provider_change"
	SignalPollDue             ChangeSignalKind = "poll_due"
	SignalEpochMayHaveChanged ChangeSignalKind = "epoch_may_have_changed"
)

type ChangeRequest struct {
	Mailbox     MailboxRef
	Cursor      ProviderCursor
	MaximumWait time.Duration
	// Check asks only whether mail arrived since the mailbox was last
	// watched (one SELECT), without IDLE or poll pacing: a short look
	// between another folder's sync pages.
	Check bool
}
type ChangeSignal struct {
	Mailbox MailboxRef
	Kind    ChangeSignalKind
}

type ChangeKind string

const (
	ChangeUpsert            ChangeKind = "upsert"
	ChangeMembershipRemoved ChangeKind = "membership_removed"
	// ChangeSkipped names one message the sync could not keep even as a
	// minimal message. It carries no content; SkipTag says why. The caller
	// records it durably and the cursor moves past it, so one unreadable
	// message never stops its mailbox. Every later sweep tries it again.
	ChangeSkipped ChangeKind = "skipped"
	// ChangeMetadata carries only the current flags and labels of a message
	// the Node already holds: a steady-state sync reads them, never its
	// headers or bodies again. Flags and Labels are set; Message is nil.
	ChangeMetadata ChangeKind = "metadata"
)

type MessageFlag string

const (
	FlagSeen     MessageFlag = "seen"
	FlagAnswered MessageFlag = "answered"
	FlagFlagged  MessageFlag = "flagged"
	FlagDraft    MessageFlag = "draft"
	FlagDeleted  MessageFlag = "deleted"
)

type PartDisposition string

const (
	DispositionNone       PartDisposition = "none"
	DispositionInline     PartDisposition = "inline"
	DispositionAttachment PartDisposition = "attachment"
)

type BodyState string

const (
	BodyComplete         BodyState = "complete"
	BodyAbsent           BodyState = "absent"
	BodyMalformed        BodyState = "malformed"
	BodyOmittedOversized BodyState = "omitted_oversized"
)

type Address struct {
	DisplayName string
	Mailbox     string
}
type ProviderLabel struct {
	ID          string
	DisplayName string
}
type BodyValue struct {
	State BodyState
	Value string
}
type ProviderMessageRef struct {
	Mailbox MailboxRef
	RawID   string
}
type ProviderMessageChange struct {
	Kind    ChangeKind
	Ref     ProviderMessageRef
	Message *NormalizedMessage
	// SkipTag is set only for ChangeSkipped.
	SkipTag ErrorTag
	// Flags and Labels are set only for ChangeMetadata.
	Flags  []MessageFlag
	Labels []ProviderLabel
}
type NormalizedMessage struct {
	RFCMessageID     string
	ProviderStableID string
	ProviderThreadID string
	InReplyTo        []string
	References       []string
	From             []Address
	Sender           *Address
	ReplyTo          []Address
	To               []Address
	CC               []Address
	BCC              []Address
	Subject          string
	ReceivedAt       time.Time
	SentAt           *time.Time
	Flags            []MessageFlag
	Labels           []ProviderLabel
	TextBody         BodyValue
	HTMLBody         BodyValue
	Parts            []PartDescriptor
	CalendarParts    []CalendarPart
	// ListUnsubscribe and ListUnsubscribePost are the unfolded header values;
	// "" when absent or not storable (listUnsubscribeHeader).
	ListUnsubscribe     string
	ListUnsubscribePost string
	// RawHeader is the message's header block as the server sent it (BODY[HEADER]), for a caller that reads
	// headers the normalized fields leave out (the device import's classifier and verification check). Empty
	// for a minimal message. Never serialized.
	RawHeader string `json:"-"`

	// partDescriptors is runtime-only synchronization metadata.  Parts exposes
	// attachments to callers; this index additionally records display-body
	// leaves so FetchPart can retain a descriptor derived during synchronization
	// instead of inventing one later.
	partDescriptors       []PartDescriptor
	partTransferEncodings map[string]string
}

func (m NormalizedMessage) partTransferEncoding(path string) string {
	if m.partTransferEncodings == nil {
		return ""
	}
	return m.partTransferEncodings[path]
}

// DecodedPartSize is part's size once its transfer encoding is undone, from the size the server declared for it on
// the wire: an estimate for base64 (57 bytes in each 76-character line and its line break), the wire size itself
// for any other encoding (quoted-printable decodes to less, never to more) and for a part this message has no
// encoding for. Zero when the server declared no size.
func (m NormalizedMessage) DecodedPartSize(part PartDescriptor) uint64 {
	wire := part.DeclaredSize
	if m.partTransferEncoding(part.Path) == "base64" {
		return wire/78*57 + (wire%78)*3/4
	}
	return wire
}

type PartDescriptor struct {
	Path         string
	Filename     string
	MIMEType     string
	Disposition  PartDisposition
	ContentID    string
	DeclaredSize uint64
}
type PartRequest struct {
	Ref          ProviderMessageRef
	Path         string
	ExpectedSize *uint64
}
type FetchedPart interface {
	io.ReadCloser
	Descriptor() PartDescriptor
	BytesRead() uint64
	SHA256() ([sha256.Size]byte, bool)
}

// OperationKind is the shared closed mutation vocabulary. The alias preserves
// the Task 4 API while durable mail records use the same underlying type.
type OperationKind = vocabulary.OperationKind

const (
	OperationSetFlags  = vocabulary.OperationSetFlags
	OperationSetLabels = vocabulary.OperationSetLabels
	OperationMove      = vocabulary.OperationMove
	OperationDelete    = vocabulary.OperationDelete
	OperationAppend    = vocabulary.OperationAppend
	OperationSubmit    = vocabulary.OperationSubmit
)

type SetFlagsOperation struct {
	Ref                 ProviderMessageRef
	Add                 []MessageFlag
	Remove              []MessageFlag
	ExpectedModSequence *uint64
	// RequireExisting asks the provider to confirm the message is still at Ref after the store. IMAP answers OK to
	// a UID STORE of a UID that is gone (moved or expunged by another client), so without it a store that changed
	// nothing reads as applied; with it that is TagNotFound.
	RequireExisting bool
}
type SetLabelsOperation struct {
	Ref    ProviderMessageRef
	Add    []ProviderLabel
	Remove []ProviderLabel
}
type MoveOperation struct {
	Ref         ProviderMessageRef
	Destination MailboxRef
	// Archive marks a move to the archive role. Gmail archives by dropping
	// only the Inbox label (from INBOX a move to All Mail, elsewhere a label
	// removal; see moveUIDs); any other move, Gmail's included, moves the message.
	// It is re-derived from the signed kind on every resolution.
	Archive bool
	// Duplicates are the other UIDs of Ref's mailbox holding the same
	// message (one Message-ID): Purelymail sometimes delivers one message
	// more than once. They move with Ref in the same UID command, so an
	// action on the message acts on every copy (the apps' moveDuplicates;
	// imap-transcripts `generic-duplicate-uids-move-every-copy`).
	Duplicates []string
}
type DeleteOperation struct {
	Ref ProviderMessageRef
	// Duplicates are Ref's other copies, as for MoveOperation; they are
	// deleted with Ref (`generic-duplicate-uids-delete-every-copy`).
	Duplicates []string
}

// MaxDuplicateCopies bounds a move's or delete's duplicate UIDs, so its UID
// set stays a short command.
const MaxDuplicateCopies = 32

// validDuplicates holds duplicate copies to canonical UIDs, distinct from ref
// and each other, at most MaxDuplicateCopies.
func validDuplicates(ref ProviderMessageRef, duplicates []string) bool {
	if len(duplicates) > MaxDuplicateCopies {
		return false
	}
	seen := make(map[string]struct{}, len(duplicates)+1)
	seen[ref.RawID] = struct{}{}
	for _, rawID := range duplicates {
		if !validRawID(rawID) {
			return false
		}
		if _, repeated := seen[rawID]; repeated {
			return false
		}
		seen[rawID] = struct{}{}
	}
	return true
}

// copiesUIDSet is the UID set of ref and its duplicates, ref first.
func copiesUIDSet(ref ProviderMessageRef, duplicates []string) string {
	if len(duplicates) == 0 {
		return ref.RawID
	}
	return ref.RawID + "," + strings.Join(duplicates, ",")
}

type AppendPurpose string

const (
	AppendDraft    AppendPurpose = "draft"
	AppendSentCopy AppendPurpose = "sent_copy"
)

type AppendOperation struct {
	Destination MailboxRef
	Flags       []MessageFlag
	Message     []byte
	MessageID   string
	Purpose     AppendPurpose
}
type SubmitOperation struct {
	EnvelopeFrom string
	Recipients   []string
	// BCC is envelope-only recipient data. It is deliberately not represented
	// in Message, so the fixture and real SMTP peer can prove no Bcc header is
	// disclosed while still delivering to blind recipients.
	BCC       []string
	Message   []byte
	MessageID string
}

func (s SubmitOperation) EnvelopeRecipients() []string {
	result := make([]string, 0, len(s.Recipients)+len(s.BCC))
	result = append(result, s.Recipients...)
	result = append(result, s.BCC...)
	return result
}

type Operation struct {
	ID        string
	Kind      OperationKind
	SetFlags  *SetFlagsOperation
	SetLabels *SetLabelsOperation
	Move      *MoveOperation
	Delete    *DeleteOperation
	Append    *AppendOperation
	Submit    *SubmitOperation
}

func (o Operation) Validate() error {
	if !bounded(o.ID, maxOperationIDBytes, true) {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	count := 0
	if o.SetFlags != nil {
		count++
	}
	if o.SetLabels != nil {
		count++
	}
	if o.Move != nil {
		count++
	}
	if o.Delete != nil {
		count++
	}
	if o.Append != nil {
		count++
	}
	if o.Submit != nil {
		count++
	}
	if count != 1 {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	switch o.Kind {
	case OperationSetFlags:
		if o.SetFlags == nil || !validProviderMessageRef(o.SetFlags.Ref) || !validFlags(o.SetFlags.Add) || !validFlags(o.SetFlags.Remove) || !disjointFlags(o.SetFlags.Add, o.SetFlags.Remove) || (o.SetFlags.ExpectedModSequence != nil && *o.SetFlags.ExpectedModSequence == 0) {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
	case OperationSetLabels:
		if o.SetLabels == nil || !validProviderMessageRef(o.SetLabels.Ref) || !validLabels(o.SetLabels.Add) || !validLabels(o.SetLabels.Remove) || !disjointLabels(o.SetLabels.Add, o.SetLabels.Remove) {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
	case OperationMove:
		if o.Move == nil || !validProviderMessageRef(o.Move.Ref) || !validDuplicates(o.Move.Ref, o.Move.Duplicates) || o.Move.Destination.Validate() != nil {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
	case OperationDelete:
		if o.Delete == nil || !validProviderMessageRef(o.Delete.Ref) || !validDuplicates(o.Delete.Ref, o.Delete.Duplicates) {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
	case OperationAppend:
		if o.Append == nil || o.Append.Destination.Validate() != nil || !validFlags(o.Append.Flags) || !o.Append.Purpose.valid() || !validRFCMessage(o.Append.Message, o.Append.MessageID) {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
	case OperationSubmit:
		if o.Submit == nil || !validSubmit(*o.Submit) {
			return NewError(TagInvalid, RetryNever, 0, nil)
		}
	default:
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	return nil
}

// BindsVerifiedMailboxAuthority confirms every provider mailbox reference in
// a mutation semantic operation belongs to the verified logical mailbox and
// carries the private remote UIDVALIDITY expected by its eventual IMAP
// command. Provider epochs identify provider resources and deliberately are
// never compared to the signed logical writer-authority epoch.
func (o Operation) BindsVerifiedMailboxAuthority(logical identity.LogicalMailboxID) bool {
	if logical == (identity.LogicalMailboxID{}) {
		return false
	}
	match := func(mailbox MailboxRef) bool {
		return mailbox.Logical == logical && mailbox.ExpectedUIDValidity != 0
	}
	switch o.Kind {
	case OperationSetFlags:
		return o.SetFlags != nil && match(o.SetFlags.Ref.Mailbox)
	case OperationSetLabels:
		return o.SetLabels != nil && match(o.SetLabels.Ref.Mailbox)
	case OperationMove:
		return o.Move != nil && match(o.Move.Ref.Mailbox) && match(o.Move.Destination)
	case OperationDelete:
		return o.Delete != nil && match(o.Delete.Ref.Mailbox)
	case OperationAppend:
		return o.Append != nil && match(o.Append.Destination)
	case OperationSubmit:
		return o.Submit != nil
	default:
		return false
	}
}

func validFlags(values []MessageFlag) bool {
	if len(values) > maxFlagsOrLabels {
		return false
	}
	for i, value := range values {
		if value != FlagSeen && value != FlagAnswered && value != FlagFlagged && value != FlagDraft && value != FlagDeleted {
			return false
		}
		if i > 0 && values[i-1] >= value {
			return false
		}
	}
	return true
}
func disjointFlags(a, b []MessageFlag) bool {
	if len(a)+len(b) == 0 || len(a)+len(b) > maxFlagsOrLabels {
		return false
	}
	seen := make(map[MessageFlag]struct{}, len(a))
	for _, value := range a {
		seen[value] = struct{}{}
	}
	for _, value := range b {
		if _, found := seen[value]; found {
			return false
		}
	}
	return true
}
func validLabels(values []ProviderLabel) bool {
	if len(values) > maxFlagsOrLabels {
		return false
	}
	for i, value := range values {
		if !bounded(value.ID, maxIdentifierBytes, true) || !bounded(value.DisplayName, maxIdentifierBytes, false) || strings.ContainsAny(value.ID, "\r\n") {
			return false
		}
		if i > 0 && values[i-1].ID >= value.ID {
			return false
		}
	}
	return true
}
func disjointLabels(a, b []ProviderLabel) bool {
	if len(a)+len(b) == 0 || len(a)+len(b) > maxFlagsOrLabels {
		return false
	}
	seen := make(map[string]struct{}, len(a))
	for _, value := range a {
		seen[value.ID] = struct{}{}
	}
	for _, value := range b {
		if _, found := seen[value.ID]; found {
			return false
		}
	}
	return true
}
func validSubmit(s SubmitOperation) bool {
	envelopeRecipients := s.EnvelopeRecipients()
	if !bounded(s.EnvelopeFrom, maxIdentifierBytes, true) || len(envelopeRecipients) == 0 || len(envelopeRecipients) > maxRecipients || !validRFCMessage(s.Message, s.MessageID) {
		return false
	}
	from, err := netmail.ParseAddress(s.EnvelopeFrom)
	if err != nil || from.Address != s.EnvelopeFrom {
		return false
	}
	seen := make(map[string]struct{}, len(envelopeRecipients))
	for _, recipient := range envelopeRecipients {
		if !bounded(recipient, maxRecipientAddressBytes, true) {
			return false
		}
		address, err := netmail.ParseAddress(recipient)
		if err != nil || address.Address != recipient {
			return false
		}
		canonical := canonicalEnvelope(address.Address)
		if _, exists := seen[canonical]; exists {
			return false
		}
		seen[canonical] = struct{}{}
	}
	return true
}

func canonicalEnvelope(address string) string {
	at := strings.LastIndexByte(address, '@')
	if at < 0 {
		return address
	}
	return address[:at+1] + strings.ToLower(address[at+1:])
}
func validRFCMessage(message []byte, messageID string) bool {
	if len(message) == 0 || len(message) > MaxMessageBytes || !mail.ValidMessageID(messageID) {
		return false
	}
	headerEnd := bytes.Index(message, []byte("\r\n\r\n"))
	headerBytes := headerEnd + 4
	if headerEnd < 0 {
		headerEnd = bytes.Index(message, []byte("\n\n"))
		headerBytes = headerEnd + 2
	}
	if headerEnd < 0 || headerBytes > maxMIMEHeaderBytes {
		return false
	}
	parsed, err := netmail.ReadMessage(bytes.NewReader(message))
	if err != nil {
		return false
	}
	var values []string
	for key, candidate := range parsed.Header {
		if strings.EqualFold(key, "Message-ID") {
			values = append(values, candidate...)
		}
	}
	return len(values) == 1 && values[0] == messageID
}

func validProviderMessageRef(ref ProviderMessageRef) bool { return validRawID(ref.RawID) }
func (p AppendPurpose) valid() bool                       { return p == AppendDraft || p == AppendSentCopy }
func isASCII(value string) bool {
	for i := range value {
		if value[i] > 0x7f {
			return false
		}
	}
	return true
}

type OperationState string

const (
	OutcomeApplied           OperationState = "applied"
	OutcomeRejected          OperationState = "rejected"
	OutcomeConflicted        OperationState = "conflicted"
	OutcomeDeliveryUncertain OperationState = "delivery_uncertain"
)

type OutcomeCode string

const (
	CodeApplied           OutcomeCode = "applied"
	CodeAccepted          OutcomeCode = "accepted"
	CodeUnsupported       OutcomeCode = "unsupported"
	CodeNotFound          OutcomeCode = "not_found"
	CodePermissionDenied  OutcomeCode = "permission_denied"
	CodeRecipientRejected OutcomeCode = "recipient_rejected"
	CodeProviderRejected  OutcomeCode = "provider_rejected"
	// CodeMessageTooLarge: over the size the provider advertised, so never offered.
	CodeMessageTooLarge    OutcomeCode = "message_too_large"
	CodePreconditionFailed OutcomeCode = "precondition_failed"
	// CodeProviderEpochChanged is durable internal journal evidence that a
	// repository-verified local provider generation rolled before provider
	// start. It never crosses node-sync: public mapping exposes only the
	// conflicted state.
	CodeProviderEpochChanged OutcomeCode = "provider_epoch_changed"
	CodeAcceptanceUnknown    OutcomeCode = "acceptance_unknown"
)

// SentCopyState is shared with the durable operation journal.
type SentCopyState = vocabulary.SentCopyState

const (
	SentCopyNotApplicable   = vocabulary.SentCopyNotApplicable
	SentCopyProviderManaged = vocabulary.SentCopyProviderManaged
	SentCopyAppended        = vocabulary.SentCopyAppended
	SentCopyObserved        = vocabulary.SentCopyObserved
	SentCopyMissing         = vocabulary.SentCopyMissing
	SentCopyUnknown         = vocabulary.SentCopyUnknown
)

type OperationOutcome struct {
	State             OperationState
	Code              OutcomeCode
	ProviderReference string
	DestinationRawID  string
	SentCopy          SentCopyState
}

func (o OperationOutcome) Validate() error {
	if !o.State.valid() || !o.Code.valid() || !o.SentCopy.Valid() || !bounded(o.ProviderReference, maxProviderReference, false) || !bounded(o.DestinationRawID, maxIdentifierBytes, false) {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	switch o.State {
	case OutcomeDeliveryUncertain:
		if o.Code == CodeAcceptanceUnknown && o.SentCopy == SentCopyUnknown {
			return nil
		}
	case OutcomeApplied:
		if o.Code == CodeApplied && o.SentCopy == SentCopyNotApplicable {
			return nil
		}
		if o.Code == CodeAccepted && (o.SentCopy == SentCopyProviderManaged || o.SentCopy == SentCopyAppended || o.SentCopy == SentCopyObserved || o.SentCopy == SentCopyMissing || o.SentCopy == SentCopyUnknown || o.SentCopy == SentCopyNotApplicable) {
			return nil
		}
	case OutcomeRejected:
		switch o.Code {
		case CodeUnsupported, CodeNotFound, CodePermissionDenied, CodeRecipientRejected, CodeProviderRejected, CodeMessageTooLarge:
			if o.SentCopy == SentCopyNotApplicable {
				return nil
			}
		}
	case OutcomeConflicted:
		if (o.Code == CodePreconditionFailed || o.Code == CodeProviderEpochChanged) && o.SentCopy == SentCopyNotApplicable {
			return nil
		}
	}
	return NewError(TagInvalid, RetryNever, 0, nil)
}

// UnobservedReconciliationOutcome is the conservative terminal result for a
// provider-started operation whose effect was never observed within its
// reconciliation window. A submission may have been accepted, so it is
// delivery-uncertain (still resolvable by a later Sent observation, never
// resent). Every other kind has no uncertain shape; it becomes the existing
// no-effect conflict, which never claims the change was applied and makes the
// client re-read provider truth from sync.
func UnobservedReconciliationOutcome(kind OperationKind) OperationOutcome {
	if kind == OperationSubmit {
		return OperationOutcome{State: OutcomeDeliveryUncertain, Code: CodeAcceptanceUnknown, SentCopy: SentCopyUnknown}
	}
	return OperationOutcome{State: OutcomeConflicted, Code: CodePreconditionFailed, SentCopy: SentCopyNotApplicable}
}

// ValidateForOperation closes the public result union at the operation
// boundary. Sent-copy progress belongs only to SMTP submission; every IMAP
// action, including Gmail's intentionally skipped Sent-copy APPEND, must use
// the non-submit shape.
func (o OperationOutcome) ValidateForOperation(kind OperationKind) error {
	if err := o.Validate(); err != nil {
		return err
	}
	if kind != OperationSubmit && o.SentCopy != SentCopyNotApplicable {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	return nil
}

func (state OperationState) valid() bool {
	switch state {
	case OutcomeApplied, OutcomeRejected, OutcomeConflicted, OutcomeDeliveryUncertain:
		return true
	}
	return false
}

func (code OutcomeCode) valid() bool {
	switch code {
	case CodeApplied, CodeAccepted, CodeUnsupported, CodeNotFound, CodePermissionDenied, CodeRecipientRejected, CodeProviderRejected, CodeMessageTooLarge, CodePreconditionFailed, CodeProviderEpochChanged, CodeAcceptanceUnknown:
		return true
	}
	return false
}

// ErrorTag is the shared closed checkpoint/provider failure vocabulary.
type ErrorTag = vocabulary.ErrorTag

const (
	TagInvalid        = vocabulary.ErrorInvalid
	TagUnsupported    = vocabulary.ErrorUnsupported
	TagAuthentication = vocabulary.ErrorAuthentication
	TagPermission     = vocabulary.ErrorPermission
	TagNotFound       = vocabulary.ErrorNotFound
	TagConflict       = vocabulary.ErrorConflict
	TagRateLimited    = vocabulary.ErrorRateLimited
	TagUnavailable    = vocabulary.ErrorUnavailable
	TagProtocol       = vocabulary.ErrorProtocol
	TagTLS            = vocabulary.ErrorTLS
	TagResourceLimit  = vocabulary.ErrorResourceLimit
	TagClosed         = vocabulary.ErrorClosed
)

type RetryDisposition string

const (
	RetryNever          RetryDisposition = "never"
	RetrySafe           RetryDisposition = "safe"
	RetryReconcileFirst RetryDisposition = "reconcile_first"
)

type ProviderError struct {
	Tag        ErrorTag
	RetryAfter time.Duration
	Retry      RetryDisposition
	// Detail narrows the tag, when known, without naming a host or a
	// credential: why a connection failed, or that the Node's own
	// configuration was refused.
	Detail FailureDetail
	cause  error
}

// FailureDetail is a closed vocabulary that narrows an ErrorTag.
type FailureDetail string

const (
	// DetailDNS: the provider's name did not resolve.
	DetailDNS FailureDetail = FailureDetail(netfailure.DNS)
	// DetailUnreachable: the connection was refused, reset or had no route.
	DetailUnreachable FailureDetail = FailureDetail(netfailure.Unreachable)
	// DetailTimeout: the provider did not answer the connection in time.
	DetailTimeout FailureDetail = FailureDetail(netfailure.Timeout)
	// DetailTLS: the TLS handshake or the provider's certificate failed.
	DetailTLS FailureDetail = "tls"
	// DetailProtocol: the provider answered something the Node cannot use.
	DetailProtocol FailureDetail = "protocol"
	// DetailRateLimited: the provider asked to slow down.
	DetailRateLimited FailureDetail = "rate_limited"
	// DetailUnavailable: the provider failed or closed the connection.
	DetailUnavailable FailureDetail = "unavailable"
	// DetailNodeConfiguration: the provider refused the Node's own
	// configuration (for example its OAuth client), not the user's account.
	DetailNodeConfiguration FailureDetail = "node_configuration"
	// DetailSignInMismatch narrows a conflict: the Gmail account is already
	// on this Node with the other sign-in (OAuth or an app password). The app
	// removes that account first.
	DetailSignInMismatch FailureDetail = "sign_in_mismatch"
	// DetailSMTPAuthDisabled narrows a permission failure of a send: the
	// Microsoft account has SMTP AUTH turned off and the message is too large
	// for Graph, the only other way it can go. Nothing was sent.
	DetailSMTPAuthDisabled FailureDetail = "smtp_auth_disabled"
)

// withDetail returns the error with its detail set. A nil error stays nil.
func (e *ProviderError) withDetail(detail FailureDetail) *ProviderError {
	if e != nil {
		e.Detail = detail
	}
	return e
}

// networkDetail is the detail of a wire client's unavailable error: why its
// connection failed, or that the provider failed or closed it.
func networkDetail(err error) FailureDetail {
	if kind := netfailure.KindOf(err); kind != "" {
		return FailureDetail(kind)
	}
	return DetailUnavailable
}

func NewError(tag ErrorTag, retry RetryDisposition, after time.Duration, cause error) *ProviderError {
	if after < 0 {
		after = 0
	}
	if after > maxRetryAfter {
		after = maxRetryAfter
	}
	if cause != context.Canceled && cause != context.DeadlineExceeded && cause != ErrCertificateRefused {
		cause = nil
	}
	return &ProviderError{Tag: tag, Retry: retry, RetryAfter: after, cause: cause}
}
func (e *ProviderError) Error() string        { return "provider " + string(e.Tag) }
func (e *ProviderError) Unwrap() error        { return e.cause }
func (e *ProviderError) Is(target error) bool { return target == sentinelFor(e.Tag) }
func sentinelFor(tag ErrorTag) error {
	switch tag {
	case TagInvalid:
		return ErrInvalid
	case TagUnsupported:
		return ErrUnsupported
	case TagAuthentication:
		return ErrAuthentication
	case TagPermission:
		return ErrPermission
	case TagNotFound:
		return ErrNotFound
	case TagConflict:
		return ErrConflict
	case TagRateLimited:
		return ErrRateLimited
	case TagUnavailable:
		return ErrUnavailable
	case TagProtocol:
		return ErrProtocol
	case TagTLS:
		return ErrTLS
	case TagResourceLimit:
		return ErrResourceLimit
	case TagClosed:
		return ErrClosed
	}
	return nil
}

func (k ProviderKind) valid() bool {
	return k == ProviderGmail || k == ProviderICloud || k == ProviderGeneric
}
func (k AuthenticationKind) valid() bool {
	return k == AuthenticationOAuthBearer || k == AuthenticationAppPassword || k == AuthenticationPassword
}
func (s TransportSecurity) productionValid() bool {
	return s == TransportImplicitTLS || s == TransportSTARTTLS
}
func (s SentPolicy) valid() bool {
	return s == SentProviderManaged || s == SentAppendRequired || s == SentDisabled
}
func (m ChangeMode) valid() bool { return m == ChangeIdle || m == ChangePoll }
func (m MoveMode) valid() bool {
	return m == MoveNative || m == MoveCopyUIDExpunge || m == MoveUnsupported
}
func (m DeleteMode) valid() bool {
	return m == DeleteMoveToTrash || m == DeleteGmailTrash || m == DeleteUnsupported
}
func (m LabelMode) valid() bool { return m == LabelGmailLabels || m == LabelFolderMembership }
func (m AppendMode) valid() bool {
	return m == AppendWithUID || m == AppendWithoutUID || m == AppendUnsupported
}
func bounded(value string, max int, required bool) bool {
	return (!required || value != "") && len(value) <= max && utf8.ValidString(value) && !strings.ContainsRune(value, '\x00')
}

// normalizedFlags returns a deterministic closed flag list for internal callers.
func normalizedFlags(flags []MessageFlag) []MessageFlag {
	result := append([]MessageFlag(nil), flags...)
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result
}

var _ = fmt.Sprintf
