package threading

// The provider rule (Spec A phase 5, decision 10; P5-h1b): a Direct Gmail account's messages carry Gmail's thread ID
// (X-GM-THRID, Message.ProviderThreadID), and the messages that share one are one thread.
//
//   - A provider thread's ID is the header ID (HeaderThreadIDs, over the whole stored set) of its earliest member
//     (Earlier: sent time, then row ID). A Gmail thread its headers agree with keeps the header rule's ID, and a lone
//     message whose headers name stored mail without a provider thread ID (rows the X-GM-THRID backfill hasn't
//     reached) joins that mail, so a reply never leaves its conversation while the backfill is pending.
//   - Provider threads whose earliest members share a header ID (Gmail split what the headers join) don't share it:
//     the one holding the message the ID is anchored on (the top of its earliest member's parent chain) keeps it,
//     else the one with the earliest member (Outranks), and the others take SplitThreadID. So a message never joins
//     a stored message with another provider thread ID.
//   - A message without a provider thread ID takes the thread of the nearest message up its parent chain that has
//     one (a reply the backfill hasn't reached, a sent copy before its Sent mailbox syncs), else its header ID.
//
// Over a set where no message has a provider thread ID, ThreadIDs is HeaderThreadIDs.

// ThreadIDs is the rule over one account's stored messages, by Key.
func ThreadIDs(accountID string, messages []Message) map[string]string {
	threads, _ := Assign(accountID, messages)
	return threads
}

// Assign is ThreadIDs, with each message's header ID (HeaderThreadIDs) beside it.
func Assign(accountID string, messages []Message) (threads, headers map[string]string) {
	graph := newHeaderGraph(messages)
	headers = make(map[string]string, len(messages))
	for index, message := range messages {
		headers[message.Key] = graph.headerID(accountID, index)
	}
	earliest := map[string]int{}
	for index, message := range messages {
		thread := message.ProviderThreadID
		if thread == "" {
			continue
		}
		if current, ok := earliest[thread]; !ok || Earlier(message, messages[current]) {
			earliest[thread] = index
		}
	}
	contenders := map[string][]Contender{}
	for thread, index := range earliest {
		candidate := headers[messages[index].Key]
		contenders[candidate] = append(contenders[candidate], Contender{Thread: thread, Earliest: messages[index],
			HoldsAnchor: messages[graph.tops[index]].ProviderThreadID == thread})
	}
	finals := make(map[string]string, len(earliest))
	for candidate, group := range contenders {
		for thread, id := range Resolve(accountID, candidate, group) {
			finals[thread] = id
		}
	}
	threads = make(map[string]string, len(messages))
	for index, message := range messages {
		switch {
		case message.ProviderThreadID != "":
			threads[message.Key] = finals[message.ProviderThreadID]
		default:
			if near := graph.nearestProviderAncestor(index); near >= 0 {
				threads[message.Key] = finals[messages[near].ProviderThreadID]
			} else {
				threads[message.Key] = headers[message.Key]
			}
		}
	}
	return threads, headers
}

// nearestProviderAncestor is the first message up the parent chain of the message at index (not itself) that has a
// provider thread ID, or -1 when the chain reaches its top, or comes round a cycle, without one.
func (g *headerGraph) nearestProviderAncestor(index int) int {
	visited := map[int]bool{index: true}
	for current := g.parent(index); current >= 0 && !visited[current]; current = g.parent(current) {
		if g.messages[current].ProviderThreadID != "" {
			return current
		}
		visited[current] = true
	}
	return -1
}

// Contender is a provider thread whose earliest member has the header ID being resolved (its candidate ID).
type Contender struct {
	Thread string
	// Earliest is the thread's earliest member (Earlier).
	Earliest Message
	// HoldsAnchor: the top of Earliest's parent chain, whose formula the candidate ID is, is one of its members.
	HoldsAnchor bool
}

// Outranks reports whether contender a keeps a candidate ID before b: the one holding the anchor, else the one with
// the earliest member.
func Outranks(a, b Contender) bool {
	if a.HoldsAnchor != b.HoldsAnchor {
		return a.HoldsAnchor
	}
	return Earlier(a.Earliest, b.Earliest)
}

// Resolve gives each provider thread contending for the header ID candidate its thread ID: the one that outranks
// the others keeps candidate, the others take SplitThreadID.
func Resolve(accountID, candidate string, contenders []Contender) map[string]string {
	ids := make(map[string]string, len(contenders))
	if len(contenders) == 0 {
		return ids
	}
	winner := contenders[0]
	for _, contender := range contenders[1:] {
		if Outranks(contender, winner) {
			winner = contender
		}
	}
	for _, contender := range contenders {
		if contender.Thread == winner.Thread {
			ids[contender.Thread] = candidate
		} else {
			ids[contender.Thread] = SplitThreadID(accountID, contender.Thread)
		}
	}
	return ids
}

// Earlier orders a provider thread's members: by sent time, then by Key (the store's row ID).
func Earlier(a, b Message) bool {
	if a.Sent != b.Sent {
		return a.Sent < b.Sent
	}
	return a.Key < b.Key
}

// SplitThreadID is the ID of a provider thread that doesn't keep its header ID (another one holds it): "thr_" and
// the hex FNV-1a 64 of "<account ID>|gm:<provider thread ID>". A header ID's identity is a Message-ID (bracketed) or
// "fallback|…", so the two never meet.
func SplitThreadID(accountID, providerThreadID string) string {
	return "thr_" + stableToken(accountID+"|gm:"+providerThreadID)
}
