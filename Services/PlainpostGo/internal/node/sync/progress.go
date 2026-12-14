package sync

import (
	"log/slog"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// baselineProgressEvery is how many first-sync pages of one mailbox pass
// between two progress lines. A page is up to 100 messages, so a big
// mailbox logs every thousand messages and a small one only when it is done.
const baselineProgressEvery = 10

// baselineProgress counts one mailbox's first-sync pages in this process.
type baselineProgress struct {
	started  time.Time
	pages    uint64
	messages uint64
}

// recordBaselinePage counts one committed first-sync page and logs progress
// every baselineProgressEvery pages and when the baseline completes. The line
// names the mailbox only by the opaque handles `operations status` prints.
// downloaded, when set, reads the mail account's IMAP download over the last
// 24 hours for the line; it is called only when a line is logged.
func (managed *managedWorker) recordBaselinePage(worker Worker, mailbox mail.ProviderMailbox, messages int, remaining uint32, complete bool, now time.Time, downloaded func() (uint64, bool)) {
	managed.mu.Lock()
	progress := &managed.progress
	if progress.started.IsZero() {
		progress.started = now
	}
	progress.pages++
	progress.messages += uint64(messages)
	snapshot := *progress
	managed.mu.Unlock()
	if !complete && snapshot.pages%baselineProgressEvery != 0 {
		return
	}
	perMinute := uint64(0)
	if elapsed := now.Sub(snapshot.started); elapsed >= time.Second {
		perMinute = uint64(float64(snapshot.messages) / elapsed.Minutes())
	}
	attributes := []any{
		"mail_account", identity.EncodeLogicalMailboxID(worker.Mailbox.Logical),
		"mailbox", postgres.OperationsMailboxHandle(worker.Account, worker.Mailbox.Logical, mailbox.ID, mailbox.Epoch),
		"pages", snapshot.pages,
		"messages_synced", snapshot.messages,
		"baseline_remaining", remaining,
		"messages_per_minute", perMinute,
		"complete", complete,
	}
	if downloaded != nil {
		if bytes, ok := downloaded(); ok {
			attributes = append(attributes, "imap_download_24h_mb", bytes>>20)
		}
	}
	slog.Info("sync mailbox baseline progress", attributes...)
}
