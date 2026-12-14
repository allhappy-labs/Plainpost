package sqlite

import (
	"context"
	"strings"
)

// The device calendar's view of this file (phase 7 plan, decision 6; P7-e1): core-calendar.sqlite keeps no
// cross-file keys, so what its invitation reads need of a message (present, its mailbox coordinates, thread and
// addresses) comes from here, through calendarsqlite.Mail. Read-only.

// CalendarMailMessage is one present message's membership: one row per mailbox it is in.
type CalendarMailMessage struct {
	MessageID   string
	ThreadID    string
	MailboxPath string
	UIDValidity int64
	UID         int64
	From        string
	To, Cc, Bcc string
}

// CalendarMailMessages answers the memberships of the account's present (not deleted) messages among ids, ordered
// by message, mailbox, UID validity and UID. An absent id has no row.
func (d *DB) CalendarMailMessages(ctx context.Context, accountID string, ids []string) ([]CalendarMailMessage, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := []any{accountID}
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := d.query(ctx, `SELECT m.id, COALESCE(m.thread_id, ''), mm.mailbox_path, mm.uid_validity, mm.uid, m.from_email,
            m.to_emails, m.cc_emails, m.bcc_emails
        FROM messages m JOIN mailbox_messages mm ON mm.message_id = m.id AND mm.account_id = m.account_id
        WHERE m.account_id = ? AND `+liveRow("m")+` AND m.id IN (?`+strings.Repeat(",?", len(ids)-1)+`)
        ORDER BY m.id, mm.mailbox_path, mm.uid_validity, mm.uid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CalendarMailMessage
	for rows.Next() {
		var m CalendarMailMessage
		if err := rows.Scan(&m.MessageID, &m.ThreadID, &m.MailboxPath, &m.UIDValidity, &m.UID, &m.From, &m.To, &m.Cc, &m.Bcc); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
