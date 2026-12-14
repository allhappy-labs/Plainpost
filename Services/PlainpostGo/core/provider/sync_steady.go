package provider

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
)

// A steady-state sync (SyncIncremental after a change signal, SyncReconcile
// after a poll) used to read every message of its mailbox again, headers and
// bodies, each time: a big Gmail All Mail would pass Gmail's daily IMAP
// download limit within hours. It now costs what changed:
//
//   - New mail is the UIDs above the cursor, found with UIDNEXT or
//     "UID SEARCH UID n:*", and read in full, newest first.
//   - Flag and label changes are read without bodies: with CONDSTORE only the
//     messages changed since the cursor's HIGHESTMODSEQ, otherwise a sweep of
//     every message's flags at most every verifyIntervalWithoutModSeq.
//   - Expunges on a server with QRESYNC are named by the flag pass itself
//     (CHANGEDSINCE with VANISHED), so a removal costs what was removed.
//   - Otherwise they are found by comparing SELECT's EXISTS with the Node's count;
//     only a difference (or verifyInterval*) reads the whole membership. The
//     count is the cursor's verified observation (UIDNEXT and EXISTS after
//     the last page that left the Node holding exactly the mailbox) when it
//     has one, so a reconcile reads the Node's membership from the database
//     only when the counts disagree, a check is due or flags are swept.
//   - Only a UID the Node does not hold is ever read in full.
//
// A caught-up mailbox whose HIGHESTMODSEQ, UIDNEXT and EXISTS did not move
// costs its SELECT alone, and its page is the cursor it was given: the
// caller has nothing to commit.

// The whole membership is compared with UID SEARCH ALL at most this often
// even when every count agrees; without CONDSTORE the same pass sweeps every
// message's flags, the only way to see changes made by other clients.
var (
	verifyIntervalWithModSeq    = 6 * time.Hour
	verifyIntervalWithoutModSeq = 15 * time.Minute
)

const (
	// syncFlagsLiteralBytes bounds one literal in a flags FETCH (a Gmail
	// label sent as a literal); syncFlagsTotalBytes bounds its whole answer.
	syncFlagsLiteralBytes = 64 << 10
	syncFlagsTotalBytes   = 32 << 20
)

// mailboxSelection is what a SELECT answered.
type mailboxSelection struct {
	uidValidity   uint32
	uidNext       uint32
	exists        uint32
	existsKnown   bool
	highestModSeq uint64
}

func parseSelection(lines []string) mailboxSelection {
	selection := mailboxSelection{uidValidity: parseUIDValidity(lines), uidNext: parseUIDNext(lines)}
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "*" && strings.EqualFold(fields[2], "EXISTS") {
			if value, err := strconv.ParseUint(fields[1], 10, 32); err == nil {
				selection.exists, selection.existsKnown = uint32(value), true
			}
			continue
		}
		index := indexASCIIFold(line, "[HIGHESTMODSEQ ")
		if !strings.HasPrefix(line, "* ") || index < 0 {
			continue
		}
		value, _, found := strings.Cut(line[index+len("[HIGHESTMODSEQ "):], "]")
		if !found {
			continue
		}
		if parsed, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64); err == nil && parsed > 0 {
			selection.highestModSeq = parsed
		}
	}
	return selection
}

