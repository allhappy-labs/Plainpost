package compose

import (
	"errors"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// StableSaveDateHeader is the fixed Date header Sync Node draft saves have always carried, so a retried save is
// byte-identical. The weekday is wrong for that date; it stays byte for byte as it was.
const StableSaveDateHeader = "Thu, 08 Jul 2026 20:00:00 +0000"

// Attachment is a DraftAttachment.
type Attachment struct {
	ID       string
	Filename string
	MIMEType string
	Data     []byte
}

// Draft is what Render reads of a Swift Draft. Addresses are trimmed as EmailAddress trims them, and
// RecipientNames are kept only for the draft's own recipients (Draft.init), so a raw draft renders as Swift would.
type Draft struct {
	ID             string
	From           string
	To             []string
	Cc             []string
	Bcc            []string
	Subject        string
	BodyPlain      string
	BodyMarkdown   *string // nil: a legacy plain-text draft
	InReplyTo      *string
	References     []string
	Attachments    []Attachment
	RecipientNames map[string]string // keyed by address, any case
}

// Message is a RenderedMessage: the header block and the body, joined by a blank line in Bytes, and the bare
// envelope recipients (To, Cc, Bcc in order; Bcc is never a header).
type Message struct {
	Headers            string
	Body               string
	EnvelopeRecipients []string
}

// Bytes is the RFC 5322 message: headers, CRLF CRLF, body.
func (m Message) Bytes() []byte { return []byte(m.Headers + "\r\n\r\n" + m.Body) }

// ValidationError is PlainpostError.validationFailed: the draft can't be rendered.
type ValidationError struct{ Message string }

func (e *ValidationError) Error() string { return e.Message }

func invalid(message string) error { return &ValidationError{Message: message} }

// IsValidationError reports whether err is a ValidationError.
func IsValidationError(err error) bool {
	var v *ValidationError
	return errors.As(err, &v)
}

// DateHeader is the Date header for t: RFC 5322 in UTC with English names (DraftRenderer's dateHeaderValue).
func DateHeader(t time.Time) string {
	return t.UTC().Format("Mon, 02 Jan 2006 15:04:05 -0700")
}

// Attachment limits (DraftAttachmentContract).
const (
	MaxAttachments            = 10
	MaxAttachmentBytes        = 2 * 1024 * 1024
	MaxAttachmentsBytes       = 8 * 1024 * 1024
	maxAttachmentIDBytes      = 128
	maxAttachmentFilenameSize = 255
	maxAttachmentMIMETypeSize = 127
	maxRecipients             = 256
	maxMessageIDBytes         = 900
)

// ValidateAttachments is DraftAttachmentContract.validate.
func ValidateAttachments(attachments []Attachment) error {
	ids := map[string]bool{}
	for _, a := range attachments {
		ids[swiftKey(a.ID)] = true
	}
	if len(attachments) > MaxAttachments || len(ids) != len(attachments) {
		return invalid("The attachment list is invalid.")
	}
	aggregate := 0
	for _, a := range attachments {
		if a.ID == "" || len(a.ID) > maxAttachmentIDBytes ||
			a.Filename == "" || len(a.Filename) > maxAttachmentFilenameSize ||
			swiftEqual(a.Filename, ".") || swiftEqual(a.Filename, "..") ||
			strings.ContainsAny(a.Filename, "\x00\n\r/\\") ||
			a.MIMEType == "" || len(a.MIMEType) > maxAttachmentMIMETypeSize || !validMIMEType(a.MIMEType) ||
			len(a.Data) > MaxAttachmentBytes {
			return invalid("An attachment is invalid.")
		}
		aggregate += len(a.Data)
		if aggregate > MaxAttachmentsBytes {
			return invalid("Attachments exceed the draft size limit.")
		}
	}
	return nil
}

func validMIMEType(value string) bool {
	parts := strings.Split(value, "/")
	if len(parts) != 2 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for i := 0; i < len(part); i++ {
			c := part[i]
			if !(c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || strings.IndexByte("!#$&^_.+-", c) >= 0) {
				return false
			}
		}
	}
	return true
}

