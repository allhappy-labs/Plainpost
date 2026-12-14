package provider

import (
	"bytes"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestParseUIDNextReadsTheSelectResponseCode(t *testing.T) {
	lines := []string{"* FLAGS (\\Seen)", "* 12 EXISTS", "* OK [UIDVALIDITY 7] UIDs valid", "* OK [UIDNEXT 43] Predicted next UID", "A0003 OK [READ-WRITE] Select completed"}
	if got := parseUIDNext(lines); got != 43 {
		t.Fatalf("parseUIDNext() = %d, want 43", got)
	}
	if got := parseUIDNext([]string{"* OK [UIDNEXT x]", "* OK [UIDNEXT 0]", "A1 OK [UIDNEXT 9]"}); got != 0 {
		t.Fatalf("parseUIDNext(malformed) = %d, want 0", got)
	}
}

// With one IDLE per account rotating over its folders, mail can land in
// INBOX while another folder holds the IDLE. The next wait on INBOX reports
// it at once from SELECT's UIDNEXT, and reports each UIDNEXT value only once,
// so a UIDNEXT past expunged messages never makes the worker spin.
func TestWaitReportsMailThatArrivedWhileAnotherFolderHeldTheIDLE(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	inbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	cursor, err := NewCursor(ProviderGeneric, inbox, 7, 42)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}}
	request := ChangeRequest{Mailbox: inbox, Cursor: cursor}
	if runtime.uidNextAdvanced(request, 43) {
		t.Fatal("UIDNEXT right after the cursor's last UID reported a change")
	}
	if !runtime.uidNextAdvanced(request, 45) {
		t.Fatal("UIDNEXT past the last observation did not report the mail that arrived")
	}
	if runtime.uidNextAdvanced(request, 45) {
		t.Fatal("the same UIDNEXT was reported twice; a worker would spin")
	}
	fresh := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}}
	if !fresh.uidNextAdvanced(request, 50) || fresh.uidNextAdvanced(request, 50) {
		t.Fatal("a first observation past the cursor must report once, then not again")
	}
	unread := &liveRuntime{s: &session{config: SessionConfig{Provider: ProviderGeneric}}}
	if unread.uidNextAdvanced(ChangeRequest{Mailbox: inbox, Cursor: "not-a-cursor"}, 99) {
		t.Fatal("an unreadable cursor on first observation reported a change")
	}
}