func (r *liveRuntime) synchronizeSteady(ctx context.Context, connection *syncPageConnection, request SyncRequest, checkpoint cursorCheckpoint, selection mailboxSelection) (SyncPage, error) {
	c := connection.cached
	reconcile := request.Mode == SyncReconcile
	// The Node's membership is read only when this page needs it: to compare
	// counts no verified observation answers, to find removals, or to sweep
	// flags.
	var known []uint32
	knownLoaded := false
	membership := func() ([]uint32, error) {
		if knownLoaded {
			return known, nil
		}
		if request.Membership == nil {
			return nil, NewError(TagInvalid, RetryNever, 0, nil)
		}
		values, err := request.Membership(ctx)
		if err != nil {
			return nil, err
		}
		parsed, err := knownUIDs(values)
		if err != nil {
			return nil, NewError(TagInvalid, RetryNever, 0, nil)
		}
		known, knownLoaded = parsed, true
		return known, nil
	}
	condstore := selection.highestModSeq > 0
	qresync := condstore && c.QResyncEnabled()
	// A modseq that went back, or a server that no longer has any, says nothing about the membership.
	if checkpoint.MemberModSeq > selection.highestModSeq {
		checkpoint.MemberModSeq = 0
	}
	interval := verifyIntervalWithoutModSeq
	if condstore {
		interval = verifyIntervalWithModSeq
	}
	now := r.clockNow().Unix()
	due := reconcile && checkpoint.FlagPass == 0 && (now-checkpoint.VerifiedAt >= int64(interval/time.Second) || request.SweepFlags && !condstore)
	next := checkpoint
	// UIDs only grow: with UIDNEXT where the verified observation left it,
	// nothing was added since, and nothing above the cursor can exist.
	nothingAdded := checkpoint.seen() && checkpoint.TopUID == 0 && selection.uidNext == checkpoint.SeenUIDNext

	// Membership: what is above the cursor, and, on a reconcile whose counts
	// disagree or whose check is due, everything.
	var found, current []uint32
	verified := false
	searchAll := func() error {
		all, err := c.UIDSearch(ctx, "ALL")
		if err != nil {
			return imapError(err)
		}
		if !distinctUIDs(all) {
			return NewError(TagProtocol, RetryNever, 0, nil)
		}
		current, verified = canonicalUIDs(all), true
		found = found[:0]
		for _, uid := range current {
			if uid > checkpoint.LastUID {
				found = append(found, uid)
			}
		}
		return nil
	}
	if due {
		if err := searchAll(); err != nil {
			return SyncPage{}, err
		}
	} else if !nothingAdded && (checkpoint.TopUID != 0 || selection.uidNext == 0 || selection.uidNext > checkpoint.LastUID+1) {
		// "n:*" names the highest UID even when it is below n, so the
		// answer is filtered.
		above, err := c.UIDSearch(ctx, "UID "+strconv.FormatUint(uint64(checkpoint.LastUID)+1, 10)+":*")
		if err != nil {
			return SyncPage{}, imapError(err)
		}
		if !distinctUIDs(above) {
			return SyncPage{}, NewError(TagProtocol, RetryNever, 0, nil)
		}
		for _, uid := range canonicalUIDs(above) {
			if uid > checkpoint.LastUID {
				found = append(found, uid)
			}
		}
	}
	// countsAgree: nothing the Node holds was expunged. A verified
	// observation answers that from the counts alone: the Node then held
	// SeenExists messages, all at or below the cursor, and everything added
	// since is above it.
	countsAgree := verified
	// countsKnown: the counts could be compared at all (a verified observation to compare with).
	countsKnown := !verified && !request.CompareMembership && checkpoint.seen() && checkpoint.TopUID == 0 && selection.existsKnown && selection.uidNext >= checkpoint.SeenUIDNext
	if countsKnown {
		countsAgree = int64(selection.exists) == int64(checkpoint.SeenExists)+int64(len(found))
	}
	// vanishing: this page's flag pass names what was expunged, so a count that disagrees is settled by that
	// answer and not by the whole membership.
	vanishing := !verified && checkpoint.vanishedPass(selection.highestModSeq, qresync)
	if reconcile && !verified && !countsAgree && !vanishing {
		held, err := membership()
		if err != nil {
			return SyncPage{}, err
		}
		heldUpToLast := 0
		for _, uid := range held {
			if uid <= checkpoint.LastUID {
				heldUpToLast++
			}
		}
		if selection.existsKnown && int64(selection.exists)-int64(len(found)) == int64(heldUpToLast) {
			countsAgree = true
		} else {
			if err := searchAll(); err != nil {
				return SyncPage{}, err
			}
			countsAgree = true
		}
	}
	if due {
		// Only the scheduled check moves the clock; one a count difference
		// forced leaves the cursor as deterministic as its retry.
		next.VerifiedAt = now
	}

	newMail := planNewMail(checkpoint, found, int(request.PageSize))
	next.LastUID, next.ScanUID, next.TopUID = newMail.Next.LastUID, newMail.Next.ScanUID, newMail.Next.TopUID
	var removals, missing []uint32
	if verified {
		held, err := membership()
		if err != nil {
			return SyncPage{}, err
		}
		present := make(map[uint32]struct{}, len(current))
		for _, uid := range current {
			present[uid] = struct{}{}
		}
		heldSet := make(map[uint32]struct{}, len(held))
		for _, uid := range held {
			heldSet[uid] = struct{}{}
			if _, ok := present[uid]; !ok {
				removals = append(removals, uid)
			}
		}
		for _, uid := range current {
			if _, ok := heldSet[uid]; !ok && uid <= checkpoint.LastUID && uid > request.Floor {
				missing = append(missing, uid)
			}
		}
	}
	bodies := append([]uint32(nil), newMail.Take...)
	room := int(request.PageSize) - len(bodies)
	if room < 0 {
		room = 0
	}
	moreMissing := len(missing) > room
	if moreMissing {
		missing = missing[:room]
	}
	bodies = append(bodies, missing...)
	budget := maxPageChanges - len(bodies)
	moreRemovals := len(removals) > budget
	if moreRemovals {
		removals = removals[:budget]
	}
	budget -= len(removals)

	exclude := make(map[uint32]struct{}, len(bodies)+len(removals))
	for _, uid := range bodies {
		exclude[uid] = struct{}{}
	}
	for _, uid := range removals {
		exclude[uid] = struct{}{}
	}
	flags, err := r.synchronizeFlags(ctx, connection, flagSyncInput{
		checkpoint: checkpoint, selection: selection, reconcile: reconcile, due: due, known: membership, qresync: qresync,
		exclude: exclude, budget: budget, held: func(uid uint32) bool {
			return uid <= checkpoint.LastUID || checkpoint.TopUID != 0 && uid >= checkpoint.ScanUID && uid <= checkpoint.TopUID
		},
	})
	if err != nil {
		return SyncPage{}, err
	}
	next.ModSeq, next.FlagPass, next.FlagUID, next.FlagModSeq = flags.next.ModSeq, flags.next.FlagPass, flags.next.FlagUID, flags.next.FlagModSeq
	next.MemberModSeq = flags.next.MemberModSeq
	// compare: the answer with VANISHED could not settle the membership, so the next page compares it whole.
	compare := false
	if verified {
		// The whole membership was compared: what the Node holds is what the mailbox held at this modseq, once
		// every removal is applied. The pass's own list is not needed.
		if moreRemovals || !condstore {
			next.MemberModSeq = 0
		} else if next.FlagPass != flagPassVanished {
			next.MemberModSeq = selection.highestModSeq
		}
	} else {
		// A message at or below the floor was never read unless a device's view page brought it ("Device views
		// page too"): such a page commits below the floor without moving it. A reconcile carries the membership
		// (a windowed mailbox's, small) and keeps only the held; an incremental page has none and reports every
		// one, which the device ignores for a UID it doesn't hold.
		var heldBelow map[uint32]struct{}
		for _, uid := range flags.removals {
			if uid <= request.Floor && request.Membership != nil {
				if heldBelow == nil {
					held, err := membership()
					if err != nil {
						return SyncPage{}, err
					}
					heldBelow = make(map[uint32]struct{}, len(held))
					for _, h := range held {
						if h <= request.Floor {
							heldBelow[h] = struct{}{}
						}
					}
				}
				if _, ok := heldBelow[uid]; !ok {
					continue
				}
			}
			removals = append(removals, uid)
		}
		if vanishing && flags.vanished {
			// The pass ended: the Node holds what the mailbox does, as far as the server tells. The counts have
			// to bear that out before the page is taken as settled.
			switch {
			case countsKnown:
				// Nothing but the named messages left, and some of those the Node may never have held.
				most := int64(checkpoint.SeenExists) + int64(len(found))
				countsAgree = int64(selection.exists) <= most && int64(selection.exists) >= most-int64(len(flags.removals))
				compare = !countsAgree
			case reconcile:
				// No observation to count from: count what the Node holds, as a reconcile without one always did.
				held, err := membership()
				if err != nil {
					return SyncPage{}, err
				}
				gone := make(map[uint32]struct{}, len(flags.removals))
				for _, uid := range flags.removals {
					gone[uid] = struct{}{}
				}
				left := 0
				for _, uid := range held {
					if _, removed := gone[uid]; !removed && uid <= checkpoint.LastUID {
						left++
					}
				}
				countsAgree = selection.existsKnown && int64(selection.exists)-int64(len(found)) == int64(left)
				compare = !countsAgree
			}
			if compare {
				next.MemberModSeq = 0
			}
		}
		if vanishing && flags.vanishedFailed {
			compare = true
		}
	}
	// pending: the pass with VANISHED goes on with the next page; the counts are judged when it ends.
	pending := vanishing && !flags.vanished && !flags.vanishedFailed

	page := SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: selection.uidValidity}
	page.ReconcileNeeded = !reconcile && !pending && (countsKnown && !countsAgree || compare)
	fetched, err := r.fetchMessages(ctx, connection, request.Mailbox, bodies)
	if err != nil {
		return SyncPage{}, err
	}
	page.Changes = append(page.Changes, fetched...)
	for _, uid := range removals {
		page.Changes = append(page.Changes, ProviderMessageChange{Kind: ChangeMembershipRemoved, Ref: ProviderMessageRef{Mailbox: request.Mailbox, RawID: imapwire.CanonicalUID(uid)}})
	}
	for _, update := range flags.changes {
		update.Ref.Mailbox = request.Mailbox
		page.Changes = append(page.Changes, update)
	}
	// The Node holds exactly the mailbox once this page commits: every count
	// agreed (or the whole membership was compared and fully applied), every
	// new message was read, and no flag pass is left, which with CONDSTORE
	// means every change up to this HIGHESTMODSEQ was read. The next page
	// that sees the same UIDNEXT, EXISTS and HIGHESTMODSEQ has nothing to do.
	next.SeenUIDNext, next.SeenExists = 0, 0
	settled := countsAgree && !moreMissing && !moreRemovals && newMail.Remaining == 0 && next.TopUID == 0 &&
		!flags.more && next.FlagPass == 0 && (!condstore || next.ModSeq == selection.highestModSeq)
	if settled && selection.existsKnown && selection.uidNext > next.LastUID {
		next.SeenUIDNext, next.SeenExists = selection.uidNext, selection.exists
	}
	encoded, err := newCursorWithCheckpoint(r.s.config.Provider, request.Mailbox, selection.uidValidity, next)
	if err != nil {
		return SyncPage{}, err
	}
	page.NextCursor = encoded
	page.HasMore = newMail.Remaining > 0 || moreMissing || moreRemovals || flags.more || reconcile && compare
	remaining := newMail.Remaining
	if moreMissing || moreRemovals || reconcile && compare {
		remaining++
	}
	page.Remaining = uint32(remaining)
	return page, nil
}

