// Package classify is what the import decides about a message from its headers and body before it stores it: the
// local SmartCategory (Swift: IMAPSyncService.downloadMessage feeding SmartCategoryClassifier the parsed sender,
// subject, the List-Unsubscribe, Precedence and Auto-Submitted values and the preview) and whether it is the account
// verification mail Plainpost sends itself, which the import deletes instead of storing
// (AccountVerificationMessage.recognizes). Protocol/classifier-v1 pins both sides; the classifier's own rules are
// notifyfilter.Classify (smart-inbox-rules-v1/category-v1).
package classify

import (
	"strings"
	"unicode"

	"github.com/allhappy-labs/plainpost/services/core/policy/notifyfilter"
)

// Category is the import's category of a message: from is the parsed From mailbox, subject the decoded Subject,
// header the raw header block, and preview the message's preview (bodytext.Preview of its trimmed plain body).
func Category(from, subject, header, preview string) notifyfilter.Category {
	return notifyfilter.Classify(from, subject, Headers(header), preview)
}

// Headers is IMAPMessageParser.classifierHeaders: List-Unsubscribe, Precedence and Auto-Submitted under those names,
// each left out when the message doesn't have it.
func Headers(header string) map[string]string {
	headers := map[string]string{}
	for _, name := range []string{"List-Unsubscribe", "Precedence", "Auto-Submitted"} {
		if value, ok := HeaderValue(name, headerLiteral(header)); ok {
			headers[name] = value
		}
	}
	return headers
}

// HeaderValue is the apps' header reader (IMAPMessageParser.headerValue and AccountVerificationMessage's copy): the
// first field whose line starts with "<name>:" (any case, not a folded continuation), its value and the folded lines
// after it trimmed and joined with one space. A field with an empty value is absent (ok false).
func HeaderValue(name, text string) (string, bool) {
	prefix := strings.ToLower(name) + ":"
	var values []string
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimFunc(line, isWhitespaceOrNewline)
		folded := strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
		if values == nil {
			if folded || !hasPrefixFold(trimmed, prefix) {
				continue
			}
			values = append(values, strings.TrimFunc(trimmed[len(prefix):], isWhitespace))
		} else if folded {
			values = append(values, trimmed)
		} else {
			break
		}
	}
	value := strings.Join(values, " ")
	return value, value != ""
}

// headerLiteral starts a FETCH response's header at its literal: IMAPClient splices it in right after
// `* n FETCH (… BODY[HEADER.FIELDS (…)] `.
func headerLiteral(text string) string {
	if !strings.HasPrefix(text, "* ") {
		return text
	}
	section := indexFold(text, "body[header")
	if section < 0 {
		return text
	}
	rest := text[section+len("body[header"):]
	closing := strings.Index(rest, "] ")
	if closing < 0 {
		return text
	}
	return rest[closing+2:]
}

// AutoSubmitted reports machine mail that answers nobody (CAL-7): a follow-up's reply and a
// snooze's wake ignore it. header is the raw header block. It is auto-submitted when
//   - Auto-Submitted is present and not "no" (RFC 3834: auto-replied, auto-generated, …);
//   - X-Autoreply or X-Autorespond is present (vacation responders that predate RFC 3834);
//   - Precedence is auto_reply, bulk or junk;
//   - the top-level Content-Type is multipart/report (RFC 6522: delivery status, read
//     receipts and feedback reports are all generated).
func AutoSubmitted(header string) bool {
	header = headerLiteral(header)
	token := func(value string) string {
		value, _, _ = strings.Cut(value, ";")
		return lowercased(strings.TrimFunc(value, isWhitespace))
	}
	if value, ok := HeaderValue("Auto-Submitted", header); ok && token(value) != "no" {
		return true
	}
	for _, name := range []string{"X-Autoreply", "X-Autorespond"} {
		if _, ok := HeaderValue(name, header); ok {
			return true
		}
	}
	if value, ok := HeaderValue("Precedence", header); ok {
		switch token(value) {
		case "auto_reply", "bulk", "junk":
			return true
		}
	}
	if value, ok := HeaderValue("Content-Type", header); ok && token(value) == "multipart/report" {
		return true
	}
	return false
}

