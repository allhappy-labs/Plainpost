package calendar

import (
	"context"
	"errors"
	"slices"
	"sort"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
)

// Invitations on Direct mail (phase 7 plan, P7-i1; decision 10, and decision 9's new-calendar-mail trigger):
//   - the device import's calendar-parts hook (MailArrived): every message a sync page imported is described (its
//     calendar leaves, with the payloads the sync fetched on its own connection, and the "described" marker, in one
//     transaction), so an invitation read never discovers it again; a message with calendar leaves is queued for the
//     loop's ingest, and the account's subscribed window is due at once (an invitation a scheduling server delivered
//     shows with it). Nothing else is dropped;
//   - the loop's invitation pass (ingestPass): InvitationIngress.Read for the queued messages, with Config.Parts for a
//     leaf the sync couldn't fetch and for mail synced before the hook (on-demand discovery, bounded by the discovery
//     markers' attempts), then calendarChanged{invitations};
//   - message erasure (ForgetMessages, refresh.go) removes what the calendar keeps of an erased message.
//
// Invitation parts are mail content: nothing here logs a body, a leaf or an address, only counts and error codes.

const (
	// ingestQueueLimit bounds the messages queued per account; past it, a message waits for its next read.
	ingestQueueLimit = 1000
	// ingestBatch is one pass's read per account (InvitationIngress's bound).
	ingestBatch = calendar.MaxInvitationsPerRead
)

// MailMessage is one message a device sync imported, with its calendar leaves (none included).
type MailMessage struct {
	ID    string
	Parts []mail.CalendarPart
}

// MailArrived is the device import's calendar-parts hook, called after a sync page's commit with every message it
// imported.
func (e *Engine) MailArrived(ctx context.Context, accountID string, messages []MailMessage) error {
	if len(messages) == 0 {
		return nil
	}
	inst, err := e.instance()
	if err != nil {
		return err
	}
	if _, readOnly := inst.store.(readOnlyStore); readOnly {
		return nil
	}
	described := make([]calendarsqlite.DescribedMessage, 0, len(messages))
	withParts := map[string]bool{}
	for _, m := range messages {
		described = append(described, calendarsqlite.DescribedMessage{ID: m.ID, Parts: m.Parts})
		if len(m.Parts) > 0 {
			withParts[m.ID] = true
		}
	}
	ids, err := inst.store.DescribeMessages(ctx, e.accountID(accountID), described)
	if err != nil {
		return err
	}
	var queued []string
	for _, id := range ids {
		if withParts[id] {
			queued = append(queued, id)
		}
	}
	if len(queued) == 0 {
		return nil
	}
	e.queueIngest(accountID, queued)
	e.refreshSubscribedSoon(accountID)
	return nil
}

// queueIngest hands messages to the loop's invitation pass.
func (e *Engine) queueIngest(accountID string, ids []string) {
	if len(ids) == 0 {
		return
	}
	e.mu.Lock()
	if e.ingest == nil {
		e.ingest = map[string]map[string]struct{}{}
	}
	queue := e.ingest[accountID]
	if queue == nil {
		queue = map[string]struct{}{}
		e.ingest[accountID] = queue
	}
	added := false
	for _, id := range ids {
		if _, ok := queue[id]; !ok && len(queue) < ingestQueueLimit {
			queue[id] = struct{}{}
			added = true
		}
	}
	e.mu.Unlock()
	if added {
		e.nudge()
	}
}

// refreshSubscribedSoon makes the account's subscribed window due now (the Node route's twin).
func (e *Engine) refreshSubscribedSoon(accountID string) {
	e.mu.Lock()
	sub := e.subs[accountID]
	if sub != nil {
		sub.next = e.cfg.Now()
	}
	e.mu.Unlock()
	if sub != nil {
		e.nudge()
	}
}