type flagSyncInput struct {
	checkpoint cursorCheckpoint
	selection  mailboxSelection
	reconcile  bool
	due        bool
	// known reads the Node's whole membership, on a reconcile only.
	known func() ([]uint32, error)
	// exclude names the UIDs this page reads in full or removes.
	exclude map[uint32]struct{}
	// held reports whether the Node holds a UID (it is not unread new mail).
	held   func(uint32) bool
	budget int
	// qresync: QRESYNC is enabled on the page's connection.
	qresync bool
}

type flagSyncResult struct {
	changes []ProviderMessageChange
	next    cursorCheckpoint
	more    bool
	// removals are the held UIDs the server named as expunged (VANISHED), in this page's share of the pass.
	removals []uint32
	// vanished: a pass with VANISHED ended on this page; next.MemberModSeq is where it began reading.
	vanished bool
	// vanishedFailed: a pass with VANISHED was due or under way and could not be read (QRESYNC is gone from
	// the connection, or the answer names more than a page holds). The membership is unknown again.
	vanishedFailed bool
}

// synchronizeFlags reads the flag and label changes this page reports, never
// a header or body. With CONDSTORE a pass reads only what changed since the
// cursor's HIGHESTMODSEQ; a cursor without one (written before modseqs were
// kept, or by a server that had none) sweeps the flags of every message once,
// in pages, on reconciles, which carry the Node's membership. Without
// CONDSTORE that sweep runs every verifyIntervalWithoutModSeq.
func (r *liveRuntime) synchronizeFlags(ctx context.Context, connection *syncPageConnection, input flagSyncInput) (flagSyncResult, error) {
	result := flagSyncResult{next: input.checkpoint}
	next := &result.next
	condstore := input.selection.highestModSeq > 0
	if next.FlagPass == flagPassVanished && !next.vanishedPass(input.selection.highestModSeq, input.qresync) {
		next.FlagPass, next.FlagUID, next.FlagModSeq, next.MemberModSeq = 0, 0, 0, 0
		result.vanishedFailed = true
		return result, nil
	}
	switch next.FlagPass {
	case 0:
		switch {
		case next.vanishedPass(input.selection.highestModSeq, input.qresync):
			next.FlagPass, next.FlagUID, next.FlagModSeq = flagPassVanished, 0, input.selection.highestModSeq
		case condstore && (next.ModSeq == 0 || input.selection.highestModSeq < next.ModSeq):
			if !input.reconcile {
				return result, nil
			}
			next.FlagPass, next.FlagUID, next.FlagModSeq = flagPassSweep, 0, input.selection.highestModSeq
		case condstore && input.selection.highestModSeq > next.ModSeq:
			next.FlagPass, next.FlagUID, next.FlagModSeq = flagPassChangedSince, 0, input.selection.highestModSeq
		case !condstore && input.due:
			next.FlagPass, next.FlagUID, next.FlagModSeq = flagPassSweep, 0, 0
		default:
			return result, nil
		}
	case flagPassChangedSince:
		if !condstore {
			// The server stopped answering with modseqs; sweep instead.
			next.FlagPass, next.FlagUID, next.FlagModSeq, next.ModSeq = 0, 0, 0, 0
			return result, nil
		}
	case flagPassSweep, flagPassVanished:
	default:
		next.FlagPass, next.FlagUID, next.FlagModSeq = 0, 0, 0
		return result, nil
	}
	if next.FlagPass == flagPassSweep && !input.reconcile {
		// A sweep goes on with the next reconcile, which has the membership.
		return result, nil
	}
	if input.budget <= 0 {
		result.more = true
		return result, nil
	}
	c, err := connection.client(ctx)
	if err != nil {
		return result, err
	}
	gmail := r.s.config.Provider == ProviderGmail && c.Capabilities().XGMExt1
	fields := "UID FLAGS"
	if gmail {
		fields += " X-GM-LABELS"
	}
	finish := func() {
		// A pass over a server with modseqs makes the HIGHESTMODSEQ it began
		// at the cursor's: every change after that is read by the next one.
		if next.FlagModSeq != 0 {
			next.ModSeq = next.FlagModSeq
			if next.FlagPass == flagPassVanished {
				next.MemberModSeq, result.vanished = next.FlagModSeq, true
			}
		}
		next.FlagPass, next.FlagUID, next.FlagModSeq = 0, 0, 0
	}
	if next.FlagPass == flagPassChangedSince || next.FlagPass == flagPassVanished {
		vanishing := next.FlagPass == flagPassVanished
		if vanishing && !c.QResyncEnabled() {
			// The command would go out on a connection that has no QRESYNC.
			next.FlagPass, next.FlagUID, next.FlagModSeq, next.MemberModSeq = 0, 0, 0, 0
			result.vanishedFailed = true
			return result, nil
		}
		modifier := "(CHANGEDSINCE " + strconv.FormatUint(next.ModSeq, 10) + ")"
		if vanishing {
			modifier = "(CHANGEDSINCE " + strconv.FormatUint(next.vanishedSince(), 10) + " VANISHED)"
		}
		through := "*"
		if vanishing {
			// "*" is the highest UID the mailbox holds now, which leaves out a higher one that was expunged;
			// only what the Node has read matters, and that has a number.
			if next.FlagUID >= input.checkpoint.highestRead() {
				finish()
				return result, nil
			}
			through = strconv.FormatUint(uint64(input.checkpoint.highestRead()), 10)
		}
		command := "UID FETCH " + strconv.FormatUint(uint64(next.FlagUID)+1, 10) + ":" + through + " (" + fields + ") " + modifier
		rows, gone, err := r.fetchFlagRows(ctx, connection, c, command, gmail)
		if errors.Is(err, imapwire.ErrResourceLimit) {
			// Too many changes for one answer: sweep the flags instead, page
			// by page, on the next reconcile.
			next.FlagPass, next.FlagUID, next.FlagModSeq, next.ModSeq, next.MemberModSeq = 0, 0, 0, 0, 0
			result.vanishedFailed = vanishing
			return result, nil
		}
		if err != nil {
			return result, err
		}
		// A server names every UID that is gone in the range it was asked about, and may name ones the Node
		// never held: those are removals of nothing. More than a page of them is not read in pages. The whole
		// membership is compared once instead, which costs the mailbox and is bounded.
		vanished, fits := heldVanished(gone, next.FlagUID, input.checkpoint.highestRead(), input.budget, input.held)
		if !fits {
			next.FlagPass, next.FlagUID, next.FlagModSeq, next.MemberModSeq = 0, 0, 0, 0
			result.vanishedFailed = true
			return result, nil
		}
		removed := make(map[uint32]struct{}, len(vanished))
		uids := append([]uint32(nil), vanished...)
		for _, uid := range vanished {
			removed[uid] = struct{}{}
		}
		for uid := range rows {
			if _, isGone := removed[uid]; !isGone && uid > next.FlagUID && input.held(uid) {
				if _, skip := input.exclude[uid]; !skip {
					uids = append(uids, uid)
				}
			}
		}
		sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
		if len(uids) > input.budget {
			uids = uids[:input.budget]
			next.FlagUID = uids[len(uids)-1]
			result.more = true
		} else {
			finish()
		}
		for _, uid := range uids {
			if _, isGone := removed[uid]; isGone {
				result.removals = append(result.removals, uid)
				continue
			}
			result.changes = append(result.changes, rows[uid].change(uid))
		}
		return result, nil
	}
	// A sweep reads the next run of the Node's own UIDs.
	known, err := input.known()
	if err != nil {
		return result, err
	}
	batch := make([]uint32, 0, input.budget)
	rest := false
	for _, uid := range known {
		if uid <= next.FlagUID {
			continue
		}
		if _, skip := input.exclude[uid]; skip {
			continue
		}
		if len(batch) == input.budget {
			rest = true
			break
		}
		batch = append(batch, uid)
	}
	if len(batch) != 0 {
		rows, _, err := r.fetchFlagRows(ctx, connection, c, "UID FETCH "+imapwire.UIDSet(batch)+" ("+fields+")", gmail)
		if err != nil {
			return result, err
		}
		for _, uid := range batch {
			if row, ok := rows[uid]; ok {
				result.changes = append(result.changes, row.change(uid))
			}
		}
	}
	if rest {
		next.FlagUID = batch[len(batch)-1]
		result.more = true
	} else {
		finish()
	}
	return result, nil
}

