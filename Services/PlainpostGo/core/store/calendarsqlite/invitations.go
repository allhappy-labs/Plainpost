package calendarsqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/storerules"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The port of internal/node/postgres/calendar_invitations.go and the invitation reads of calendar_operations.go.
// Where the Node joins its message tables (present in an active mailbox, not tombstoned), the device asks the Mail
// port, since mail is in the other file.

var (
	_ calendar.InvitationPartStore           = (*DB)(nil)
	_ calendar.InvitationDiscoveryStore      = (*DB)(nil)
	_ calendar.InvitationReconciliationStore = (*DB)(nil)
	_ calendar.ResponseInvitationStore       = (*DB)(nil)
	_ calendar.InvitationSettlementStore     = (*DB)(nil)
)

// errNoMail: an invitation read or write without the Mail port.
var errNoMail = errors.New("calendar store: no mail port")

// mailBatch is the most ids one Mail.Messages call carries.
const mailBatch = 500

// presentMessages asks the Mail port which of ids are present.
func (d *DB) presentMessages(ctx context.Context, a identity.AccountID, ids []string) (map[string]MailMessage, error) {
	out := map[string]MailMessage{}
	if len(ids) == 0 {
		return out, nil
	}
	if d.opts.Mail == nil {
		return nil, errNoMail
	}
	for _, batch := range chunks(ids, mailBatch) {
		found, err := d.opts.Mail.Messages(ctx, a, batch)
		if err != nil {
			return nil, err
		}
		for _, id := range batch {
			if m, ok := found[id]; ok {
				out[id] = m
			}
		}
	}
	return out, nil
}

// message is one present message, or mail.ErrNotFound (as the Node's ReadMessage answers).
func (d *DB) message(ctx context.Context, a identity.AccountID, id string) (MailMessage, error) {
	if a.IsZero() || id == "" {
		return MailMessage{}, calendar.ErrInvalid
	}
	present, err := d.presentMessages(ctx, a, []string{id})
	if err != nil {
		return MailMessage{}, err
	}
	m, ok := present[id]
	if !ok {
		return MailMessage{}, mail.ErrNotFound
	}
	return m, nil
}

func persistParts(ctx context.Context, tx *sql.Tx, a identity.AccountID, id string, parts []mail.CalendarPart) error {
	for _, p := range parts {
		var payload any
		if p.Bytes != nil {
			payload = p.Bytes
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_mail_parts(account_id,message_id,path,method,content_type,payload) VALUES(?,?,?,?,?,?)
 ON CONFLICT(account_id,message_id,path) DO UPDATE SET method=excluded.method,content_type=excluded.content_type,payload=CASE WHEN calendar_mail_parts.method=excluded.method AND calendar_mail_parts.content_type=excluded.content_type THEN COALESCE(excluded.payload,calendar_mail_parts.payload) ELSE excluded.payload END`,
			a.String(), id, p.Path, p.Method, p.ContentType, payload); err != nil {
			return err
		}
	}
	return nil
}

func partsValid(parts []mail.CalendarPart) bool {
	if len(parts) > 256 {
		return false
	}
	total := 0
	for _, p := range parts {
		total += len(p.Bytes)
		if p.Path == "" || len(p.Path) > 512 || len(p.ContentType) > 4096 || len(p.Method) > 32 || total > 2<<20 {
			return false
		}
	}
	return true
}

// SaveInvitationParts stores a present message's calendar part descriptors (and fetched payloads). On the device the
// import hook (P7-i1) calls it with what the sync found; the Node stores them with the message.
func (d *DB) SaveInvitationParts(ctx context.Context, a identity.AccountID, id string, parts []mail.CalendarPart) error {
	if _, err := d.message(ctx, a, id); err != nil {
		return err
	}
	if !partsValid(parts) {
		return calendar.ErrInvalid
	}
	return d.update(ctx, func(tx *sql.Tx) error { return persistParts(ctx, tx, a, id, parts) })
}

// DescribedMessage is one message a device sync imported, with the calendar leaves it classified (none included) and
// the payloads it fetched on the sync's connection.
type DescribedMessage struct {
	ID    string
	Parts []mail.CalendarPart
}

// DescribeMessages is the device import's calendar-parts hook (P7-i1; the Node stores them with the message,
// internal/node/postgres/repository.go): for each present message, its leaves and the "described" marker in one
// transaction, so an invitation read never discovers it again. An absent message (erased meanwhile) and one whose
// leaves break the bounds are left out: the latter is discovered on demand, which answers it invalid. It answers the
// IDs it described.
func (d *DB) DescribeMessages(ctx context.Context, a identity.AccountID, messages []DescribedMessage) ([]string, error) {
	if a.IsZero() {
		return nil, calendar.ErrInvalid
	}
	ids := make([]string, 0, len(messages))
	for _, m := range messages {
		if m.ID == "" || len(m.ID) > 512 {
			return nil, calendar.ErrInvalid
		}
		ids = append(ids, m.ID)
	}
	present, err := d.presentMessages(ctx, a, ids)
	if err != nil {
		return nil, err
	}
	var described []string
	err = d.update(ctx, func(tx *sql.Tx) error {
		described = described[:0]
		for _, m := range messages {
			if _, ok := present[m.ID]; !ok || !partsValid(m.Parts) {
				continue
			}
			if err := persistParts(ctx, tx, a, m.ID, m.Parts); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_mail_discovery(account_id,message_id,state) VALUES(?,?,'described') ON CONFLICT DO NOTHING`, a.String(), m.ID); err != nil {
				return err
			}
			described = append(described, m.ID)
		}
		return nil
	})
	return described, err
}

