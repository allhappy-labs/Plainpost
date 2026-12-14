package calendarsqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/storerules"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The port of internal/node/postgres/calendar_index.go: the UID index, invitation resolution and links.

var (
	_ calendar.InvitationIndexStore = (*DB)(nil)
	_ calendar.EventLinkStore       = (*DB)(nil)
	_ calendar.ResponseEventStore   = (*DB)(nil)
)

// indexResource replaces one resource's UID index rows in the caller's transaction, from exactly the bytes being
// committed.
func indexResource(ctx context.Context, tx *sql.Tx, account identity.AccountID, r calendar.Resource) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM calendar_uid_index WHERE account_id=? AND connection_id=? AND calendar_id=? AND provider_id=?", account.String(), string(r.Connection), string(r.Calendar), r.ProviderID); err != nil {
		return err
	}
	identities, unidentifiable := storerules.ResourceIdentities(r)
	for _, row := range identities {
		if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_uid_index(account_id,connection_id,calendar_id,provider_id,uid,organizer,recurrence_key,native_recurrence_id,recurring,cancelled)
 VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, account.String(), string(r.Connection), string(r.Calendar), r.ProviderID, row.UID, row.Organizer, row.RecurrenceKey, row.NativeRecurrenceID, row.Recurring, row.Cancelled); err != nil {
			return err
		}
	}
	// A present UID without derivable identities blocks resolution of that UID.
	for _, uid := range unidentifiable {
		if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_uid_index(account_id,connection_id,calendar_id,provider_id,uid,organizer,recurrence_key,native_recurrence_id,recurring,cancelled,unidentifiable)
 VALUES(?,?,?,?,?,'','','',0,0,1) ON CONFLICT DO NOTHING`, account.String(), string(r.Connection), string(r.Calendar), r.ProviderID, uid); err != nil {
			return err
		}
	}
	return nil
}

// resolveQuery reads one UID's index rows on one enabled connection, with their untombstoned resources.
const resolveQuery = `SELECT i.calendar_id,i.provider_id,x.provider_kind,x.etag,i.organizer,i.recurrence_key,i.native_recurrence_id,i.recurring,i.cancelled,i.unidentifiable
 FROM calendar_uid_index i INDEXED BY calendar_uid_index_lookup
 JOIN calendar_resources x ON x.account_id=i.account_id AND x.connection_id=i.connection_id AND x.calendar_id=i.calendar_id AND x.provider_id=i.provider_id AND NOT x.tombstone
 JOIN calendar_connections c ON c.account_id=i.account_id AND c.id=i.connection_id AND c.enabled
 WHERE i.account_id=? AND i.connection_id=? AND i.uid=?
 ORDER BY i.calendar_id,i.provider_id,i.recurrence_key LIMIT 2049`

// resolveLimit is resolveQuery's bound, per UID.
const resolveLimit = 2049

// resolveManyQuery is resolveQuery for several UIDs, each UID's rows in resolveQuery's order (ResolveInvitations
// keeps the first resolveLimit of each).
func resolveManyQuery(n int) string {
	return `SELECT i.uid,i.calendar_id,i.provider_id,x.provider_kind,x.etag,i.organizer,i.recurrence_key,i.native_recurrence_id,i.recurring,i.cancelled,i.unidentifiable
 FROM calendar_uid_index i INDEXED BY calendar_uid_index_lookup
 JOIN calendar_resources x ON x.account_id=i.account_id AND x.connection_id=i.connection_id AND x.calendar_id=i.calendar_id AND x.provider_id=i.provider_id AND NOT x.tombstone
 JOIN calendar_connections c ON c.account_id=i.account_id AND c.id=i.connection_id AND c.enabled
 WHERE i.account_id=? AND i.connection_id=? AND i.uid IN (` + placeholders(n) + `)
 ORDER BY i.uid,i.calendar_id,i.provider_id,i.recurrence_key`
}

// indexPendingQuery: some calendar of the connection the device can synchronize has no complete UID index yet.
const indexPendingQuery = `SELECT EXISTS(SELECT 1 FROM calendar_collections col
 LEFT JOIN calendar_sync_generations g ON g.account_id=col.account_id AND g.connection_id=col.connection_id AND g.calendar_id=col.id
 WHERE col.account_id=? AND col.connection_id=? AND NOT col.unreadable AND col.sync_blocked='' AND NOT COALESCE(g.uid_indexed,0))`

// ResolveInvitation finds the single stored resource for an invitation on one enabled connection
// (storerules.ResolveIndexRows).
func (d *DB) ResolveInvitation(ctx context.Context, a identity.AccountID, connection calendar.ConnectionID, v calendar.Invitation) (calendar.InvitationMatch, error) {
	if a.IsZero() || v.UID == "" || !storerules.ConnectionValid(a, connection) {
		return calendar.InvitationMatch{}, calendar.ErrInvalid
	}
	// Existence is unknown while a calendar the device can synchronize has no complete UID index yet. Unreadable
	// calendars and calendars whose last synchronization failed permanently are never indexed and never wait.
	var pending bool
	if err := d.db.QueryRowContext(ctx, indexPendingQuery, a.String(), string(connection)).Scan(&pending); err != nil {
		return calendar.InvitationMatch{}, err
	}
	if pending {
		return calendar.InvitationMatch{}, calendar.ErrIndexPending
	}
	rows, err := d.db.QueryContext(ctx, resolveQuery, a.String(), string(connection), v.UID)
	if err != nil {
		return calendar.InvitationMatch{}, err
	}
	var found []storerules.IndexRow
	for rows.Next() {
		var row storerules.IndexRow
		if err := rows.Scan(&row.Calendar, &row.ProviderID, &row.Kind, &row.Revision, &row.Identity.Organizer, &row.Identity.RecurrenceKey, &row.Identity.NativeRecurrenceID, &row.Identity.Recurring, &row.Identity.Cancelled, &row.Unidentifiable); err != nil {
			rows.Close()
			return calendar.InvitationMatch{}, err
		}
		found = append(found, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return calendar.InvitationMatch{}, err
	}
	return storerules.ResolveIndexRows(connection, v, found)
}

// ResolveInvitations is calendar.InvitationBatchIndexStore's: ResolveInvitation for each invitation, with the index's
// state read once and every UID's rows in one query (in resolveQuery's order and bound, per UID).
func (d *DB) ResolveInvitations(ctx context.Context, a identity.AccountID, connection calendar.ConnectionID, invitations []calendar.Invitation) ([]calendar.InvitationMatch, []error, error) {
	results, errs := make([]calendar.InvitationMatch, len(invitations)), make([]error, len(invitations))
	if a.IsZero() || !storerules.ConnectionValid(a, connection) {
		return nil, nil, calendar.ErrInvalid
	}
	var uids []string
	seen := map[string]bool{}
	for i, v := range invitations {
		if v.UID == "" {
			errs[i] = calendar.ErrInvalid
			continue
		}
		if !seen[v.UID] {
			seen[v.UID] = true
			uids = append(uids, v.UID)
		}
	}
	if len(uids) == 0 {
		return results, errs, nil
	}
	var pending bool
	if err := d.db.QueryRowContext(ctx, indexPendingQuery, a.String(), string(connection)).Scan(&pending); err != nil {
		return nil, nil, err
	}
	if pending {
		for i := range errs {
			if errs[i] == nil {
				errs[i] = calendar.ErrIndexPending
			}
		}
		return results, errs, nil
	}
	found := map[string][]storerules.IndexRow{}
	for _, batch := range chunks(uids, 200) {
		rows, err := d.db.QueryContext(ctx, resolveManyQuery(len(batch)), append([]any{a.String(), string(connection)}, stringArgs(batch)...)...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var uid string
			var row storerules.IndexRow
			if err := rows.Scan(&uid, &row.Calendar, &row.ProviderID, &row.Kind, &row.Revision, &row.Identity.Organizer, &row.Identity.RecurrenceKey, &row.Identity.NativeRecurrenceID, &row.Identity.Recurring, &row.Identity.Cancelled, &row.Unidentifiable); err != nil {
				rows.Close()
				return nil, nil, err
			}
			if len(found[uid]) < resolveLimit {
				found[uid] = append(found[uid], row)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
	}
	for i, v := range invitations {
		if errs[i] == nil {
			results[i], errs[i] = storerules.ResolveIndexRows(connection, v, found[v.UID])
		}
	}
	return results, errs, nil
}

// LinkInvitation records that an invitation message resolved to a resource.
func (d *DB) LinkInvitation(ctx context.Context, a identity.AccountID, match calendar.InvitationMatch, v calendar.Invitation) error {
	if a.IsZero() || match.ProviderID == "" || v.ID == "" || v.MessageID == "" || v.UID == "" || v.Sequence > nodecalendarv1.CounterMaximum || len(v.Stamp) > 128 {
		return calendar.ErrInvalid
	}
	native := match.Identity.NativeRecurrenceID
	if match.Occurrence {
		native = ""
		if resource, err := resource(ctx, d.db, a, match.Connection, match.Calendar, match.ProviderID); err == nil {
			native, _ = storerules.OccurrenceNativeID(resource, v.UID, match.RecurrenceKey)
		}
	}
	return d.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO calendar_invitation_events(account_id,connection_id,calendar_id,provider_id,message_id,invitation_id,uid,organizer,attendee_address,recurrence_key,native_recurrence_id,sequence,stamp)
 SELECT ?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13 WHERE EXISTS(SELECT 1 FROM calendar_resources WHERE account_id=?1 AND connection_id=?2 AND calendar_id=?3 AND provider_id=?4 AND NOT tombstone)
 ON CONFLICT(account_id,connection_id,invitation_id,message_id) DO UPDATE SET calendar_id=excluded.calendar_id,provider_id=excluded.provider_id,uid=excluded.uid,organizer=excluded.organizer,attendee_address=excluded.attendee_address,recurrence_key=excluded.recurrence_key,native_recurrence_id=excluded.native_recurrence_id,sequence=excluded.sequence,stamp=excluded.stamp`,
			a.String(), string(match.Connection), string(match.Calendar), match.ProviderID, v.MessageID, string(v.ID), v.UID, match.Identity.Organizer, strings.ToLower(v.AttendeeAddress), match.RecurrenceKey, native, v.Sequence, v.Stamp)
		return err
	})
}

