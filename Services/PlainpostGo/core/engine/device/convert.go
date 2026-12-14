package device

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/bodytext"
	"github.com/allhappy-labs/plainpost/services/core/mail/classify"
	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/policy/convkey"
	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// unknownSender is Swift's From when a message names none.
const unknownSender = "unknown@example.invalid"

// Swift's limits on stored attachments (IncomingMessageAttachmentPayload).
const (
	maxAttachmentCount     = 256
	maxAttachmentBytes     = 50 << 20
	maxAggregateAttachment = 100 << 20
	maxContentIDBytes      = 998
	maxFilenameBytes       = 255
)

// incomingMessage is one provider message as Swift's IMAPSyncService.downloadMessage stores it: the ID
// (msg_rfc_… from the Message-ID, else msg_<account>_<path component>_<uidvalidity>_<uid>, the component being the
// path's among the listed mailboxes), the category
// (SmartCategoryClassifier), the preview (MailPreviewNormalizer) and the sent date (the Date header, else
// INTERNALDATE). The thread is the store's: the rule over the account's stored messages (Spec A phase 5, decision 10;
// core/store/sqlite/threading.go) reads the Message-ID, In-Reply-To, References, subject, From and sent date carried
// here, and the provider thread ID the caller adds (gmailThreadID).
func incomingMessage(accountID, mailboxPath, component string, uidValidity, uid uint32, m *provider.NormalizedMessage) store.IncomingMessage {
	id := identity.LocalMessageIDWithComponent(accountID, component, int64(uidValidity), int64(uid))
	if m.RFCMessageID != "" {
		id = identity.CanonicalMessageID(accountID, m.RFCMessageID)
	}
	from := unknownSender
	var fromName *string
	if len(m.From) > 0 {
		if m.From[0].Mailbox != "" {
			from = m.From[0].Mailbox
		}
		if m.From[0].DisplayName != "" {
			name := m.From[0].DisplayName
			fromName = &name
		}
	}
	subject := m.Subject
	if subject == "" {
		subject = "(No subject)"
	}
	inReplyTo := ""
	if len(m.InReplyTo) > 0 {
		inReplyTo = m.InReplyTo[0]
	}
	body := ""
	if m.TextBody.State == provider.BodyComplete {
		// Swift's safeText has LF line endings.
		body = strings.TrimFunc(strings.ReplaceAll(m.TextBody.Value, "\r\n", "\n"), isWhitespaceOrNewline)
	}
	var bodyHTML *string
	if m.HTMLBody.State == provider.BodyComplete && m.HTMLBody.Value != "" {
		html := m.HTMLBody.Value
		bodyHTML = &html
	}
	html := ""
	if bodyHTML != nil {
		html = *bodyHTML
	}
	preview := bodytext.MessagePreview(body, html, bodytext.DefaultPreviewLimit)
	sent := m.ReceivedAt
	if m.SentAt != nil {
		sent = *m.SentAt
	}
	var sentAt *float64
	if !sent.IsZero() {
		value := unixSeconds(sent)
		sentAt = &value
	}
	var internalDate *float64
	if !m.ReceivedAt.IsZero() {
		value := unixSeconds(m.ReceivedAt)
		internalDate = &value
	}
	to, cc, bcc := mailboxes(m.To), mailboxes(m.CC), mailboxes(m.BCC)
	var replyTo *string
	if len(m.ReplyTo) > 0 && m.ReplyTo[0].Mailbox != "" {
		value := m.ReplyTo[0].Mailbox
		replyTo = &value
	}
	participants := []string{from}
	if replyTo != nil {
		participants = append(participants, *replyTo)
	}
	participants = append(append(participants, to...), cc...)
	identifiers := []string{}
	if m.RFCMessageID != "" {
		identifiers = append(identifiers, m.RFCMessageID)
	}
	if inReplyTo != "" {
		identifiers = append(identifiers, inReplyTo)
	}
	identifiers = append(identifiers, m.References...)
	message := store.IncomingMessage{
		UID:               uid,
		ID:                id,
		FromEmail:         from,
		FromDisplayName:   fromName,
		Subject:           subject,
		Preview:           preview,
		BodyText:          body,
		BodyHTML:          bodyHTML,
		SmartCategory:     string(classify.Category(from, subject, m.RawHeader, preview)),
		AutoSubmitted:     classify.AutoSubmitted(m.RawHeader),
		SentAt:            sentAt,
		References:        append([]string{}, m.References...),
		ReplyTo:           replyTo,
		To:                to,
		CC:                cc,
		BCC:               bcc,
		ThreadSubject:     threading.NormalizedSubject(subject),
		Participants:      participants,
		Flags:             flagStrings(m.Flags, m.Labels),
		InternalDate:      internalDate,
		SearchIdentifiers: identifiers,
		RuleFrom:          from,
	}
	if m.RFCMessageID != "" {
		value := m.RFCMessageID
		message.RFCMessageID = &value
	}
	if inReplyTo != "" {
		value := inReplyTo
		message.InReplyTo = &value
	}
	for _, flag := range m.Flags {
		if flag == provider.FlagSeen {
			message.IsSeen = true
		}
	}
	if value := listUnsubscribeJSON(m.ListUnsubscribe, m.ListUnsubscribePost); value != "" {
		message.ListUnsubscribeJSON = &value
	}
	message.ConversationKey = conversationKey(accountID, id, m)
	return message
}

