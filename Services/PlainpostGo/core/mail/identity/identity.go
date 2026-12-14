// Package identity makes the IDs the apps give a synced message, its mailbox and its Node mirror copy, so the core
// keeps every row the Swift import made (and the AI caches keyed by them) when it takes the import over (Spec A
// phase 4, decision 8).
//
// It is a port of IMAPSyncService.canonicalMessageID, localMessageID and accountMailboxes, the sent-copy IDs of
// SQLiteMailStore.recordSentMessage/recordDirectSentMessage, and NodeMailMirrorMapping's computedMessageID and
// preferred membership (Sources/PlainpostCore, PlainpostDB, PlainpostNodeMailMode). Protocol/message-identity-v1
// pins both sides. Thread IDs are core/policy/threading's.
package identity

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// CanonicalMessageID is the ID of a message with an RFC Message-ID: "msg_rfc_" and the hex SHA-256 of the account
// ID, U+001F, and the Message-ID trimmed and lowercased (as given, angle brackets included).
func CanonicalMessageID(accountID, rfcMessageID string) string {
	normalized := lowercased(strings.TrimFunc(rfcMessageID, isWhitespaceOrNewline))
	digest := sha256.Sum256([]byte(accountID + "\x1f" + normalized))
	return "msg_rfc_" + hex.EncodeToString(digest[:])
}

// LocalMessageID is the ID of a message without a Message-ID: its first mailbox copy,
// "msg_<stableID(account)>_<stableID(path)>_<uidvalidity>_<uid>".
func LocalMessageID(accountID, mailboxPath string, uidValidity, uid int64) string {
	return "msg_" + StableID(accountID) + "_" + StableID(mailboxPath) + "_" +
		strconv.FormatInt(uidValidity, 10) + "_" + strconv.FormatInt(uid, 10)
}

// SentMessageID is the local copy of a message sent through a send request (an approval, a browser reply): the
// canonical ID of the Message-ID it is sent with, "<draft ID@plainpost.local>", as DirectSentMessageID's, so the
// next Sent sync's copy of it is the same row (P4-f2). Copies recorded before were "msg_sent_<request ID>" and keep
// that ID; the request ID no longer names the copy.
func SentMessageID(accountID, draftID string) string { return DirectSentMessageID(accountID, draftID) }

// DirectSentMessageID is the local copy of a draft sent directly: the canonical ID of the Message-ID the draft is
// sent with, "<draft ID@plainpost.local>".
func DirectSentMessageID(accountID, draftID string) string {
	return CanonicalMessageID(accountID, "<"+draftID+"@plainpost.local>")
}

// MailboxID is a listed mailbox's ID: "mbx_<account ID>_<stableID(path)>" (the account ID as it is). It is the ID
// of a path no other listed path collides with; MailboxIDs is the ID among a whole listing.
func MailboxID(accountID, mailboxPath string) string {
	return "mbx_" + accountID + "_" + StableID(mailboxPath)
}

// MailboxIDs are the listed mailboxes' IDs, by exact path: "mbx_<account ID>_<component>" with the component of
// MailboxComponents, so two folders whose stableIDs collide (`Receipts` and `receipts`, `Work/Projects` and
// `Work Projects`) keep two rows.
func MailboxIDs(accountID string, paths []string) map[string]string {
	components := MailboxComponents(paths)
	ids := make(map[string]string, len(components))
	for path, component := range components {
		ids[path] = "mbx_" + accountID + "_" + component
	}
	return ids
}

// MailboxIDAmong is mailboxPath's ID among the listed paths (MailboxComponent).
func MailboxIDAmong(accountID, mailboxPath string, listed []string) string {
	return "mbx_" + accountID + "_" + MailboxComponent(mailboxPath, listed)
}

// LocalMessageIDAmong is LocalMessageID with the path's component among the listed paths (MailboxComponents over
// listed plus mailboxPath), so messages without a Message-ID in two colliding folders that share a UIDVALIDITY and a
// UID stay two messages. Without a collision it is LocalMessageID.
func LocalMessageIDAmong(accountID, mailboxPath string, listed []string, uidValidity, uid int64) string {
	return LocalMessageIDWithComponent(accountID, MailboxComponent(mailboxPath, listed), uidValidity, uid)
}

// LocalMessageIDWithComponent is LocalMessageID with the path's component already worked out (MailboxComponents).
func LocalMessageIDWithComponent(accountID, component string, uidValidity, uid int64) string {
	return "msg_" + StableID(accountID) + "_" + component + "_" +
		strconv.FormatInt(uidValidity, 10) + "_" + strconv.FormatInt(uid, 10)
}

// MailboxComponent is mailboxPath's component among listed plus mailboxPath (MailboxComponents).
func MailboxComponent(mailboxPath string, listed []string) string {
	plain := StableID(mailboxPath)
	collides := false
	for _, other := range listed {
		if other != mailboxPath && StableID(other) == plain {
			collides = true
			break
		}
	}
	if !collides {
		return plain
	}
	return MailboxComponents(append(append(make([]string, 0, len(listed)+1), listed...), mailboxPath))[mailboxPath]
}

