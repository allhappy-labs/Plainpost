// Package mail defines the bounded, provider-neutral Sync Node projection.
package mail

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/mail/bodytext"
	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
	"github.com/allhappy-labs/plainpost/services/core/policy/searchrank"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// MaxCounter is the largest Node revision, epoch, generation, watermark or
// provider coordinate the Node stores: PostgreSQL BIGINT (migration 0097).
// Values stay uint64 in Go and on the wire; a value above MaxCounter is
// refused before it reaches SQL, and a counter at MaxCounter does not
// advance.
const MaxCounter uint64 = math.MaxInt64

var (
	ErrConflict         = errors.New("mail projection conflict")
	ErrNotFound         = errors.New("mail projection not found")
	ErrStaleEpoch       = errors.New("stale provider epoch")
	ErrRevisionMismatch = errors.New("mail projection revision mismatch")
	// ErrMailboxNotObserved goes with ErrNotFound for a provider mailbox the
	// Node has not observed yet but still can (no UIDVALIDITY, not blocked,
	// first baseline not finished: its first sync is running). It passes,
	// unlike a missing mailbox: every caller that resolves a destination waits
	// on it (a mutation answers unavailable, a Node action or rule action is
	// deferred, an erase tries again next tick) instead of settling it as gone.
	ErrMailboxNotObserved = errors.New("provider mailbox not observed yet")
)

type MessageID string
type ThreadID string
type DraftID string
type ClientID string

// Projection bounds shared with the node_messages and node_memberships CHECK
// constraints (migration 0009: node_valid_address_array,
// node_valid_bounded_strings, node_valid_provider_labels and
// node_messages_rfc_message_id). The sync projection clamps to these before
// a page is committed, so a provider message can never fail a CHECK.
// TestProjectionBoundsMatchTheMigrationChecks keeps them in step.
const (
	// MaxListEntries bounds every address, reference and label list.
	MaxListEntries = 256
	// MaxAddressPartBytes bounds an address's display name and its mailbox.
	MaxAddressPartBytes = 4096
	// MaxJSONColumnBytes is the pg_column_size bound of each JSONB list.
	MaxJSONColumnBytes = 65536
	// MinRFCMessageIDBytes and MaxRFCMessageIDBytes bound rfc_message_id and
	// every In-Reply-To/References item.
	MinRFCMessageIDBytes = 5
	MaxRFCMessageIDBytes = 998
	// MaxLabelIDBytes and MaxLabelNameBytes bound a provider label.
	MaxLabelIDBytes   = 512
	MaxLabelNameBytes = 512
	// MaxTextBytes bounds subject and body text.
	MaxTextBytes = maxTextBytes
	// MaxDraftRFC5322Bytes bounds a draft's exact RFC 5322 bytes (35 MiB, attachments
	// included as MIME parts). Drafts above the signed inline cap reach the Node as a
	// chunked draft upload the signed save_draft names by SHA-256; node_drafts'
	// node_drafts_rfc5322_within_draft_cap CHECK (0067) is the same bound.
	MaxDraftRFC5322Bytes = 35 << 20
	// MaxListUnsubscribeBytes bounds the stored List-Unsubscribe and
	// List-Unsubscribe-Post header values (migration 0082's CHECK).
	MaxListUnsubscribeBytes = 4096
)

const (
	maxIdentifierBytes          = 512
	maxAddressBytes             = MaxAddressPartBytes
	maxTextBytes                = 1 << 20
	maxRecipients               = MaxListEntries
	maxAttachments              = 256
	maxAttachmentMetadataBytes  = 64 << 10
	maxTombstoneAge             = 90 * 24 * time.Hour
	maxSearchLexemeBytes        = 1 << 10
	maxSearchSenderBytes        = 1 << 10
	maxSearchFromBytes          = 2 << 10
	maxSearchSenderAddressBytes = 1 << 10
	maxSearchRecipientsBytes    = 4 << 10
	maxSearchReplyToBytes       = 5 << 10
	maxSearchToBytes            = 5 << 10
	maxSearchCCBytes            = 5 << 10
	maxSearchBCCBytes           = 5 << 10
	maxSearchSubjectBytes       = 28 << 10
	maxSearchBodyBytes          = 24 << 10
	maxSearchHTMLBodyBytes      = 24 << 10
	maxSearchAttachmentBytes    = 8 << 10
	maxSearchDocumentBytes      = maxSearchSenderBytes + maxSearchFromBytes + maxSearchSenderAddressBytes + maxSearchRecipientsBytes + maxSearchReplyToBytes + maxSearchToBytes + maxSearchCCBytes + maxSearchBCCBytes + maxSearchSubjectBytes + maxSearchBodyBytes + maxSearchHTMLBodyBytes + maxSearchAttachmentBytes
)

func bounded(name, value string, maximum int) error {
	if value == "" || len(value) > maximum || !utf8.ValidString(value) || strings.ContainsRune(value, '\x00') {
		return fmt.Errorf("%w: %s is required and must be at most %d bytes", ErrConflict, name, maximum)
	}
	return nil
}

func boundedOptional(name, value string, maximum int) error {
	if len(value) > maximum || !utf8.ValidString(value) || strings.ContainsRune(value, '\x00') {
		return fmt.Errorf("%w: %s must be at most %d bytes", ErrConflict, name, maximum)
	}
	return nil
}

func ValidateSearchQuery(query string) error { return bounded("search query", query, maxAddressBytes) }

func (id MessageID) Validate() error { return bounded("message ID", string(id), maxIdentifierBytes) }
func (id ThreadID) Validate() error  { return bounded("thread ID", string(id), maxIdentifierBytes) }
func (id DraftID) Validate() error   { return bounded("draft ID", string(id), maxIdentifierBytes) }
func (id ClientID) Validate() error  { return bounded("client ID", string(id), maxIdentifierBytes) }

type ProviderMailbox struct {
	ID    string
	Epoch uint64
}

func (m ProviderMailbox) Validate() error {
	if err := bounded("provider mailbox ID", m.ID, maxIdentifierBytes); err != nil {
		return err
	}
	if m.Epoch == 0 || m.Epoch > MaxCounter {
		return fmt.Errorf("%w: provider epoch must be in 1...MaxCounter", ErrConflict)
	}
	return nil
}

// Address is the lossless normalized mailbox/display-name pair supplied by a
// provider. It deliberately remains structured all the way to PostgreSQL;
// the legacy Sender/Recipients search helpers below are only derived views.
type Address struct {
	DisplayName string `json:"display_name"`
	Mailbox     string `json:"mailbox"`
}

func (address Address) Validate() error {
	if err := boundedOptional("address display name", address.DisplayName, maxAddressBytes); err != nil {
		return err
	}
	return bounded("address mailbox", address.Mailbox, maxAddressBytes)
}

type BodyState string

const (
	BodyComplete         BodyState = "complete"
	BodyAbsent           BodyState = "absent"
	BodyMalformed        BodyState = "malformed"
	BodyOmittedOversized BodyState = "omitted_oversized"
)

// BodyValue preserves the provider's distinction between absent, malformed,
// oversized, and successfully decoded content. An empty complete body is
// meaningful and must not be collapsed into absent.
type BodyValue struct {
	State BodyState
	Value string
}

func (body BodyValue) Validate() error {
	if body.State != BodyComplete && body.State != BodyAbsent && body.State != BodyMalformed && body.State != BodyOmittedOversized {
		return fmt.Errorf("%w: message body state is invalid", ErrConflict)
	}
	if body.State != BodyComplete && body.Value != "" {
		return fmt.Errorf("%w: non-complete message body contains text", ErrConflict)
	}
	return boundedOptional("message body", body.Value, maxTextBytes)
}

type MessageFlag string

const (
	FlagSeen     MessageFlag = "seen"
	FlagAnswered MessageFlag = "answered"
	FlagFlagged  MessageFlag = "flagged"
	FlagDraft    MessageFlag = "draft"
	FlagDeleted  MessageFlag = "deleted"
)

func (flag MessageFlag) Validate() error {
	switch flag {
	case FlagSeen, FlagAnswered, FlagFlagged, FlagDraft, FlagDeleted:
		return nil
	default:
		return fmt.Errorf("%w: message flag is invalid", ErrConflict)
	}
}

type ProviderLabel struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
}

func (label ProviderLabel) Validate() error {
	if err := bounded("provider label ID", label.ID, maxIdentifierBytes); err != nil {
		return err
	}
	return boundedOptional("provider label display name", label.DisplayName, maxIdentifierBytes)
}

type AttachmentDisposition string

const (
	DispositionNone       AttachmentDisposition = "none"
	DispositionInline     AttachmentDisposition = "inline"
	DispositionAttachment AttachmentDisposition = "attachment"
)

type Attachment struct {
	PartID        string                `json:"part_id"`
	Filename      string                `json:"filename"`
	MIME          string                `json:"mime"`
	Size          uint64                `json:"size"`
	Hydrated      bool                  `json:"hydrated"`
	ContentDigest []byte                `json:"content_digest"`
	Disposition   AttachmentDisposition `json:"disposition"`
	ContentID     string                `json:"content_id"`
}

func (attachment Attachment) Validate() error {
	if err := bounded("attachment part ID", attachment.PartID, maxIdentifierBytes); err != nil {
		return err
	}
	if err := bounded("attachment filename", attachment.Filename, maxIdentifierBytes); err != nil {
		return err
	}
	if err := bounded("attachment MIME", attachment.MIME, 255); err != nil {
		return err
	}
	if len(attachment.ContentDigest) != 0 && len(attachment.ContentDigest) != sha256.Size {
		return fmt.Errorf("%w: attachment content digest must be SHA-256", ErrConflict)
	}
	if attachment.Hydrated != (len(attachment.ContentDigest) == sha256.Size) {
		return fmt.Errorf("%w: attachment hydration state must match its digest", ErrConflict)
	}
	if attachment.Disposition != "" && attachment.Disposition != DispositionNone && attachment.Disposition != DispositionInline && attachment.Disposition != DispositionAttachment {
		return fmt.Errorf("%w: attachment disposition is invalid", ErrConflict)
	}
	if err := boundedOptional("attachment content ID", attachment.ContentID, 998); err != nil {
		return err
	}
	return nil
}