// resource reads one stored, untombstoned resource on an enabled connection.
func resource(ctx context.Context, q querier, a identity.AccountID, connection calendar.ConnectionID, id calendar.CalendarID, provider string) (calendar.Resource, error) {
	r := calendar.Resource{Account: a, Connection: connection, Calendar: id, ProviderID: provider}
	err := q.QueryRowContext(ctx, `SELECT x.provider_kind,x.original_bytes,x.etag,x.schedule_tag,x.tombstone FROM calendar_resources x JOIN calendar_connections c ON c.account_id=x.account_id AND c.id=x.connection_id AND c.enabled
 WHERE x.account_id=? AND x.connection_id=? AND x.calendar_id=? AND x.provider_id=?`, a.String(), string(connection), string(id), provider).Scan(&r.Kind, &r.Data, &r.Revision, &r.ScheduleTag, &r.Deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return r, calendar.ErrNotFound
	}
	if err == nil && r.Deleted {
		return r, calendar.ErrNotFound
	}
	return r, err
}

// UIDResources returns one calendar's stored resources that carry a UID.
func (d *DB) UIDResources(ctx context.Context, a identity.AccountID, connection calendar.ConnectionID, id calendar.CalendarID, uid string) ([]calendar.Resource, error) {
	if a.IsZero() || uid == "" {
		return nil, calendar.ErrInvalid
	}
	rows, err := d.db.QueryContext(ctx, `SELECT DISTINCT x.provider_id,x.provider_kind,x.original_bytes,x.etag,x.schedule_tag,x.tombstone
 FROM calendar_uid_index i JOIN calendar_resources x ON x.account_id=i.account_id AND x.connection_id=i.connection_id AND x.calendar_id=i.calendar_id AND x.provider_id=i.provider_id AND NOT x.tombstone
 JOIN calendar_connections c ON c.account_id=i.account_id AND c.id=i.connection_id AND c.enabled
 WHERE i.account_id=? AND i.connection_id=? AND i.calendar_id=? AND i.uid=? AND NOT `+hiddenByConfirmedDecline+`
 ORDER BY x.provider_id LIMIT 257`, a.String(), string(connection), string(id), uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []calendar.Resource{}
	for rows.Next() {
		r := calendar.Resource{Account: a, Connection: connection, Calendar: id}
		if err := rows.Scan(&r.ProviderID, &r.Kind, &r.Data, &r.Revision, &r.ScheduleTag, &r.Deleted); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if len(out) > 256 {
		return nil, calendar.ErrConflict
	}
	return out, rows.Err()
}

// CalendarEventLinks returns the invitation links of one calendar with their mail thread, for present messages only
// (the Mail port answers which are, and their threads).
func (d *DB) CalendarEventLinks(ctx context.Context, a identity.AccountID, connection calendar.ConnectionID, id calendar.CalendarID) ([]calendar.EventLink, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT l.provider_id,l.uid,l.recurrence_key,l.native_recurrence_id,l.message_id,l.sequence,l.stamp
 FROM calendar_invitation_events l WHERE l.account_id=? AND l.connection_id=? AND l.calendar_id=?
 ORDER BY l.provider_id,l.sequence DESC,l.stamp DESC,l.message_id DESC`, a.String(), string(connection), string(id))
	if err != nil {
		return nil, err
	}
	var links []calendar.EventLink
	var ids []string
	seen := map[string]bool{}
	for rows.Next() {
		var link calendar.EventLink
		if err := rows.Scan(&link.ProviderID, &link.UID, &link.RecurrenceKey, &link.NativeRecurrenceID, &link.MessageID, &link.Sequence, &link.Stamp); err != nil {
			rows.Close()
			return nil, err
		}
		links = append(links, link)
		if !seen[link.MessageID] {
			seen[link.MessageID] = true
			ids = append(ids, link.MessageID)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	present, err := d.presentMessages(ctx, a, ids)
	if err != nil {
		return nil, err
	}
	out := []calendar.EventLink{}
	for _, link := range links {
		m, ok := present[link.MessageID]
		if !ok {
			continue
		}
		link.ThreadID = m.ThreadID
		out = append(out, link)
		if len(out) == 10000 {
			break
		}
	}
	return out, nil
}

// ResponseEvent resolves the single stored resource an invitation applies to on one connection through the UID
// index, so a response updates that resource (series master, exception or generated occurrence) instead of
// importing a duplicate attendee copy.
func (d *DB) ResponseEvent(ctx context.Context, a identity.AccountID, connection calendar.ConnectionID, v calendar.Invitation) (calendar.Event, calendar.Resource, error) {
	match, err := d.ResolveInvitation(ctx, a, connection, v)
	if err != nil {
		return calendar.Event{}, calendar.Resource{}, err
	}
	r, err := resource(ctx, d.db, a, connection, match.Calendar, match.ProviderID)
	if errors.Is(err, calendar.ErrNotFound) {
		return calendar.Event{}, calendar.Resource{}, calendar.ErrConflict
	}
	if err != nil {
		return calendar.Event{}, calendar.Resource{}, err
	}
	native := match.Identity.NativeRecurrenceID
	if match.Occurrence {
		if native, err = storerules.OccurrenceNativeID(r, v.UID, match.RecurrenceKey); err != nil {
			return calendar.Event{}, calendar.Resource{}, calendar.ErrConflict
		}
	}
	event := calendar.Event{
		Key:      calendar.EventKey{Account: a, Connection: connection, Calendar: match.Calendar, ProviderID: match.ProviderID, UID: v.UID, Organizer: match.Identity.Organizer, RecurrenceID: native},
		Revision: r.Revision, Recurring: match.Identity.Recurring || match.Occurrence || match.Identity.RecurrenceKey != "", Cancelled: match.Identity.Cancelled,
		OccurrenceOfSeries: match.Occurrence,
	}
	return event, r, nil
}
