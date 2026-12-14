package postgres

import (
	"context"
	"errors"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/storerules"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
)

var (
	_ calendar.InvitationIndexStore = (*Repository)(nil)
	_ calendar.EventLinkStore       = (*Repository)(nil)
)

// indexCalendarResource replaces one resource's UID index rows in the caller's
// transaction, from exactly the bytes being committed.
func indexCalendarResource(ctx context.Context, tx pgx.Tx, account identity.AccountID, r calendar.Resource) error {
	if _, err := tx.Exec(ctx, "DELETE FROM node_calendar_uid_index WHERE account_id=$1 AND connection_id=$2 AND calendar_id=$3 AND provider_id=$4", account.String(), string(r.Connection), string(r.Calendar), r.ProviderID); err != nil {
		return err
	}
	identities, unidentifiable := calendarResourceIdentities(r)
	for _, row := range identities {
		if _, err := tx.Exec(ctx, `INSERT INTO node_calendar_uid_index(account_id,connection_id,calendar_id,provider_id,uid,organizer,recurrence_key,native_recurrence_id,recurring,cancelled)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT DO NOTHING`, account.String(), string(r.Connection), string(r.Calendar), r.ProviderID, row.UID, row.Organizer, row.RecurrenceKey, row.NativeRecurrenceID, row.Recurring, row.Cancelled); err != nil {
			return err
		}
	}
	// A present UID without derivable identities blocks resolution of that UID.
	for _, uid := range unidentifiable {
		if _, err := tx.Exec(ctx, `INSERT INTO node_calendar_uid_index(account_id,connection_id,calendar_id,provider_id,uid,organizer,recurrence_key,native_recurrence_id,recurring,cancelled,unidentifiable)
 VALUES($1,$2,$3,$4,$5,'','','',false,false,true) ON CONFLICT DO NOTHING`, account.String(), string(r.Connection), string(r.Calendar), r.ProviderID, uid); err != nil {
			return err
		}
	}
	return nil
}