// InvitationDiscovery reads the per-message discovery marker. A message with no marker predates calendar
// descriptor capture.
func (d *DB) InvitationDiscovery(ctx context.Context, a identity.AccountID, id string) (calendar.InvitationDiscovery, error) {
	var out calendar.InvitationDiscovery
	var attempted sql.NullInt64
	err := d.db.QueryRowContext(ctx, "SELECT state,attempts,attempted_at FROM calendar_mail_discovery WHERE account_id=? AND message_id=?", a.String(), id).Scan(&out.State, &out.Attempts, &attempted)
	if errors.Is(err, sql.ErrNoRows) {
		return calendar.InvitationDiscovery{}, nil
	}
	if attempted.Valid {
		out.AttemptedAt = fromNanos(attempted.Int64)
	}
	return out, err
}

// RecordInvitationAttempt durably counts provider work before it starts (a message that isn't present records
// nothing).
func (d *DB) RecordInvitationAttempt(ctx context.Context, a identity.AccountID, id string) error {
	if _, err := d.message(ctx, a, id); err != nil {
		if errors.Is(err, mail.ErrNotFound) {
			return nil
		}
		return err
	}
	now := nanos(d.now())
	return d.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO calendar_mail_discovery(account_id,message_id,state,attempts,attempted_at) VALUES(?1,?2,'attempted',1,?3)
 ON CONFLICT(account_id,message_id) DO UPDATE SET attempts=MIN(calendar_mail_discovery.attempts+1,32),attempted_at=?3`, a.String(), id, now)
		return err
	})
}

// RecordInvitationDiscovered stores discovered descriptors, including an empty result, and settles the marker in the
// same transaction.
func (d *DB) RecordInvitationDiscovered(ctx context.Context, a identity.AccountID, id string, parts []mail.CalendarPart) error {
	if _, err := d.message(ctx, a, id); err != nil {
		return err
	}
	if len(parts) > 256 {
		return calendar.ErrInvalid
	}
	return d.update(ctx, func(tx *sql.Tx) error {
		if err := persistParts(ctx, tx, a, id, parts); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO calendar_mail_discovery(account_id,message_id,state) VALUES(?,?,'discovered')
 ON CONFLICT(account_id,message_id) DO UPDATE SET state='discovered'`, a.String(), id)
		return err
	})
}

