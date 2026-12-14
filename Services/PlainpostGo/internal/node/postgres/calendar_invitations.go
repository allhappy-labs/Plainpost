package postgres

import (
	"context"
	"errors"
	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/storerules"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
	"strings"
	"time"
)

func persistCalendarParts(ctx context.Context, tx pgx.Tx, a identity.AccountID, id string, parts []mail.CalendarPart) error {
	for _, p := range parts {
		if _, err := tx.Exec(ctx, `INSERT INTO node_mail_calendar_parts(account_id,message_id,path,method,content_type,payload) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(tenant_id,account_id,message_id,path) DO UPDATE SET method=excluded.method,content_type=excluded.content_type,payload=CASE WHEN node_mail_calendar_parts.method=excluded.method AND node_mail_calendar_parts.content_type=excluded.content_type THEN COALESCE(excluded.payload,node_mail_calendar_parts.payload) ELSE excluded.payload END`, a.String(), id, p.Path, p.Method, p.ContentType, p.Bytes); err != nil {
			return err
		}
	}
	return nil
}
func (r *Repository) SaveInvitationParts(ctx context.Context, a identity.AccountID, id string, parts []mail.CalendarPart) error {
	if _, err := r.ReadMessage(ctx, a, mail.MessageID(id)); err != nil {
		return err
	}
	if len(parts) > 256 {
		return calendar.ErrInvalid
	}
	total := 0
	for _, p := range parts {
		total += len(p.Bytes)
		if p.Path == "" || len(p.Path) > 512 || len(p.ContentType) > 4096 || len(p.Method) > 32 || total > 2<<20 {
			return calendar.ErrInvalid
		}
	}
	return r.transact(ctx, func(tx pgx.Tx) error { return persistCalendarParts(ctx, tx, a, id, parts) })
}

var _ calendar.InvitationDiscoveryStore = (*Repository)(nil)

// InvitationDiscovery reads the per-message discovery marker. A message with no
// marker predates calendar descriptor capture.
func (r *Repository) InvitationDiscovery(ctx context.Context, a identity.AccountID, id string) (calendar.InvitationDiscovery, error) {
	var out calendar.InvitationDiscovery
	var attempted *time.Time
	err := r.pool.QueryRow(ctx, "SELECT state,attempts,attempted_at FROM node_mail_calendar_discovery WHERE account_id=$1 AND message_id=$2", a.String(), id).Scan(&out.State, &out.Attempts, &attempted)
	if errors.Is(err, pgx.ErrNoRows) {
		return calendar.InvitationDiscovery{}, nil
	}
	if attempted != nil {
		out.AttemptedAt = *attempted
	}
	return out, err
}

// RecordInvitationAttempt durably counts provider work before it starts.
func (r *Repository) RecordInvitationAttempt(ctx context.Context, a identity.AccountID, id string) error {
	_, err := r.pool.Exec(ctx, `INSERT INTO node_mail_calendar_discovery(account_id,message_id,state,attempts,attempted_at)
 SELECT $1,$2,'attempted',1,clock_timestamp() WHERE EXISTS(SELECT 1 FROM node_messages WHERE account_id=$1 AND id=$2)
 ON CONFLICT(tenant_id,account_id,message_id) DO UPDATE SET attempts=LEAST(node_mail_calendar_discovery.attempts+1,32),attempted_at=clock_timestamp()`, a.String(), id)
	return err
}