// OwnRecipientNames is Draft.ownRecipientNames: names keyed by lowercased address, cleaned, only for recipients,
// without blank names or a name that is just the address. Keys differing only in case: the first in sorted order
// wins (Swift's pick depends on dictionary order).
func OwnRecipientNames(names map[string]string, recipients []string) map[string]string {
	if len(names) == 0 {
		return map[string]string{}
	}
	keys := make([]string, 0, len(names))
	for key := range names {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	lowered := map[string]string{}
	for _, key := range keys {
		k := swiftKey(lowercased(key))
		if _, ok := lowered[k]; !ok {
			lowered[k] = names[key]
		}
	}
	kept := map[string]string{}
	for _, recipient := range recipients {
		key := lowercased(trimAddress(recipient))
		raw, ok := lowered[swiftKey(key)]
		if !ok {
			continue
		}
		name := CleanedName(raw)
		if name == "" || swiftEqual(lowercased(name), key) {
			continue
		}
		kept[swiftKey(key)] = name
	}
	return kept
}

// Render is DraftRenderer.render with the given Date header value.
func Render(draft Draft, dateHeader string) (Message, error) {
	if err := ValidateAttachments(draft.Attachments); err != nil {
		return Message{}, err
	}
	from := trimAddress(draft.From)
	to := trimAll(draft.To)
	cc := trimAll(draft.Cc)
	bcc := trimAll(draft.Bcc)
	all := append(append(append([]string{}, to...), cc...), bcc...)
	if len(all) == 0 || len(all) > maxRecipients {
		return Message{}, invalid("Draft must have between 1 and 256 recipients.")
	}
	if err := validateHeaderValue(from); err != nil {
		return Message{}, err
	}
	if err := validateHeaderValue(draft.Subject); err != nil {
		return Message{}, err
	}
	for _, recipient := range all {
		if err := validateHeaderValue(recipient); err != nil {
			return Message{}, err
		}
	}
	// PRV-9: the draft ID goes into the Message-ID and the quoted boundaries, the Date header as it is.
	if err := validateDraftID(draft.ID); err != nil {
		return Message{}, err
	}
	if err := validateDateHeader(dateHeader); err != nil {
		return Message{}, err
	}
	names := OwnRecipientNames(draft.RecipientNames, all)
	displayName := func(address string) *string {
		if name, ok := names[swiftKey(lowercased(trimAddress(address)))]; ok {
			return &name
		}
		return nil
	}
	mailboxes := func(addresses []string) []Mailbox {
		out := make([]Mailbox, len(addresses))
		for i, recipient := range addresses {
			parts := Parts(recipient)
			name := displayName(recipient)
			if name == nil {
				name = displayName(parts.Address)
			}
			if name == nil {
				name = parts.Name
			}
			out[i] = Mailbox{Address: parts.Address, Name: name}
		}
		return out
	}

	sender := Parts(from)
	lines := []string{"From: " + HeaderMailbox(sender.Address, sender.Name)}
	lines = append(lines, AddressListLines("To", mailboxes(to))...)
	lines = append(lines,
		"Subject: "+encodedHeaderText(draft.Subject, len("Subject: ")),
		"Date: "+dateHeader,
		"Message-ID: <"+draft.ID+"@plainpost.local>",
		"MIME-Version: 1.0",
	)
	if len(cc) > 0 {
		lines = append(lines, AddressListLines("Cc", mailboxes(cc))...)
	}
	if draft.InReplyTo != nil {
		if err := validateMessageIdentifier(*draft.InReplyTo); err != nil {
			return Message{}, err
		}
		lines = append(lines, "In-Reply-To: "+*draft.InReplyTo)
	}
	if len(draft.References) > 0 {
		references := orderedUnique(draft.References)
		for _, reference := range references {
			if err := validateMessageIdentifier(reference); err != nil {
				return Message{}, err
			}
		}
		lines = append(lines, foldedHeaderLines("References", references)...)
	}

	var body string
	switch {
	case draft.BodyMarkdown != nil:
		html := MarkdownHTML(*draft.BodyMarkdown)
		if len(draft.Attachments) == 0 {
			boundary := "plainpost-alternative-" + draft.ID
			lines = append(lines, `Content-Type: multipart/alternative; boundary="`+boundary+`"`)
			body = alternativeBody(draft.BodyPlain, html, boundary)
		} else {
			boundary := "plainpost-mixed-" + draft.ID
			lines = append(lines, `Content-Type: multipart/mixed; boundary="`+boundary+`"`)
			// Neither boundary is a prefix of the other (RFC 2046 5.1.1).
			alternative := "plainpost-alternative-" + draft.ID
			parts := []string{
				"--" + boundary,
				`Content-Type: multipart/alternative; boundary="` + alternative + `"`,
				"",
				alternativeBody(draft.BodyPlain, html, alternative),
			}
			parts = appendAttachments(parts, draft.Attachments, boundary)
			body = strings.Join(append(parts, "--"+boundary+"--"), "\r\n")
		}
	case len(draft.Attachments) == 0:
		encoding, encoded := textPart(draft.BodyPlain)
		lines = append(lines, "Content-Type: text/plain; charset=utf-8", "Content-Transfer-Encoding: "+encoding)
		body = encoded
	default:
		boundary := "plainpost-mixed-" + draft.ID
		lines = append(lines, `Content-Type: multipart/mixed; boundary="`+boundary+`"`)
		parts := append([]string{"--" + boundary}, textPartLines(draft.BodyPlain, "text/plain")...)
		parts = appendAttachments(parts, draft.Attachments, boundary)
		body = strings.Join(append(parts, "--"+boundary+"--"), "\r\n")
	}

	envelope := make([]string, len(all))
	for i, recipient := range all {
		envelope[i] = trimAddress(Parts(recipient).Address)
	}
	return Message{Headers: strings.Join(lines, "\r\n"), Body: body, EnvelopeRecipients: envelope}, nil
}

func trimAll(values []string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = trimAddress(v)
	}
	return out
}