// ingestPass reads the queued messages' invitations in full (provider work included) and says
// calendarChanged{invitations}. It answers whether messages are left for another pass.
func (e *Engine) ingestPass(ctx context.Context, inst *instance) bool {
	if inst.invitations == nil {
		return false
	}
	e.mu.Lock()
	accounts := make([]string, 0, len(e.ingest))
	for id := range e.ingest {
		accounts = append(accounts, id)
	}
	e.mu.Unlock()
	sort.Strings(accounts)
	more := false
	for _, accountID := range accounts {
		if ctx.Err() != nil {
			return true
		}
		e.mu.Lock()
		queue := e.ingest[accountID]
		batch := make([]string, 0, min(len(queue), ingestBatch))
		for id := range queue {
			if len(batch) == ingestBatch {
				break
			}
			batch = append(batch, id)
		}
		for _, id := range batch {
			delete(queue, id)
		}
		if len(queue) == 0 {
			delete(e.ingest, accountID)
		} else {
			more = true
		}
		e.mu.Unlock()
		if len(batch) == 0 {
			continue
		}
		sort.Strings(batch)
		a := e.accountID(accountID)
		// One read for the batch (its discovery opens one session per mailbox); a message erased since it was queued
		// fails that read (not found), and then each message is read alone.
		read := 0
		_, err := inst.invitations.Read(ctx, a, batch)
		switch {
		case err == nil:
			read = len(batch)
		case ctx.Err() != nil:
			e.queueIngest(accountID, batch)
		case errors.Is(err, calendar.ErrNotFound):
			for _, id := range batch {
				if _, err := inst.invitations.Read(ctx, a, []string{id}); err == nil {
					read++
				} else if ctx.Err() != nil {
					e.queueIngest(accountID, []string{id})
				} else if !errors.Is(err, calendar.ErrNotFound) {
					e.log("calendar invitations ingest: " + calendar.CalendarErrorCode(err))
				}
			}
		default:
			e.log("calendar invitations ingest: " + calendar.CalendarErrorCode(err))
		}
		if read > 0 {
			e.changed(accountID, ScopeInvitations)
		}
	}
	return more
}

// Ingest is a reader's forward (P7-u3, CalendarIngest): the Mac's reader core can only Peek a Direct account's
// invitations, so the app hands the writer the messages a reader read answered in ingestPending. The writer does what
// its own read would (InvitationIngress.ReadLocal: stored leaves are ingested now, provider work goes to the loop, which
// says calendarChanged{invitations} when done). A message ingested here says calendarChanged{invitations} at once, so
// the app reads again; one that a read would still list as pending (a leaf that yields no invitation) doesn't, so a
// forward never loops. The discovery markers bound repeats: a settled message queues nothing. A message the mail port
// answers absent (erased since the reader's read) is skipped. A reader's handle ingests nothing.
func (e *Engine) Ingest(ctx context.Context, accountID string, messageIDs []string) error {
	if len(messageIDs) == 0 {
		return nil
	}
	inst, err := e.instance()
	if err != nil {
		return err
	}
	if _, readOnly := inst.store.(readOnlyStore); readOnly || inst.invitations == nil {
		return nil
	}
	a := e.accountID(accountID)
	ids, before, err := e.peekPresent(ctx, inst, accountID, messageIDs)
	if err != nil || len(ids) == 0 {
		return err
	}
	_, work, err := inst.invitations.ReadLocal(ctx, a, ids)
	if err != nil {
		return err
	}
	e.queueIngest(accountID, work)
	_, after, err := inst.invitations.Peek(ctx, a, ids)
	if err != nil {
		return err
	}
	for _, id := range before {
		if !slices.Contains(work, id) && !slices.Contains(after, id) {
			e.changed(accountID, ScopeInvitations)
			break
		}
	}
	return nil
}

// peekPresent is Peek over the messages the mail port still has (a batch failing not_found is peeked message by
// message): the present IDs, in order, and Peek's work for them.
func (e *Engine) peekPresent(ctx context.Context, inst *instance, accountID string, ids []string) (present, work []string, err error) {
	a := e.accountID(accountID)
	_, work, err = inst.invitations.Peek(ctx, a, ids)
	if err == nil {
		return ids, work, nil
	}
	if !errors.Is(err, calendar.ErrNotFound) {
		return nil, nil, err
	}
	for _, id := range ids {
		_, one, err := inst.invitations.Peek(ctx, a, []string{id})
		if errors.Is(err, calendar.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		present = append(present, id)
		work = append(work, one...)
	}
	return present, work, nil
}
