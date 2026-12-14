package convkey

import (
	"fmt"
	"sort"

	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
)

// MaxKeys is the most keys an object names (design §2.3): the anchor, then the smallest of the rest.
const MaxKeys = 32

// StoredMessage is one message of a mailbox's stored set: the caller's unique Key for it (the store's row ID), its
// headers, and Gmail's thread ID (X-GM-THRID, "" for none).
type StoredMessage struct {
	Key           string
	Message       Message
	GmailThreadID string
}

// Conversation is one thread as the lists show it, with the keys an object on it is filed with.
type Conversation struct {
	// ThreadID is the thread rule's ID (threading.ThreadIDs); Messages its members' Keys, ascending.
	ThreadID string
	Messages []string
	// Anchor is the key of the top of the parent chain (the header rule's top) of the thread's earliest member
	// (threading.Earlier): the root most of the chain names.
	Anchor string
	// Keys is the key set: the anchor, then the members' distinct keys and the gmt1_ alias of each Gmail thread among
	// them, ascending, at most MaxKeys.
	Keys []string
}

// KeySets groups one mailbox's stored messages into threads by the existing thread rule (threading.ThreadIDs: the
// header rule, with Gmail's threads on top) and gives each its anchor and key set. accountID is the thread rule's
// account; accountAddress names the Gmail aliases. The result is in ascending order of each thread's first member
// Key and depends on the set only, never on its order.
func KeySets(accountID, accountAddress string, messages []StoredMessage) ([]Conversation, error) {
	rule := make([]threading.Message, len(messages))
	keys := make([]string, len(messages))
	index := make(map[string]int, len(messages))
	for i, stored := range messages {
		if _, duplicate := index[stored.Key]; duplicate {
			return nil, fmt.Errorf("convkey: message key %q appears twice", stored.Key)
		}
		index[stored.Key] = i
		key, err := Key(stored.Message)
		if err != nil {
			return nil, fmt.Errorf("convkey: message %q: %w", stored.Key, err)
		}
		keys[i] = key
		rule[i] = threadingMessage(stored)
	}
	threads := threading.ThreadIDs(accountID, rule)
	tops := headerTops(rule)

	members := map[string][]int{}
	for i, stored := range messages {
		members[threads[stored.Key]] = append(members[threads[stored.Key]], i)
	}
	result := make([]Conversation, 0, len(members))
	for threadID, group := range members {
		earliest := group[0]
		set := map[string]bool{}
		names := make([]string, 0, len(group))
		for _, i := range group {
			if threading.Earlier(rule[i], rule[earliest]) {
				earliest = i
			}
			set[keys[i]] = true
			names = append(names, messages[i].Key)
			if thread := messages[i].GmailThreadID; thread != "" {
				alias, err := GmailThreadAlias(accountAddress, thread)
				if err != nil {
					return nil, fmt.Errorf("convkey: message %q: %w", messages[i].Key, err)
				}
				set[alias] = true
			}
		}
		anchor := keys[tops[earliest]]
		delete(set, anchor)
		rest := make([]string, 0, len(set))
		for key := range set {
			rest = append(rest, key)
		}
		sort.Strings(rest)
		sort.Strings(names)
		ordered := append([]string{anchor}, rest...)
		if len(ordered) > MaxKeys {
			ordered = ordered[:MaxKeys]
		}
		result = append(result, Conversation{ThreadID: threadID, Messages: names, Anchor: anchor, Keys: ordered})
	}
	sort.Slice(result, func(a, b int) bool { return result[a].Messages[0] < result[b].Messages[0] })
	return result, nil
}

// threadingMessage is the thread rule's view of a stored message: canonical IDs ("" when absent), the first valid
// In-Reply-To, the valid References in order, the From as the sender and the Date as the sent time.
func threadingMessage(stored StoredMessage) threading.Message {
	m := stored.Message
	references := make([]string, 0, len(m.References))
	for _, id := range m.References {
		if value := Canon(id); value != "" {
			references = append(references, value)
		}
	}
	sent := 0.0
	if !m.Date.IsZero() {
		sent = float64(m.Date.Unix())
	}
	return threading.Message{
		Key:              stored.Key,
		MessageID:        Canon(m.MessageID),
		InReplyTo:        firstCanon(m.InReplyTo),
		References:       references,
		Subject:          m.Subject,
		Sender:           m.From,
		ProviderThreadID: stored.GmailThreadID,
		Sent:             sent,
	}
}

// headerTops is, for each message, the index of the top of its parent chain under the header rule
// (threading.HeaderThreadIDs): a message's parent is the message whose Message-ID its threading.ParentLink names (the
// lowest Key among those sharing it); a chain ends at a message without a parent in the set, or at a cycle, whose top
// is threading.CycleTop.
func headerTops(messages []threading.Message) []int {
	owner := make(map[string]int, len(messages))
	for i, m := range messages {
		if m.MessageID == "" {
			continue
		}
		if current, ok := owner[m.MessageID]; !ok || m.Key < messages[current].Key {
			owner[m.MessageID] = i
		}
	}
	parent := func(i int) int {
		if link := threading.ParentLink(messages[i].InReplyTo, messages[i].References); link != "" {
			if found, ok := owner[link]; ok {
				return found
			}
		}
		return -1
	}
	tops := make([]int, len(messages))
	for i := range tops {
		tops[i] = -1
	}
	for start := range messages {
		if tops[start] >= 0 {
			continue
		}
		var path []int
		onPath := map[int]int{}
		top := -1
		for current := start; ; {
			if tops[current] >= 0 {
				top = tops[current]
				break
			}
			if position, seen := onPath[current]; seen {
				top = threading.CycleTop(path[position:], func(i int) string { return messages[i].MessageID })
				break
			}
			onPath[current] = len(path)
			path = append(path, current)
			next := parent(current)
			if next < 0 {
				top = current
				break
			}
			current = next
		}
		for _, i := range path {
			tops[i] = top
		}
	}
	return tops
}