// The verification mail's fixed parts (AccountVerificationMessage).
const (
	verificationSubject     = "Plainpost account verification"
	verificationBody        = "Testing local SMTP credentials."
	verificationMarkerName  = "X-Plainpost-Account-Verification"
	verificationMarkerValue = "v1"
	verificationIDPrefix    = "<plainpost-account-verification-"
	verificationIDSuffix    = "@local.plainpost>"
)

// IsAccountVerification is AccountVerificationMessage.recognizes: a Message-ID of the verification form with a UUID,
// From the account (lowercased, inside any angle brackets), the exact subject, the marker header (any case) and the
// exact body with at most one trailing line ending.
func IsAccountVerification(header, body, accountEmail string) bool {
	messageID, ok := HeaderValue("Message-ID", header)
	if !ok || !isVerificationMessageID(messageID) {
		return false
	}
	from, ok := HeaderValue("From", header)
	if !ok || normalizedAddress(from) != lowercased(strings.TrimFunc(accountEmail, isWhitespaceOrNewline)) {
		return false
	}
	if subject, ok := HeaderValue("Subject", header); !ok || subject != verificationSubject {
		return false
	}
	if marker, ok := HeaderValue(verificationMarkerName, header); !ok || lowercased(marker) != verificationMarkerValue {
		return false
	}
	if strings.HasSuffix(body, "\r\n") {
		body = strings.TrimSuffix(body, "\r\n")
	} else {
		body = strings.TrimSuffix(body, "\n")
	}
	return body == verificationBody
}

func isVerificationMessageID(value string) bool {
	lowered := lowercased(value)
	if !strings.HasPrefix(lowered, verificationIDPrefix) || !strings.HasSuffix(lowered, verificationIDSuffix) ||
		len(lowered) < len(verificationIDPrefix)+len(verificationIDSuffix) {
		return false
	}
	return isUUID(lowered[len(verificationIDPrefix) : len(lowered)-len(verificationIDSuffix)])
}

// isUUID is Foundation's UUID(uuidString:): exactly 8-4-4-4-12 hex digits.
func isUUID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		switch index {
		case 8, 13, 18, 23:
			if character != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", rune(character)) {
				return false
			}
		}
	}
	return true
}

func normalizedAddress(value string) string {
	value = strings.TrimFunc(value, isWhitespaceOrNewline)
	if start := strings.LastIndex(value, "<"); start >= 0 {
		if end := strings.Index(value[start+1:], ">"); end >= 0 {
			value = value[start+1 : start+1+end]
		}
	}
	return lowercased(value)
}

// hasPrefixFold is `text.lowercased().hasPrefix(prefix)` for a lowercase ASCII prefix.
func hasPrefixFold(text, prefix string) bool {
	if len(text) < len(prefix) {
		return false
	}
	for index := 0; index < len(prefix); index++ {
		character := text[index]
		if 'A' <= character && character <= 'Z' {
			character += 'a' - 'A'
		}
		if character != prefix[index] {
			return false
		}
	}
	return true
}

// indexFold is the first index of a lowercase ASCII needle in text, ASCII case-insensitively.
func indexFold(text, needle string) int {
	for index := 0; index+len(needle) <= len(text); index++ {
		if hasPrefixFold(text[index:], needle) {
			return index
		}
	}
	return -1
}

// isWhitespace is CharacterSet.whitespaces: Zs, tab and U+200B.
func isWhitespace(r rune) bool {
	return r == '\t' || r == 0x200B || unicode.Is(unicode.Zs, r)
}

// isWhitespaceOrNewline is CharacterSet.whitespacesAndNewlines: Z*, tab, LF through CR, NEL and U+200B.
func isWhitespaceOrNewline(r rune) bool {
	return r == '\t' || (r >= 0x0A && r <= 0x0D) || r == 0x85 || r == 0x200B || unicode.In(r, unicode.Z)
}

// lowercased is Swift's String.lowercased() (U+0130 is the one full mapping simple case mapping lacks).
func lowercased(value string) string {
	return strings.ToLower(strings.ReplaceAll(value, "İ", "i̇"))
}
