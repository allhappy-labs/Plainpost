package ffi

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/api"
	enginecal "github.com/allhappy-labs/plainpost/services/core/engine/calendar"
)

// The device calendar file's carry-over state (R7) is the device's, not a route's: a Node account's calendar lives in
// the same file (its cache), and a device whose last Direct account was deleted still has the kept files that hold
// the deleted accounts' rows. So every account's CalendarAccess carries it (answerCalendar adds it to the Node
// route's answer), and the writer announces calendarChanged{access} for every account when it changes: a carry-over
// that ran or was given up on at an open (a launch, a ResetStore's reattach), and an account erasure that reached (or
// recorded) a kept file.

// deviceCalendarStoreState is the file's state on the wire; nil when there is nothing to say or it can't be read
// (a diagnosable state, never a failed call).
func (c *core) deviceCalendarStoreState(ctx context.Context) *api.CalendarStoreState {
	state, ok := c.readDeviceCalendarStoreState(ctx)
	if !ok || state.Zero() {
		return nil
	}
	return calendarStoreState(state)
}

// readDeviceCalendarStoreState reads the file's state; a device with no calendar file has nothing to say. ok is false
// when the file couldn't be read (a reset under way, a closed core).
func (c *core) readDeviceCalendarStoreState(ctx context.Context) (enginecal.StoreState, bool) {
	if !c.calendarFileInUse() {
		return enginecal.StoreState{}, true
	}
	db, release, err := c.calendarStore(ctx)
	if err != nil {
		return enginecal.StoreState{}, false
	}
	defer release()
	state, err := enginecal.ReadStoreState(ctx, db)
	if err != nil {
		return enginecal.StoreState{}, false
	}
	return state, true
}

// announceCalendarStoreState emits calendarChanged{access} for every account when the file's state differs from the
// last one this writer saw (none seen: nothing to say). The hosts re-read CalendarAccess on it. The read, the compare
// and the store run under the directCalendar's announce lock, so two overlapping announces can't leave an older
// reading as the last one seen (the next change back to it would never be said); the events go out after it.
func (c *core) announceCalendarStoreState(ctx context.Context) {
	if c.config.Role != api.CoreRoleWriter {
		return
	}
	d := c.directCalendar()
	d.announceMu.Lock()
	state, ok := c.readDeviceCalendarStoreState(ctx)
	changed := ok && d.storeState != state
	if changed {
		d.storeState = state
	}
	d.announceMu.Unlock()
	if !changed {
		return
	}
	for _, id := range c.accounts.IDs() {
		c.emitCalendarChanged(id, api.CalendarChangedScopeAccess, nil)
	}
}
