package provider

import "sort"

// cursorCheckpoint is the adapter state that chooses the next deterministic
// provider page. It is encoded only in ProviderCursor; liveRuntime never
// advances it before the caller commits SyncPage and NextCursor together.
//
// During a first sync (SyncBaseline) the mailbox is read in ascending UID
// order: LastUID and ScanUID are the last UID read. Once it is complete, a
// sync costs what changed, not the mailbox size:
//
//   - Every UID up to LastUID has been read (kept, skipped or found gone).
//     New mail is the UIDs above it, read newest first; while more arrived
//     than one page holds, [ScanUID, TopUID] is the run of them already read,
//     and ScanUID is how far down the sweep has got. TopUID is zero otherwise.
//   - ModSeq is the CONDSTORE HIGHESTMODSEQ through which every flag and
//     label the Node holds is known; zero means unknown, so flags must be
//     swept once. FlagPass, FlagUID and FlagModSeq are one flag pass split
//     over several pages: its kind, the last UID it covered, and the
//     HIGHESTMODSEQ that becomes ModSeq when it ends.
//   - VerifiedAt (Unix seconds) is when the membership was last compared
//     whole with UID SEARCH ALL, and, without CONDSTORE, flags last swept.
//   - MemberModSeq is the modseq through which every expunge of a message at
//     or below the cursor has been applied; zero means unknown. From there a
//     server with QRESYNC names what was expunged since (VANISHED), so finding
//     a removal does not cost the whole membership (NS-P3).
type cursorCheckpoint struct {
	LastUID    uint32
	ScanUID    uint32
	TopUID     uint32
	ModSeq     uint64
	FlagPass   uint8
	FlagUID    uint32
	FlagModSeq uint64
	VerifiedAt int64
	// SeenUIDNext and SeenExists are the UIDNEXT and EXISTS of the SELECT of
	// the last page after which the Node held exactly the mailbox's messages
	// (and, with CONDSTORE, every flag change up to ModSeq). SeenUIDNext is
	// zero when no page since has shown that; then a reconcile compares the
	// mailbox with the Node's membership instead.
	SeenUIDNext uint32
	SeenExists  uint32
	// MemberModSeq: see above. It is set when a first sync begins (a message read and then expunged has a
	// later modseq), when the whole membership was compared and its removals applied, and when a pass with
	// VANISHED ends. It is kept for every server with modseqs and used only with QRESYNC.
	MemberModSeq uint64
}

// vanishedSince is the modseq a flag pass with VANISHED asks from: flags are known through ModSeq and expunges
// through MemberModSeq, and one command reads both, so it starts at the older. A flag read twice changes nothing.
func (checkpoint cursorCheckpoint) vanishedSince() uint64 {
	return min(checkpoint.ModSeq, checkpoint.MemberModSeq)
}

// vanishedPass reports whether this page's flag pass asks for VANISHED too: QRESYNC is enabled on the connection,
// the checkpoint knows where its membership stands, and such a pass is under way or has something to read.
func (checkpoint cursorCheckpoint) vanishedPass(highestModSeq uint64, qresync bool) bool {
	if !qresync || checkpoint.MemberModSeq == 0 || checkpoint.ModSeq == 0 || highestModSeq < checkpoint.ModSeq {
		return false
	}
	switch checkpoint.FlagPass {
	case flagPassVanished:
		return true
	case 0:
		return highestModSeq > checkpoint.vanishedSince()
	}
	return false
}

// seen reports whether the checkpoint carries a verified observation.
func (checkpoint cursorCheckpoint) seen() bool { return checkpoint.SeenUIDNext != 0 }

const (
	// flagPassChangedSince reads only the messages whose flags or labels
	// changed since ModSeq (CONDSTORE CHANGEDSINCE).
	flagPassChangedSince uint8 = 1
	// flagPassSweep reads the flags and labels, never the bodies, of every
	// message the Node holds.
	flagPassSweep uint8 = 2
	// flagPassVanished is flagPassChangedSince on a connection with QRESYNC: the same FETCH also names the
	// messages expunged since (VANISHED), and the pass moves MemberModSeq with ModSeq when it ends.
	flagPassVanished uint8 = 3
)

// highestRead is the highest UID this cursor's mailbox has been read to.
func (checkpoint cursorCheckpoint) highestRead() uint32 {
	if checkpoint.TopUID > checkpoint.LastUID {
		return checkpoint.TopUID
	}
	return checkpoint.LastUID
}

