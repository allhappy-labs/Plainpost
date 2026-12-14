package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// What an approval card shows beside the held record (security review of #71, S3): the targets' subjects and
// senders, a label action's label and a move's destination as its folder path. Read when the queue is listed, never
// kept on the record: a message that left the store drops out, a renamed label shows its name now.

// ApprovalTarget is one stored target of a held change as its card lists it. Subject and the sender are
// third-party text.
type ApprovalTarget struct {
	MessageID string
	AccountID string
	Subject   string
	FromName  *string
	FromEmail string
}

// ApprovalTargets are the stored messages among ids, in ids' order (an ID not stored is left out).
func (d *DB) ApprovalTargets(ctx context.Context, ids []string) ([]ApprovalTarget, error) {
	byID := map[string]ApprovalTarget{}
	err := d.readTx(ctx, func(q outboxQuerier) error {
		rows, err := q.QueryContext(ctx, `SELECT id, account_id, subject, from_display_name, from_email FROM messages
            WHERE id IN (SELECT value FROM json_each(?)) AND `+visible(""), jsonList(ids))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t ApprovalTarget
			var name sql.NullString
			if err := rows.Scan(&t.MessageID, &t.AccountID, &t.Subject, &name, &t.FromEmail); err != nil {
				return err
			}
			if name.Valid && strings.TrimSpace(name.String) != "" {
				n := name.String
				t.FromName = &n
			}
			byID[t.MessageID] = t
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("core store: approval targets: %w", err)
	}
	out := make([]ApprovalTarget, 0, len(byID))
	for _, id := range ids {
		if t, ok := byID[id]; ok {
			out = append(out, t)
			delete(byID, id)
		}
	}
	return out, nil
}

// LabelTitle is the label's title, nil when no label has the ID.
func (d *DB) LabelTitle(ctx context.Context, labelID string) (*string, error) {
	var title string
	err := d.readTx(ctx, func(q outboxQuerier) error {
		return q.QueryRowContext(ctx, `SELECT title FROM mail_labels WHERE id = ?`, labelID).Scan(&title)
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("core store: label title: %w", err)
	}
	return &title, nil
}

// MailboxPathComponents is path's folders, outermost first, split on the hierarchy delimiter of the first of
// accountIDs that has a cached mailbox at path: the delimiter is the character before the mailbox's name (its last
// component as the server's delimiter splits it, mailboxRows). A path no account has cached, or one whose name is the
// whole path, is one component: the path as it is (never split on a guessed delimiter, so "v1.2 notes" stays whole).
func (d *DB) MailboxPathComponents(ctx context.Context, accountIDs []string, path string) ([]string, error) {
	var name string
	err := d.readTx(ctx, func(q outboxQuerier) error {
		return q.QueryRowContext(ctx, `SELECT m.name FROM mailboxes m JOIN json_each(?) a ON a.value = m.account_id
            WHERE m.path = ? ORDER BY a.key LIMIT 1`, jsonList(accountIDs), path).Scan(&name)
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return []string{path}, nil
	case err != nil:
		return nil, fmt.Errorf("core store: mailbox path: %w", err)
	}
	return splitMailboxPath(path, name), nil
}

// splitMailboxPath splits path on the delimiter just before its last component name; path whole when name isn't a
// proper suffix of it after one delimiter character.
func splitMailboxPath(path, name string) []string {
	if name == "" || name == path || !strings.HasSuffix(path, name) {
		return []string{path}
	}
	parent := path[:len(path)-len(name)]
	delimiter, size := utf8.DecodeLastRuneInString(parent)
	if delimiter == utf8.RuneError || size == len(parent) {
		return []string{path}
	}
	var out []string
	for _, part := range strings.Split(parent[:len(parent)-size], string(delimiter)) {
		if part != "" {
			out = append(out, part)
		}
	}
	return append(out, name)
}
