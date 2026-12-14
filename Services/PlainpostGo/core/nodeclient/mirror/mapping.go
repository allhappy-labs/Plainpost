package mirror

import (
	"bytes"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/mail/bodytext"
	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The Node message → local message mapping (NodeMailMirrorMapping.swift): built exactly the way direct IMAP sync
// builds a message, so both resolve to one local row. The core store gives it its thread and category (P5-h2): the
// message carries neither, only the Node's thread ID and List-Unsubscribe header.

// unknownSender is the From of a message without one (NodeMailMirrorMapping's unknown@example.invalid).
const unknownSender = "unknown@example.invalid"

// content is NodeMirroredContent: one Node message prepared for CommitMirroredMessage.
type content struct {
	message  sqlite.MirroredMessage
	metadata sqlite.SearchMetadata
	// providerThreadID is the Node's thread ID (X-GM-THRID raw or gm2. for Gmail, the message's own identity
	// otherwise); the store keeps a Gmail one (decision 12).
	providerThreadID string
	listUnsubscribe  *string
	// preserveExistingBodies: a body the Node did not deliver in full keeps the stored one.
	preserveExistingBodies bool
	hydration              string
	attachmentIDs          []string
}

// logicalKey is the canonical base64url form account_mail_sources stores.
func logicalKey(id [32]byte) string {
	key, _ := mailmode.EncodeLogicalMailboxIDV1(id)
	return key
}

// mailboxPathKey is the single mailbox-path rule both sides share: the wire name byte for byte.
func mailboxPathKey(path string) string { return path }

// memberships are the coordinate's memberships of scope's logical mailbox only.
func memberships(record mailmode.MirrorCoordinate, scope sqlite.NodeMirrorScope) []sqlite.MirroredMembership {
	out := []sqlite.MirroredMembership{}
	for _, membership := range record.Memberships {
		if logicalKey(membership.LogicalMailboxID) != scope.LogicalMailboxID {
			continue
		}
		out = append(out, sqlite.NewMirroredMembership(sqlite.StableMessageKey{
			AccountID: scope.AccountID, MailboxPath: mailboxPathKey(membership.MailboxPath),
			UIDValidity: int64(membership.UIDValidity), UID: int64(membership.UID),
		}, membership.Flags))
	}
	return out
}

// keyLess orders by (mailbox path bytes, UIDVALIDITY, UID).
func keyLess(left, right sqlite.StableMessageKey) bool {
	if left.MailboxPath != right.MailboxPath {
		return bytes.Compare([]byte(left.MailboxPath), []byte(right.MailboxPath)) < 0
	}
	if left.UIDValidity != right.UIDValidity {
		return left.UIDValidity < right.UIDValidity
	}
	return left.UID < right.UID
}

// lowest is the lowest membership by keyLess.
func lowest(list []sqlite.MirroredMembership) (sqlite.MirroredMembership, bool) {
	if len(list) == 0 {
		return sqlite.MirroredMembership{}, false
	}
	best := list[0]
	for _, m := range list[1:] {
		if keyLess(m.Key, best.Key) {
			best = m
		}
	}
	return best, true
}

// preferred is INBOX when present (case-insensitive), else the lowest membership.
func preferred(list []sqlite.MirroredMembership) (sqlite.MirroredMembership, bool) {
	for _, m := range list {
		if strings.EqualFold(m.Key.MailboxPath, "INBOX") {
			return m, true
		}
	}
	return lowest(list)
}

// computedMessageID is direct sync's identity: the account-scoped RFC Message-ID hash when there is one, else the
// local ID of the lowest membership; "" when neither.
func computedMessageID(accountID string, rfcMessageID *string, list []sqlite.MirroredMembership) string {
	if rfcMessageID != nil && strings.TrimFunc(*rfcMessageID, isWhitespaceOrNewline) != "" {
		return identity.CanonicalMessageID(accountID, *rfcMessageID)
	}
	low, ok := lowest(list)
	if !ok {
		return ""
	}
	return identity.LocalMessageID(accountID, low.Key.MailboxPath, low.Key.UIDValidity, low.Key.UID)
}

// sentOrArrived is message's Date, or its arrival when it has none that parses, as the device sync dates a message
// (engine/device convert): an undated row would sort below every list's older-mail cut. False when neither parses.
func sentOrArrived(message mailmode.Message) (time.Time, bool) {
	if message.SentAt != nil {
		if at, ok := parseDate(*message.SentAt); ok {
			return at, true
		}
	}
	at, err := time.Parse(time.RFC3339, message.ReceivedAt)
	return at, err == nil
}

// mapContent is NodeMailMirrorMapping.content(of:messageID:rfcMessageID:memberships:).
func mapContent(message mailmode.Message, messageID string, rfcMessageID *string, list []sqlite.MirroredMembership) content {
	from := unknownSender
	var fromName *string
	if len(message.From) > 0 {
		from = trimmed(message.From[0].Mailbox)
		fromName = nonEmpty(trimmed(message.From[0].DisplayName))
	}
	text := ""
	if message.TextBody.State == mailmode.BodyComplete && message.TextBody.Value != nil {
		text = *message.TextBody.Value
	}
	var html *string
	if message.HTMLBody.State == mailmode.BodyComplete && message.HTMLBody.Value != nil && *message.HTMLBody.Value != "" {
		value := *message.HTMLBody.Value
		html = &value
	}
	body := text
	markup := ""
	if html != nil {
		markup = *html
	}
	preview := bodytext.MessagePreview(text, markup, bodytext.DefaultPreviewLimit)
	var inReplyTo *string
	if len(message.InReplyTo) > 0 {
		inReplyTo = nonEmpty(trimmed(message.InReplyTo[0]))
	}
	mailboxPath, seen, deleted := "INBOX", false, false
	if p, ok := preferred(list); ok {
		mailboxPath, seen, deleted = p.Key.MailboxPath, p.IsSeen(), p.IsDeleted()
	}
	to, cc, bcc := addresses(message.To), addresses(message.CC), addresses(message.BCC)
	var replyTo *string
	if len(message.ReplyTo) > 0 {
		value := trimmed(message.ReplyTo[0].Mailbox)
		replyTo = &value
	}
	var sentAt *float64
	if at, ok := sentOrArrived(message); ok {
		value := seconds(at)
		sentAt = &value
	}
	var rfc *string
	if rfcMessageID != nil {
		rfc = nonEmpty(trimmed(*rfcMessageID))
	}
	references := append([]string{}, message.References...)
	summary := sqlite.MirroredMessage{
		ID: messageID, From: from, FromDisplayName: fromName, Subject: message.Subject, Preview: preview,
		Body: body, BodyHTML: html, IsSeen: seen, MailboxPath: mailboxPath, IsDeleted: deleted, SentAt: sentAt,
		RFCMessageID: rfc, InReplyTo: inReplyTo, References: references, ReplyTo: replyTo, To: to, Cc: cc,
	}
	header, post := "", ""
	if message.ListUnsubscribe != nil {
		header = *message.ListUnsubscribe
	}
	if message.ListUnsubscribePost != nil {
		post = *message.ListUnsubscribePost
	}
	if message.ListUnsubscribe != nil {
		if value := device.ListUnsubscribeJSON(header, post); value != "" {
			summary.ListUnsubscribeJSON = &value
		}
	}
	attachments := make([]sqlite.SearchMetadataAttachment, 0, len(message.Attachments))
	attachmentIDs := make([]string, 0, len(message.Attachments))
	for _, attachment := range message.Attachments {
		mime := attachment.MIME
		attachments = append(attachments, sqlite.SearchMetadataAttachment{Filename: attachment.Filename, MIMEType: &mime})
		attachmentIDs = append(attachmentIDs, attachment.ID)
	}
	identifiers := []string{}
	if rfc != nil {
		identifiers = append(identifiers, *rfc)
	}
	if inReplyTo != nil {
		identifiers = append(identifiers, *inReplyTo)
	}
	identifiers = append(identifiers, message.References...)
	complete := message.TextBody.State == mailmode.BodyComplete && message.HTMLBody.State == mailmode.BodyComplete
	omitted := message.TextBody.State == mailmode.BodyOmittedOversized || message.HTMLBody.State == mailmode.BodyOmittedOversized
	hydration := "complete"
	if omitted || len(message.Attachments) > 0 {
		hydration = "pending"
	}
	return content{
		message:                summary,
		metadata:               sqlite.SearchMetadata{To: to, Cc: cc, Bcc: bcc, Attachments: attachments, MessageIdentifiers: identifiers},
		providerThreadID:       message.ThreadID,
		listUnsubscribe:        message.ListUnsubscribe,
		preserveExistingBodies: !complete,
		hydration:              hydration,
		attachmentIDs:          attachmentIDs,
	}
}

// hasCalendarPart: one of the message's Node attachments is a calendar (text/calendar, or application/ics, the type an
// .ics file often travels as). The Node's message lists only its attachment leaves, so an invitation carried by an
// inline text/calendar leaf alone is seen only through the delta page's hasCalendarPart (a Node that lists
// mail_deltas_calendar.v1); this attachment check is the fallback for an older Node, and keeps application/ics.
func hasCalendarPart(message mailmode.Message) bool {
	for _, attachment := range message.Attachments {
		switch device.CanonicalMIMEType(attachment.MIME) {
		case "text/calendar", "application/ics":
			return true
		}
	}
	return false
}

func addresses(list []mailmode.Address) []string {
	out := make([]string, 0, len(list))
	for _, address := range list {
		out = append(out, trimmed(address.Mailbox))
	}
	return out
}

// parseDate reads a Node timestamp (yyyy-MM-ddTHH:mm:ssZ; ISO8601DateFormatter's withInternetDateTime: no
// fractional seconds).
func parseDate(value string) (time.Time, bool) {
	if strings.ContainsRune(value, '.') {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, false
	}
	return at, true
}

// seconds is t as Swift's timeIntervalSince1970.
func seconds(t time.Time) float64 { return sqlite.TimeSeconds(t) }

func trimmed(value string) string { return strings.TrimFunc(value, isWhitespaceOrNewline) }

func nonEmpty(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// isWhitespaceOrNewline is CharacterSet.whitespacesAndNewlines.
func isWhitespaceOrNewline(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0x85, 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}