// conversationKey is the message's conversation key (conversation-key-v1) from the provider's headers as read, before
// the store's substitutions (the unknown sender, "(No subject)", the arrival for a missing Date): the Message-ID,
// In-Reply-To and References, the Date header, the first From addr-spec and the subject. A local key hashes the
// account and the provider's stable ID (the store's message ID when the session gives none). "" when there is none.
func conversationKey(accountID, messageID string, m *provider.NormalizedMessage) string {
	message := convkey.Message{MessageID: m.RFCMessageID, InReplyTo: m.InReplyTo, References: m.References,
		Subject: m.Subject, AccountID: accountID, ProviderStableID: m.ProviderStableID}
	if message.ProviderStableID == "" {
		message.ProviderStableID = messageID
	}
	if m.SentAt != nil {
		message.Date = *m.SentAt
	}
	if len(m.From) > 0 {
		message.From = m.From[0].Mailbox
	}
	key, err := convkey.Key(message)
	if err != nil {
		return ""
	}
	return key
}

// gmailThreadID is the provider thread ID a synced message carries into the store (Spec A phase 5, decision 10; a
// Direct account's threads follow it, a Sync Node account in fallback only stores it): Gmail's X-GM-THRID, which a
// Gmail session reads with every message; "" for any other provider, whose session gives each message a thread ID of
// its own (syncMessageIdentities) that groups nothing.
func gmailThreadID(kind provider.ProviderKind, m *provider.NormalizedMessage) string {
	if kind != provider.ProviderGmail {
		return ""
	}
	return m.ProviderThreadID
}

// isVerification is AccountVerificationMessage.recognizes on the message's raw header and exact plain body.
func isVerification(m *provider.NormalizedMessage, accountEmail string) bool {
	if m.RawHeader == "" || m.TextBody.State != provider.BodyComplete {
		return false
	}
	return classify.IsAccountVerification(m.RawHeader, m.TextBody.Value, accountEmail)
}

// LazyAttachmentBytes is the decoded size above which a part is not downloaded with its message (issue #60, owner
// decision 2026-11-21): it is stored without bytes and downloaded when it is opened (DownloadAttachments), with no
// background fill. At or below it a part arrives with the mail. On a real mailbox the parts above it were 8% of the
// parts and 76% of the attachment bytes.
const LazyAttachmentBytes = 1 << 20

// fetchAttachments reads the message's attachment parts (the provider projection's parts, which Swift's
// decodedAttachments stores) within Swift's limits: a part past them, or one the provider can't give, ends the
// list there (Swift then stores none; the core keeps the ones it read). A part the server declares over
// LazyAttachmentBytes is listed without its bytes (store.IncomingAttachment.DeclaredBytes), counted against the
// limits by that size.
func fetchAttachments(ctx context.Context, session provider.ProviderSession, ref provider.ProviderMessageRef, message *provider.NormalizedMessage) ([]store.IncomingAttachment, error) {
	out, err := attachmentRows(message, true, func(part provider.PartDescriptor) ([]byte, error) {
		return fetchPartPayload(ctx, session, ref, part.Path)
	})
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return out, err
}