type CalendarPart struct {
	Path, Method, ContentType string
	Bytes                     []byte
}

type Message struct {
	CalendarParts []CalendarPart
	ID            MessageID
	ThreadID      ThreadID
	Sender        string
	Recipients    []string
	Subject, Body string
	ReceivedAt    time.Time
	Attachments   []Attachment

	// The fields below retain the exact Task 4 normalized representation. The
	// older flattened fields above remain derived compatibility/search views
	// while callers migrate, never the durable source of truth.
	RFCMessageID  string
	InReplyTo     []string
	References    []string
	From          []Address
	SenderAddress *Address
	ReplyTo       []Address
	To            []Address
	CC            []Address
	BCC           []Address
	SentAt        *time.Time
	TextBody      BodyValue
	HTMLBody      BodyValue
	// ListUnsubscribe and ListUnsubscribePost are the unfolded header values
	// (RFC 2369, RFC 8058); "" when the message has none or one is past
	// MaxListUnsubscribeBytes.
	ListUnsubscribe     string
	ListUnsubscribePost string
	// AutoSubmitted is machine mail that answers nobody (classify.AutoSubmitted over the
	// raw header): follow-ups and snoozes don't count it as a reply.
	AutoSubmitted bool
}

func (message Message) Validate() error {
	if len(message.CalendarParts) > 256 {
		return ErrConflict
	}
	total := 0
	seen := map[string]bool{}
	for _, p := range message.CalendarParts {
		total += len(p.Path) + len(p.Method) + len(p.ContentType) + len(p.Bytes)
		if seen[p.Path] || bounded("calendar path", p.Path, 512) != nil || bounded("calendar content type", p.ContentType, 4096) != nil || len(p.Method) > 32 || len(p.Bytes) > 2<<20 || total > 2<<20 {
			return ErrConflict
		}
		seen[p.Path] = true
	}

	if err := message.ID.Validate(); err != nil {
		return err
	}
	if err := message.ThreadID.Validate(); err != nil {
		return err
	}
	if err := boundedOptional("sender", message.Sender, maxAddressBytes); err != nil {
		return err
	}
	if len(message.Recipients) > maxRecipients {
		return fmt.Errorf("%w: too many recipients", ErrConflict)
	}
	for _, recipient := range message.Recipients {
		if err := boundedOptional("recipient", recipient, maxAddressBytes); err != nil {
			return err
		}
	}
	if err := boundedOptional("subject", message.Subject, maxTextBytes); err != nil {
		return err
	}
	if err := boundedOptional("body", message.Body, maxTextBytes); err != nil {
		return err
	}
	if message.ReceivedAt.IsZero() {
		return fmt.Errorf("%w: message received time is required", ErrConflict)
	}
	if len(message.Attachments) > maxAttachments {
		return fmt.Errorf("%w: too many attachments", ErrConflict)
	}
	partIDs := make(map[string]struct{}, len(message.Attachments))
	metadataBytes := 0
	for _, attachment := range message.Attachments {
		if err := attachment.Validate(); err != nil {
			return err
		}
		if _, exists := partIDs[attachment.PartID]; exists {
			return fmt.Errorf("%w: duplicate attachment part ID", ErrConflict)
		}
		partIDs[attachment.PartID] = struct{}{}
		metadataBytes += len(attachment.PartID) + len(attachment.Filename) + len(attachment.MIME) + len(attachment.ContentDigest)
		if metadataBytes > maxAttachmentMetadataBytes {
			return fmt.Errorf("%w: attachment metadata exceeds bounded projection", ErrConflict)
		}
	}
	if err := boundedOptional("RFC message ID", message.RFCMessageID, 998); err != nil {
		return err
	}
	for _, values := range [][]string{message.InReplyTo, message.References} {
		if len(values) > maxRecipients {
			return fmt.Errorf("%w: too many message references", ErrConflict)
		}
		for _, value := range values {
			if err := bounded("message reference", value, 998); err != nil {
				return err
			}
		}
	}
	for _, values := range [][]Address{message.From, message.ReplyTo, message.To, message.CC, message.BCC} {
		if len(values) > maxRecipients {
			return fmt.Errorf("%w: too many message addresses", ErrConflict)
		}
		for _, address := range values {
			if err := address.Validate(); err != nil {
				return err
			}
		}
	}
	if message.SenderAddress != nil {
		if err := message.SenderAddress.Validate(); err != nil {
			return err
		}
	}
	if message.losslessBodyPresent() {
		if err := message.TextBody.Validate(); err != nil {
			return err
		}
		if err := message.HTMLBody.Validate(); err != nil {
			return err
		}
	}
	if message.SentAt != nil && message.SentAt.IsZero() {
		return fmt.Errorf("%w: sent time is invalid", ErrConflict)
	}
	if err := boundedOptional("List-Unsubscribe", message.ListUnsubscribe, MaxListUnsubscribeBytes); err != nil {
		return err
	}
	if err := boundedOptional("List-Unsubscribe-Post", message.ListUnsubscribePost, MaxListUnsubscribeBytes); err != nil {
		return err
	}
	return nil
}

func (message Message) losslessBodyPresent() bool {
	return message.TextBody.State != "" || message.HTMLBody.State != "" || message.TextBody.Value != "" || message.HTMLBody.Value != ""
}

// ProjectionBodies gives persistence one canonical compatibility conversion:
// pre-lossless callers' Body becomes complete text with an absent HTML body;
// new callers retain both provider-authored states exactly.
func (message Message) ProjectionBodies() (BodyValue, BodyValue) {
	if !message.losslessBodyPresent() {
		return BodyValue{State: BodyComplete, Value: message.Body}, BodyValue{State: BodyAbsent}
	}
	return message.TextBody, message.HTMLBody
}

// SearchFields is a message's server search document in the four weight classes of core/policy/searchrank (subject
// A, sender B, recipients and attachment names C, body D), each bounded plain text for PostgreSQL's simple dictionary
// with its Latin diacritics folded (searchrank.Fold, as the query is). Each indexed field receives an independent byte
// budget so a large recipient list or body cannot crowd any required field out of search. Whitespace-delimited source
// tokens are truncated below PostgreSQL's 2 KiB lexeme limit; the aggregate stays far below its 1 MiB tsvector limit.
type SearchFields struct {
	Subject, Sender, Recipients, Body string
}

// SearchScope is what a message's server search document holds.
type SearchScope int16

const (
	// SearchHeaders indexes sender, recipients and subject only (spec §7.3).
	SearchHeaders SearchScope = 1
	// SearchFull also indexes bodies and attachment metadata.
	SearchFull SearchScope = 2
)

// SearchFieldsFor returns the message's search fields for scope. SearchHeaders keeps sender, recipients and subject
// only, never body text or attachment metadata. SearchFull adds the body as search reads it
// (bodytext.SearchableBodyText: the plain part, else the HTML's text, so markup and styles aren't words), the
// attachments' names among the recipients' class and their type, disposition and size in the body's.
func (message Message) SearchFieldsFor(scope SearchScope) SearchFields {
	var subject, sender, recipients, body strings.Builder
	appendSearchField(&subject, message.Subject, maxSearchSubjectBytes)
	appendSearchField(&sender, message.Sender, maxSearchSenderBytes)
	appendSearchAddresses(&sender, message.From, maxSearchFromBytes)
	if message.SenderAddress != nil {
		appendSearchAddress(&sender, *message.SenderAddress, maxSearchSenderAddressBytes)
	}
	appendSearchAddresses(&sender, message.ReplyTo, maxSearchReplyToBytes)
	appendSearchValues(&recipients, message.Recipients, maxSearchRecipientsBytes)
	for _, field := range []struct {
		addresses []Address
		maximum   int
	}{
		{addresses: message.To, maximum: maxSearchToBytes},
		{addresses: message.CC, maximum: maxSearchCCBytes},
		{addresses: message.BCC, maximum: maxSearchBCCBytes},
	} {
		appendSearchAddresses(&recipients, field.addresses, field.maximum)
	}
	if scope != SearchHeaders {
		text, html := message.ProjectionBodies()
		plain, markup := "", ""
		if text.State == BodyComplete {
			plain = text.Value
		}
		if html.State == BodyComplete {
			markup = html.Value
		}
		appendSearchField(&body, bodytext.SearchableBodyText(plain, markup), maxSearchBodyBytes+maxSearchHTMLBodyBytes)
		names := make([]string, 0, len(message.Attachments))
		metadata := make([]string, 0, len(message.Attachments))
		for _, attachment := range message.Attachments {
			names = append(names, attachment.Filename)
			metadata = append(metadata, attachment.MIME+" "+string(attachment.Disposition)+" "+fmt.Sprintf("%d", attachment.Size))
		}
		appendSearchValues(&recipients, names, maxSearchAttachmentBytes/2)
		appendSearchValues(&body, metadata, maxSearchAttachmentBytes/2)
	}
	return SearchFields{
		Subject:    searchrank.Fold(subject.String()),
		Sender:     searchrank.Fold(sender.String()),
		Recipients: searchrank.Fold(recipients.String()),
		Body:       searchrank.Fold(body.String()),
	}
}

func appendSearchAddresses(document *strings.Builder, values []Address, maximum int) {
	remaining := min(maximum, maxSearchDocumentBytes-document.Len())
	displayBudget := remaining / 2
	mailboxBudget := remaining - displayBudget
	for _, value := range values {
		displayBudget = appendSearchFieldWithin(document, value.DisplayName, displayBudget)
		if displayBudget == 0 {
			break
		}
	}
	for _, value := range values {
		mailboxBudget = appendSearchFieldWithin(document, searchMailbox(value.Mailbox), mailboxBudget)
		if mailboxBudget == 0 {
			return
		}
	}
}

