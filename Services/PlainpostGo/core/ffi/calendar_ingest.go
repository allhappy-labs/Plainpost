package ffi

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/calendar"
	enginecal "github.com/allhappy-labs/plainpost/services/core/engine/calendar"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Invitations on Direct mail (phase 7 plan, P7-i1; decision 10 and decision 9's new-calendar-mail trigger), the
// core's wiring: the writer's device engine calls directCalendarParts after each sync page's commit (the
// calendar-parts hook) and directMessagesErased after a commit erased messages; the calendar engine's on-demand
// discovery source is the current device engine's (directPartSource: it follows a ResetStore's new engine).
//
// A device that never used the calendar keeps no calendar file: a page with no calendar leaves opens nothing (its
// messages are discovered on demand if a read ever asks, as mail from before P7-i1 is), and an erasure with no file has
// nothing to erase. An erasure that meets a ResetStore's swap waits for the new file (flushDirectErasures).

var _ calendar.InvitationPartSource = directPartSource{}
var _ calendar.InvitationBatchPartSource = directPartSource{}

// directPartSource is the calendar's discovery source over the writer's current device engine.
type directPartSource struct{ d *directCalendar }

func (s directPartSource) source() (*device.CalendarPartSource, error) {
	if engine := s.d.outbox.Load(); engine != nil {
		return engine.CalendarParts(), nil
	}
	return nil, provider.ErrUnavailable
}

func (s directPartSource) FetchPart(ctx context.Context, logical identity.LogicalMailboxID, request provider.PartRequest) (provider.FetchedPart, error) {
	source, err := s.source()
	if err != nil {
		return nil, err
	}
	return source.FetchPart(ctx, logical, request)
}

func (s directPartSource) DiscoverCalendarParts(ctx context.Context, ref provider.ProviderMessageRef) ([]provider.CalendarPart, error) {
	source, err := s.source()
	if err != nil {
		return nil, err
	}
	return source.DiscoverCalendarParts(ctx, ref)
}

func (s directPartSource) DiscoverCalendarPartsBatch(ctx context.Context, refs []provider.ProviderMessageRef) ([][]provider.CalendarPart, error) {
	source, err := s.source()
	if err != nil {
		return nil, err
	}
	return source.DiscoverCalendarPartsBatch(ctx, refs)
}

// calendarFileInUse: the writer's calendar file exists, or a moved-aside one waits for its carry-over.
func (c *core) calendarFileInUse() bool {
	path := filepath.Join(c.config.DataDir, store.CalendarFileName)
	if _, err := os.Stat(path); err == nil {
		return true
	}
	asides, _ := calendarsqlite.AsideFiles(path)
	return len(asides) > 0
}

// directCalendarParts is the device import's calendar-parts hook (device.Config.CalendarParts).
func (c *core) directCalendarParts(ctx context.Context, accountID string, messages []device.CalendarPartsMessage) {
	leaves := false
	for _, m := range messages {
		leaves = leaves || len(m.Parts) > 0
	}
	if !leaves && !c.calendarFileInUse() {
		return
	}
	engine, err := c.writerEngine(ctx)
	if err != nil {
		c.logCalendarHook("calendar parts", err)
		return
	}
	out := make([]enginecal.MailMessage, 0, len(messages))
	for _, m := range messages {
		out = append(out, enginecal.MailMessage{ID: m.ID, Parts: m.Parts})
	}
	if err := engine.MailArrived(ctx, accountID, out); err != nil {
		c.logCalendarHook("calendar parts", err)
	}
}

// directMessagesErased is the device's erasure hook (device.Config.MessagesErased): the calendar forgets the messages.
func (c *core) directMessagesErased(ctx context.Context, accountID string, ids []string) {
	if len(ids) == 0 || !c.calendarFileInUse() {
		return
	}
	engine, err := c.writerEngine(ctx)
	if err == nil {
		err = engine.ForgetMessages(ctx, accountID, ids)
	}
	if err != nil {
		// Kept for the next attach (a ResetStore's swap, a closed handle): an erasure is never dropped while the
		// core runs. Invitation reads already leave the message out (the mail port answers it absent).
		d := c.directCalendar()
		d.mu.Lock()
		if d.erasures == nil {
			d.erasures = map[string][]string{}
		}
		d.erasures[accountID] = append(d.erasures[accountID], ids...)
		d.mu.Unlock()
		if !errors.Is(err, errCalendarResetting) {
			c.logCalendarHook("calendar erasure", err)
		}
	}
}

// directCalendarEraseAccount is account deletion's calendar half (P7-u3): after PurgeAccountMail (deletion only; the
// apps then call RemoveAccount without deleteSecrets, which must not erase a calendar: the registry also uses it when
// an account merely stops being registered) the account's whole calendar goes, in both groups, its CalDAV passwords
// in the background after the commit (recorded in the calendar file until the host deleted them). The purge recorded
// the obligation in its own transaction (sqlite.recordCalendarErasure); it is forgotten here once the erase committed.
// One that fails (a ResetStore's swap, a closed handle) is kept in memory for this process's next attach and stays
// recorded for the next writer start (sweepCalendarErasures), so a process exit never loses it. The purge's answer
// never depends on it. db is the writer's store, held by the caller. Idempotent: a deletion recovery's repeated purge
// erases nothing more.
func (c *core) directCalendarEraseAccount(ctx context.Context, db *sqlite.DB, accountID string) {
	if c.config.Role != api.CoreRoleWriter {
		return
	}
	if !c.calendarFileInUse() {
		c.forgetCalendarErasure(ctx, db, accountID) // no calendar file: nothing to erase
		return
	}
	engine, err := c.writerEngine(ctx)
	if err == nil {
		err = engine.EraseAccount(ctx, accountID)
	}
	if err == nil {
		c.forgetCalendarErasure(ctx, db, accountID)
		c.announceCalendarStoreState(ctx)
		return
	}
	d := c.directCalendar()
	d.mu.Lock()
	if d.accountErasures == nil {
		d.accountErasures = map[string]bool{}
	}
	d.accountErasures[accountID] = true
	d.mu.Unlock()
	if !errors.Is(err, errCalendarResetting) {
		c.logCalendarHook("calendar erasure", err)
	}
}

func (c *core) forgetCalendarErasure(ctx context.Context, db *sqlite.DB, accountID string) {
	if err := db.ForgetCalendarErasure(ctx, accountID); err != nil {
		// Kept: the next writer start's sweep finds nothing to erase and forgets it then.
		c.logCalendarHook("calendar erasure record", err)
	}
}

// sweepCalendarErasures applies the calendar erasures the mail store still records (a purge whose calendar erase
// failed, or a process exit in between): the writer start runs it (startDirectCalendar). An account with mail state
// again (Live: added again since, or a deletion recovery that hasn't purged yet; its purge records it again) keeps its
// calendar, and its record goes.
func (c *core) sweepCalendarErasures(ctx context.Context) {
	if c.config.Role != api.CoreRoleWriter {
		return
	}
	defer c.useStore()()
	db, err := c.nodeStore(ctx)
	if err != nil {
		return
	}
	pending, err := db.PendingCalendarErasures(ctx)
	if err != nil {
		c.logCalendarHook("calendar erasure record", err)
		return
	}
	erased := false
	defer func() {
		if erased {
			c.announceCalendarStoreState(ctx)
		}
	}()
	for _, p := range pending {
		if ctx.Err() != nil {
			return
		}
		if !p.Live && c.calendarFileInUse() {
			engine, err := c.writerEngine(ctx)
			if err == nil {
				err = engine.EraseAccount(ctx, p.AccountID)
			}
			if err != nil {
				if !errors.Is(err, errCalendarResetting) {
					c.logCalendarHook("calendar erasure", err)
				}
				continue // still recorded: the next start tries again
			}
			erased = true
		}
		c.forgetCalendarErasure(ctx, db, p.AccountID)
	}
}

// flushDirectErasures applies the erasures an attach missed (writerEngine and reattachDirect call it after attaching):
// deleted accounts first, then the messages of the accounts still there.
func (c *core) flushDirectErasures(ctx context.Context) {
	d := c.loadedDirectCalendar()
	if d == nil {
		return
	}
	d.mu.Lock()
	engine, pending, accounts := d.engine, d.erasures, d.accountErasures
	if engine == nil || d.attached == nil || len(pending) == 0 && len(accounts) == 0 {
		d.mu.Unlock()
		return
	}
	d.erasures, d.accountErasures = nil, nil
	d.mu.Unlock()
	for accountID := range accounts {
		delete(pending, accountID) // the account's whole calendar goes
		if err := engine.EraseAccount(ctx, accountID); err != nil {
			d.mu.Lock()
			if d.accountErasures == nil {
				d.accountErasures = map[string]bool{}
			}
			d.accountErasures[accountID] = true
			d.mu.Unlock()
			c.logCalendarHook("calendar erasure", err)
		}
	}
	for accountID, ids := range pending {
		if err := engine.ForgetMessages(ctx, accountID, ids); err != nil {
			d.mu.Lock()
			if d.erasures == nil {
				d.erasures = map[string][]string{}
			}
			d.erasures[accountID] = append(d.erasures[accountID], ids...)
			d.mu.Unlock()
			c.logCalendarHook("calendar erasure", err)
		}
	}
}

// logCalendarHook logs a hook's failure: its error code only, never a message's content.
func (c *core) logCalendarHook(what string, err error) {
	if errors.Is(err, errClosedCore) || errors.Is(err, context.Canceled) || c.ctx.Err() != nil {
		return
	}
	c.log(api.LogEventLevelWarning, what+": "+calendar.CalendarErrorCode(err), "")
}