// ResolveInvitation finds the single stored resource for an invitation on one
// enabled connection by UID, organizer and original recurrence identity. An
// empty recurrence identity resolves to the series master; an occurrence
// resolves to its exception, or to its recurring master when none exists.
func (r *Repository) ResolveInvitation(ctx context.Context, a identity.AccountID, connection calendar.ConnectionID, v calendar.Invitation) (calendar.InvitationMatch, error) {
	if a.IsZero() || v.UID == "" || !calendarConnectionValid(a, connection) {
		return calendar.InvitationMatch{}, calendar.ErrInvalid
	}
	// Existence is unknown while a calendar the Node can synchronize has no
	// complete UID index yet. Unreadable calendars and calendars whose last
	// synchronization failed permanently are never indexed and never wait.
	var pending bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_calendar_collections col
 LEFT JOIN node_calendar_sync_generations g ON g.account_id=col.account_id AND g.connection_id=col.connection_id AND g.calendar_id=col.id
 WHERE col.account_id=$1 AND col.connection_id=$2 AND NOT col.unreadable AND col.sync_blocked='' AND NOT COALESCE(g.uid_indexed,false))`, a.String(), string(connection)).Scan(&pending); err != nil {
		return calendar.InvitationMatch{}, err
	}
	if pending {
		return calendar.InvitationMatch{}, calendar.ErrIndexPending
	}
	rows, err := r.pool.Query(ctx, `SELECT i.calendar_id,i.provider_id,x.provider_kind,x.etag,i.organizer,i.recurrence_key,i.native_recurrence_id,i.recurring,i.cancelled,i.unidentifiable
 FROM node_calendar_uid_index i
 JOIN node_calendar_resources x ON x.account_id=i.account_id AND x.connection_id=i.connection_id AND x.calendar_id=i.calendar_id AND x.provider_id=i.provider_id AND NOT x.tombstone
 JOIN node_calendar_connections c ON c.account_id=i.account_id AND c.id=i.connection_id AND c.enabled
 WHERE i.account_id=$1 AND i.connection_id=$2 AND i.uid=$3
 ORDER BY i.calendar_id,i.provider_id,i.recurrence_key LIMIT 2049`, a.String(), string(connection), v.UID)
	if err != nil {
		return calendar.InvitationMatch{}, err
	}
	defer rows.Close()
	var found []storerules.IndexRow
	for rows.Next() {
		var row storerules.IndexRow
		if err := rows.Scan(&row.Calendar, &row.ProviderID, &row.Kind, &row.Revision, &row.Identity.Organizer, &row.Identity.RecurrenceKey, &row.Identity.NativeRecurrenceID, &row.Identity.Recurring, &row.Identity.Cancelled, &row.Unidentifiable); err != nil {
			return calendar.InvitationMatch{}, err
		}
		found = append(found, row)
	}
	if err := rows.Err(); err != nil {
		return calendar.InvitationMatch{}, err
	}
	return storerules.ResolveIndexRows(connection, v, found)
}

// LinkInvitation records that an invitation message resolved to a resource.
func (r *Repository) LinkInvitation(ctx context.Context, a identity.AccountID, match calendar.InvitationMatch, v calendar.Invitation) error {
	if a.IsZero() || match.ProviderID == "" || v.ID == "" || v.MessageID == "" || v.UID == "" || v.Sequence > nodecalendarv1.CounterMaximum || len(v.Stamp) > 128 {
		return calendar.ErrInvalid
	}
	native := match.Identity.NativeRecurrenceID
	if match.Occurrence {
		native = ""
		if resource, err := r.calendarResource(ctx, a, match.Connection, match.Calendar, match.ProviderID); err == nil {
			native, _ = calendarOccurrenceNativeID(resource, v.UID, match.RecurrenceKey)
		}
	}
	_, err := r.pool.Exec(ctx, `INSERT INTO node_calendar_invitation_events(account_id,connection_id,calendar_id,provider_id,message_id,invitation_id,uid,organizer,attendee_address,recurrence_key,native_recurrence_id,sequence,stamp)
 SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13 WHERE EXISTS(SELECT 1 FROM node_calendar_resources WHERE account_id=$1 AND connection_id=$2 AND calendar_id=$3 AND provider_id=$4 AND NOT tombstone)
 ON CONFLICT(tenant_id,account_id,connection_id,invitation_id,message_id) DO UPDATE SET calendar_id=excluded.calendar_id,provider_id=excluded.provider_id,uid=excluded.uid,organizer=excluded.organizer,attendee_address=excluded.attendee_address,recurrence_key=excluded.recurrence_key,native_recurrence_id=excluded.native_recurrence_id,sequence=excluded.sequence,stamp=excluded.stamp`,
		a.String(), string(match.Connection), string(match.Calendar), match.ProviderID, v.MessageID, string(v.ID), v.UID, match.Identity.Organizer, strings.ToLower(v.AttendeeAddress), match.RecurrenceKey, native, v.Sequence, v.Stamp)
	return err
}

func (r *Repository) calendarResource(ctx context.Context, a identity.AccountID, connection calendar.ConnectionID, id calendar.CalendarID, provider string) (calendar.Resource, error) {
	resource := calendar.Resource{Account: a, Connection: connection, Calendar: id, ProviderID: provider}
	err := r.pool.QueryRow(ctx, `SELECT x.provider_kind,x.original_bytes,x.etag,x.schedule_tag,x.tombstone FROM node_calendar_resources x JOIN node_calendar_connections c ON c.account_id=x.account_id AND c.id=x.connection_id AND c.enabled
 WHERE x.account_id=$1 AND x.connection_id=$2 AND x.calendar_id=$3 AND x.provider_id=$4`, a.String(), string(connection), string(id), provider).Scan(&resource.Kind, &resource.Data, &resource.Revision, &resource.ScheduleTag, &resource.Deleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return resource, calendar.ErrNotFound
	}
	if err == nil && resource.Deleted {
		return resource, calendar.ErrNotFound
	}
	return resource, err
}

// UIDResources returns one calendar's stored resources that carry a UID.
func (r *Repository) UIDResources(ctx context.Context, a identity.AccountID, connection calendar.ConnectionID, id calendar.CalendarID, uid string) ([]calendar.Resource, error) {
	if a.IsZero() || uid == "" {
		return nil, calendar.ErrInvalid
	}
	rows, err := r.pool.Query(ctx, `SELECT DISTINCT x.provider_id,x.provider_kind,x.original_bytes,x.etag,x.schedule_tag,x.tombstone
 FROM node_calendar_uid_index i JOIN node_calendar_resources x ON x.account_id=i.account_id AND x.connection_id=i.connection_id AND x.calendar_id=i.calendar_id AND x.provider_id=i.provider_id AND NOT x.tombstone
 JOIN node_calendar_connections c ON c.account_id=i.account_id AND c.id=i.connection_id AND c.enabled
 WHERE i.account_id=$1 AND i.connection_id=$2 AND i.calendar_id=$3 AND i.uid=$4
 AND NOT EXISTS(SELECT 1 FROM node_calendar_operations o WHERE o.account_id=x.account_id AND o.connection_id=x.connection_id AND o.hidden_provider_id=x.provider_id AND o.calendar_state='confirmed' AND o.revision=x.etag)
 ORDER BY x.provider_id LIMIT 257`, a.String(), string(connection), string(id), uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []calendar.Resource{}
	for rows.Next() {
		resource := calendar.Resource{Account: a, Connection: connection, Calendar: id}
		if err := rows.Scan(&resource.ProviderID, &resource.Kind, &resource.Data, &resource.Revision, &resource.ScheduleTag, &resource.Deleted); err != nil {
			return nil, err
		}
		out = append(out, resource)
	}
	if len(out) > 256 {
		return nil, calendar.ErrConflict
	}
	return out, rows.Err()
}

// CalendarEventLinks returns the invitation links of one calendar with their
// mail thread, for present messages only.
func (r *Repository) CalendarEventLinks(ctx context.Context, a identity.AccountID, connection calendar.ConnectionID, id calendar.CalendarID) ([]calendar.EventLink, error) {
	rows, err := r.pool.Query(ctx, `SELECT l.provider_id,l.uid,l.recurrence_key,l.native_recurrence_id,m.thread_id,l.message_id,l.sequence::bigint,l.stamp
 FROM node_calendar_invitation_events l JOIN node_messages m ON m.account_id=l.account_id AND m.id=l.message_id
 WHERE l.account_id=$1 AND l.connection_id=$2 AND l.calendar_id=$3
 AND NOT EXISTS(SELECT 1 FROM node_tombstones t WHERE t.account_id=l.account_id AND t.message_id=l.message_id)
 ORDER BY l.provider_id,l.sequence DESC,l.stamp DESC,l.message_id DESC LIMIT 10001`, a.String(), string(connection), string(id))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []calendar.EventLink{}
	for rows.Next() {
		var link calendar.EventLink
		if err := rows.Scan(&link.ProviderID, &link.UID, &link.RecurrenceKey, &link.NativeRecurrenceID, &link.ThreadID, &link.MessageID, &link.Sequence, &link.Stamp); err != nil {
			return nil, err
		}
		out = append(out, link)
	}
	if len(out) > 10000 {
		out = out[:10000]
	}
	return out, rows.Err()
}
