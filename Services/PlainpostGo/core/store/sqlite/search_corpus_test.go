//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// A search corpus as Protocol/search-results-v1 describes it: accounts, mailboxes and messages exactly as the store
// keeps them. storeCorpusMessage writes a message the way Swift's SQLiteMailStore.commitIncomingMessage did for the
// capture (Tests/PlainpostDBTests/SearchResultsVectorTests.swift): the messages row, its labels (first insert only),
// one mailbox_messages row and a projection upsert with the sync's metadata per membership; then the memberships'
// IMAP flags and a refresh. The projection is the core's own (search_projection.go).

type corpusAccount struct {
	ID    string `json:"id"`
	Email string `json:"email"`
}

type corpusMailbox struct {
	ID         string  `json:"id"`
	AccountID  string  `json:"accountID"`
	Name       string  `json:"name"`
	Path       string  `json:"path"`
	SpecialUse *string `json:"specialUse"`
}

type corpusAttachment struct {
	Filename string  `json:"filename"`
	MIMEType *string `json:"mimeType"`
}

type corpusMembership struct {
	MailboxPath string `json:"mailboxPath"`
	UID         int64  `json:"uid"`
	Flags       string `json:"flags"`
}

type corpusMessage struct {
	ID              string             `json:"id"`
	AccountID       string             `json:"accountID"`
	ThreadID        *string            `json:"threadID"`
	From            string             `json:"from"`
	FromDisplayName *string            `json:"fromDisplayName"`
	Subject         string             `json:"subject"`
	Preview         string             `json:"preview"`
	Body            string             `json:"body"`
	BodyHTML        *string            `json:"bodyHTML"`
	Labels          []string           `json:"labels"`
	IsSeen          bool               `json:"isSeen"`
	IsDeleted       bool               `json:"isDeleted"`
	SentAt          *string            `json:"sentAt"`
	To              []string           `json:"to"`
	Cc              []string           `json:"cc"`
	Bcc             []string           `json:"bcc"`
	Attachments     []corpusAttachment `json:"attachments"`
	Identifiers     []string           `json:"identifiers"`
	SmartCategory   string             `json:"smartCategory"`
	Memberships     []corpusMembership `json:"memberships"`
}