type flagRow struct {
	flags  []MessageFlag
	labels []ProviderLabel
}

func (row flagRow) change(uid uint32) ProviderMessageChange {
	return ProviderMessageChange{Kind: ChangeMetadata, Ref: ProviderMessageRef{RawID: imapwire.CanonicalUID(uid)}, Flags: row.flags, Labels: row.labels}
}

// fetchFlagRows runs one flags FETCH and returns each answered message's
// flags (and Gmail labels) by UID. A message whose answer carries a literal
// (a Gmail label that needs one) is read again on its own. The second value is
// the UID sets of the answer's VANISHED (EARLIER) responses, as written.
func (r *liveRuntime) fetchFlagRows(ctx context.Context, connection *syncPageConnection, c *imapwire.Client, command string, gmail bool) (map[uint32]flagRow, []string, error) {
	responses, err := c.FetchResponses(ctx, command, syncFlagsLiteralBytes, syncFlagsTotalBytes)
	if err != nil {
		var tagged *imapwire.TaggedFailure
		if !errors.As(err, &tagged) {
			connection.discard(c)
		}
		return nil, nil, imapError(err)
	}
	rows := make(map[uint32]flagRow, len(responses))
	var again []uint32
	var gone []string
	for _, response := range responses {
		if set, ok := vanishedEarlier(response.Line); ok {
			gone = append(gone, set)
			continue
		}
		attributes, isFetch, err := parseIMAPFetchResponse(response.Line)
		if !isFetch || err != nil {
			continue
		}
		uidValue, ok := attributes["UID"]
		if !ok || uidValue.isList || uidValue.isNil || !canonicalSyncUID(uidValue.scalar) {
			continue
		}
		parsed, err := strconv.ParseUint(uidValue.scalar, 10, 32)
		if err != nil {
			continue
		}
		uid := uint32(parsed)
		if len(response.Literals) != 0 {
			again = append(again, uid)
			continue
		}
		if row, ok := flagRowFromAttributes(attributes, gmail); ok {
			rows[uid] = row
		}
	}
	for _, uid := range again {
		rawID := imapwire.CanonicalUID(uid)
		fields := "UID FLAGS"
		if gmail {
			fields += " X-GM-LABELS"
		}
		lines, err := c.Command(ctx, "UID FETCH "+rawID+" ("+fields+")")
		if err != nil {
			var tagged *imapwire.TaggedFailure
			if errors.As(err, &tagged) {
				continue
			}
			connection.discard(c)
			return nil, nil, imapError(err)
		}
		attributes, err := syncFetchAttributes(lines, rawID)
		if err != nil {
			continue
		}
		if row, ok := flagRowFromAttributes(attributes, gmail); ok {
			rows[uid] = row
		}
	}
	return rows, gone, nil
}

