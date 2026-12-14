package mailmode

import (
	"encoding/base64"
	"strings"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The scoped mail read routes. {logical} is the base64url logical mailbox ID.
const (
	MailScopedMessagesPrefix    = "/v1/mail/messages/"
	MailScopedAttachmentsPrefix = "/v1/mail/attachments/"
)

// clientAttachmentCapabilityBytes is the size of the opaque attachment
// capability the Node issues (its attachment.ValidClientAttachmentCapability).
const clientAttachmentCapabilityBytes = 32

// MessagePathToken is the path segment of a message ID in
// /v1/mail/messages/{logical}/{token}: the raw (unpadded) base64url of the ID's
// UTF-8 bytes. The rule matches the Swift client's messagePathToken (a
// non-empty ID without leading or trailing whitespace) and the Node's
// decodeHTTPMessageID (a valid identifier: at most the identifier bound, UTF-8,
// no NUL), so a token this returns always decodes on the Node.
func MessagePathToken(id string) (string, error) {
	if id == "" || id != strings.TrimSpace(id) || !validIdentifier(id) {
		return "", invalid("message path token")
	}
	return base64.RawURLEncoding.EncodeToString([]byte(id)), nil
}

// DecodeMessagePathToken is the Node's read of a message path segment: strict
// canonical raw base64url of a valid identifier.
func DecodeMessagePathToken(segment string) (string, bool) {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(segment)
	if err != nil || base64.RawURLEncoding.EncodeToString(decoded) != segment || len(decoded) == 0 || len(decoded) > maxIdentifierBytes || !utf8.Valid(decoded) || strings.IndexByte(string(decoded), 0) >= 0 {
		return "", false
	}
	id := string(decoded)
	return id, validIdentifier(id)
}

// ValidAttachmentCapability reports whether value is an attachment capability
// the Node's /v1/mail/attachments/{logical}/{capability} route accepts: 43
// characters of canonical raw base64url (32 bytes). The capability is the
// path segment as given; it is not encoded again.
func ValidAttachmentCapability(value string) bool {
	if len(value) != base64.RawURLEncoding.EncodedLen(clientAttachmentCapabilityBytes) || strings.ContainsAny(value, "=+/\r\n\t ") {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	return err == nil && len(decoded) == clientAttachmentCapabilityBytes && base64.RawURLEncoding.EncodeToString(decoded) == value
}

// MailMessagePath is /v1/mail/messages/{logical}/{token} for a message of one
// logical mailbox.
func MailMessagePath(logicalMailboxID, messageID string) (string, error) {
	if _, err := DecodeLogicalMailboxIDV1(logicalMailboxID); err != nil {
		return "", err
	}
	token, err := MessagePathToken(messageID)
	if err != nil {
		return "", err
	}
	return MailScopedMessagesPrefix + logicalMailboxID + "/" + token, nil
}

// MailAttachmentPath is /v1/mail/attachments/{logical}/{capability}.
func MailAttachmentPath(logicalMailboxID, capability string) (string, error) {
	if _, err := DecodeLogicalMailboxIDV1(logicalMailboxID); err != nil {
		return "", err
	}
	if !ValidAttachmentCapability(capability) {
		return "", invalid("attachment capability")
	}
	return MailScopedAttachmentsPrefix + logicalMailboxID + "/" + capability, nil
}

// EncodeLogicalMailboxIDV1 is the wire form of a logical mailbox ID: raw
// base64url of its 32 bytes.
func EncodeLogicalMailboxIDV1(value identity.LogicalMailboxID) (string, error) {
	return encodeLogicalMailboxIDV1(value)
}