type plannedSyncChange struct {
	UID  uint32
	Kind ChangeKind
}

type synchronizationPlan struct {
	Changes []plannedSyncChange
	Next    cursorCheckpoint
	HasMore bool
	// Remaining is how many planned changes are left after this page.
	Remaining int
}

// planBaseline builds one page of a first sync: the UIDs past the checkpoint
// in ascending order. It has no runtime side effects, so retrying an
// uncommitted cursor gives the exact same plan even after a process restart.
func planBaseline(checkpoint cursorCheckpoint, current []uint32, pageSize uint16) synchronizationPlan {
	current = canonicalUIDs(current)
	ordered := make([]plannedSyncChange, 0, len(current))
	for _, uid := range current {
		if uid > checkpoint.LastUID && uid > checkpoint.ScanUID {
			ordered = append(ordered, plannedSyncChange{UID: uid, Kind: ChangeUpsert})
		}
	}
	plan := synchronizationPlan{Next: checkpoint}
	limit := int(pageSize)
	if limit > len(ordered) {
		limit = len(ordered)
	}
	plan.Changes = append(plan.Changes, ordered[:limit]...)
	for _, change := range plan.Changes {
		plan.Next.ScanUID = change.UID
		if change.UID > plan.Next.LastUID {
			plan.Next.LastUID = change.UID
		}
	}
	plan.HasMore = len(ordered) > limit
	plan.Remaining = len(ordered) - limit
	if !plan.HasMore {
		// The completed first sync hands over to steady state, whose ScanUID
		// is the low end of a new-mail sweep, never a baseline position.
		plan.Next.ScanUID = 0
		for _, uid := range current {
			if uid > plan.Next.LastUID {
				plan.Next.LastUID = uid
			}
		}
	}
	return plan
}

// newMailPlan is one page of new mail: the UIDs to read in full, newest
// first, and the checkpoint once they are committed.
type newMailPlan struct {
	Take      []uint32
	Next      cursorCheckpoint
	Remaining int
}

// planNewMail picks a page of the new mail above checkpoint.LastUID, newest
// first, from found (the mailbox's UIDs above LastUID). What it has read
// stays one contiguous run of UIDs, [ScanUID, TopUID], so the cursor never
// has to remember a gap: mail that arrives during a sweep is read before the
// rest of it when it fits in the page, and otherwise just above the run.
// Once nothing below the run is left, LastUID moves up to its top.
func planNewMail(checkpoint cursorCheckpoint, found []uint32, limit int) newMailPlan {
	found = canonicalUIDs(found)
	window := checkpoint.TopUID != 0
	var above, below []uint32
	for _, uid := range found {
		switch {
		case uid <= checkpoint.LastUID:
		case window && uid >= checkpoint.ScanUID && uid <= checkpoint.TopUID:
		case window && uid > checkpoint.TopUID:
			above = append(above, uid)
		default:
			below = append(below, uid)
		}
	}
	if limit < 0 {
		limit = 0
	}
	var take []uint32
	if len(above) > limit {
		// More new mail than a page arrived during the sweep: read the oldest
		// of it, just above the run, so the run stays contiguous.
		take = append(take, above[:limit]...)
	} else {
		take = append(take, above...)
		for index := len(below) - 1; index >= 0 && len(take) < limit; index-- {
			take = append(take, below[index])
		}
	}
	sort.Slice(take, func(i, j int) bool { return take[i] > take[j] })
	plan := newMailPlan{Take: take, Next: checkpoint, Remaining: len(above) + len(below) - len(take)}
	low, high := uint32(0), uint32(0)
	if window {
		low, high = checkpoint.ScanUID, checkpoint.TopUID
	}
	for _, uid := range take {
		if low == 0 || uid < low {
			low = uid
		}
		if uid > high {
			high = uid
		}
	}
	if plan.Remaining == 0 {
		if high > plan.Next.LastUID {
			plan.Next.LastUID = high
		}
		plan.Next.ScanUID, plan.Next.TopUID = 0, 0
		return plan
	}
	plan.Next.ScanUID, plan.Next.TopUID = low, high
	return plan
}

func canonicalUIDs(values []uint32) []uint32 {
	sorted := append([]uint32(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	result := make([]uint32, 0, len(sorted))
	for _, uid := range sorted {
		if uid == 0 || len(result) != 0 && result[len(result)-1] == uid {
			continue
		}
		result = append(result, uid)
	}
	return result
}