// searchMailbox is an address as the index keeps it: the address, then its domain. PostgreSQL's parser keeps an
// address as one word, so the domain on its own (from:shop.example) is found only through its own copy.
func searchMailbox(mailbox string) string {
	if _, domain, ok := strings.Cut(mailbox, "@"); ok && domain != "" && !strings.ContainsAny(domain, " \t\n") {
		return mailbox + " " + domain
	}
	return mailbox
}

func appendSearchAddress(document *strings.Builder, value Address, maximum int) {
	remaining := min(maximum, maxSearchDocumentBytes-document.Len())
	displayBudget := remaining / 2
	mailboxBudget := remaining - displayBudget
	_ = appendSearchFieldWithin(document, value.DisplayName, displayBudget)
	_ = appendSearchFieldWithin(document, searchMailbox(value.Mailbox), mailboxBudget)
}

func appendSearchValues(document *strings.Builder, values []string, maximum int) {
	remaining := min(maximum, maxSearchDocumentBytes-document.Len())
	for _, value := range values {
		remaining = appendSearchFieldWithin(document, value, remaining)
		if remaining == 0 {
			return
		}
	}
}

func appendSearchField(document *strings.Builder, value string, maximum int) {
	_ = appendSearchFieldWithin(document, value, min(maximum, maxSearchDocumentBytes-document.Len()))
}

func appendSearchFieldWithin(document *strings.Builder, value string, remaining int) int {
	for _, token := range strings.Fields(value) {
		separator := 0
		if document.Len() > 0 {
			separator = 1
		}
		available := min(maxSearchLexemeBytes, remaining-separator)
		if available <= 0 {
			return 0
		}
		token = truncateUTF8(token, available)
		if token == "" {
			return 0
		}
		if separator != 0 {
			document.WriteByte(' ')
		}
		document.WriteString(token)
		remaining -= separator + len(token)
	}
	return remaining
}

func truncateUTF8(value string, maximum int) string {
	if len(value) <= maximum {
		return value
	}
	for maximum > 0 && !utf8.RuneStart(value[maximum]) {
		maximum--
	}
	return value[:maximum]
}

type Membership struct {
	LogicalMailbox   identity.LogicalMailboxID
	Provider         ProviderMailbox
	RawID            string
	MessageID        MessageID
	ProviderStableID string
	ProviderThreadID string
	Flags            []MessageFlag
	Labels           []ProviderLabel
	ModSequence      *uint64
}

func (membership Membership) Validate() error {
	if err := membership.Provider.Validate(); err != nil {
		return err
	}
	if err := bounded("provider raw message ID", membership.RawID, maxIdentifierBytes); err != nil {
		return err
	}
	if err := membership.MessageID.Validate(); err != nil {
		return err
	}
	if err := boundedOptional("provider stable message ID", membership.ProviderStableID, maxIdentifierBytes); err != nil {
		return err
	}
	if err := boundedOptional("provider thread ID", membership.ProviderThreadID, maxIdentifierBytes); err != nil {
		return err
	}
	if len(membership.Flags) > maxRecipients || len(membership.Labels) > maxRecipients {
		return fmt.Errorf("%w: too many provider flags or labels", ErrConflict)
	}
	for index, flag := range membership.Flags {
		if err := flag.Validate(); err != nil {
			return err
		}
		if index > 0 && membership.Flags[index-1] >= flag {
			return fmt.Errorf("%w: provider flags are not canonical", ErrConflict)
		}
	}
	for index, label := range membership.Labels {
		if err := label.Validate(); err != nil {
			return err
		}
		if index > 0 && membership.Labels[index-1].ID >= label.ID {
			return fmt.Errorf("%w: provider labels are not canonical", ErrConflict)
		}
	}
	if membership.ModSequence != nil && (*membership.ModSequence == 0 || *membership.ModSequence > MaxCounter) {
		return fmt.Errorf("%w: provider mod-sequence must be in 1...2^63-1 (RFC 7162)", ErrConflict)
	}
	return nil
}

// MembershipUpdate replaces the flags and labels of one provider mailbox
// member the Node already holds. A steady-state sync reads only these for a
// message it has; it never creates a membership (a member the Node does not
// hold is read in full instead), and an update that changes nothing
// publishes nothing.
type MembershipUpdate struct {
	LogicalMailbox identity.LogicalMailboxID
	Provider       ProviderMailbox
	RawID          string
	Flags          []MessageFlag
	Labels         []ProviderLabel
}

func (update MembershipUpdate) Validate() error {
	if err := update.Provider.Validate(); err != nil {
		return err
	}
	if err := bounded("provider raw message ID", update.RawID, maxIdentifierBytes); err != nil {
		return err
	}
	if len(update.Flags) > maxRecipients || len(update.Labels) > maxRecipients {
		return fmt.Errorf("%w: too many provider flags or labels", ErrConflict)
	}
	for index, flag := range update.Flags {
		if err := flag.Validate(); err != nil {
			return err
		}
		if index > 0 && update.Flags[index-1] >= flag {
			return fmt.Errorf("%w: provider flags are not canonical", ErrConflict)
		}
	}
	for index, label := range update.Labels {
		if err := label.Validate(); err != nil {
			return err
		}
		if index > 0 && update.Labels[index-1].ID >= label.ID {
			return fmt.Errorf("%w: provider labels are not canonical", ErrConflict)
		}
	}
	return nil
}

// MembershipRemoval is the provider-authoritative disappearance of one raw
// mailbox member. It removes only the membership projection: a message can
// remain referenced by another label or mailbox.
type MembershipRemoval struct {
	LogicalMailbox identity.LogicalMailboxID
	Provider       ProviderMailbox
	RawID          string
}

func (removal MembershipRemoval) Validate() error {
	if err := removal.Provider.Validate(); err != nil {
		return err
	}
	return bounded("provider raw message ID", removal.RawID, maxIdentifierBytes)
}

// MailboxCheckpoint is the one durable checkpoint a runtime needs to resume
// one provider mailbox. It carries no membership: a reconcile reads that
// separately, and only when its provider page needs it. It deliberately
// includes its logical/provider identity, so adapters pass one model rather
// than reconstructing a parallel sync-local state.
type MailboxCheckpoint struct {
	LogicalMailbox      identity.LogicalMailboxID
	Provider            ProviderMailbox
	Cursor              string
	Revision            uint64
	ObservedUIDValidity uint32
	BaselineComplete    bool
	FailureCount        uint32
	NextAttemptAt       *time.Time
	LastSuccessAt       *time.Time
	BlockedErrorTag     vocabulary.ErrorTag
}

// ProviderSyncState is retained as a source-compatible alias while Task 5
// callers migrate to MailboxCheckpoint. It is not a second state model.
// Deprecated: use MailboxCheckpoint.
type ProviderSyncState = MailboxCheckpoint

type ProviderDelta struct {
	LogicalMailbox      identity.LogicalMailboxID
	Provider            ProviderMailbox
	ExpectedCursor      string
	ExpectedRevision    uint64
	Cursor              string
	Revision            uint64
	ObservedUIDValidity uint32
	BaselineComplete    bool
	Messages            []Message
	Memberships         []Membership
	MembershipRemovals  []MembershipRemoval
	// MembershipUpdates replace the flags and labels of members the Node
	// already holds, without their message content.
	MembershipUpdates []MembershipUpdate
	Tombstones        []Tombstone
	// Skipped records provider messages the sync could not keep, even as a
	// minimal message. The cursor still moves past them; the record is what
	// says they exist and why they are absent.
	Skipped []SkippedMessage
}

// SkippedMessage is one provider message left out of the projection, with the
// closed error tag that says why. It is durable so a skipped message is never
// silently missing; a later sweep that keeps the message deletes it.
type SkippedMessage struct {
	LogicalMailbox identity.LogicalMailboxID
	Provider       ProviderMailbox
	RawID          string
	ErrorTag       string
}

func (skipped SkippedMessage) Validate() error {
	if err := skipped.Provider.Validate(); err != nil {
		return err
	}
	if err := bounded("provider raw message ID", skipped.RawID, maxIdentifierBytes); err != nil {
		return err
	}
	return bounded("skipped message error tag", skipped.ErrorTag, 64)
}

// ProjectionChange is the compact, durable publication record for one
// committed provider-page effect. It names identities only: presentation
// payloads stay in the normalized projection, and Task 8 will own any future
// client wire delta.
type ProjectionChangeKind string

const (
	ProjectionUpsert            ProjectionChangeKind = "upsert"
	ProjectionMembershipRemoved ProjectionChangeKind = "membership_removed"
	ProjectionTombstoned        ProjectionChangeKind = "tombstoned"
	ProjectionEpochReset        ProjectionChangeKind = "epoch_reset"
	ProjectionBaselineComplete  ProjectionChangeKind = "baseline_complete"
)

type ProjectionChange struct {
	LogicalMailbox     identity.LogicalMailboxID
	Provider           ProviderMailbox
	Kind               ProjectionChangeKind
	MessageID          MessageID
	ThreadID           ThreadID
	BaselineSuppressed bool
	// FlagsOnly marks an upsert that changed nothing but the message's flags or labels: a device reads the
	// message's coordinates and not the message (issue #55).
	FlagsOnly bool
}