// vanishedEarlier reads "* VANISHED (EARLIER) <uid set>" (RFC 7162): the UIDs of a UID FETCH's range that were
// expunged since its CHANGEDSINCE.
func vanishedEarlier(line string) (string, bool) {
	fields := strings.Fields(line)
	if len(fields) != 4 || fields[0] != "*" || !strings.EqualFold(fields[1], "VANISHED") || !strings.EqualFold(fields[2], "(EARLIER)") {
		return "", false
	}
	return fields[3], true
}

// heldVanished is the held UIDs above after that sets name, in ascending order. A range is walked only up to
// through, the highest UID the Node has read, so a server that names a whole range it no longer remembers costs
// no more than what the Node holds of it. It reports false when a set is malformed or the UIDs are more than limit.
func heldVanished(sets []string, after, through uint32, limit int, held func(uint32) bool) ([]uint32, bool) {
	seen := map[uint32]struct{}{}
	var uids []uint32
	for _, set := range sets {
		for _, part := range strings.Split(set, ",") {
			low, high, isRange := strings.Cut(part, ":")
			first, err := strconv.ParseUint(low, 10, 32)
			if err != nil || first == 0 {
				return nil, false
			}
			last := first
			if isRange {
				if last, err = strconv.ParseUint(high, 10, 32); err != nil || last == 0 {
					return nil, false
				}
			}
			if first > last {
				first, last = last, first
			}
			first, last = max(first, uint64(after)+1), min(last, uint64(through))
			for uid := first; uid <= last; uid++ {
				if _, again := seen[uint32(uid)]; again || !held(uint32(uid)) {
					continue
				}
				if len(uids) == limit {
					return nil, false
				}
				seen[uint32(uid)] = struct{}{}
				uids = append(uids, uint32(uid))
			}
		}
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	return uids, true
}

func flagRowFromAttributes(attributes map[string]imapBodyValue, gmail bool) (flagRow, bool) {
	value, ok := attributes["FLAGS"]
	if !ok {
		return flagRow{}, false
	}
	flags, err := parseIMAPFlags(value)
	if err != nil {
		return flagRow{}, false
	}
	row := flagRow{flags: flags}
	if gmail {
		labels, present := attributes["X-GM-LABELS"]
		if !present {
			return flagRow{}, false
		}
		if row.labels, err = parseIMAPLabels(labels); err != nil {
			return flagRow{}, false
		}
	}
	return row, true
}
