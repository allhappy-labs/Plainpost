package calendar

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
)

// A stored invitation is settled (G5: the writer's read of it is a read, with no parse and no write) only while what
// its ingest decided still holds. Two things undo that: the account's verified addresses changed since (an alias
// verified after the invitation arrived turns "unresolved" into "actionable"), and a calendar leaf of the message
// still lacks its bytes (one leaf ingested, another failed to download). Both the writer's read and a reader core's
// Peek (the Mac app's) must then list the message for ingest again.

const aliasAddress = "alias@example.test"

func aliasInvitationMail(messageID string) []byte {
	ics := strings.ReplaceAll(invitationRequest, "mailto:"+testEmail, "mailto:"+aliasAddress)
	ics = strings.ReplaceAll(ics, "review-2026@example.test", "alias-review-2026@example.test")
	return []byte("Message-ID: " + messageID + "\r\nFrom: Olga <organizer@example.test>\r\nTo: " + aliasAddress + "\r\nSubject: Invitation: Alias review\r\n" +
		"Date: Tue, 10 Nov 2026 09:00:00 +0000\r\nMIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=alt\r\n\r\n" +
		"--alt\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nYou are invited.\r\n" +
		"--alt\r\nContent-Type: text/calendar; charset=utf-8; method=REQUEST\r\n\r\n" + ics + "--alt--\r\n")
}

func (w *mailWorld) readerEngine(t *testing.T) *Engine {
	t.Helper()
	ro, err := calendarsqlite.Open(context.Background(), w.calDir, store.Reader, calendarsqlite.Options{Epoch: "epoch-1", Now: w.clock.Now, Mail: w.mail()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ro.Close() })
	reader := New(Config{Accounts: w.accounts, Direct: func(context.Context, string) (bool, error) { return true, nil }, Now: w.clock.Now,
		Parts: &lazyParts{device: w.device}})
	reader.Attach(ReadOnly(ro))
	t.Cleanup(reader.Close)
	return reader
}

func states(t *testing.T, e *Engine, id string) ([]string, []string) {
	t.Helper()
	got, pending, err := e.InvitationsPending(context.Background(), testAccountID, []string{id})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, inv := range got {
		out = append(out, inv.State+"/"+inv.Revision)
	}
	return out, pending
}

func TestInvitationsReingestWhenAVerifiedAddressIsAdded(t *testing.T) {
	w := newMailWorld(t, []providertest.Message{{Raw: aliasInvitationMail("<alias-review@example.test>")}})
	w.sync()
	w.engine.Pass(context.Background())
	id := w.id("Invitation: Alias review")
	reader := w.readerEngine(t)
	if got, _ := states(t, w.engine, id); len(got) != 1 || !strings.HasPrefix(got[0], "unresolved/") {
		t.Fatalf("before the alias is verified: %v", got)
	}
	if got, pending := states(t, reader, id); len(got) != 1 || !strings.HasPrefix(got[0], "unresolved/") || len(pending) != 0 {
		t.Fatalf("reader before the alias is verified: %v pending %v", got, pending)
	}

	aliases := []string{testEmail, aliasAddress}
	w.aliases.Store(&aliases)
	// The reader (the Mac app) lists the message for the writer, and the writer's forward re-ingests it.
	got, pending := states(t, reader, id)
	if !slices.Equal(pending, []string{id}) {
		t.Fatalf("reader after the alias is verified: %v pending %v, want the message pending", got, pending)
	}
	if err := w.engine.Ingest(context.Background(), testAccountID, pending); err != nil {
		t.Fatal(err)
	}
	if got, pending := states(t, reader, id); len(got) != 1 || !strings.HasPrefix(got[0], "actionable/") || len(pending) != 0 {
		t.Fatalf("reader after the forward: %v pending %v", got, pending)
	}

	// The writer's own read (the iPhone app) re-ingests in the call.
	aliases = []string{testEmail}
	w.aliases.Store(&aliases)
	if got, _ := states(t, w.engine, id); len(got) != 1 || !strings.HasPrefix(got[0], "unresolved/") {
		t.Fatalf("writer after the alias is removed: %v", got)
	}
	aliases = []string{aliasAddress, testEmail}
	w.aliases.Store(&aliases)
	if got, _ := states(t, w.engine, id); len(got) != 1 || !strings.HasPrefix(got[0], "actionable/") {
		t.Fatalf("writer after the alias is verified again: %v", got)
	}
	// Settled again: the reader lists nothing.
	if _, pending := states(t, reader, id); len(pending) != 0 {
		t.Fatalf("reader after the writer's read: pending %v", pending)
	}
}

func TestInvitationsWithALeafStillMissingAreNotSettled(t *testing.T) {
	w := newMailWorld(t, []providertest.Message{{Raw: invitationMail("<leaf-review@example.test>", invitationRequest)}})
	w.sync()
	w.engine.Pass(context.Background())
	id := w.id("Invitation: Review")
	if got, _ := states(t, w.engine, id); len(got) != 1 || strings.Contains(got[0], "pending_parse") {
		t.Fatalf("after the ingest: %v", got)
	}
	// A second calendar leaf of the message whose download failed: its descriptor is stored without bytes.
	a, _ := device.AccountIdentity(testAccountID)
	if err := w.calDB.SaveInvitationParts(context.Background(), a, id, []mail.CalendarPart{{Path: "9", Method: "REQUEST", ContentType: "text/calendar"}}); err != nil {
		t.Fatal(err)
	}
	reader := w.readerEngine(t)
	got, pending := states(t, reader, id)
	if len(got) != 2 || !slices.Contains(got, "unresolved/pending_parse") || !slices.Equal(pending, []string{id}) {
		t.Fatalf("reader with a leaf missing: %v pending %v", got, pending)
	}
	got, _ = states(t, w.engine, id)
	if len(got) != 2 || !slices.Contains(got, "unresolved/pending_parse") {
		t.Fatalf("writer with a leaf missing: %v", got)
	}
	w.engine.mu.Lock()
	_, queued := w.engine.ingest[testAccountID][id]
	w.engine.mu.Unlock()
	if !queued {
		t.Fatal("the writer's read queued no fetch of the missing leaf")
	}
}
