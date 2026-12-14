// Package threading is the core's thread rule (Spec A phase 5, decision 10).
//
// ThreadID is the apps' per-message formula (Swift MailThreading, Sources/PlainpostCore/MailThreading.swift): the
// thread of a message's References root, else its In-Reply-To, else its own Message-ID; a message with none of them
// falls back to its sender and normalised subject. The ID is "thr_" and the hex FNV-1a 64 of "<account ID>|<identity>".
//
// HeaderThreadIDs is the header rule the core stores: the formula applied to the top of a message's parent chain
// over one account's stored messages, so a reply that names only its direct parent joins the thread that parent is in.
// Every well-formed thread keeps the formula's ID, and an ID is a pure function of the stored set, never of the order
// the messages arrived in. Protocol/threading-v1 pins the grouping and Protocol/message-identity-v1 the exact IDs.
//
// ThreadIDs (provider.go) is the rule a Direct account's mail follows: the header rule, with Gmail's own threads
// (X-GM-THRID) on top for the messages that carry one.
package threading

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Message is one stored message as the rule reads it. Key is the caller's unique key for it (the store's message
// row ID); the IDs are canonical as ThreadID takes them, "" when absent; Sender is the From mailbox.
// ProviderThreadID and Sent are read by the provider rule (ThreadIDs) only: the provider's thread ID (Gmail's
// X-GM-THRID; "" for none) and the sent time in Unix seconds (0 for none), which with Key orders a provider thread's
// members (Earlier).
type Message struct {
	Key              string
	MessageID        string
	InReplyTo        string
	References       []string
	Subject          string
	Sender           string
	ProviderThreadID string
	Sent             float64
}

// ParentLink is the Message-ID a message names as its parent: its In-Reply-To, else the last entry of its
// References, else "". The store keeps it as messages.parent_rfc_message_id (a generated column with the same rule)
// to find a message's children.
func ParentLink(inReplyTo string, references []string) string {
	if inReplyTo != "" {
		return inReplyTo
	}
	if len(references) > 0 {
		return references[len(references)-1]
	}
	return ""
}

// HeaderThreadIDs is decision 10's header rule over one account's stored messages, by Key. A message's parent is
// the message of the set whose Message-ID its ParentLink names (the one with the lowest Key when several share that
// Message-ID); following parents from a message reaches its top, or a cycle, whose top is the member with the
// smallest Message-ID; the message's thread ID is ThreadID applied to its top.
func HeaderThreadIDs(accountID string, messages []Message) map[string]string {
	graph := newHeaderGraph(messages)
	ids := make(map[string]string, len(messages))
	for index, message := range messages {
		ids[message.Key] = graph.headerID(accountID, index)
	}
	return ids
}

// headerGraph is the parent links of one account's stored messages and the top each message's chain reaches.
type headerGraph struct {
	messages []Message
	// owner is the message each Message-ID resolves to: the one with the lowest Key among those that share it.
	owner map[string]int
	tops  []int
}

func newHeaderGraph(messages []Message) *headerGraph {
	g := &headerGraph{messages: messages, owner: make(map[string]int, len(messages)), tops: make([]int, len(messages))}
	for index, message := range messages {
		if message.MessageID == "" {
			continue
		}
		if current, ok := g.owner[message.MessageID]; !ok || message.Key < messages[current].Key {
			g.owner[message.MessageID] = index
		}
	}
	for index := range g.tops {
		g.tops[index] = -1
	}
	for start := range messages {
		if g.tops[start] >= 0 {
			continue
		}
		var path []int
		onPath := map[int]int{}
		top := -1
		for current := start; ; {
			if g.tops[current] >= 0 {
				top = g.tops[current]
				break
			}
			if position, seen := onPath[current]; seen {
				top = CycleTop(path[position:], func(index int) string { return messages[index].MessageID })
				break
			}
			onPath[current] = len(path)
			path = append(path, current)
			next := g.parent(current)
			if next < 0 {
				top = current
				break
			}
			current = next
		}
		for _, index := range path {
			g.tops[index] = top
		}
	}
	return g
}

// parent is the index of the message's parent in the set, or -1.
func (g *headerGraph) parent(index int) int {
	link := ParentLink(g.messages[index].InReplyTo, g.messages[index].References)
	if link == "" {
		return -1
	}
	if found, ok := g.owner[link]; ok {
		return found
	}
	return -1
}

// headerID is the header rule's thread ID of the message: the formula of its top.
func (g *headerGraph) headerID(accountID string, index int) string {
	top := g.messages[g.tops[index]]
	return ThreadID(accountID, top.MessageID, top.InReplyTo, top.References, top.Subject, top.Sender)
}

// CycleTop is the top of a parent cycle: the member with the smallest Message-ID (each member has one, since it is
// named as a parent). members is never empty.
func CycleTop[T any](members []T, messageID func(T) string) T {
	top := members[0]
	for _, member := range members[1:] {
		if messageID(member) < messageID(top) {
			top = member
		}
	}
	return top
}

// ThreadID is the header formula (Swift's MailThreading.threadID until P5-h2). messageID and inReplyTo are the canonical (lowercased, bracketed) IDs the
// header canonicaliser gives, "" when the header is absent; references is the References list in order; sender is
// the From mailbox.
func ThreadID(accountID, messageID, inReplyTo string, references []string, subject, sender string) string {
	identity := ""
	switch {
	case len(references) > 0:
		identity = references[0]
	case inReplyTo != "":
		identity = inReplyTo
	case messageID != "":
		identity = messageID
	default:
		identity = "fallback|" + lowercased(sender) + "|" + NormalizedSubject(subject)
	}
	return "thr_" + stableToken(accountID+"|"+identity)
}

// replyPrefixes is `^(?:(?:re|fw|fwd)\s*(?:\[[0-9]+\])?\s*:\s*)+` under ICU's case-insensitive matching, with \s as
// the Unicode White_Space property (RE2's \s is ASCII only).
var replyPrefixes = regexp.MustCompile(`(?i)^(?:(?:re|fw|fwd)` + space + `*(?:\[[0-9]+\])?` + space + `*:` + space + `*)+`)

const space = `[\t\n\v\f\r \x{85}\x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}]`

// NormalizedSubject is MailThreading.normalizedSubject: trimmed, every leading "Re:", "Fw:", "Fwd:" (any case, an
// optional "[n]" count, spaces around the colon) removed, trimmed again and lowercased.
func NormalizedSubject(subject string) string {
	result := strings.TrimFunc(subject, isWhitespaceOrNewline)
	if location := replyPrefixes.FindStringIndex(result); location != nil {
		result = result[location[1]:]
	}
	return lowercased(strings.TrimFunc(result, isWhitespaceOrNewline))
}

// stableToken is the hex (unpadded) FNV-1a 64 of value's UTF-8 bytes.
func stableToken(value string) string {
	hash := uint64(14695981039346656037)
	for index := 0; index < len(value); index++ {
		hash ^= uint64(value[index])
		hash *= 1099511628211
	}
	return strconv.FormatUint(hash, 16)
}

// isWhitespaceOrNewline is CharacterSet.whitespacesAndNewlines: Z*, tab, LF through CR, NEL and U+200B.
func isWhitespaceOrNewline(r rune) bool {
	return r == '\t' || (r >= 0x0A && r <= 0x0D) || r == 0x85 || r == 0x200B || unicode.In(r, unicode.Z)
}

// lowercased is Swift's String.lowercased(): each scalar's full lowercase mapping; U+0130 is the one that differs
// from simple case mapping.
func lowercased(value string) string {
	return strings.ToLower(strings.ReplaceAll(value, "İ", "i̇"))
}