// attachmentRows are a message's attachment parts as the store keeps them, within Swift's limits (fetchAttachments):
// each part's display filename, canonical type and Content-ID, and its decoded bytes from payload. lazy lists a part
// declared over LazyAttachmentBytes without its bytes (a sync); the Sent copy, which has every byte, stores them all.
func attachmentRows(message *provider.NormalizedMessage, lazy bool, payload func(provider.PartDescriptor) ([]byte, error)) ([]store.IncomingAttachment, error) {
	out := []store.IncomingAttachment{}
	aggregate := 0
	seen := map[string]bool{}
	for _, part := range message.Parts {
		if len(out) >= maxAttachmentCount || seen[part.Path] {
			break
		}
		seen[part.Path] = true
		attachment := store.IncomingAttachment{PartPath: part.Path, Filename: safeDisplayFilename(part.Filename)}
		if mimeType := canonicalMIMEType(part.MIMEType); mimeType != "" {
			attachment.MIMEType = &mimeType
		}
		if contentID := normalizedContentID(part.ContentID); contentID != "" && len(contentID) <= maxContentIDBytes {
			attachment.ContentID = &contentID
		}
		if declared := message.DecodedPartSize(part); lazy && declared > LazyAttachmentBytes {
			if declared > maxAttachmentBytes || uint64(aggregate)+declared > maxAggregateAttachment {
				return out, fmt.Errorf("attachment %s: over the size limits", part.Path)
			}
			aggregate += int(declared)
			attachment.DeclaredBytes = int64(declared)
			out = append(out, attachment)
			continue
		}
		bytes, err := payload(part)
		if err != nil {
			return out, fmt.Errorf("attachment %s: %w", part.Path, err)
		}
		if len(bytes) > maxAttachmentBytes || aggregate+len(bytes) > maxAggregateAttachment {
			return out, fmt.Errorf("attachment %s: over the size limits", part.Path)
		}
		aggregate += len(bytes)
		digest := sha256.Sum256(bytes)
		attachment.Payload, attachment.SHA256 = bytes, hex.EncodeToString(digest[:])
		out = append(out, attachment)
	}
	return out, nil
}

// fetchPartPayload is one part's decoded bytes, read whole within maxAttachmentBytes + 1 (a longer one comes back
// that long, for the caller to refuse).
func fetchPartPayload(ctx context.Context, session provider.ProviderSession, ref provider.ProviderMessageRef, path string) ([]byte, error) {
	fetched, err := session.FetchPart(ctx, provider.PartRequest{Ref: ref, Path: path})
	if err != nil {
		return nil, err
	}
	payload, err := io.ReadAll(io.LimitReader(fetched, maxAttachmentBytes+1))
	_ = fetched.Close()
	return payload, err
}

// SafeDisplayFilename and CanonicalMIMEType are the attachment payload's rules for the Node mirror's hydration
// (core/nodeclient/mirror), which stores payloads the way direct sync does.
func SafeDisplayFilename(value string) string { return safeDisplayFilename(value) }

// CanonicalMIMEType is canonicalMIMEType.
func CanonicalMIMEType(value string) string { return canonicalMIMEType(value) }

// safeDisplayFilename is IncomingMessageAttachmentPayload.safeDisplayFilename: NFC, path separators and control
// characters as "_", trimmed, "Attachment" for nothing, ".", or "..", at most 255 UTF-8 bytes.
func safeDisplayFilename(value string) string {
	var b strings.Builder
	for _, r := range norm.NFC.String(value) {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			b.WriteRune('_')
		} else {
			b.WriteRune(r)
		}
	}
	trimmed := strings.TrimFunc(b.String(), isWhitespaceOrNewline)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		trimmed = "Attachment"
	}
	result := ""
	for _, r := range trimmed {
		next := result + string(r)
		if len(next) > maxFilenameBytes {
			break
		}
		result = next
	}
	if result == "" {
		return "Attachment"
	}
	return result
}

// canonicalMIMEType is MailSearchDocumentClassifier.canonicalMIMEType ("" for nil).
func canonicalMIMEType(value string) string {
	trimmed := strings.TrimFunc(value, isWhitespaceOrNewline)
	if trimmed == "" {
		return ""
	}
	first, rest, found := strings.Cut(trimmed, ";")
	if found && first == "" {
		first = rest
	}
	return strings.ToLower(strings.TrimFunc(first, isWhitespaceOrNewline))
}

// normalizedContentID is InlineImageResolver.normalizedContentID.
func normalizedContentID(value string) string {
	trimmed := strings.TrimFunc(value, isWhitespaceOrNewline)
	if strings.HasPrefix(trimmed, "<") && strings.HasSuffix(trimmed, ">") && len(trimmed) >= 2 {
		trimmed = trimmed[1 : len(trimmed)-1]
	}
	if decoded, err := url.PathUnescape(trimmed); err == nil {
		return decoded
	}
	return trimmed
}