func alternativeBody(plainText, html, boundary string) string {
	parts := append([]string{"--" + boundary}, textPartLines(plainText, "text/plain")...)
	parts = append(append(parts, "--"+boundary), textPartLines(html, "text/html")...)
	return strings.Join(append(parts, "--"+boundary+"--"), "\r\n")
}

// textPartLines is a text part's header lines, the blank line and its encoded content.
func textPartLines(text, contentType string) []string {
	encoding, body := textPart(text)
	return []string{
		"Content-Type: " + contentType + "; charset=utf-8",
		"Content-Transfer-Encoding: " + encoding,
		"",
		body,
	}
}

func appendAttachments(parts []string, attachments []Attachment, boundary string) []string {
	for _, a := range attachments {
		contentType, disposition := attachmentHeaders(a.MIMEType, a.Filename)
		parts = append(parts, "--"+boundary)
		parts = append(parts, contentType...)
		parts = append(parts, "Content-Transfer-Encoding: base64")
		parts = append(parts, disposition...)
		parts = append(parts, "", base64Lines(a.Data))
	}
	return parts
}

// encodedHeaderText is DraftRenderer.encodedHeaderText: non-ASCII text as RFC 2047 words (for servers without
// SMTPUTF8), folded onto lines of at most 78 characters; the first word leaves room for the header name.
func encodedHeaderText(value string, nameLength int) string {
	if isASCII(value) {
		return value
	}
	first := (78 - nameLength - 12) / 4 * 3
	if first < 3 {
		first = 3
	}
	return strings.Join(encodeWords(value, first, 45), "\r\n ")
}

func validateHeaderValue(value string) error {
	if strings.ContainsAny(value, "\r\n") {
		return invalid("Header values cannot contain CR or LF.")
	}
	return nil
}

// maxDraftIDBytes bounds a draft ID in Render (mail.DraftID's identifier bound).
const maxDraftIDBytes = 512

// validateDraftID is the ID grammar the apps generate (drf_<uuid>, drf_ai_<message or thread ID>, drf_browser_…):
// 1 to 512 bytes of ASCII letters, digits, ".", "_" and "-", and non-ASCII characters other than controls and
// separators (a local message ID keeps the letters of its folder's name). Nothing that could end the Message-ID or a
// quoted boundary parameter, or start a header, gets through. DraftRenderer.validateDraftID is the Swift twin.
func validateDraftID(id string) error {
	if id == "" || len(id) > maxDraftIDBytes || !utf8.ValidString(id) {
		return invalid("Draft ID is not valid.")
	}
	for _, r := range id {
		switch {
		case r < utf8.RuneSelf:
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
				return invalid("Draft ID is not valid.")
			}
		case unicode.IsControl(r) || unicode.In(r, unicode.Z):
			return invalid("Draft ID is not valid.")
		}
	}
	return nil
}

// validateDateHeader is the RFC 5322 date-time the apps write (DateHeader, StableSaveDateHeader):
// "Day, DD Mon YYYY HH:MM:SS +ZZZZ", nothing else. DraftRenderer.validateDateHeader is the Swift twin.
func validateDateHeader(value string) error {
	if !dateHeaderPattern.MatchString(value) {
		return invalid("Date header is not valid.")
	}
	return nil
}

var dateHeaderPattern = regexp.MustCompile(`\A(Mon|Tue|Wed|Thu|Fri|Sat|Sun), [0-9]{2} (Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) [0-9]{4} [0-9]{2}:[0-9]{2}:[0-9]{2} [+-][0-9]{4}\z`)

// validateMessageIdentifier is `^<[^<>\s]+>$` (ICU \s) within 900 bytes.
func validateMessageIdentifier(value string) error {
	if err := validateHeaderValue(value); err != nil {
		return err
	}
	ok := len(value) <= maxMessageIDBytes && len(value) >= 3 && value[0] == '<' && value[len(value)-1] == '>' &&
		utf8.ValidString(value)
	if ok {
		for _, r := range value[1 : len(value)-1] {
			if r == '<' || r == '>' || isICUSpace(r) {
				ok = false
				break
			}
		}
	}
	if !ok {
		return invalid("Reply message identifiers are invalid.")
	}
	return nil
}

func orderedUnique(values []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range values {
		k := swiftKey(v)
		if !seen[k] {
			seen[k] = true
			out = append(out, v)
		}
	}
	return out
}

func foldedHeaderLines(name string, values []string) []string {
	prefix := name + ":"
	var lines []string
	current := prefix
	for _, value := range values {
		candidate := current + " " + value
		if current != prefix && len(candidate) > 78 {
			lines = append(lines, current)
			current = " " + value
		} else {
			current = candidate
		}
	}
	if current != prefix {
		lines = append(lines, current)
	}
	return lines
}
