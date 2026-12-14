// Package draftsync is the Direct draft save's compare-and-set (conversation-state design §3.5, #37;
// Protocol/draft-sync-v1): given the server copies of a draft (its `<draftID@plainpost.local>` messages in the
// account's Drafts, each with its X-Plainpost-Draft-Revision) and the revision the save is based on, Decide says
// whether the save goes up and what it replaces. IMAP has no atomic compare-and-set, so two devices can still both
// pass the check; the copies they leave are told apart here (the higher revision wins, then the higher UID), and a
// loser is kept as a conflict copy the person sees, never erased silently.
package draftsync

import (
	"math"
	"sort"
	"strconv"
	"strings"
)

// Copy is one server copy of a draft: its UID in the Drafts folder and its revision (ParseRevision of its header).
type Copy struct {
	UID      int64
	Revision int64
}

// Action is what a save does.
type Action string

const (
	// Replace: the newest copy is the base (or the base is unknown): append, and erase what the save replaces.
	Replace Action = "replace"
	// KeepBoth: as Replace, but other copies are left from a lost race (or from before revisions): they stay, as
	// conflict copies.
	KeepBoth Action = "keep-both"
	// Conflict: the newest copy isn't the base, or the base's copy is gone: nothing is appended.
	Conflict Action = "conflict"
)

// Decision is Decide's answer.
type Decision struct {
	Action Action
	// Current is the newest copy's revision (0 with none): a conflict's "current" for the person's choice.
	Current int64
	// AppendRevision is the revision the new copy carries: above the base, the newest copy and the draft's own
	// revision, so every other writer's base no longer matches. 0 on a conflict.
	AppendRevision int64
	// Replaces is the UID of the copy the save supersedes, to erase once the new copy is recorded: the newest copy
	// when the base named it. 0 when the base is unknown (the core erases only the copy it recorded) or on a conflict.
	Replaces int64
	// ConflictCopies are the other copies' UIDs, ascending: left in Drafts. Empty on a conflict.
	ConflictCopies []int64
}

// Decide is the decision for a save of a draft at revision, based on base (0: not known), over its server copies.
func Decide(copies []Copy, base, revision int64) Decision {
	newest, found := Newest(copies)
	if base > 0 {
		if !found {
			return Decision{Action: Conflict}
		}
		if newest.Revision != base {
			return Decision{Action: Conflict, Current: newest.Revision}
		}
	}
	decision := Decision{Action: Replace, Current: newest.Revision, AppendRevision: above(revision, newest.Revision, base)}
	if base > 0 {
		decision.Replaces = newest.UID
	}
	for _, c := range copies {
		if c.UID != newest.UID {
			decision.ConflictCopies = append(decision.ConflictCopies, c.UID)
		}
	}
	if len(decision.ConflictCopies) > 0 {
		decision.Action = KeepBoth
		sort.Slice(decision.ConflictCopies, func(i, j int) bool { return decision.ConflictCopies[i] < decision.ConflictCopies[j] })
	}
	return decision
}

// Newest is the winning copy: the highest revision, then the highest UID (the later append).
func Newest(copies []Copy) (Copy, bool) {
	if len(copies) == 0 {
		return Copy{}, false
	}
	best := copies[0]
	for _, c := range copies[1:] {
		if c.Revision > best.Revision || (c.Revision == best.Revision && c.UID > best.UID) {
			best = c
		}
	}
	return best, true
}

// above is revision, raised past current and base when it isn't already.
func above(revision, current, base int64) int64 {
	floor := max(current, base)
	if floor >= math.MaxInt64 {
		return math.MaxInt64
	}
	return max(revision, floor+1)
}

// ParseRevision reads an X-Plainpost-Draft-Revision value: ASCII digits (surrounding whitespace allowed) that fit
// an int64. Anything else (absent, empty, signed, too large, other text) is 0, as is a copy that never had one.
func ParseRevision(value string) int64 {
	value = strings.Trim(value, " \t\r\n")
	if value == "" || len(value) > 19 {
		return 0
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0
		}
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0
	}
	return n
}