// flagStrings are the membership's flags as Swift keeps them: each server flag lowercased (system flags with their
// backslash), and a generic account's keywords.
func flagStrings(flags []provider.MessageFlag, labels []provider.ProviderLabel) []string {
	out := []string{}
	for _, flag := range flags {
		switch flag {
		case provider.FlagSeen:
			out = append(out, `\seen`)
		case provider.FlagAnswered:
			out = append(out, `\answered`)
		case provider.FlagFlagged:
			out = append(out, `\flagged`)
		case provider.FlagDraft:
			out = append(out, `\draft`)
		case provider.FlagDeleted:
			out = append(out, `\deleted`)
		}
	}
	for _, label := range labels {
		if label.ID != "" && !strings.HasPrefix(label.ID, `\`) {
			out = append(out, strings.ToLower(label.ID))
		}
	}
	return out
}

func mailboxes(list []provider.Address) []string {
	out := make([]string, 0, len(list))
	for _, a := range list {
		if a.Mailbox != "" {
			out = append(out, a.Mailbox)
		}
	}
	return out
}

// ListUnsubscribeJSON is listUnsubscribeJSON for the Node mirror's mapping (core/nodeclient/mirror), which builds
// a mirrored message the way direct sync builds a synced one.
func ListUnsubscribeJSON(listUnsubscribe, post string) string {
	return listUnsubscribeJSON(listUnsubscribe, post)
}

// listUnsubscribeJSON is ListUnsubscribe.parse encoded as Swift's JSONEncoder writes it (CodingKeys order, nil
// links left out, slashes escaped); "" when the headers offer no https or mailto link.
func listUnsubscribeJSON(listUnsubscribe, post string) string {
	if listUnsubscribe == "" {
		return ""
	}
	var httpsURL, mailto string
	for _, uri := range bracketedURIs(listUnsubscribe) {
		parsed, err := url.Parse(uri)
		if err != nil || parsed.Scheme == "" {
			continue
		}
		switch strings.ToLower(parsed.Scheme) {
		case "https":
			if parsed.Host != "" && httpsURL == "" {
				httpsURL = uri
			}
		case "mailto":
			if mailto == "" {
				mailto = uri
			}
		}
	}
	if httpsURL == "" && mailto == "" {
		return ""
	}
	oneClick := httpsURL != "" && strings.EqualFold(strings.TrimFunc(post, isWhitespaceOrNewline), "List-Unsubscribe=One-Click")
	var b bytes.Buffer
	b.WriteByte('{')
	if httpsURL != "" {
		b.WriteString(`"httpsURL":` + swiftJSONString(httpsURL) + ",")
	}
	if mailto != "" {
		b.WriteString(`"mailto":` + swiftJSONString(mailto) + ",")
	}
	if oneClick {
		b.WriteString(`"oneClick":true}`)
	} else {
		b.WriteString(`"oneClick":false}`)
	}
	return b.String()
}

func bracketedURIs(value string) []string {
	var uris []string
	var current *strings.Builder
	for _, r := range value {
		switch {
		case r == '<':
			current = &strings.Builder{}
		case r == '>' && current != nil:
			uris = append(uris, current.String())
			current = nil
		case current != nil && !unicode.IsSpace(r):
			current.WriteRune(r)
		}
	}
	return uris
}

func swiftJSONString(value string) string {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return strings.ReplaceAll(strings.TrimSuffix(b.String(), "\n"), "/", `\/`)
}

func isWhitespaceOrNewline(r rune) bool {
	return unicode.IsSpace(r) || r == '\u0085' || r == ' ' || r == ' '
}

// CalendarPartsMessage is one message a sync page imported, with its calendar leaves (phase 7 plan, P7-i1; decision
// 10): the descriptors the provider classified, and the payloads fetched on the sync's own connection (a leaf the
// fetch missed has none, and the calendar fetches it on demand).
type CalendarPartsMessage struct {
	ID    string
	Parts []mail.CalendarPart
}

// calendarLeaves are a message's calendar leaves with their payloads: an attachment leaf the page fetched already is
// reused, any other is fetched (within provider.MaxCalendarBytes for the message). A failed fetch leaves the leaf
// without a payload; nothing of its content is logged.
func calendarLeaves(ctx context.Context, session provider.ProviderSession, ref provider.ProviderMessageRef, parts []provider.CalendarPart,
	attachments []store.IncomingAttachment) ([]mail.CalendarPart, error) {
	out := make([]mail.CalendarPart, 0, len(parts))
	total := 0
	for _, part := range parts {
		leaf := mail.CalendarPart{Path: part.Path, Method: part.Method, ContentType: part.ContentType}
		var payload []byte
		for _, a := range attachments {
			if a.PartPath == part.Path {
				payload = a.Payload
				break
			}
		}
		if payload == nil && total < provider.MaxCalendarBytes {
			fetched, err := session.FetchPart(ctx, provider.PartRequest{Ref: ref, Path: part.Path})
			if err == nil {
				payload, err = io.ReadAll(io.LimitReader(fetched, provider.MaxCalendarBytes+1))
				_ = fetched.Close()
			}
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				payload = nil
			}
		}
		if payload != nil && len(payload) <= provider.MaxCalendarBytes && total+len(payload) <= provider.MaxCalendarBytes {
			leaf.Bytes = append([]byte{}, payload...)
			total += len(payload)
		}
		out = append(out, leaf)
	}
	return out, nil
}