// RecordInvitationDiscovered stores discovered descriptors, including an empty
// result, and settles the marker in the same transaction.
func (r *Repository) RecordInvitationDiscovered(ctx context.Context, a identity.AccountID, id string, parts []mail.CalendarPart) error {
	if _, err := r.ReadMessage(ctx, a, mail.MessageID(id)); err != nil {
		return err
	}
	if len(parts) > 256 {
		return calendar.ErrInvalid
	}
	return r.transact(ctx, func(tx pgx.Tx) error {
		if err := persistCalendarParts(ctx, tx, a, id, parts); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO node_mail_calendar_discovery(account_id,message_id,state) VALUES($1,$2,'discovered')
 ON CONFLICT(tenant_id,account_id,message_id) DO UPDATE SET state='discovered'`, a.String(), id)
		return err
	})
}

func (r *Repository) InvitationParts(ctx context.Context, a identity.AccountID, id string) ([]mail.CalendarPart, provider.ProviderMessageRef, error) {
	if _, err := r.ReadMessage(ctx, a, mail.MessageID(id)); err != nil {
		return nil, provider.ProviderMessageRef{}, err
	}
	var ref provider.ProviderMessageRef
	var logical []byte
	err := r.pool.QueryRow(ctx, `SELECT m.logical_mailbox,m.provider_mailbox_id,m.epoch,m.raw_id FROM node_memberships m JOIN node_provider_mailboxes p ON p.account_id=m.account_id AND p.logical_mailbox=m.logical_mailbox AND p.provider_mailbox_id=m.provider_mailbox_id AND p.epoch=m.epoch AND p.active WHERE m.account_id=$1 AND m.message_id=$2 ORDER BY m.logical_mailbox,m.provider_mailbox_id LIMIT 1`, a.String(), id).Scan(&logical, &ref.Mailbox.Provider.ID, &ref.Mailbox.Provider.Epoch, &ref.RawID)
	if err != nil {
		return nil, ref, calendar.ErrNotFound
	}
	ref.Mailbox.Logical, err = identity.NewLogicalMailboxID(logical)
	if err != nil {
		return nil, ref, err
	}
	rows, err := r.pool.Query(ctx, `SELECT path,method,content_type,payload FROM node_mail_calendar_parts WHERE account_id=$1 AND message_id=$2 ORDER BY path LIMIT 257`, a.String(), id)
	if err != nil {
		return nil, ref, err
	}
	defer rows.Close()
	parts := []mail.CalendarPart{}
	for rows.Next() {
		var p mail.CalendarPart
		if err := rows.Scan(&p.Path, &p.Method, &p.ContentType, &p.Bytes); err != nil {
			return nil, ref, err
		}
		parts = append(parts, p)
	}
	if len(parts) > 256 {
		return nil, ref, calendar.ErrInvalid
	}
	return parts, ref, rows.Err()
}
func (r *Repository) InvitationMessageIdentity(ctx context.Context, a identity.AccountID, id string) (calendar.MessageProvenance, error) {
	m, err := r.ReadMessage(ctx, a, mail.MessageID(id))
	if err != nil {
		return calendar.MessageProvenance{}, err
	}
	p := calendar.MessageProvenance{}
	if len(m.From) == 1 {
		p.From = m.From[0].Mailbox
	}
	for _, group := range [][]mail.Address{m.To, m.CC, m.BCC} {
		for _, address := range group {
			p.Recipients = append(p.Recipients, address.Mailbox)
		}
	}
	assignments, err := r.LoadMailboxAssignments(ctx, a)
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return p, err
	}
	for _, row := range assignments {
		if row.ProviderIdentity != "" {
			p.VerifiedAliases = append(p.VerifiedAliases, row.ProviderIdentity)
		}
	}
	// Current mail storage has no authenticated DKIM/DMARC verdict. From alone
	// must never promote a claimed organizer to authenticated provenance.
	return p, nil
}
func (r *Repository) UpsertInvitations(ctx context.Context, a identity.AccountID, id string, incoming []calendar.Invitation) error {
	if a.IsZero() || id == "" || len(incoming) > 256 {
		return calendar.ErrInvalid
	}
	return r.transact(ctx, func(tx pgx.Tx) error {
		// Serialize semantic updates even when they arrive through different messages.
		var account string
		if err := tx.QueryRow(ctx, "SELECT id::text FROM node_accounts WHERE id=$1 FOR UPDATE", a.String()).Scan(&account); err != nil {
			return err
		}
		uids := []string{}
		for _, v := range incoming {
			if v.MessageID != id || v.UID == "" || len(v.Payload) > 2<<20 {
				return calendar.ErrInvalid
			}
			uids = append(uids, v.UID)
		}
		rows, err := tx.Query(ctx, "SELECT invitation FROM node_calendar_invitations WHERE account_id=$1 AND uid=ANY($2) ORDER BY message_id,invitation_id LIMIT 4097", a.String(), uids)
		if err != nil {
			return err
		}
		existing := []calendar.Invitation{}
		for rows.Next() {
			var b []byte
			if err := rows.Scan(&b); err != nil {
				rows.Close()
				return err
			}
			v, err := invitationValue(b)
			if err != nil {
				rows.Close()
				return err
			}
			existing = append(existing, v)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(existing) > 4096 {
			return calendar.ErrInvalid
		}
		for _, v := range calendar.MergeInvitations(existing, incoming) {
			if _, err := tx.Exec(ctx, `INSERT INTO node_calendar_invitations(account_id,message_id,invitation_id,uid,invitation) VALUES($1,$2,$3,$4,$5) ON CONFLICT(tenant_id,account_id,message_id,invitation_id) DO UPDATE SET invitation=excluded.invitation`, a.String(), v.MessageID, string(v.ID), v.UID, invitationBytes(v)); err != nil {
				return err
			}
		}
		for _, v := range incoming {
			if v.ID == "" {
				return calendar.ErrInvalid
			}
			// Reconciliation only applies trusted organizer updates to a linked copy.
			// Work that can never be reconciled is not queued, so it can never turn
			// response eligibility into review.
			if !calendar.ReconcilableInvitation(v) {
				continue
			}
			if _, err := tx.Exec(ctx, "INSERT INTO node_calendar_invitation_jobs(account_id,message_id,invitation_id) VALUES($1,$2,$3) ON CONFLICT DO NOTHING", a.String(), id, string(v.ID)); err != nil {
				return err
			}
		}
		return nil
	})
}
func (r *Repository) Invitations(ctx context.Context, a identity.AccountID, ids []string) ([]calendar.Invitation, error) {
	out := []calendar.Invitation{}
	if a.IsZero() || len(ids) == 0 || len(ids) > 200 {
		return nil, calendar.ErrInvalid
	}
	for _, id := range ids {
		if id == "" || len(id) > 512 {
			return nil, calendar.ErrInvalid
		}
	}
	rows, err := r.pool.Query(ctx, `SELECT i.invitation,COALESCE(j.state,'pending') FROM node_calendar_invitations i LEFT JOIN node_calendar_invitation_jobs j ON j.account_id=i.account_id AND j.invitation_id=i.invitation_id WHERE i.account_id=$1 AND i.message_id=ANY($2) AND EXISTS(SELECT 1 FROM node_memberships m JOIN node_provider_mailboxes p ON p.account_id=m.account_id AND p.logical_mailbox=m.logical_mailbox AND p.provider_mailbox_id=m.provider_mailbox_id AND p.epoch=m.epoch AND p.active WHERE m.account_id=i.account_id AND m.message_id=i.message_id) AND NOT EXISTS(SELECT 1 FROM node_tombstones t WHERE t.account_id=i.account_id AND t.message_id=i.message_id) ORDER BY i.message_id,i.invitation_id LIMIT 257`, a.String(), ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		var workState string
		if err := rows.Scan(&b, &workState); err != nil {
			return nil, err
		}
		v, err := invitationValue(b)
		if err != nil {
			return nil, err
		}
		out = append(out, storerules.InvitationWorkState(v, workState))
	}
	if len(out) > 256 {
		return nil, calendar.ErrInvalid
	}
	return out, rows.Err()
}

var _ calendar.InvitationStore = (*Repository)(nil)

func (r *Repository) PendingInvitationJobs(ctx context.Context, a identity.AccountID) ([]calendar.Invitation, error) {
	if r == nil || r.pool == nil || a.IsZero() {
		return nil, calendar.ErrInvalid
	}
	rows, err := r.pool.Query(ctx, `SELECT i.invitation FROM node_calendar_invitations i JOIN node_calendar_invitation_jobs j ON j.account_id=i.account_id AND j.message_id=i.message_id AND j.invitation_id=i.invitation_id WHERE j.account_id=$1 AND j.state='pending' ORDER BY i.message_id,i.invitation_id LIMIT 256`, a.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []calendar.Invitation{}
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		v, err := invitationValue(b)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Claim returns the current semantic state under the same account serialization
// as ingestion. The public read joins work state, so uncertainty is visible in
// the same transaction that removes this revision from retryable work.
func (r *Repository) ClaimInvitationJob(ctx context.Context, a identity.AccountID, id string) (calendar.Invitation, bool, error) {
	var v calendar.Invitation
	claimed := false
	err := r.transact(ctx, func(tx pgx.Tx) error {
		var account string
		if err := tx.QueryRow(ctx, "SELECT id::text FROM node_accounts WHERE id=$1 FOR UPDATE", a.String()).Scan(&account); err != nil {
			return err
		}
		var b []byte
		err := tx.QueryRow(ctx, `SELECT i.invitation FROM node_calendar_invitation_jobs j JOIN node_calendar_invitations i ON i.account_id=j.account_id AND i.message_id=j.message_id AND i.invitation_id=j.invitation_id WHERE j.account_id=$1 AND j.invitation_id=$2 AND j.state='pending' FOR UPDATE OF j`, a.String(), id).Scan(&b)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		v, err = invitationValue(b)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, "UPDATE node_calendar_invitation_jobs SET state='uncertain' WHERE account_id=$1 AND invitation_id=$2", a.String(), id); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	return v, claimed, err
}
func (r *Repository) FinishInvitationJob(ctx context.Context, a identity.AccountID, id, state string, result *calendar.InvitationResult) error {
	switch state {
	case "done":
	case "review", "skipped", "pending":
		// Only a written result is applied; skipped/review never change the
		// resource, and pending returns proven-undispatched work for retry.
		if result != nil {
			return calendar.ErrInvalid
		}
	default:
		return calendar.ErrInvalid
	}
	return r.transact(ctx, func(tx pgx.Tx) error {
		var current string
		err := tx.QueryRow(ctx, "SELECT state FROM node_calendar_invitation_jobs WHERE account_id=$1 AND invitation_id=$2 FOR UPDATE", a.String(), id).Scan(&current)
		if err != nil {
			return err
		}
		if current != "uncertain" {
			return calendar.ErrConflict
		}
		if result != nil {
			target, next := result.Target, result.Resource
			if target.Connection.Account != a || next.Account != a || next.Connection != target.Connection.ID || next.Calendar != target.Collection.ID || next.ProviderID != target.Resource.ProviderID || next.Kind != target.Connection.Kind || next.Revision == "" || next.Deleted || len(next.Data) > 2<<20 {
				return calendar.ErrInvalid
			}
			if err := lockCalendarConnection(ctx, tx, a, target.Connection.ID, target.Connection.Generation); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `UPDATE node_calendar_resources SET original_bytes=$6,etag=$7,schedule_tag=$8 WHERE account_id=$1 AND connection_id=$2 AND calendar_id=$3 AND provider_id=$4 AND etag=$5 AND NOT tombstone`, a.String(), string(next.Connection), string(next.Calendar), next.ProviderID, target.Resource.Revision, next.Data, next.Revision, next.ScheduleTag)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return calendar.ErrConflict
			}
			if err := indexCalendarResource(ctx, tx, a, next); err != nil {
				return err
			}
			// Window reads project from these authoritative bytes. Direct event reads
			// reject stale cached ETags until that bounded projection is refreshed.
		}
		_, err = tx.Exec(ctx, "UPDATE node_calendar_invitation_jobs SET state=$3 WHERE account_id=$1 AND invitation_id=$2 AND state='uncertain'", a.String(), id, state)
		return err
	})
}

// Only a durable invitation-to-event link grants a reconciliation target. A
// matching UID discovered in a new unsolicited message cannot create a resource.
func (r *Repository) InvitationTarget(ctx context.Context, a identity.AccountID, v calendar.Invitation) (calendar.InvitationTarget, error) {
	rows, err := r.pool.Query(ctx, `SELECT DISTINCT l.connection_id::text,l.calendar_id,l.provider_id FROM node_calendar_invitation_events l
 JOIN node_calendar_connections c ON c.account_id=l.account_id AND c.id=l.connection_id AND c.enabled
 WHERE l.account_id=$1 AND l.uid=$2 AND l.organizer=$3 AND l.attendee_address=$4 AND (l.recurrence_key=$5 OR l.recurrence_key='')
 ORDER BY 1,2,3 LIMIT 3`, a.String(), v.UID, strings.ToLower(v.Organizer), strings.ToLower(v.AttendeeAddress), calendar.RecurrenceKey(v.RecurrenceID))
	if err != nil {
		return calendar.InvitationTarget{}, err
	}
	type coordinate struct {
		connection calendar.ConnectionID
		calendar   calendar.CalendarID
		provider   string
	}
	var found []coordinate
	for rows.Next() {
		var c coordinate
		if err := rows.Scan(&c.connection, &c.calendar, &c.provider); err != nil {
			rows.Close()
			return calendar.InvitationTarget{}, err
		}
		found = append(found, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return calendar.InvitationTarget{}, err
	}
	if len(found) == 0 && v.Method == "REPLY" && v.Trusted {
		// An attendee REPLY applies to the organizer's own stored event: resolve it
		// through the UID index on connections that act as that organizer.
		connections, err := r.Connections(ctx, a)
		if err != nil {
			return calendar.InvitationTarget{}, err
		}
		for _, c := range connections {
			if !c.Enabled || !strings.EqualFold(c.AttendeeAddress, v.Organizer) {
				continue
			}
			match, err := r.ResolveInvitation(ctx, a, c.ID, v)
			if errors.Is(err, calendar.ErrNotFound) {
				continue
			}
			if err != nil {
				return calendar.InvitationTarget{}, err
			}
			found = append(found, coordinate{connection: c.ID, calendar: match.Calendar, provider: match.ProviderID})
		}
	}
	if len(found) == 0 {
		return calendar.InvitationTarget{}, calendar.ErrNotFound
	}
	if len(found) > 1 {
		return calendar.InvitationTarget{}, calendar.ErrConflict
	}
	out := calendar.InvitationTarget{}
	connections, err := r.Connections(ctx, a)
	if err != nil {
		return out, err
	}
	for _, c := range connections {
		if c.ID == found[0].connection {
			out.Connection = c
		}
	}
	cols, err := r.Collections(ctx, a, []calendar.CalendarID{found[0].calendar})
	if err != nil || len(cols) != 1 {
		return out, calendar.ErrNotFound
	}
	out.Collection = cols[0]
	out.Resource, err = r.calendarResource(ctx, a, found[0].connection, found[0].calendar, found[0].provider)
	return out, err
}

// MessagesWithCalendarParts names which of ids, messages of account, have a
// calendar part recorded (at ingest, or by discovery for older mail). An
// unknown ID, another account's message and a message without one are all
// left out alike.
func (r *Repository) MessagesWithCalendarParts(ctx context.Context, a identity.AccountID, ids []mail.MessageID) (map[mail.MessageID]bool, error) {
	if r == nil || r.pool == nil || ctx == nil || a.IsZero() || len(ids) > maxCalendarMailIDs {
		return nil, mail.ErrConflict
	}
	result := map[mail.MessageID]bool{}
	if len(ids) == 0 {
		return result, nil
	}
	filter := make([]string, len(ids))
	for index, id := range ids {
		if err := id.Validate(); err != nil {
			return nil, mail.ErrConflict
		}
		filter[index] = string(id)
	}
	rows, err := r.pool.Query(ctx, `SELECT DISTINCT message_id FROM node_mail_calendar_parts WHERE account_id=$1 AND message_id=ANY($2)`, a.String(), filter)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, normalizeNodeError(err)
		}
		result[mail.MessageID(id)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	return result, nil
}

// maxCalendarMailIDs bounds one MessagesWithCalendarParts read: a delta page.
const maxCalendarMailIDs = 200
