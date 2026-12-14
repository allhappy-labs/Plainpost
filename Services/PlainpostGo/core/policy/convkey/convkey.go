// Package convkey is the conversation key (conversation-key-v1; design: docs/plans/2026-11-19-conversation-state-design.md,
// §2.2 and §2.3; issue #23).
//
// A key is a property of one message, computed from that message's own headers only: never from the stored set, the
// arrival order, the account, the device or the person. Its inputs are immutable headers, so nothing can recompute it
// to another value; regrouping changes only which keys a conversation holds (KeySets), never a key.
//
//	canon(id) = message-identity-v1's Message-ID canonical form (trimmed of Foundation whitespace, Swift's full
//	            lowercase mapping, brackets kept); a value not matching ^<[^<>\s]+>$ afterwards is absent
//	root(m)   = canon(first valid References entry) ?? canon(first valid In-Reply-To entry) ?? canon(Message-ID)
//	key(m)    = "cv1_" + hex(SHA-256("plainpost.conversation-key.v1" 0x00 root(m)))[:40]
//
// A message with no root takes a synthetic key ("cv1s_", portable: Date, From and normalised subject), and one without
// a Date or a From a local key ("cvl_", this mailbox only). A Gmail thread (X-GM-THRID) is an alias ("gmt1_"), never a
// key. Protocol/conversation-key-v1 pins every form; this package is its Go reader's subject.
package convkey

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
)

// The key and alias prefixes. Every value is the prefix and 40 lowercase hex digits (160 bits of SHA-256).
const (
	PortablePrefix   = "cv1_"
	SyntheticPrefix  = "cv1s_"
	LocalPrefix      = "cvl_"
	GmailAliasPrefix = "gmt1_"

	hexDigits = 40

	portableDomain   = "plainpost.conversation-key.v1"
	syntheticDomain  = "plainpost.conversation-key.v1.synthetic"
	localDomain      = "plainpost.conversation-key.v1.local"
	gmailAliasDomain = "plainpost.gmail-thread.v1"

	// syntheticDateLayout is RFC 3339 in UTC at whole seconds: a fraction is dropped, not rounded.
	syntheticDateLayout = "2006-01-02T15:04:05Z"
)

// ErrLocalKeyNeedsIdentity is Key's answer for a message that needs a local key (no root, and no Date or no From)
// without the mail account ID and the provider stable ID that key hashes.
var ErrLocalKeyNeedsIdentity = errors.New("convkey: a local key needs the mail account ID and the provider stable ID")

// ErrGmailAliasNeedsIdentity is GmailThreadAlias's answer without an account address or a thread ID.
var ErrGmailAliasNeedsIdentity = errors.New("convkey: a Gmail thread alias needs the account address and the thread ID")

// Message is one message's headers as the key reads them, raw: Canon is applied here. Empty strings and nil slices
// are absent headers; Date is absent when zero.
type Message struct {
	// MessageID is the Message-ID header value.
	MessageID string
	// InReplyTo and References are the msg-id lists of those headers, in header order (the store keeps In-Reply-To
	// as one value; the Node as a list).
	InReplyTo  []string
	References []string
	// Date is the Date header; From the From addr-spec; Subject the Subject. Only the synthetic key reads them.
	Date    time.Time
	From    string
	Subject string
	// AccountID (the mail account ID) and ProviderStableID (the provider's stable ID for the message) are read by the
	// local key only.
	AccountID        string
	ProviderStableID string
}

// Canon is message-identity-v1's canonical form of a msg-id (trimmed, lowercased, brackets kept), or "" when the
// result is not one bracketed token without whitespace or brackets inside.
func Canon(id string) string {
	value := lowercased(strings.TrimFunc(id, isWhitespaceOrNewline))
	if len(value) < 3 || value[0] != '<' || value[len(value)-1] != '>' {
		return ""
	}
	for _, r := range value[1 : len(value)-1] {
		if r == '<' || r == '>' || isWhitespaceOrNewline(r) || unicode.IsSpace(r) {
			return ""
		}
	}
	return value
}

// Root is the canonical msg-id the message's key hashes, or "" when it has none.
func Root(m Message) string {
	if root := firstCanon(m.References); root != "" {
		return root
	}
	if root := firstCanon(m.InReplyTo); root != "" {
		return root
	}
	return Canon(m.MessageID)
}

// Key is the message's conversation key: portable from its root; else synthetic from its Date, From and normalised
// subject; else local to its mailbox.
func Key(m Message) (string, error) {
	if root := Root(m); root != "" {
		return digest(PortablePrefix, portableDomain, root), nil
	}
	if !m.Date.IsZero() && m.From != "" {
		return digest(SyntheticPrefix, syntheticDomain,
			m.Date.UTC().Format(syntheticDateLayout), lowercased(m.From), threading.NormalizedSubject(m.Subject)), nil
	}
	if m.AccountID == "" || m.ProviderStableID == "" {
		return "", ErrLocalKeyNeedsIdentity
	}
	return digest(LocalPrefix, localDomain, m.AccountID, m.ProviderStableID), nil
}

// GmailThreadAlias is the alias of a Gmail thread (X-GM-THRID) in the account with that address: it joins the
// thread's key set, so it matches only within that Google account.
func GmailThreadAlias(accountAddress, threadID string) (string, error) {
	if accountAddress == "" || threadID == "" {
		return "", ErrGmailAliasNeedsIdentity
	}
	return digest(GmailAliasPrefix, gmailAliasDomain, lowercased(accountAddress), threadID), nil
}

// IsLocal says whether key is a local key, which matches only in its own mailbox.
func IsLocal(key string) bool { return strings.HasPrefix(key, LocalPrefix) }

// Valid says whether value is a key or an alias of one of the four forms.
func Valid(value string) bool {
	for _, prefix := range []string{PortablePrefix, SyntheticPrefix, LocalPrefix, GmailAliasPrefix} {
		if rest, ok := strings.CutPrefix(value, prefix); ok {
			return len(rest) == hexDigits && strings.Trim(rest, "0123456789abcdef") == ""
		}
	}
	return false
}

// ValidMessageKey says whether value is a message's key (cv1_, cv1s_ or cvl_), the form node-sync-v1's message
// carries; a gmt1_ alias names a Gmail thread, never a message.
func ValidMessageKey(value string) bool {
	return Valid(value) && !strings.HasPrefix(value, GmailAliasPrefix)
}

func firstCanon(ids []string) string {
	for _, id := range ids {
		if value := Canon(id); value != "" {
			return value
		}
	}
	return ""
}

// digest is prefix + the first 40 hex digits of SHA-256(domain 0x00 field 0x00 field …).
func digest(prefix, domain string, fields ...string) string {
	hash := sha256.New()
	hash.Write([]byte(domain))
	for _, field := range fields {
		hash.Write([]byte{0})
		hash.Write([]byte(field))
	}
	return prefix + hex.EncodeToString(hash.Sum(nil))[:hexDigits]
}

// isWhitespaceOrNewline is Foundation's CharacterSet.whitespacesAndNewlines (Z*, tab, LF through CR, NEL, U+200B),
// the set message-identity-v1 trims.
func isWhitespaceOrNewline(r rune) bool {
	return r == '\t' || (r >= 0x0A && r <= 0x0D) || r == 0x85 || r == 0x200B || unicode.In(r, unicode.Z)
}

// lowercased is Swift's String.lowercased(), as message-identity-v1 lowercases: each scalar's full lowercase mapping
// without context; U+0130 is the one that differs from simple case mapping.
func lowercased(value string) string {
	return strings.ToLower(strings.ReplaceAll(value, "İ", "i̇"))
}
