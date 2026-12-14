package sync

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// A first sync logs its progress at Info every few pages and at the end, by
// opaque handles and counts only: never a folder name.
func TestRuntimeLogsFirstSyncProgressWithoutNames(t *testing.T) {
	var output bytes.Buffer
	var outputMu sync.Mutex
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{mu: &outputMu, w: &output}, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	account := testAccount(t, "10000000-0000-4000-8000-000000000095")
	logical := testLogical(t, 95)
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Private Folder Name", Epoch: 1}}
	session := newFirstSyncSession("Private Folder Name")
	store := newMultiCheckpointStore(archive)
	startFirstSync(t, []Worker{{Account: account, Mailbox: archive, Owner: testSessionOwner(t, logical, session)}}, store, runtimeHooks{})
	waitFor(t, func() bool { return session.pageCount("Private Folder Name") >= baselineProgressEvery+1 }, "ten first-sync pages")
	close(session.finish)
	waitFor(t, func() bool {
		outputMu.Lock()
		defer outputMu.Unlock()
		return strings.Contains(output.String(), "complete=true")
	}, "the completion progress line")
	outputMu.Lock()
	logged := output.String()
	outputMu.Unlock()
	var lines []string
	for _, line := range strings.Split(logged, "\n") {
		if strings.Contains(line, "sync mailbox baseline progress") {
			lines = append(lines, line)
		}
	}
	if len(lines) < 2 {
		t.Fatalf("progress lines = %q, want one at %d pages and one at completion", lines, baselineProgressEvery)
	}
	if !strings.Contains(lines[0], "level=INFO") || !strings.Contains(lines[0], "pages=10 ") || !strings.Contains(lines[0], "messages_synced=10 ") || !strings.Contains(lines[0], "baseline_remaining=5000 ") || !strings.Contains(lines[0], "mailbox=") || !strings.Contains(lines[0], "complete=false") {
		t.Fatalf("first progress line = %q", lines[0])
	}
	if strings.Contains(logged, "Private") {
		t.Fatalf("progress log names the folder: %q", logged)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (writer lockedWriter) Write(value []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.w.Write(value)
}