// openCorpusStore opens a writer on a fresh directory with the corpus stored, and a reader on the same file.
func openCorpusStore(t testing.TB, mailboxes []corpusMailbox, messages []corpusMessage) (writer, reader *DB) {
	t.Helper()
	dir := t.TempDir()
	ctx := context.Background()
	var err error
	seedFreshStore(t, dir)
	writer, err = Open(ctx, dir, store.Writer)
	if err != nil {
		t.Fatalf("open writer: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	err = writer.Update(ctx, func(tx *sql.Tx) error {
		for _, m := range mailboxes {
			if _, err := tx.ExecContext(ctx, `INSERT INTO mailboxes (id, account_id, name, path, special_use)
                VALUES (?, ?, ?, ?, ?)`, m.ID, m.AccountID, m.Name, m.Path, m.SpecialUse); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("store mailboxes: %v", err)
	}
	for _, m := range messages {
		if err := storeCorpusMessage(ctx, writer, m); err != nil {
			t.Fatalf("store %s: %v", m.ID, err)
		}
	}
	reader, err = Open(ctx, dir, store.Reader)
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	return writer, reader
}

func corpusSentAt(m corpusMessage) (*float64, error) {
	if m.SentAt == nil {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, *m.SentAt)
	if err != nil {
		return nil, err
	}
	seconds := float64(t.Unix())
	return &seconds, nil
}

// storeCorpusMessage commits m once per membership, then its flags (see the file comment).
func storeCorpusMessage(ctx context.Context, db *DB, m corpusMessage) error {
	if len(m.Memberships) == 0 {
		return fmt.Errorf("%s has no membership", m.ID)
	}
	sentAt, err := corpusSentAt(m)
	if err != nil {
		return err
	}
	attachments := make([]attachmentMeta, len(m.Attachments))
	for i, a := range m.Attachments {
		attachments[i] = attachmentMeta{Filename: a.Filename, MIMEType: a.MIMEType}
	}
	metadata := &searchMetadata{to: m.To, cc: m.Cc, bcc: m.Bcc, attachments: attachments, identifiers: m.Identifiers}
	seen, deleted := 0, 0
	if m.IsSeen {
		seen = 1
	}
	if m.IsDeleted {
		deleted = 1
	}
	return db.Update(ctx, func(tx *sql.Tx) error {
		for _, membership := range m.Memberships {
			var existed bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE id = ?)`, m.ID).Scan(&existed); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO messages (id, account_id, thread_id, from_email, from_display_name,
                    subject, preview, smart_category, labels_json, is_seen, mailbox_path, is_deleted,
                    sent_at, rfc_message_id, in_reply_to, references_json, reply_to_email, to_emails, cc_emails)
                VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, '[]', NULL, ?, ?)
                ON CONFLICT(id) DO UPDATE SET
                    account_id = excluded.account_id, thread_id = excluded.thread_id, from_email = excluded.from_email,
                    from_display_name = excluded.from_display_name, subject = excluded.subject,
                    preview = excluded.preview,
                    labels_json = messages.labels_json, is_seen = excluded.is_seen, mailbox_path = excluded.mailbox_path,
                    is_deleted = excluded.is_deleted, sent_at = excluded.sent_at,
                    to_emails = excluded.to_emails, cc_emails = excluded.cc_emails`,
				m.ID, m.AccountID, m.ThreadID, m.From, m.FromDisplayName, m.Subject, m.Preview,
				m.SmartCategory, swiftJSONStrings(nonNilStrings(m.Labels)), seen, m.Memberships[0].MailboxPath, deleted,
				sentAt, strings.Join(m.To, "\n"), strings.Join(m.Cc, "\n"))
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, messageBodyUpsertSQL, m.ID, m.Body, m.BodyHTML); err != nil {
				return err
			}
			if !existed && len(m.Labels) > 0 {
				if err := importCorpusLabels(ctx, tx, m.ID, m.Labels); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO mailbox_messages
                (account_id, mailbox_path, uid_validity, uid, message_id) VALUES (?, ?, 1, ?, ?)`,
				m.AccountID, membership.MailboxPath, membership.UID, m.ID); err != nil {
				return err
			}
			if err := upsertSearch(ctx, tx, m.ID, metadata); err != nil {
				return err
			}
		}
		flagged := false
		for _, membership := range m.Memberships {
			if membership.Flags == "" {
				continue
			}
			flagged = true
			result, err := tx.ExecContext(ctx, `UPDATE mailbox_messages SET flags = ?
                WHERE account_id = ? AND mailbox_path = ? AND uid_validity = 1 AND uid = ?`,
				membership.Flags, m.AccountID, membership.MailboxPath, membership.UID)
			if err != nil {
				return err
			}
			if n, _ := result.RowsAffected(); n != 1 {
				return fmt.Errorf("%s: no membership to flag", m.ID)
			}
		}
		if flagged {
			return upsertSearch(ctx, tx, m.ID, nil)
		}
		return nil
	})
}

// importCorpusLabels is importUserVisibleLabels for the corpus's plain titles: a label per normalized title, a user
// assignment each, then labels_json rebuilt from the assignments (and the projection refreshed).
func importCorpusLabels(ctx context.Context, tx *sql.Tx, messageID string, titles []string) error {
	for _, raw := range titles {
		title := strings.TrimSpace(raw)
		if title == "" {
			continue
		}
		normalized := lowercased(title)
		id := "lbl_" + normalized
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO mail_labels (id, title, normalized_title, created_at, updated_at)
            VALUES (?, ?, ?, 0, 0)`, id, title, normalized); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO message_label_assignments
            (message_id, label_id, source_kind, source_id, created_at) VALUES (?, ?, 'user', '', 0)`, messageID, id); err != nil {
			return err
		}
	}
	return rebuildLabelProjection(ctx, tx, messageID)
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}