func (d *DB) InvitationParts(ctx context.Context, a identity.AccountID, id string) ([]mail.CalendarPart, provider.ProviderMessageRef, error) {
	m, err := d.message(ctx, a, id)
	if err != nil {
		return nil, provider.ProviderMessageRef{}, err
	}
	rows, err := d.db.QueryContext(ctx, `SELECT path,method,content_type,payload FROM calendar_mail_parts WHERE account_id=? AND message_id=? ORDER BY path LIMIT 257`, a.String(), id)
	if err != nil {
		return nil, m.Ref, err
	}
	defer rows.Close()
	parts := []mail.CalendarPart{}
	for rows.Next() {
		var p mail.CalendarPart
		if err := rows.Scan(&p.Path, &p.Method, &p.ContentType, &p.Bytes); err != nil {
			return nil, m.Ref, err
		}
		parts = append(parts, p)
	}
	if len(parts) > 256 {
		return nil, m.Ref, calendar.ErrInvalid
	}
	return parts, m.Ref, rows.Err()
}

// InvitationMessageIdentity is the provenance of a present message (calendar.InvitationService.MessageIdentity).
// There is no authenticated DKIM/DMARC verdict: From alone never promotes a claimed organizer.
func (d *DB) InvitationMessageIdentity(ctx context.Context, a identity.AccountID, id string) (calendar.MessageProvenance, error) {
	m, err := d.message(ctx, a, id)
	if err != nil {
		return calendar.MessageProvenance{}, err
	}
	p := calendar.MessageProvenance{}
	if len(m.From) == 1 {
		p.From = m.From[0]
	}
	p.Recipients = append(p.Recipients, m.Recipients...)
	aliases, err := d.opts.Mail.VerifiedAliases(ctx, a)
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return p, err
	}
	for _, alias := range aliases {
		if alias != "" {
			p.VerifiedAliases = append(p.VerifiedAliases, alias)
		}
	}
	return p, nil
}