func (change ProjectionChange) Validate() error {
	if change.LogicalMailbox == (identity.LogicalMailboxID{}) || change.Provider.Validate() != nil {
		return fmt.Errorf("%w: projection change mailbox is invalid", ErrConflict)
	}
	switch change.Kind {
	case ProjectionUpsert, ProjectionMembershipRemoved, ProjectionTombstoned, ProjectionEpochReset, ProjectionBaselineComplete:
	default:
		return fmt.Errorf("%w: projection change kind is invalid", ErrConflict)
	}
	if change.FlagsOnly && change.Kind != ProjectionUpsert {
		return fmt.Errorf("%w: only an upsert changes flags alone", ErrConflict)
	}
	if change.MessageID != "" {
		if err := change.MessageID.Validate(); err != nil {
			return err
		}
	}
	if change.ThreadID != "" {
		if err := change.ThreadID.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// CommittedProjection exists only after the complete SQL transaction has
// committed. It gives the runtime an identity-only durable wake signal; it is
// intentionally not a second client-facing DTO.
type CommittedProjection struct {
	Account                  identity.AccountID
	Revision                 uint64
	EarliestRetainedRevision uint64
	// Cursor is the already-committed provider checkpoint associated with this
	// one revision. It lets a restarted publisher re-emit the exact wake without
	// reading a newer mailbox checkpoint. Epoch-reset invalidations have no
	// cursor and use the empty value deliberately.
	Cursor  string
	Changes []ProjectionChange
}

// Validate verifies that a publication was committed as a bounded,
// identity-only projection before a post-commit consumer derives any work.
func (projection CommittedProjection) Validate() error {
	if projection.Account.IsZero() || projection.Revision < projection.EarliestRetainedRevision || boundedOptional("committed projection cursor", projection.Cursor, maxIdentifierBytes) != nil || len(projection.Changes) > 500 {
		return fmt.Errorf("%w: committed projection is invalid", ErrConflict)
	}
	for _, change := range projection.Changes {
		if err := change.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (delta ProviderDelta) Validate() error {
	if err := delta.Provider.Validate(); err != nil {
		return err
	}
	if err := boundedOptional("expected cursor", delta.ExpectedCursor, maxIdentifierBytes); err != nil {
		return err
	}
	if err := boundedOptional("cursor", delta.Cursor, maxIdentifierBytes); err != nil {
		return err
	}
	if delta.ExpectedRevision >= MaxCounter || delta.Revision != delta.ExpectedRevision+1 {
		return fmt.Errorf("%w: projection revision must advance exactly once", ErrConflict)
	}
	for _, message := range delta.Messages {
		if err := message.Validate(); err != nil {
			return err
		}
	}
	for _, membership := range delta.Memberships {
		if membership.LogicalMailbox != delta.LogicalMailbox || membership.Provider != delta.Provider {
			return fmt.Errorf("%w: membership belongs to another provider mailbox", ErrConflict)
		}
		if err := membership.Validate(); err != nil {
			return err
		}
	}
	membershipRawIDs := make(map[string]struct{}, len(delta.Memberships))
	for _, membership := range delta.Memberships {
		membershipRawIDs[membership.RawID] = struct{}{}
	}
	removalRawIDs := make(map[string]struct{}, len(delta.MembershipRemovals))
	for _, removal := range delta.MembershipRemovals {
		if removal.LogicalMailbox != delta.LogicalMailbox || removal.Provider != delta.Provider {
			return fmt.Errorf("%w: membership removal belongs to another provider mailbox", ErrConflict)
		}
		if err := removal.Validate(); err != nil {
			return err
		}
		if _, duplicate := removalRawIDs[removal.RawID]; duplicate {
			return fmt.Errorf("%w: duplicate membership removal", ErrConflict)
		}
		if _, upsert := membershipRawIDs[removal.RawID]; upsert {
			return fmt.Errorf("%w: membership cannot be upserted and removed in one page", ErrConflict)
		}
		removalRawIDs[removal.RawID] = struct{}{}
	}
	updateRawIDs := make(map[string]struct{}, len(delta.MembershipUpdates))
	for _, update := range delta.MembershipUpdates {
		if update.LogicalMailbox != delta.LogicalMailbox || update.Provider != delta.Provider {
			return fmt.Errorf("%w: membership update belongs to another provider mailbox", ErrConflict)
		}
		if err := update.Validate(); err != nil {
			return err
		}
		_, duplicate := updateRawIDs[update.RawID]
		_, upsert := membershipRawIDs[update.RawID]
		_, removed := removalRawIDs[update.RawID]
		if duplicate || upsert || removed {
			return fmt.Errorf("%w: a membership update must be the page's only change to its member", ErrConflict)
		}
		updateRawIDs[update.RawID] = struct{}{}
	}
	for _, tombstone := range delta.Tombstones {
		if err := tombstone.Validate(time.Now().UTC()); err != nil {
			return err
		}
	}
	skippedRawIDs := make(map[string]struct{}, len(delta.Skipped))
	for _, skipped := range delta.Skipped {
		if skipped.LogicalMailbox != delta.LogicalMailbox || skipped.Provider != delta.Provider {
			return fmt.Errorf("%w: skipped message belongs to another provider mailbox", ErrConflict)
		}
		if err := skipped.Validate(); err != nil {
			return err
		}
		if _, duplicate := skippedRawIDs[skipped.RawID]; duplicate {
			return fmt.Errorf("%w: duplicate skipped message", ErrConflict)
		}
		_, upsert := membershipRawIDs[skipped.RawID]
		_, removed := removalRawIDs[skipped.RawID]
		_, updated := updateRawIDs[skipped.RawID]
		if upsert || removed || updated {
			return fmt.Errorf("%w: a skipped message cannot also be kept or removed in one page", ErrConflict)
		}
		skippedRawIDs[skipped.RawID] = struct{}{}
	}
	return nil
}

type Tombstone struct {
	MessageID         MessageID
	PurgeAt           time.Time
	ProviderConfirmed bool
	RetainedUntil     time.Time
}

func (tombstone Tombstone) Validate(now time.Time) error {
	if err := tombstone.MessageID.Validate(); err != nil {
		return err
	}
	if tombstone.PurgeAt.IsZero() || tombstone.RetainedUntil.IsZero() {
		return fmt.Errorf("%w: tombstone purge and retention times are required", ErrConflict)
	}
	if tombstone.RetainedUntil.Before(tombstone.PurgeAt) || tombstone.RetainedUntil.After(tombstone.PurgeAt.Add(maxTombstoneAge)) {
		return fmt.Errorf("%w: tombstone retention is outside the bounded window", ErrConflict)
	}
	if tombstone.ProviderConfirmed && tombstone.PurgeAt.After(now.Add(24*time.Hour)) {
		return fmt.Errorf("%w: provider-confirmed content must purge within 24 hours", ErrConflict)
	}
	if !tombstone.ProviderConfirmed && (tombstone.PurgeAt.After(now.Add(maxTombstoneAge)) || tombstone.RetainedUntil.After(now.Add(maxTombstoneAge))) {
		return fmt.Errorf("%w: unconfirmed tombstone expiry exceeds the bounded window from now", ErrConflict)
	}
	return nil
}

type Draft struct {
	ID            DraftID
	Revision      uint64
	Subject, Body string
	UpdatedAt     time.Time

	// The entire draft composition is durable and structured. RFC5322 is the
	// exact persisted provider payload; its digest binds a revision to a stable
	// send/append identity without reparsing or rebuilding it at side effect
	// time.
	LogicalMailbox identity.LogicalMailboxID
	From           []Address
	To             []Address
	CC             []Address
	BCC            []Address
	MarkdownBody   string
	RFCMessageID   string
	RFC5322        []byte
	ContentDigest  []byte
	SourceThreadID string
	InReplyTo      []string
	References     []string
	ProviderRef    *DraftProviderReference
	// PreviousProviderRef remains durable only while a replacement has
	// successfully created its new Drafts copy but has not yet deleted the old
	// one. It prevents a crash between those provider commands from orphaning
	// or accidentally deleting the newly appended copy.
	PreviousProviderRef *DraftProviderReference
	SyncState           DraftSyncState
	DeletedAt           *time.Time
	Attachments         []Attachment
}

// Clone returns a value-identical draft with independent ownership of every
// reference-bearing field. Recovery/finalization transitions may update one
// field after snapshotting the draft, so sharing nested attachment digests or
// provider/timestamp pointers would mutate the persisted source by alias.
func (draft Draft) Clone() Draft {
	copy := draft
	copy.From = append([]Address(nil), draft.From...)
	copy.To = append([]Address(nil), draft.To...)
	copy.CC = append([]Address(nil), draft.CC...)
	copy.BCC = append([]Address(nil), draft.BCC...)
	copy.RFC5322 = append([]byte(nil), draft.RFC5322...)
	copy.ContentDigest = append([]byte(nil), draft.ContentDigest...)
	copy.InReplyTo = append([]string(nil), draft.InReplyTo...)
	copy.References = append([]string(nil), draft.References...)
	copy.Attachments = append([]Attachment(nil), draft.Attachments...)
	for index := range copy.Attachments {
		copy.Attachments[index].ContentDigest = append([]byte(nil), draft.Attachments[index].ContentDigest...)
	}
	if draft.ProviderRef != nil {
		reference := *draft.ProviderRef
		copy.ProviderRef = &reference
	}
	if draft.PreviousProviderRef != nil {
		reference := *draft.PreviousProviderRef
		copy.PreviousProviderRef = &reference
	}
	if draft.DeletedAt != nil {
		deletedAt := *draft.DeletedAt
		copy.DeletedAt = &deletedAt
	}
	return copy
}

type DraftProviderReference struct {
	Mailbox ProviderMailbox
	RawID   string
}

type DraftSyncState string

const (
	DraftLocal         DraftSyncState = "local"
	DraftAppendPending DraftSyncState = "append_pending"
	DraftAppended      DraftSyncState = "appended"
	DraftDeletePending DraftSyncState = "delete_pending"
	DraftDeleted       DraftSyncState = "deleted"
	DraftReconciling   DraftSyncState = "reconciling"
	DraftSendPending   DraftSyncState = "send_pending"
	DraftSendUncertain DraftSyncState = "send_uncertain"

	// DraftSendScheduled is reported by /v1/drafts/{id} while an active scheduled_send job
	// holds an appended draft. It is never stored: the job is the source of truth, so every
	// save, cleanup and recovery path keeps its existing appended transitions.
	DraftSendScheduled DraftSyncState = "send_scheduled"
)

// DraftMutationAction is the closed signed-operation action retained with a
// durable child receipt. It is intentionally separate from draft sync state:
// one signed child may finish by transferring a subsequent cleanup state to
// the generic draft lifecycle only after that child is terminal.
type DraftMutationAction string

const (
	DraftMutationSave   DraftMutationAction = "save"
	DraftMutationDelete DraftMutationAction = "delete"
	DraftMutationSend   DraftMutationAction = "send"
)

// DraftChildEvidence is immutable child-only evidence for a signed draft
// mutation. It creates the durable ownership join from an active operation to
// the prepared draft without storing routing supplied on the public wire.
// Save retains the verified durable Drafts destination solely because an
// observed/direct APPEND result needs it to install the provider reference.
type DraftChildEvidence struct {
	DraftID           DraftID
	Action            DraftMutationAction
	ExpectedRevision  uint64
	AppendDestination ProviderMailbox
}

const (
	// A signed save/delete performs prepare then one final child transition;
	// submit may also perform an uncertainty-resolution transition. Bound the
	// signed expected revision before any provider start so those increments can
	// never wrap a durable uint64 revision after side effects begin.
	maxDraftSaveDeleteExpectedRevision uint64 = MaxCounter - 2
	maxDraftSendExpectedRevision       uint64 = MaxCounter - 3
)

func (evidence DraftChildEvidence) Empty() bool {
	return evidence.DraftID == "" && evidence.Action == "" && evidence.ExpectedRevision == 0 && evidence.AppendDestination == (ProviderMailbox{})
}

// ValidateDraftMutationExpectedRevision reserves the revisions a signed draft
// child still needs after prepare. It is independent of draft routing so
// semantic resolution can reject an unfinalizable authenticated request
// before provider references, child receipts, or provider I/O exist.
func ValidateDraftMutationExpectedRevision(action DraftMutationAction, expected uint64) error {
	switch action {
	case DraftMutationSave, DraftMutationDelete:
		if expected > maxDraftSaveDeleteExpectedRevision {
			return fmt.Errorf("%w: draft mutation revision lacks finalization headroom", ErrConflict)
		}
	case DraftMutationSend:
		if expected > maxDraftSendExpectedRevision {
			return fmt.Errorf("%w: draft send revision lacks finalization headroom", ErrConflict)
		}
	default:
		return fmt.Errorf("%w: draft child action is invalid", ErrConflict)
	}
	return nil
}

func (evidence DraftChildEvidence) ValidateForOperation(kind vocabulary.OperationKind) error {
	if evidence.Empty() {
		return nil
	}
	if err := evidence.DraftID.Validate(); err != nil {
		return err
	}
	switch evidence.Action {
	case DraftMutationSave:
		if kind != vocabulary.OperationAppend || ValidateDraftMutationExpectedRevision(evidence.Action, evidence.ExpectedRevision) != nil || evidence.AppendDestination.Validate() != nil {
			return fmt.Errorf("%w: draft save child evidence is invalid", ErrConflict)
		}
	case DraftMutationDelete:
		if kind != vocabulary.OperationDelete || evidence.ExpectedRevision == 0 || ValidateDraftMutationExpectedRevision(evidence.Action, evidence.ExpectedRevision) != nil || evidence.AppendDestination != (ProviderMailbox{}) {
			return fmt.Errorf("%w: draft delete child evidence is invalid", ErrConflict)
		}
	case DraftMutationSend:
		if kind != vocabulary.OperationSubmit || evidence.ExpectedRevision == 0 || ValidateDraftMutationExpectedRevision(evidence.Action, evidence.ExpectedRevision) != nil || evidence.AppendDestination != (ProviderMailbox{}) {
			return fmt.Errorf("%w: draft send child evidence is invalid", ErrConflict)
		}
	default:
		return fmt.Errorf("%w: draft child action is invalid", ErrConflict)
	}
	return nil
}

func (draft Draft) Validate(expected uint64) error {
	if err := draft.ID.Validate(); err != nil {
		return err
	}
	if expected >= MaxCounter || draft.Revision != expected+1 {
		return fmt.Errorf("%w: draft revision must advance exactly once", ErrConflict)
	}
	if err := boundedOptional("draft subject", draft.Subject, maxTextBytes); err != nil {
		return err
	}
	if err := boundedOptional("draft body", draft.Body, maxTextBytes); err != nil {
		return err
	}
	if err := boundedOptional("draft markdown body", draft.MarkdownBody, maxTextBytes); err != nil {
		return err
	}
	if err := boundedOptional("draft RFC message ID", draft.RFCMessageID, 998); err != nil {
		return err
	}
	if draft.RFCMessageID != "" && len(draft.RFCMessageID) < 5 {
		return fmt.Errorf("%w: draft RFC message ID is too short", ErrConflict)
	}
	if len(draft.RFC5322) > MaxDraftRFC5322Bytes || len(draft.RFC5322) > 0 && !utf8.Valid(draft.RFC5322) {
		return fmt.Errorf("%w: draft RFC5322 bytes are invalid", ErrConflict)
	}
	if len(draft.ContentDigest) != 0 && len(draft.ContentDigest) != sha256.Size {
		return fmt.Errorf("%w: draft content digest must be SHA-256", ErrConflict)
	}
	if len(draft.RFC5322) > 0 {
		digest := Digest(draft.RFC5322)
		if draft.RFCMessageID == "" || len(draft.ContentDigest) != sha256.Size || !bytes.Equal(digest[:], draft.ContentDigest) {
			return fmt.Errorf("%w: draft RFC5322 identity or digest is invalid", ErrConflict)
		}
	} else if len(draft.ContentDigest) != 0 {
		return fmt.Errorf("%w: draft content digest requires RFC5322 bytes", ErrConflict)
	}
	if err := boundedOptional("draft source thread ID", draft.SourceThreadID, maxIdentifierBytes); err != nil {
		return err
	}
	envelopeRecipients := len(draft.To) + len(draft.CC) + len(draft.BCC)
	if envelopeRecipients == 0 || envelopeRecipients > maxRecipients {
		return fmt.Errorf("%w: draft envelope recipient count must be between 1 and %d", ErrConflict, maxRecipients)
	}
	for _, addresses := range [][]Address{draft.From, draft.To, draft.CC, draft.BCC} {
		if len(addresses) > maxRecipients {
			return fmt.Errorf("%w: too many draft addresses", ErrConflict)
		}
		for _, address := range addresses {
			if err := address.Validate(); err != nil {
				return err
			}
		}
	}
	for _, values := range [][]string{draft.InReplyTo, draft.References} {
		if len(values) > maxRecipients {
			return fmt.Errorf("%w: too many draft message references", ErrConflict)
		}
		for _, value := range values {
			if err := bounded("draft message reference", value, 998); err != nil {
				return err
			}
		}
	}
	if len(draft.Attachments) > maxAttachments {
		return fmt.Errorf("%w: too many draft attachments", ErrConflict)
	}
	partIDs := make(map[string]struct{}, len(draft.Attachments))
	for _, attachment := range draft.Attachments {
		if err := attachment.Validate(); err != nil {
			return err
		}
		if _, exists := partIDs[attachment.PartID]; exists {
			return fmt.Errorf("%w: duplicate draft attachment part ID", ErrConflict)
		}
		partIDs[attachment.PartID] = struct{}{}
	}
	for _, reference := range []*DraftProviderReference{draft.ProviderRef, draft.PreviousProviderRef} {
		if reference == nil {
			continue
		}
		if draft.LogicalMailbox == (identity.LogicalMailboxID{}) || reference.Mailbox.Validate() != nil || bounded("draft provider raw ID", reference.RawID, maxIdentifierBytes) != nil {
			return fmt.Errorf("%w: draft provider reference is incomplete", ErrConflict)
		}
	}
	switch draft.SyncState {
	case "", DraftLocal:
		if draft.ProviderRef != nil || draft.PreviousProviderRef != nil || draft.DeletedAt != nil {
			return fmt.Errorf("%w: local draft cannot have provider reference", ErrConflict)
		}
	case DraftAppendPending:
		// The provider ref does not exist until APPEND succeeds. A replacement
		// retains only the old ref here; persisting this state before I/O is the
		// exact restart boundary that prevents duplicate append.
		if draft.ProviderRef != nil || draft.DeletedAt != nil {
			return fmt.Errorf("%w: append-pending draft state is invalid", ErrConflict)
		}
	case DraftAppended:
		if draft.ProviderRef == nil || draft.PreviousProviderRef != nil || draft.DeletedAt != nil {
			return fmt.Errorf("%w: appended draft state is invalid", ErrConflict)
		}
	case DraftDeletePending:
		if draft.ProviderRef == nil {
			return fmt.Errorf("%w: delete-pending draft requires provider reference", ErrConflict)
		}
		// A normal delete has a tombstone and targets ProviderRef. A replacement
		// cleanup has no tombstone, retains the newly appended ProviderRef, and
		// targets PreviousProviderRef.
		if (draft.DeletedAt == nil && draft.PreviousProviderRef == nil) || (draft.DeletedAt != nil && draft.PreviousProviderRef != nil) {
			return fmt.Errorf("%w: delete-pending draft target is invalid", ErrConflict)
		}
	case DraftSendPending, DraftSendUncertain:
		// A consumed send revision keeps its exact persisted draft bytes and
		// provider reference, but cannot be submitted again. Send uncertainty
		// is intentionally a separate terminal recovery state, not append/delete
		// reconciliation.
		if draft.ProviderRef == nil || draft.PreviousProviderRef != nil || draft.DeletedAt != nil {
			return fmt.Errorf("%w: send draft state is invalid", ErrConflict)
		}
	case DraftReconciling:
		// APPEND may be ambiguous before any provider ref is known; a direct
		// delete has a tombstone/current ref; replacement cleanup retains both.
		if draft.DeletedAt != nil && (draft.ProviderRef == nil || draft.PreviousProviderRef != nil) {
			return fmt.Errorf("%w: reconciling deleted draft state is invalid", ErrConflict)
		}
		if draft.DeletedAt == nil && draft.ProviderRef != nil && draft.PreviousProviderRef == nil {
			return fmt.Errorf("%w: reconciling draft target is invalid", ErrConflict)
		}
	case DraftDeleted:
		// A never-appended local draft still needs a durable tombstone but has no
		// provider reference to delete. A provider-backed deleted draft retains
		// its reference for reconciliation/audit.
	default:
		return fmt.Errorf("%w: draft sync state is invalid", ErrConflict)
	}
	if (draft.SyncState == DraftDeleted || (draft.SyncState == DraftDeletePending && draft.PreviousProviderRef == nil)) && draft.DeletedAt == nil {
		return fmt.Errorf("%w: draft deletion requires a durable tombstone timestamp", ErrConflict)
	}
	if draft.DeletedAt != nil && (draft.DeletedAt.IsZero() || (draft.SyncState != DraftDeletePending && draft.SyncState != DraftDeleted && draft.SyncState != DraftReconciling)) {
		return fmt.Errorf("%w: draft deletion state is invalid", ErrConflict)
	}
	if draft.UpdatedAt.IsZero() {
		return fmt.Errorf("%w: draft update time is required", ErrConflict)
	}
	return nil
}

type OperationState string

const (
	OperationPending           OperationState = "pending"
	OperationExecuting         OperationState = "executing"
	OperationReconciling       OperationState = "reconciling"
	OperationApplied           OperationState = "applied"
	OperationRejected          OperationState = "rejected"
	OperationConflicted        OperationState = "conflicted"
	OperationDeliveryUncertain OperationState = "delivery_uncertain"
)

func (s OperationState) Terminal() bool {
	return s == OperationApplied || s == OperationRejected || s == OperationConflicted || s == OperationDeliveryUncertain
}

func (s OperationState) Valid() bool {
	return s == OperationPending || s == OperationExecuting || s == OperationReconciling || s == OperationApplied || s == OperationRejected || s == OperationConflicted || s == OperationDeliveryUncertain
}

func (s OperationState) CanTransition(next OperationState, reconciled bool) bool {
	if s == OperationPending {
		return !reconciled && (next == OperationApplied || next == OperationRejected || next == OperationConflicted || next == OperationDeliveryUncertain)
	}
	return s == OperationDeliveryUncertain && reconciled && (next == OperationApplied || next == OperationRejected || next == OperationConflicted)
}

func (s OperationState) ValidateTransition(next OperationState, reconciled bool, result []byte) error {
	if !s.CanTransition(next, reconciled) || len(result) > maxTextBytes {
		return fmt.Errorf("%w: invalid operation transition", ErrConflict)
	}
	return nil
}

type Operation struct {
	ID               string
	Digest           [32]byte
	State            OperationState
	Result           []byte
	Reconciled       bool
	SignerDeviceID   identity.DeviceID
	SignerTrustEpoch identity.TrustEpoch
}

// OperationJournal is the durable Task 5 record that brackets provider I/O.
// Canonical contains authenticated upstream bytes, never a locally invented
// wire envelope. It is deliberately separate from the legacy Operation shape
// so Task 2 callers cannot accidentally create an executing provider record.
type OperationJournal struct {
	ID                string
	Digest            [32]byte
	LogicalMailbox    identity.LogicalMailboxID
	AuthorityEpoch    uint64
	Kind              vocabulary.OperationKind
	Canonical         []byte
	State             OperationState
	Result            []byte
	Reconciled        bool
	Attempt           uint32
	AvailableAt       time.Time
	LeaseOwner        string
	LeaseExpiresAt    *time.Time
	ProviderStartedAt *time.Time
	// RecoveryEvidence is verifier-derived provider identity evidence. It is
	// structured deliberately: recovery must never split a provider mailbox or
	// raw ID from a delimiter-prefixed string. The supervisor uses it only to
	// match authoritative Gmail projection truth after a crash and never as
	// permission to issue a retry.
	RecoveryEvidence  RecoveryEvidence
	ProviderReference string
	SentCopyState     vocabulary.SentCopyState
	SignerDeviceID    identity.DeviceID
	SignerTrustEpoch  identity.TrustEpoch
	DraftChild        DraftChildEvidence
	// MoveDestination is the independently resolved durable local generation
	// for a MOVE target. It is intentionally absent for every other operation.
	// Remote UIDVALIDITY is an adapter-only coordinate and never appears here.
	MoveDestination ProviderMailbox
	// LegacyGenerationUnfenced is hydration-only evidence for a receipt settled
	// before provider generations were durably retained. It is deliberately not
	// provider authority: Record, Claim, Mark, and recovery admission reject it.
	// PostgreSQL sets it only while reading the sealed 0018 compatibility shape.
	LegacyGenerationUnfenced bool
}

// The reconciliation windows bound how long a provider-started receipt may
// stay reconciling without authoritative observation. Each is measured from
// the committed provider-start boundary, stamped immediately before the
// provider command, so it is the latest moment the effect can have begun. A
// window only bounds when the effect can still be happening; it is not a
// promise that anything observed the provider meanwhile (while startup
// recovery is blocked no sync runs at all). After it the receipt resolves to
// a conservative terminal outcome that never claims success and never
// authorizes a provider retry; a send's delivery_uncertain result stays
// resolvable by a later Sent observation.
const (
	// SubmitReconciliationWindow covers an SMTP submission: connect (10 s),
	// token refresh (15 s), per-command deadlines (30 s each) and the DATA
	// limit (2 min), with generous margin because a resolved send is shown as
	// "couldn't confirm" rather than retried.
	SubmitReconciliationWindow = 15 * time.Minute
	// NonSubmitReconciliationWindow covers every IMAP kind (flags, labels,
	// move, delete, draft append). Their slowest provider call waits up to the
	// IMAP fetch limit (2 min), plus a reconnect (10 s connect), an OAuth token
	// refresh (15 s) and a few IMAP command deadlines (30 s each): about
	// 3.5 min in the worst case, so 5 min is past any effect still in flight.
	// It is kept short because an unresolved head stalls its whole mailbox
	// queue, and after a restart the whole Node.
	NonSubmitReconciliationWindow = 5 * time.Minute
)

// OperationReconciliationWindow returns the unobserved-reconciliation window
// for one operation kind.
func OperationReconciliationWindow(kind vocabulary.OperationKind) time.Duration {
	if kind == vocabulary.OperationSubmit {
		return SubmitReconciliationWindow
	}
	return NonSubmitReconciliationWindow
}

// UnstartedHeadWindow bounds how long this Node process may observe a
// receipt that never reached the provider (see Unstarted) as the head of its
// mailbox queue, waiting for its owning device to replay it, before resolving
// it to the no-effect conflict. Only that observation counts: time queued
// behind another receipt, time in a RetrySafe backoff and Node downtime are
// not time the receipt could have run. The observation clock is process-local
// and monotonic, so after a restart an abandoned head waits one more window.
// It uses the non-submit window for every kind: nothing ran at the provider,
// so nothing is left to wait for.
const UnstartedHeadWindow = NonSubmitReconciliationWindow

// OperationClaimLease is the execution lease a mutation takes when it claims
// its mailbox queue head. It must still be live when the mutation stamps
// provider start after its command-lane wait; the stamp then extends it to
// ProviderCallLease.
const OperationClaimLease = 2 * time.Minute

// ProviderCallLease is the execution lease a receipt holds from its committed
// provider-start boundary; the start stamp extends the claim-time lease to
// startedAt+ProviderCallLease. The stamp is written after the claim and the
// command-lane wait, so without the extension a provider call could begin
// with almost none of its OperationClaimLease left. Five minutes covers
// the slowest provider call of a small message measured from its start (a
// large one gets ProviderCallLeaseFor): an SMTP submission
// (connect 10 s, OAuth token refresh 15 s, a few 30 s command deadlines and
// the 2 min DATA limit: about 3.5 min) and the slowest IMAP call (the 2 min
// fetch limit plus a reconnect, a token refresh and command deadlines). While
// it is live, restart recovery leaves the row executing, so its executor's
// completion is never pre-empted.
const ProviderCallLease = 5 * time.Minute

// sentCopyBaseWindow is the Sent copy's share of a submission beyond its size-scaled part:
// provider.SentCopyWindow's two minutes for the mailbox list and Message-ID searches plus
// the two the APPEND window gives even a small message.
const sentCopyBaseWindow = 4 * time.Minute

// ProviderCallLeaseFor is the lease (from the provider-start stamp) of one operation
// carrying a message of messageBytes: ProviderCallLease plus a second per 128 KiB, the
// rate the size-scaled provider windows assume (imap/wire.AppendWindow, the SMTP DATA
// window). An append (a draft filed in Drafts) adds it once. A submission adds it twice
// and the Sent copy's own window (provider.SentCopyWindow, which runs after DATA was
// accepted and is not bounded by the submission's deadline). Every other kind carries no
// message and keeps ProviderCallLease. A provider test pins these above the provider's own
// windows.
func ProviderCallLeaseFor(kind vocabulary.OperationKind, messageBytes int) time.Duration {
	perSize := time.Duration(max(messageBytes, 0)/(128<<10)) * time.Second
	switch kind {
	case vocabulary.OperationAppend:
		return ProviderCallLease + perSize
	case vocabulary.OperationSubmit:
		return ProviderCallLease + perSize + sentCopyBaseWindow + perSize
	default:
		return ProviderCallLease
	}
}

// MaxProviderCallLease is the longest ProviderCallLeaseFor: a submission of the largest
// draft, about 18⅓ minutes.
var MaxProviderCallLease = ProviderCallLeaseFor(vocabulary.OperationSubmit, MaxDraftRFC5322Bytes)

// ReconciliationExpired reports whether a reconciling receipt has outlived
// its OperationReconciliationWindow at now.
func (entry OperationJournal) ReconciliationExpired(now time.Time) bool {
	return entry.State == OperationReconciling && entry.ProviderStartedAt != nil && !now.IsZero() && !now.Before(entry.ProviderStartedAt.Add(OperationReconciliationWindow(entry.Kind)))
}

// Unstarted reports whether a receipt is still before its provider-start
// boundary: pending, or executing before provider start.
func (entry OperationJournal) Unstarted() bool {
	return entry.ProviderStartedAt == nil && (entry.State == OperationPending || entry.State == OperationExecuting)
}

const maxOperationCanonicalBytes = 256 << 10

// RecoveryEvidenceKind is closed because the recovery observer must know
// exactly what an evidence value proves. A future desired-state proof gets a
// new explicit kind rather than smuggling another prefix into a text column.
type RecoveryEvidenceKind string

const (
	RecoveryEvidenceKindMessageID  RecoveryEvidenceKind = "message_id"
	RecoveryEvidenceKindMembership RecoveryEvidenceKind = "membership"
)

// RecoveryEvidence is the authenticated, immutable provider identity retained
// with a durable operation. MessageID is used for submit/append observation;
// ProviderMailboxID/RawID identify a membership effect. The enclosing journal
// already binds logical mailbox and authority epoch, so membership evidence
// does not repeat them.
type RecoveryEvidence struct {
	Kind              RecoveryEvidenceKind
	MessageID         string
	ProviderMailboxID string
	ProviderEpoch     uint64
	RawID             string
}

// RecoveryEvidenceFields is the storage codec shape. Nil optional values map
// to SQL NULL, preserving the mutually exclusive evidence variants rather than
// inventing empty-string sentinels. PostgreSQL adapters use this shared codec
// instead of parsing a provider identity string independently.
type RecoveryEvidenceFields struct {
	Kind              RecoveryEvidenceKind
	MessageID         *string
	ProviderMailboxID *string
	ProviderEpoch     *uint64
	RawID             *string
}

func (evidence RecoveryEvidence) Validate() error {
	switch evidence.Kind {
	case RecoveryEvidenceKindMessageID:
		if !ValidMessageID(evidence.MessageID) || evidence.ProviderMailboxID != "" || evidence.ProviderEpoch != 0 || evidence.RawID != "" {
			return fmt.Errorf("%w: message-id recovery evidence is invalid", ErrConflict)
		}
	case RecoveryEvidenceKindMembership:
		if evidence.MessageID != "" || evidence.ProviderEpoch == 0 || bounded("recovery provider mailbox ID", evidence.ProviderMailboxID, maxIdentifierBytes) != nil || bounded("recovery raw ID", evidence.RawID, maxIdentifierBytes) != nil {
			return fmt.Errorf("%w: membership recovery evidence is invalid", ErrConflict)
		}
	default:
		return fmt.Errorf("%w: recovery evidence kind is invalid", ErrConflict)
	}
	return nil
}

// EncodeRecoveryEvidence validates and maps the typed evidence into the exact
// nullable durable representation. No format is delimiter-encoded, so an
// opaque mailbox/raw identifier can use all Task 4-permitted identifier bytes.
func EncodeRecoveryEvidence(evidence RecoveryEvidence) (RecoveryEvidenceFields, error) {
	if err := evidence.Validate(); err != nil {
		return RecoveryEvidenceFields{}, err
	}
	fields := RecoveryEvidenceFields{Kind: evidence.Kind}
	switch evidence.Kind {
	case RecoveryEvidenceKindMessageID:
		fields.MessageID = recoveryEvidenceStringPointer(evidence.MessageID)
	case RecoveryEvidenceKindMembership:
		fields.ProviderMailboxID = recoveryEvidenceStringPointer(evidence.ProviderMailboxID)
		fields.ProviderEpoch = recoveryEvidenceUint64Pointer(evidence.ProviderEpoch)
		fields.RawID = recoveryEvidenceStringPointer(evidence.RawID)
	}
	return fields, nil
}

// DecodeRecoveryEvidence is the inverse storage boundary. It rejects malformed
// nullable combinations before an operation reaches recovery, keeping direct
// database corruption fail-closed and validation identical for every adapter.
func DecodeRecoveryEvidence(fields RecoveryEvidenceFields) (RecoveryEvidence, error) {
	evidence := RecoveryEvidence{Kind: fields.Kind}
	if fields.MessageID != nil {
		evidence.MessageID = *fields.MessageID
	}
	if fields.ProviderMailboxID != nil {
		evidence.ProviderMailboxID = *fields.ProviderMailboxID
	}
	if fields.ProviderEpoch != nil {
		evidence.ProviderEpoch = *fields.ProviderEpoch
	}
	if fields.RawID != nil {
		evidence.RawID = *fields.RawID
	}
	if err := evidence.Validate(); err != nil {
		return RecoveryEvidence{}, err
	}
	// A valid empty optional string cannot occur in either closed variant, so
	// Validate above also proves NULL/field-shape agreement.
	if evidence.Kind == RecoveryEvidenceKindMessageID && (fields.MessageID == nil || fields.ProviderMailboxID != nil || fields.ProviderEpoch != nil || fields.RawID != nil) || evidence.Kind == RecoveryEvidenceKindMembership && (fields.MessageID != nil || fields.ProviderMailboxID == nil || fields.ProviderEpoch == nil || fields.RawID == nil) {
		return RecoveryEvidence{}, fmt.Errorf("%w: recovery evidence storage shape is invalid", ErrConflict)
	}
	return evidence, nil
}

// DecodeLegacyGenerationUnfencedRecoveryEvidence decodes only the pre-0018
// membership shape whose local provider generation was never retained. Normal
// DecodeRecoveryEvidence remains generation-strict: this narrow decoder is for
// sealing already-settled historical receipts, never for new admission.
func DecodeLegacyGenerationUnfencedRecoveryEvidence(fields RecoveryEvidenceFields) (RecoveryEvidence, error) {
	if fields.Kind != RecoveryEvidenceKindMembership || fields.MessageID != nil || fields.ProviderMailboxID == nil || fields.ProviderEpoch != nil || fields.RawID == nil {
		return RecoveryEvidence{}, fmt.Errorf("%w: legacy generation-unfenced recovery evidence storage shape is invalid", ErrConflict)
	}
	evidence := RecoveryEvidence{Kind: RecoveryEvidenceKindMembership, ProviderMailboxID: *fields.ProviderMailboxID, RawID: *fields.RawID}
	if !legacyGenerationUnfencedMembershipValid(evidence) {
		return RecoveryEvidence{}, fmt.Errorf("%w: legacy generation-unfenced membership recovery evidence is invalid", ErrConflict)
	}
	return evidence, nil
}

func legacyGenerationUnfencedMembershipValid(evidence RecoveryEvidence) bool {
	return evidence.Kind == RecoveryEvidenceKindMembership && evidence.MessageID == "" && evidence.ProviderEpoch == 0 && bounded("recovery provider mailbox ID", evidence.ProviderMailboxID, maxIdentifierBytes) == nil && bounded("recovery raw ID", evidence.RawID, maxIdentifierBytes) == nil
}

func recoveryEvidenceStringPointer(value string) *string {
	copy := value
	return &copy
}

func recoveryEvidenceUint64Pointer(value uint64) *uint64 {
	copy := value
	return &copy
}

// ValidMessageID is the closed RFC Message-ID grammar shared by durable draft
// parsing and recovery evidence. mail cannot import provider without a cycle,
// so this common durable boundary prevents an accepted draft payload from
// later failing only while its child journal is constructed.
func ValidMessageID(value string) bool {
	if len(value) < 5 || len(value) > 998 || value[0] != '<' || value[len(value)-1] != '>' || !utf8.ValidString(value) {
		return false
	}
	for index := 0; index < len(value); index++ {
		if value[index] > 0x7f {
			return false
		}
	}
	inner := value[1 : len(value)-1]
	if strings.Count(inner, "@") != 1 || strings.ContainsAny(inner, "()<>[],:;\\\" \t\r\n") {
		return false
	}
	parts := strings.Split(inner, "@")
	return parts[0] != "" && parts[1] != "" && !strings.HasPrefix(parts[1], ".") && !strings.HasSuffix(parts[1], ".")
}

// RecoveryHeadCursor is a database-owned keyset continuation over logical
// mailboxes. It deliberately contains only the opaque logical mailbox identity
// needed to resume a bounded startup scan; it is never a client cursor.
type RecoveryHeadCursor struct {
	LogicalMailbox identity.LogicalMailboxID
}

func (cursor RecoveryHeadCursor) Validate() error {
	if cursor.LogicalMailbox == (identity.LogicalMailboxID{}) {
		return fmt.Errorf("%w: recovery continuation is invalid", ErrConflict)
	}
	return nil
}

// OperationRecoveryHeadPage is one keyset page containing at most one
// ordered durable recovery head per logical mailbox. Exhausted is explicit so
// a caller cannot mistake a full bounded page for a complete account scan.
type OperationRecoveryHeadPage struct {
	Heads     []OperationJournal
	Next      *RecoveryHeadCursor
	Exhausted bool
}

func (page OperationRecoveryHeadPage) Validate() error {
	if page.Exhausted {
		if page.Next != nil {
			return fmt.Errorf("%w: exhausted operation recovery page has continuation", ErrConflict)
		}
	} else if page.Next == nil || page.Next.Validate() != nil || len(page.Heads) == 0 {
		return fmt.Errorf("%w: incomplete operation recovery page lacks continuation", ErrConflict)
	}
	seen := make(map[identity.LogicalMailboxID]struct{}, len(page.Heads))
	var previous identity.LogicalMailboxID
	for index, head := range page.Heads {
		if head.ID == "" || head.LogicalMailbox == (identity.LogicalMailboxID{}) {
			return fmt.Errorf("%w: operation recovery head is invalid", ErrConflict)
		}
		if _, exists := seen[head.LogicalMailbox]; exists {
			return fmt.Errorf("%w: operation recovery page repeats logical mailbox", ErrConflict)
		}
		if index > 0 && bytes.Compare(previous.Bytes(), head.LogicalMailbox.Bytes()) >= 0 {
			return fmt.Errorf("%w: operation recovery page is not ordered", ErrConflict)
		}
		seen[head.LogicalMailbox] = struct{}{}
		previous = head.LogicalMailbox
	}
	if page.Next != nil && len(page.Heads) > 0 && bytes.Compare(page.Next.LogicalMailbox.Bytes(), page.Heads[len(page.Heads)-1].LogicalMailbox.Bytes()) != 0 {
		return fmt.Errorf("%w: operation recovery continuation does not match page boundary", ErrConflict)
	}
	return nil
}

// DraftRecoveryHeadPage has the same explicit continuation contract as
// operations. Draft recovery uses the same mailbox command lane and may not
// silently skip a later logical mailbox because an earlier mailbox is busy.
type DraftRecoveryHeadPage struct {
	Heads     []Draft
	Next      *RecoveryHeadCursor
	Exhausted bool
}

func (page DraftRecoveryHeadPage) Validate() error {
	if page.Exhausted {
		if page.Next != nil {
			return fmt.Errorf("%w: exhausted draft recovery page has continuation", ErrConflict)
		}
	} else if page.Next == nil || page.Next.Validate() != nil || len(page.Heads) == 0 {
		return fmt.Errorf("%w: incomplete draft recovery page lacks continuation", ErrConflict)
	}
	seen := make(map[identity.LogicalMailboxID]struct{}, len(page.Heads))
	var previous identity.LogicalMailboxID
	for index, head := range page.Heads {
		if head.ID.Validate() != nil || head.LogicalMailbox == (identity.LogicalMailboxID{}) {
			return fmt.Errorf("%w: draft recovery head is invalid", ErrConflict)
		}
		if _, exists := seen[head.LogicalMailbox]; exists {
			return fmt.Errorf("%w: draft recovery page repeats logical mailbox", ErrConflict)
		}
		if index > 0 && bytes.Compare(previous.Bytes(), head.LogicalMailbox.Bytes()) >= 0 {
			return fmt.Errorf("%w: draft recovery page is not ordered", ErrConflict)
		}
		seen[head.LogicalMailbox] = struct{}{}
		previous = head.LogicalMailbox
	}
	if page.Next != nil && len(page.Heads) > 0 && bytes.Compare(page.Next.LogicalMailbox.Bytes(), page.Heads[len(page.Heads)-1].LogicalMailbox.Bytes()) != 0 {
		return fmt.Errorf("%w: draft recovery continuation does not match page boundary", ErrConflict)
	}
	return nil
}

// ValidateForJournalRecord accepts only a new, authenticated pending entry.
// Executing and reconciliation metadata are database-owned transitions.
func (operation OperationJournal) ValidateForJournalRecord() error {
	if operation.LegacyGenerationUnfenced {
		return fmt.Errorf("%w: sealed legacy operation cannot be recorded", ErrConflict)
	}
	if err := bounded("operation ID", operation.ID, maxIdentifierBytes); err != nil {
		return err
	}
	if operation.LogicalMailbox == (identity.LogicalMailboxID{}) || operation.AuthorityEpoch == 0 || !operation.Kind.Valid() || operation.RecoveryEvidence.Validate() != nil || operation.DraftChild.ValidateForOperation(operation.Kind) != nil || !operation.draftChildRecoveryEvidenceMatches() || !operation.moveProviderGenerationMatches() || len(operation.Canonical) == 0 || len(operation.Canonical) > maxOperationCanonicalBytes || Digest(operation.Canonical) != operation.Digest {
		return fmt.Errorf("%w: invalid durable operation journal entry", ErrConflict)
	}
	if operation.State != "" && operation.State != OperationPending || operation.Reconciled || len(operation.Result) != 0 || operation.Attempt != 0 || !operation.AvailableAt.IsZero() || operation.LeaseOwner != "" || operation.LeaseExpiresAt != nil || operation.ProviderStartedAt != nil || operation.ProviderReference != "" || operation.SentCopyState != "" {
		return fmt.Errorf("%w: durable operation must begin pending", ErrConflict)
	}
	if (operation.SignerDeviceID.IsZero()) != (operation.SignerTrustEpoch.Uint64() == 0) {
		return fmt.Errorf("%w: durable operation signer coordinates are incomplete", ErrConflict)
	}
	if !operation.DraftChild.Empty() && (operation.SignerDeviceID.IsZero() || operation.SignerTrustEpoch.Uint64() == 0) {
		return fmt.Errorf("%w: signed draft child requires signer coordinates", ErrConflict)
	}
	return nil
}

// ValidateLegacyGenerationUnfencedHydration validates the one sealed
// compatibility representation produced while reading settled pre-0018 rows.
// It intentionally permits a zero provider epoch only as historical evidence;
// no journal writer or provider-admission path may use this representation.
func (operation OperationJournal) ValidateLegacyGenerationUnfencedHydration() error {
	if !operation.LegacyGenerationUnfenced || bounded("operation ID", operation.ID, maxIdentifierBytes) != nil || operation.LogicalMailbox == (identity.LogicalMailboxID{}) || operation.AuthorityEpoch == 0 || !operation.Kind.Valid() || len(operation.Canonical) == 0 || len(operation.Canonical) > maxOperationCanonicalBytes || Digest(operation.Canonical) != operation.Digest || !operation.State.Terminal() || (operation.State == OperationDeliveryUncertain && !operation.Reconciled) || (operation.State != OperationDeliveryUncertain && operation.Reconciled) || operation.LeaseOwner != "" || operation.LeaseExpiresAt != nil || !operation.DraftChild.Empty() || operation.MoveDestination != (ProviderMailbox{}) || !operation.SignerDeviceID.IsZero() || operation.SignerTrustEpoch.Uint64() != 0 {
		return fmt.Errorf("%w: sealed legacy generation-unfenced operation is invalid", ErrConflict)
	}
	legacyMembership := operation.RecoveryEvidence.Kind == RecoveryEvidenceKindMembership && legacyGenerationUnfencedMembershipValid(operation.RecoveryEvidence)
	if !legacyMembership && operation.RecoveryEvidence.Validate() != nil {
		return fmt.Errorf("%w: sealed legacy recovery evidence is invalid", ErrConflict)
	}
	if !legacyMembership && operation.Kind != vocabulary.OperationMove {
		return fmt.Errorf("%w: sealed legacy operation lacks generation evidence", ErrConflict)
	}
	return nil
}

func (operation OperationJournal) moveProviderGenerationMatches() bool {
	if operation.Kind == vocabulary.OperationMove {
		return operation.MoveDestination.Validate() == nil
	}
	return operation.MoveDestination == (ProviderMailbox{})
}

// draftChildRecoveryEvidenceMatches mirrors 0018's closed child shape. Draft
// evidence is held by a signed journal receipt, but its recovery evidence is
// operation-shaped: APPEND/SUBMIT resolve by RFC Message-ID, DELETE by its
// durable active membership. Reject mismatches before PostgreSQL sees them.
func (operation OperationJournal) draftChildRecoveryEvidenceMatches() bool {
	switch operation.DraftChild.Action {
	case "":
		return true
	case DraftMutationSave, DraftMutationSend:
		return operation.RecoveryEvidence.Kind == RecoveryEvidenceKindMessageID
	case DraftMutationDelete:
		return operation.RecoveryEvidence.Kind == RecoveryEvidenceKindMembership
	default:
		return false
	}
}

func (operation Operation) ValidateForRecord() error {
	if err := bounded("operation ID", operation.ID, maxIdentifierBytes); err != nil {
		return err
	}
	if operation.State != "" && operation.State != OperationPending {
		return fmt.Errorf("%w: operation record must begin pending", ErrConflict)
	}
	if operation.Reconciled || len(operation.Result) != 0 {
		return fmt.Errorf("%w: operation record cannot contain a result", ErrConflict)
	}
	if (operation.SignerDeviceID.IsZero()) != (operation.SignerTrustEpoch.Uint64() == 0) {
		return fmt.Errorf("%w: operation signer coordinates are incomplete", ErrConflict)
	}
	return nil
}

func ValidateOperationTransition(state OperationState, reconciled bool, result []byte) error {
	return OperationPending.ValidateTransition(state, reconciled, result)
}

// SearchResult is the bounded projection identity and ordering tuple returned
// by the database. Search cursors carry this tuple internally; callers do not
// supply ranks or timestamps. Rank is the rank score (core/policy/searchrank);
// BestRank and NewestAt are what the page ranked against (the best text rank
// and the newest received time among the search's matches), the same on every
// result of a search, for the cursor to pin.
type SearchResult struct {
	MessageID  MessageID
	Rank       float64
	ReceivedAt time.Time
	BestRank   float64
	NewestAt   time.Time
}

// SearchBoundary is the complete, total ordering boundary for keyset search.
// It is a database/internal type; the search module authenticates it before
// handing it to PostgreSQL. BestRank and NewestAt are the first page's, so a
// later page ranks against the same best match and the same time.
type SearchBoundary struct {
	Rank       float64
	ReceivedAt time.Time
	MessageID  MessageID
	BestRank   float64
	NewestAt   time.Time
}

// SearchScopeRevision identifies one durable logical-mailbox search revision.
// Provider cursor/epoch revisions are intentionally excluded: a cursor tracks
// searchable projection state, not transport topology.
type SearchScopeRevision struct {
	LogicalMailbox identity.LogicalMailboxID
	Revision       uint64
}

// SearchPage is the one transactionally consistent PostgreSQL result used by
// the Task 5 search module to bind cursors to a scope and its projection state.
type SearchPage struct {
	Results        []SearchResult
	ScopeRevisions []SearchScopeRevision
}
type Client struct {
	ID        ClientID
	Revision  uint64
	Watermark uint64
}

func (client Client) ValidateCAS(expected uint64) error {
	if err := client.ID.Validate(); err != nil {
		return err
	}
	if expected >= MaxCounter || client.Revision != expected+1 {
		return fmt.Errorf("%w: client revision must advance exactly once", ErrConflict)
	}
	if client.Watermark > client.Revision {
		return fmt.Errorf("%w: client watermark exceeds revision", ErrConflict)
	}
	return nil
}

func Digest(data []byte) [32]byte { return sha256.Sum256(data) }
