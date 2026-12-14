package device

import (
	"context"
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// recordUnseen reads the server's unseen count (STATUS UNSEEN) of each windowed mailbox the pass synced and keeps it
// beside the mailbox's paging state: a list can scroll to all of the mailbox's mail, so its count is the server's
// (the scroll-past-window design, decision 11; server_unread.go). A mailbox the device holds whole counts its own
// mail and costs no command. Best effort: a session without STATUS, or a failed read, keeps the count read before.
func (e *Engine) recordUnseen(ctx context.Context, session provider.ProviderSession, account accounts.Account, paths []string) {
	reader, ok := session.(provider.MailboxUnseenReader)
	if !ok || len(paths) == 0 {
		return
	}
	var counts []sqlite.DirectUnseen
	for _, path := range paths {
		folder, err := e.cfg.Store.DirectWindowedFolder(ctx, account.ID, path)
		if err != nil || folder == nil {
			continue
		}
		ref := provider.MailboxRef{Logical: logicalMailbox(account.ID), Provider: mail.ProviderMailbox{ID: folder.Path, Epoch: 1}}
		var status provider.MailboxUnseen
		err = e.guard("device sync: unseen count", func() (err error) {
			status, err = reader.MailboxUnseen(ctx, ref)
			return err
		})
		if err != nil {
			if ctx.Err() != nil || sessionLost(err) {
				break
			}
			continue
		}
		counts = append(counts, sqlite.DirectUnseen{Path: folder.Path, UIDValidity: status.UIDValidity, Unseen: status.Unseen})
	}
	seq, err := e.cfg.Store.RecordDirectUnseen(ctx, account.ID, counts, unixSeconds(e.cfg.Now()))
	if err != nil {
		e.log(fmt.Sprintf("device sync: unseen counts: %v", err))
		return
	}
	if seq > 0 && e.cfg.Events.MailboxChanged != nil {
		e.cfg.Events.MailboxChanged(account.ID, "", seq)
	}
}