// MailboxComponents gives each distinct path the part of its IDs that names it. A path whose stableID no other path
// shares gets its stableID, as MailboxID and LocalMessageID always did, so nobody without a collision sees an ID
// change. Among paths sharing a stableID (PRV-5: the derivation folds case and every non-alphanumeric character),
// the bytewise lowest keeps the stableID and every other one gets "-" and the first 12 hex digits of the SHA-256 of
// its exact path appended. stableID never writes "-", so a suffixed component equals no plain one, and the rule
// doesn't depend on the listing's order. Swift's MailMessageIdentity.accountMailboxes is the twin
// (Protocol/message-identity-v1).
func MailboxComponents(paths []string) map[string]string {
	components := make(map[string]string, len(paths))
	lowest := make(map[string]string, len(paths)) // stableID -> bytewise lowest path holding it
	for _, path := range paths {
		if _, seen := components[path]; seen {
			continue
		}
		stable := StableID(path)
		components[path] = stable
		if current, ok := lowest[stable]; !ok || path < current {
			lowest[stable] = path
		}
	}
	for path, stable := range components {
		if lowest[stable] != path {
			components[path] = stable + "-" + collisionSuffix(path)
		}
	}
	return components
}

// collisionSuffix is the first 12 hex digits of the SHA-256 of the exact path's bytes.
func collisionSuffix(path string) string {
	digest := sha256.Sum256([]byte(path))
	return hex.EncodeToString(digest[:6])
}

// StableID is Swift's `String(value.lowercased().map { $0.isLetter || $0.isNumber ? $0 : "_" })`: the value
// lowercased (each scalar's full mapping), then each character (extended grapheme cluster) kept whole when its first
// scalar is Alphabetic or has a numeric type, else one "_" for the whole character.
func StableID(value string) string {
	lowered := lowercased(value)
	var builder strings.Builder
	builder.Grow(len(lowered))
	state := -1
	rest := lowered
	for len(rest) > 0 {
		var cluster string
		cluster, rest, _, state = uniseg.FirstGraphemeClusterInString(rest, state)
		first, _ := utf8.DecodeRuneInString(cluster)
		if isAlphabetic(first) || unicode.IsNumber(first) {
			builder.WriteString(cluster)
		} else {
			builder.WriteByte('_')
		}
	}
	return builder.String()
}

// Membership is one mailbox copy of a Node message: its path exactly as IMAP LIST sent it, UIDVALIDITY and UID.
type Membership struct {
	MailboxPath string
	UIDValidity int64
	UID         int64
}

// MirrorMessageID is the local ID of a Node message (NodeMailMirrorMapping.computedMessageID): the canonical ID when
// its Message-ID isn't blank, else the local ID of its lowest membership, else "" (no ID) when it has none.
func MirrorMessageID(accountID, rfcMessageID string, memberships []Membership) (string, bool) {
	if strings.TrimFunc(rfcMessageID, isWhitespaceOrNewline) != "" {
		return CanonicalMessageID(accountID, rfcMessageID), true
	}
	lowest, ok := LowestMembership(memberships)
	if !ok {
		return "", false
	}
	return LocalMessageID(accountID, lowest.MailboxPath, lowest.UIDValidity, lowest.UID), true
}

// LowestMembership is the lowest by (path bytes, UIDVALIDITY, UID); the first of equals.
func LowestMembership(memberships []Membership) (Membership, bool) {
	if len(memberships) == 0 {
		return Membership{}, false
	}
	lowest := memberships[0]
	for _, candidate := range memberships[1:] {
		if lessMembership(candidate, lowest) {
			lowest = candidate
		}
	}
	return lowest, true
}

// PreferredMembership is the copy the message row shows: the first INBOX in any case, else the lowest.
func PreferredMembership(memberships []Membership) (Membership, bool) {
	for _, membership := range memberships {
		if isInbox(membership.MailboxPath) {
			return membership, true
		}
	}
	return LowestMembership(memberships)
}

func lessMembership(left, right Membership) bool {
	if left.MailboxPath != right.MailboxPath {
		return left.MailboxPath < right.MailboxPath // Go compares strings bytewise, as Swift's utf8 comparison.
	}
	if left.UIDValidity != right.UIDValidity {
		return left.UIDValidity < right.UIDValidity
	}
	return left.UID < right.UID
}

// isInbox is `caseInsensitiveCompare("INBOX") == .orderedSame`: the five ASCII letters in either case (no
// non-ASCII character folds to one of them, so a five-byte check is exact).
func isInbox(path string) bool {
	return len(path) == 5 && strings.EqualFold(path, "INBOX")
}

// isAlphabetic is the Unicode Alphabetic property (Swift's Character.isLetter of the first scalar).
func isAlphabetic(r rune) bool {
	return unicode.IsLetter(r) || unicode.Is(unicode.Nl, r) || unicode.Is(unicode.Other_Alphabetic, r)
}

// isWhitespaceOrNewline is CharacterSet.whitespacesAndNewlines: Z*, tab, LF through CR, NEL, and U+200B, which
// Foundation's whitespace set still holds (pinned by message-identity-v1).
func isWhitespaceOrNewline(r rune) bool {
	return r == '\t' || (r >= 0x0A && r <= 0x0D) || r == 0x85 || r == 0x200B || unicode.In(r, unicode.Z)
}

// lowercased is Swift's String.lowercased(): each scalar's full lowercase mapping without context; the one
// unconditional full mapping simple case mapping lacks is U+0130 (İ → "i̇").
func lowercased(value string) string {
	if !strings.ContainsRune(value, 'İ') {
		return strings.ToLower(value)
	}
	var builder strings.Builder
	builder.Grow(len(value) + 2)
	for _, r := range value {
		if r == 'İ' {
			builder.WriteString("i̇")
			continue
		}
		builder.WriteRune(unicode.ToLower(r))
	}
	return builder.String()
}