func (d *DB) UpsertInvitations(ctx context.Context, a identity.AccountID, id string, incoming []calendar.Invitation) error {
	if a.IsZero() || id == "" || len(incoming) > 256 {
		return calendar.ErrInvalid
	}
	return d.update(ctx, func(tx *sql.Tx) error {
		uids := []string{}
		for _, v := range incoming {
			if v.MessageID != id || v.UID == "" || len(v.Payload) > 2<<20 {
				return calendar.ErrInvalid
			}
			uids = append(uids, v.UID)
		}
		existing := []calendar.Invitation{}
		if len(uids) > 0 {
			rows, err := tx.QueryContext(ctx, "SELECT invitation FROM calendar_invitations WHERE account_id=? AND uid IN ("+placeholders(len(uids))+") ORDER BY message_id,invitation_id LIMIT 4097", append([]any{a.String()}, stringArgs(uids)...)...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var b []byte
				if err := rows.Scan(&b); err != nil {
					rows.Close()
					return err
				}
				v, err := storerules.DecodeInvitation(b)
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
		}
		if len(existing) > 4096 {
			return calendar.ErrInvalid
		}
		for _, v := range calendar.MergeInvitations(existing, incoming) {
			if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_invitations(account_id,message_id,invitation_id,uid,invitation) VALUES(?,?,?,?,?) ON CONFLICT(account_id,message_id,invitation_id) DO UPDATE SET invitation=excluded.invitation`,
				a.String(), v.MessageID, string(v.ID), v.UID, storerules.EncodeInvitation(v)); err != nil {
				return err
			}
		}
		for _, v := range incoming {
			if v.ID == "" {
				return calendar.ErrInvalid
			}
			// Reconciliation only applies trusted organizer updates to a linked copy. Work that can never be
			// reconciled is not queued, so it can never turn response eligibility into review.
			if !calendar.ReconcilableInvitation(v) {
				continue
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO calendar_invitation_jobs(account_id,message_id,invitation_id) VALUES(?,?,?) ON CONFLICT DO NOTHING", a.String(), id, string(v.ID)); err != nil {
				return err
			}
		}
		return nil
	})
}

// Invitations reads the invitations of present messages.
func (d *DB) Invitations(ctx context.Context, a identity.AccountID, ids []string) ([]calendar.Invitation, error) {
	if a.IsZero() || len(ids) == 0 || len(ids) > 200 {
		return nil, calendar.ErrInvalid
	}
	for _, id := range ids {
		if id == "" || len(id) > 512 {
			return nil, calendar.ErrInvalid
		}
	}
	present, err := d.presentMessages(ctx, a, ids)
	if err != nil {
		return nil, err
	}
	var keep []string
	for _, id := range ids {
		if _, ok := present[id]; ok {
			keep = append(keep, id)
		}
	}
	out := []calendar.Invitation{}
	if len(keep) == 0 {
		return out, nil
	}
	rows, err := d.db.QueryContext(ctx, invitationsQuery(len(keep)), append([]any{a.String()}, stringArgs(keep)...)...)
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
		v, err := storerules.DecodeInvitation(b)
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

func invitationsQuery(n int) string {
	return `SELECT i.invitation,COALESCE(j.state,'pending') FROM calendar_invitations i LEFT JOIN calendar_invitation_jobs j ON j.account_id=i.account_id AND j.invitation_id=i.invitation_id
 WHERE i.account_id=? AND i.message_id IN (` + placeholders(n) + `) ORDER BY i.message_id,i.invitation_id LIMIT 257`
}

// responseInvitationQuery reads every copy of one invitation ID.
const responseInvitationQuery = `SELECT i.message_id,i.invitation,COALESCE(j.state,'pending') FROM calendar_invitations i LEFT JOIN calendar_invitation_jobs j ON j.account_id=i.account_id AND j.invitation_id=i.invitation_id
 WHERE i.account_id=? AND i.invitation_id=? ORDER BY i.message_id LIMIT 4097`

// ResponseInvitation resolves private invitation evidence by account and opaque ID with the same public derivation
// as Invitations: a present message copy, and no uncertain or review reconciliation job.
func (d *DB) ResponseInvitation(ctx context.Context, a identity.AccountID, id calendar.InvitationID) (calendar.Invitation, error) {
	if a.IsZero() || id == "" || len(id) > 512 {
		return calendar.Invitation{}, calendar.ErrInvalid
	}
	rows, err := d.db.QueryContext(ctx, responseInvitationQuery, a.String(), string(id))
	if err != nil {
		return calendar.Invitation{}, err
	}
	type copyRow struct {
		message string
		value   calendar.Invitation
	}
	var copies []copyRow
	var ids []string
	for rows.Next() {
		var message, workState string
		var b []byte
		if err := rows.Scan(&message, &b, &workState); err != nil {
			rows.Close()
			return calendar.Invitation{}, err
		}
		v, err := storerules.DecodeInvitation(b)
		if err != nil {
			rows.Close()
			return calendar.Invitation{}, err
		}
		copies = append(copies, copyRow{message, storerules.InvitationWorkState(v, workState)})
		ids = append(ids, message)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return calendar.Invitation{}, err
	}
	if len(copies) > 4096 {
		return calendar.Invitation{}, calendar.ErrConflict
	}
	present, err := d.presentMessages(ctx, a, ids)
	if err != nil {
		return calendar.Invitation{}, err
	}
	var values []calendar.Invitation
	for _, c := range copies {
		if _, ok := present[c.message]; ok {
			values = append(values, c.value)
		}
	}
	out, ok, err := storerules.ResponseInvitationCopies(values)
	if err != nil {
		return calendar.Invitation{}, err
	}
	if !ok {
		return calendar.Invitation{}, calendar.ErrNotFound
	}
	return out, nil
}

func (d *DB) PendingInvitationJobs(ctx context.Context, a identity.AccountID) ([]calendar.Invitation, error) {
	if d == nil || a.IsZero() {
		return nil, calendar.ErrInvalid
	}
	rows, err := d.db.QueryContext(ctx, pendingJobsQuery, a.String())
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
		v, err := storerules.DecodeInvitation(b)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ClaimInvitationJob returns the current semantic state under the same serialization as ingestion; the claim moves
// the job to uncertain in the same transaction, so the public read shows it.
func (d *DB) ClaimInvitationJob(ctx context.Context, a identity.AccountID, id string) (calendar.Invitation, bool, error) {
	var v calendar.Invitation
	claimed := false
	err := d.update(ctx, func(tx *sql.Tx) error {
		var b []byte
		err := tx.QueryRowContext(ctx, `SELECT i.invitation FROM calendar_invitation_jobs j JOIN calendar_invitations i ON i.account_id=j.account_id AND i.message_id=j.message_id AND i.invitation_id=j.invitation_id
 WHERE j.account_id=? AND j.invitation_id=? AND j.state='pending'`, a.String(), id).Scan(&b)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if v, err = storerules.DecodeInvitation(b); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE calendar_invitation_jobs SET state='uncertain' WHERE account_id=? AND invitation_id=?", a.String(), id); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	return v, claimed, err
}

func (d *DB) FinishInvitationJob(ctx context.Context, a identity.AccountID, id, state string, result *calendar.InvitationResult) error {
	switch state {
	case "done":
	case "review", "skipped", "pending":
		// Only a written result is applied; skipped/review never change the resource, and pending returns
		// proven-undispatched work for retry.
		if result != nil {
			return calendar.ErrInvalid
		}
	default:
		return calendar.ErrInvalid
	}
	return d.update(ctx, func(tx *sql.Tx) error {
		var current string
		err := tx.QueryRowContext(ctx, "SELECT state FROM calendar_invitation_jobs WHERE account_id=? AND invitation_id=?", a.String(), id).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return calendar.ErrNotFound
		}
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
			if err := lockConnection(ctx, tx, a, target.Connection.ID, target.Connection.Generation); err != nil {
				return err
			}
			// The span follows the bytes (as PublishProjection's upsert keeps it): an applied update that moves the
			// meeting is selected by its new window, not its old one.
			spanStart, spanEnd := storerules.ResourceSpan(next)
			updated, err := tx.ExecContext(ctx, `UPDATE calendar_resources SET original_bytes=?,etag=?,schedule_tag=?,span_start=?,span_end=? WHERE account_id=? AND connection_id=? AND calendar_id=? AND provider_id=? AND etag=? AND NOT tombstone`,
				nonNilBytes(next.Data), next.Revision, next.ScheduleTag, spanStart, spanEnd, a.String(), string(next.Connection), string(next.Calendar), next.ProviderID, target.Resource.Revision)
			if err != nil {
				return err
			}
			if rowsAffected(updated) != 1 {
				return calendar.ErrConflict
			}
			if err := indexResource(ctx, tx, a, next); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "UPDATE calendar_invitation_jobs SET state=? WHERE account_id=? AND invitation_id=? AND state='uncertain'", state, a.String(), id)
		return err
	})
}

// InvitationTarget: only a durable invitation-to-event link grants a reconciliation target. A matching UID
// discovered in a new unsolicited message cannot create a resource.
func (d *DB) InvitationTarget(ctx context.Context, a identity.AccountID, v calendar.Invitation) (calendar.InvitationTarget, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT DISTINCT l.connection_id,l.calendar_id,l.provider_id FROM calendar_invitation_events l
 JOIN calendar_connections c ON c.account_id=l.account_id AND c.id=l.connection_id AND c.enabled
 WHERE l.account_id=? AND l.uid=? AND l.organizer=? AND l.attendee_address=? AND (l.recurrence_key=? OR l.recurrence_key='')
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
		// An attendee REPLY applies to the organizer's own stored event: resolve it through the UID index on
		// connections that act as that organizer.
		conns, err := d.Connections(ctx, a)
		if err != nil {
			return calendar.InvitationTarget{}, err
		}
		for _, c := range conns {
			if !c.Enabled || !strings.EqualFold(c.AttendeeAddress, v.Organizer) {
				continue
			}
			match, err := d.ResolveInvitation(ctx, a, c.ID, v)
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
	conns, err := d.Connections(ctx, a)
	if err != nil {
		return out, err
	}
	for _, c := range conns {
		if c.ID == found[0].connection {
			out.Connection = c
		}
	}
	cols, err := d.Collections(ctx, a, []calendar.CalendarID{found[0].calendar})
	if err != nil || len(cols) != 1 {
		return out, calendar.ErrNotFound
	}
	out.Collection = cols[0]
	out.Resource, err = resource(ctx, d.db, a, found[0].connection, found[0].calendar, found[0].provider)
	return out, err
}

// pendingJobsQuery lists an account's pending reconciliation work.
const pendingJobsQuery = `SELECT i.invitation FROM calendar_invitation_jobs j INDEXED BY calendar_invitation_jobs_state CROSS JOIN calendar_invitations i ON i.account_id=j.account_id AND i.message_id=j.message_id AND i.invitation_id=j.invitation_id
 WHERE j.account_id=? AND j.state='pending' ORDER BY i.message_id,i.invitation_id LIMIT 256`

// InvitationIdentity is calendar.InvitationSettlementStore's: a fingerprint of the account's verified aliases, as
// InvitationMessageIdentity reads them (lower case, without mailto:, in order, once each).
func (d *DB) InvitationIdentity(ctx context.Context, a identity.AccountID) (string, error) {
	if d.opts.Mail == nil {
		return "", errNoMail
	}
	aliases, err := d.opts.Mail.VerifiedAliases(ctx, a)
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return "", err
	}
	var normal []string
	for _, alias := range aliases {
		if alias = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(alias), "mailto:")); alias != "" {
			normal = append(normal, alias)
		}
	}
	slices.Sort(normal)
	sum := sha256.Sum256([]byte(strings.Join(slices.Compact(normal), "\n")))
	return hex.EncodeToString(sum[:]), nil
}

// UnsettledInvitationMessages is calendar.InvitationSettlementStore's, in one read: of ids, the messages with stored
// calendar leaves that have one without its bytes, or whose last ingest was against another identity (or none).
// The answer is kept for a repeat of the same read while the store is unchanged (ReadVersion, read before the query:
// what the query saw is at least that version), so a thread's repeated invitation read stays one read (G5). The
// answer is shared: callers only read it.
func (d *DB) UnsettledInvitationMessages(ctx context.Context, a identity.AccountID, ids []string, current string) (map[string]bool, error) {
	version, versioned := d.ReadVersion()
	key := ""
	if versioned {
		key = a.String() + "\x00" + current + "\x00" + strconv.FormatUint(version, 10) + "\x00" + strings.Join(ids, "\x00")
		d.unsettledMu.Lock()
		memo, hit := d.unsettledMemo, d.unsettledKey == key
		d.unsettledMu.Unlock()
		if hit {
			return memo, nil
		}
	}
	out := map[string]bool{}
	for _, batch := range chunks(ids, mailBatch) {
		rows, err := d.db.QueryContext(ctx, `SELECT p.message_id FROM calendar_mail_parts p LEFT JOIN calendar_invitation_ingests g ON g.account_id=p.account_id AND g.message_id=p.message_id
 WHERE p.account_id=? AND p.message_id IN (`+placeholders(len(batch))+`) GROUP BY p.message_id HAVING max(p.payload IS NULL) OR coalesce(max(g.identity),'')<>?`,
			append(append([]any{a.String()}, stringArgs(batch)...), current)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	if versioned {
		d.unsettledMu.Lock()
		d.unsettledKey, d.unsettledMemo = key, out
		d.unsettledMu.Unlock()
	}
	return out, nil
}

// RecordInvitationIngest is calendar.InvitationSettlementStore's.
func (d *DB) RecordInvitationIngest(ctx context.Context, a identity.AccountID, id, identity string) error {
	if a.IsZero() || id == "" || len(id) > 512 {
		return calendar.ErrInvalid
	}
	return d.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO calendar_invitation_ingests(account_id,message_id,identity) VALUES(?,?,?) ON CONFLICT(account_id,message_id) DO UPDATE SET identity=excluded.identity`, a.String(), id, identity)
		return err
	})
}
