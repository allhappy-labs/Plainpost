package calendar

import (
	"context"
	"sort"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ProjectInvitationEvent projects the event an invitation resolved to on
// demand, independent of the weeks a reader has browsed, and publishes those
// window mappings so the event can be read and shown in the calendar. An
// occurrence or exception yields that occurrence. A series yields its next
// occurrence from now within 31 days, otherwise its occurrence at the
// invitation's own start (a series starting later, or one without upcoming
// occurrences). Absence is ErrNotFound; nothing is guessed.
func (c *Coordinator) ProjectInvitationEvent(ctx context.Context, a identity.AccountID, match InvitationMatch, uid string, anchor *time.Time) (EventID, error) {
	index, ok := c.store.(InvitationIndexStore)
	if !ok || a.IsZero() || uid == "" || match.ProviderID == "" {
		return "", ErrNotFound
	}
	conns, err := c.store.Connections(ctx, a)
	if err != nil {
		return "", err
	}
	var conn Connection
	for _, candidate := range conns {
		if candidate.ID == match.Connection && candidate.Account == a && candidate.Enabled {
			conn = candidate
		}
	}
	if conn.ID == "" {
		return "", ErrNotFound
	}
	cols, err := c.store.Collections(ctx, a, []CalendarID{match.Calendar})
	if err != nil {
		return "", err
	}
	if len(cols) != 1 || cols[0].Connection != conn.ID {
		return "", ErrNotFound
	}
	col := cols[0]
	resources, err := index.UIDResources(ctx, a, conn.ID, col.ID, uid)
	if err != nil {
		return "", err
	}
	now := c.clock().UTC()
	var windows []Window
	month := func(start time.Time) Window {
		start = start.UTC().Add(-24 * time.Hour)
		return Window{Start: start, End: start.AddDate(0, 0, 31), Timezone: "UTC"}
	}
	if match.RecurrenceKey == "" {
		windows = append(windows, month(now))
		if anchor != nil {
			windows = append(windows, month(*anchor))
		}
	} else {
		if anchor != nil {
			windows = append(windows, month(*anchor))
		}
		if instant, ok := recurrenceKeyInstant(match.RecurrenceKey); ok {
			windows = append(windows, month(instant))
		}
	}
	links, err := c.eventLinks(ctx, a, conn.ID, col.ID)
	if err != nil {
		return "", err
	}
	for _, w := range windows {
		cp, err := c.store.Checkpoint(ctx, a, col.ID)
		if err != nil {
			return "", err
		}
		var events []Event
		for _, r := range resources {
			projected, err := c.projectResource(ctx, r, w)
			if err != nil {
				if fatalProjectionError(err) {
					return "", err
				}
				continue
			}
			events = append(events, projected...)
		}
		events, _ = consolidateProjection(events)
		annotateEventLinks(events, links)
		selected := selectInvitationEvent(events, match, uid, w)
		if selected == "" {
			continue
		}
		if err := c.store.PublishProjection(ctx, a, conn.ID, conn.Generation, col.ID, cp, nil, time.Time{}, events); err != nil {
			return "", err
		}
		return selected, nil
	}
	return "", ErrNotFound
}

func recurrenceKeyInstant(key string) (time.Time, bool) {
	if len(key) < 3 {
		return time.Time{}, false
	}
	switch key[:2] {
	case "T:":
		t, err := time.Parse(time.RFC3339, key[2:])
		return t, err == nil
	case "D:":
		t, err := time.Parse("20060102", key[2:])
		return t, err == nil
	case "F:":
		t, err := time.Parse("20060102T150405", key[2:])
		return t, err == nil
	}
	return time.Time{}, false
}

func selectInvitationEvent(events []Event, match InvitationMatch, uid string, w Window) EventID {
	sorted := append([]Event(nil), events...)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, _, _ := parseCalendarTime(sorted[i].Start)
		b, _, _ := parseCalendarTime(sorted[j].Start)
		return a.Before(b)
	})
	for _, e := range sorted {
		if e.Key.UID != uid || e.Cancelled {
			continue
		}
		switch {
		case match.Identity.RecurrenceKey != "":
			if e.Key.ProviderID == match.ProviderID && e.Key.RecurrenceID == match.Identity.NativeRecurrenceID {
				return e.ID
			}
		case match.Occurrence:
			if e.Key.ProviderID == match.ProviderID && !e.Exception && occurrenceStartMatches(e, match.RecurrenceKey) {
				return e.ID
			}
		default:
			start, _, err := parseCalendarTime(e.Start)
			if e.Key.ProviderID == match.ProviderID && err == nil && !start.Before(w.Start) {
				return e.ID
			}
		}
	}
	return ""
}

// occurrenceStartMatches compares a generated occurrence, whose start is its
// original recurrence instant, with a canonical recurrence key.
func occurrenceStartMatches(e Event, key string) bool {
	instant, ok := recurrenceKeyInstant(key)
	if !ok {
		return false
	}
	start, date, err := parseCalendarTime(e.Start)
	if err != nil {
		return false
	}
	switch key[:2] {
	case "D:":
		return date && e.Start.Value == instant.Format("2006-01-02")
	case "F:":
		return !date && start.Format("20060102T150405") == key[2:]
	default:
		return !date && start.Equal(instant)
	}
}

func (c *Coordinator) eventLinks(ctx context.Context, a identity.AccountID, connection ConnectionID, id CalendarID) ([]EventLink, error) {
	store, ok := c.store.(EventLinkStore)
	if !ok {
		return nil, nil
	}
	return store.CalendarEventLinks(ctx, a, connection, id)
}

// annotateEventLinks sets the related mail thread from the latest linked
// invitation message of the same resource identity (links arrive ordered by
// descending sequence and stamp).
func annotateEventLinks(events []Event, links []EventLink) {
	if len(links) == 0 {
		return
	}
	byResource := map[string][]EventLink{}
	for _, link := range links {
		key := link.ProviderID + "\x00" + link.UID
		byResource[key] = append(byResource[key], link)
	}
	for i := range events {
		for _, link := range byResource[events[i].Key.ProviderID+"\x00"+events[i].Key.UID] {
			if link.RecurrenceKey == "" || link.NativeRecurrenceID != "" && link.NativeRecurrenceID == events[i].Key.RecurrenceID {
				if fitsText(link.ThreadID, maxEventIdentityField) && fitsText(link.MessageID, maxEventIdentityField) {
					events[i].ThreadID, events[i].MessageID = link.ThreadID, link.MessageID
				}
				break
			}
		}
	}
}
