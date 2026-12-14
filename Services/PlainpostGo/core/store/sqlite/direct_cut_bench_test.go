package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// directCutBenchStore is a Direct account acc-d keeping a window of each of mailboxes mailboxes of perMailbox
// messages, and acc-o, another account's mail.
func directCutBenchStore(b *testing.B, mailboxes, perMailbox int) *DB {
	b.Helper()
	db, err := Open(context.Background(), b.TempDir(), store.Writer)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	var messages []store.MailboxListMessage
	var folders []OlderMailFolderSeed
	for box := range mailboxes {
		path := fmt.Sprintf("Box%02d", box)
		if box == 0 {
			path = "INBOX"
		}
		folders = append(folders, OlderMailFolderSeed{Path: path})
		for i := range perMailbox {
			messages = append(messages, viewMessage(fmt.Sprintf("d%02d-%05d", box, i), "acc-d", path,
				float64(1_700_000_000+box*perMailbox+i), i%50 == 0, true))
		}
	}
	for i := range 100 {
		messages = append(messages, viewMessage(fmt.Sprintf("o%05d", i), "acc-o", "INBOX", float64(1_700_000_000+i), false, true))
	}
	if _, err := db.SeedMailbox(context.Background(), messages, 1); err != nil {
		b.Fatal(err)
	}
	if err := db.SeedOlderMail(context.Background(), []OlderMailSeed{{AccountID: "acc-d", Direct: true, Folders: folders}}); err != nil {
		b.Fatal(err)
	}
	return db
}

// The Starred list's edges on a Direct account read after each write: in another account, and in acc-d itself.
func BenchmarkDirectStarredEdgesAfterAWrite(b *testing.B) {
	for _, account := range []string{"acc-o", "acc-d"} {
		b.Run("write in "+account, func(b *testing.B) {
			ctx := context.Background()
			db := directCutBenchStore(b, 8, 2_500)
			starred := RowsQuery{List: store.MailboxQuery{Kind: store.ListFlagged, Accounts: store.AllAccounts()}}
			id := "o00000"
			if account == "acc-d" {
				id = "d00-00001"
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				seen := i % 2
				if err := db.Update(ctx, func(tx *sql.Tx) error {
					if _, err := tx.ExecContext(ctx, `UPDATE messages SET is_seen = ? WHERE id = ?`, seen, id); err != nil {
						return err
					}
					_, err := AppendChange(ctx, tx, store.ChangeMailboxChanged, []string{id})
					return err
				}); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				edges, err := db.ListOlderMailEdges(ctx, starred)
				if err != nil || len(edges) != 8 {
					b.Fatalf("edges = %d, %v", len(edges), err)
				}
			}
		})
	}
}
