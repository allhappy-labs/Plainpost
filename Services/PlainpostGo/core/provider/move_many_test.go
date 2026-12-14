package provider_test

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

func (h searchHarness) mover(t *testing.T) provider.BatchMover {
	t.Helper()
	mover, ok := h.session.(provider.BatchMover)
	if !ok {
		t.Fatalf("%T does not implement provider.BatchMover", h.session)
	}
	return mover
}

func (h searchHarness) ref(name string) provider.MailboxRef {
	return provider.MailboxRef{Logical: h.logical, Provider: mail.ProviderMailbox{ID: name, Epoch: 1}, ExpectedUIDValidity: h.server.UIDValidity(name)}
}

// deliverRefs delivers count messages to name and returns their refs.
func (h searchHarness) deliverRefs(name string, count int) []provider.ProviderMessageRef {
	refs := make([]provider.ProviderMessageRef, 0, count)
	for index := range count {
		uid := h.server.Deliver(name, searchMessage(index, "bulk"))
		refs = append(refs, provider.ProviderMessageRef{Mailbox: h.ref(name), RawID: strconv.FormatUint(uint64(uid), 10)})
	}
	return refs
}

// mailboxCommands is the SELECTs and UID commands the server saw from index on.
func (h searchHarness) mailboxCommands(from int) []string {
	var out []string
	for _, command := range h.server.Commands()[from:] {
		if strings.HasPrefix(command, "SELECT ") || strings.HasPrefix(command, "UID ") {
			out = append(out, command)
		}
	}
	return out
}

func connectedHarness(t *testing.T, gmail bool, options providertest.Options) searchHarness {
	t.Helper()
	h := startSearchHarness(t, gmail, options)
	if _, err := h.session.DiscoverMailboxes(context.Background()); err != nil {
		t.Fatal(err)
	}
	return h
}

var appliedMove = provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}

// A bulk move of many messages of one mailbox is one UID MOVE of their UID set, after one
// SELECT of each side (the destination's UIDVALIDITY, then the source's right before the move).
func TestMoveManySendsOneUIDMoveForTheWholeSet(t *testing.T) {
	h := connectedHarness(t, false, providertest.Options{})
	refs := h.deliverRefs("INBOX", 5)
	mark := len(h.server.Commands())
	outcome, err := h.mover(t).MoveMany(context.Background(), provider.MoveManyOperation{ID: "bulk", Refs: refs, Destination: h.ref("Archive")})
	if err != nil || outcome != appliedMove {
		t.Fatalf("MoveMany() = %#v, %v", outcome, err)
	}
	want := []string{`SELECT "Archive"`, `SELECT "INBOX"`, `UID MOVE 1:5 "Archive"`}
	if got := h.mailboxCommands(mark); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
	if inbox, archive := len(h.server.Messages("INBOX")), len(h.server.Messages("Archive")); inbox != 0 || archive != 5 {
		t.Fatalf("after the move INBOX has %d, Archive %d; want 0 and 5", inbox, archive)
	}
}

// A server without MOVE gets the single move's fallback, once for the whole set.
func TestMoveManyFallsBackToCopyStoreAndUIDExpunge(t *testing.T) {
	h := connectedHarness(t, false, providertest.Options{NoMove: true, UIDExpunge: true})
	refs := h.deliverRefs("INBOX", 3)
	mark := len(h.server.Commands())
	outcome, err := h.mover(t).MoveMany(context.Background(), provider.MoveManyOperation{ID: "bulk", Refs: []provider.ProviderMessageRef{refs[2], refs[0], refs[1]}, Destination: h.ref("Trash")})
	if err != nil || outcome != appliedMove {
		t.Fatalf("MoveMany() = %#v, %v", outcome, err)
	}
	want := []string{`SELECT "Trash"`, `SELECT "INBOX"`, `UID COPY 1:3 "Trash"`, `UID STORE 1:3 +FLAGS.SILENT (\Deleted)`, `UID EXPUNGE 1:3`}
	if got := h.mailboxCommands(mark); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
	if inbox, trash := len(h.server.Messages("INBOX")), len(h.server.Messages("Trash")); inbox != 0 || trash != 3 {
		t.Fatalf("after the move INBOX has %d, Trash %d; want 0 and 3", inbox, trash)
	}
}

// Gmail archives from INBOX by moving the whole set to All Mail (Gmail ignores dropping \Inbox while INBOX is
// selected), then reads the set back to check the server let it go.
func TestMoveManyArchivesOnGmailWithOneMoveToAllMail(t *testing.T) {
	h := connectedHarness(t, true, providertest.Options{})
	refs := h.deliverRefs("INBOX", 2)
	refs = append(refs, h.deliverRefs("INBOX", 2)...)
	mark := len(h.server.Commands())
	outcome, err := h.mover(t).MoveMany(context.Background(), provider.MoveManyOperation{ID: "bulk", Refs: []provider.ProviderMessageRef{refs[0], refs[1], refs[3]}, Destination: h.ref("[Gmail]/All Mail"), Archive: true})
	if err != nil || outcome != appliedMove {
		t.Fatalf("MoveMany() = %#v, %v", outcome, err)
	}
	want := []string{`SELECT "[Gmail]/All Mail"`, `SELECT "INBOX"`, `UID MOVE 1:2,4 "[Gmail]/All Mail"`, `UID FETCH 1:2,4 (UID X-GM-LABELS)`}
	if got := h.mailboxCommands(mark); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
	if got := len(h.server.Messages("INBOX")); got != 1 {
		t.Fatalf("INBOX has %d messages after the archive, want 1", got)
	}
}

// Outside INBOX (a message opened from All Mail or a label) a Gmail archive drops \Inbox with a label STORE, which
// Gmail honours there, and reads the labels back.
func TestMoveManyArchivesOnGmailFromAllMailByLabel(t *testing.T) {
	h := connectedHarness(t, true, providertest.Options{})
	h.server.DeliverMessage("INBOX", providertest.Message{Raw: searchMessage(0, "bulk"), GmailID: 900})
	uid := h.server.DeliverMessage("[Gmail]/All Mail", providertest.Message{Raw: searchMessage(0, "bulk"), GmailID: 900})
	ref := provider.ProviderMessageRef{Mailbox: h.ref("[Gmail]/All Mail"), RawID: strconv.FormatUint(uint64(uid), 10)}
	mark := len(h.server.Commands())
	outcome, err := h.mover(t).MoveMany(context.Background(), provider.MoveManyOperation{ID: "bulk", Refs: []provider.ProviderMessageRef{ref}, Destination: h.ref("[Gmail]/All Mail"), Archive: true})
	if err != nil || outcome != appliedMove {
		t.Fatalf("MoveMany() = %#v, %v", outcome, err)
	}
	set := strconv.FormatUint(uint64(uid), 10)
	want := []string{`SELECT "[Gmail]/All Mail"`, `SELECT "[Gmail]/All Mail"`, `UID STORE ` + set + ` -X-GM-LABELS.SILENT (\Inbox)`, `UID FETCH ` + set + ` (UID X-GM-LABELS)`}
	if got := h.mailboxCommands(mark); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
	if inbox, all := len(h.server.Messages("INBOX")), len(h.server.Messages("[Gmail]/All Mail")); inbox != 0 || all != 1 {
		t.Fatalf("INBOX has %d, All Mail %d; want 0 and 1", inbox, all)
	}
}

// A Gmail archive the server acknowledged but didn't carry out is refused, not reported done.
func TestMoveManyRefusesAGmailArchiveTheServerIgnored(t *testing.T) {
	h := connectedHarness(t, true, providertest.Options{MoveIgnored: true})
	refs := h.deliverRefs("INBOX", 2)
	outcome, err := h.mover(t).MoveMany(context.Background(), provider.MoveManyOperation{ID: "bulk", Refs: refs, Destination: h.ref("[Gmail]/All Mail"), Archive: true})
	if outcome == appliedMove {
		t.Fatalf("MoveMany() = %#v, %v; want it refused", outcome, err)
	}
	if got := len(h.server.Messages("INBOX")); got != 2 {
		t.Fatalf("INBOX has %d messages, want both still there", got)
	}
}

// Mail already in its destination is applied without a provider command, as a single move is.
func TestMoveManyIntoItsOwnMailboxSendsNothing(t *testing.T) {
	h := connectedHarness(t, false, providertest.Options{})
	refs := h.deliverRefs("Archive", 2)
	mark := len(h.server.Commands())
	outcome, err := h.mover(t).MoveMany(context.Background(), provider.MoveManyOperation{ID: "bulk", Refs: refs, Destination: h.ref("Archive"), Archive: true})
	if err != nil || outcome != appliedMove {
		t.Fatalf("MoveMany() = %#v, %v", outcome, err)
	}
	if got := h.mailboxCommands(mark); len(got) != 0 {
		t.Fatalf("commands = %q, want none", got)
	}
}

// A single move learns its copy's UID in the destination from the server's COPYUID: a MOVE's
// comes on an untagged OK before its EXPUNGEs, a UID COPY fallback's on the tagged OK.
func TestMoveReportsTheDestinationUIDFromCOPYUID(t *testing.T) {
	for name, options := range map[string]providertest.Options{
		"MOVE":                        {},
		"UID COPY, STORE and EXPUNGE": {NoMove: true, UIDExpunge: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := connectedHarness(t, false, options)
			// Trash already holds two, so the copy's UID there differs from its UID in INBOX.
			h.deliverRefs("Trash", 2)
			refs := h.deliverRefs("INBOX", 2)
			outcome, err := h.session.Apply(context.Background(), provider.Operation{ID: "move", Kind: provider.OperationMove,
				Move: &provider.MoveOperation{Ref: refs[1], Destination: h.ref("Trash")}})
			if err != nil || outcome.State != provider.OutcomeApplied {
				t.Fatalf("Apply(move) = %#v, %v", outcome, err)
			}
			trash := h.server.Messages("Trash")
			if len(trash) != 3 {
				t.Fatalf("Trash holds %d, want 3", len(trash))
			}
			if want := strconv.FormatUint(uint64(trash[2].UID), 10); outcome.DestinationRawID != want {
				t.Fatalf("DestinationRawID = %q, want %s (the copy's UID in Trash)", outcome.DestinationRawID, want)
			}
		})
	}
}

// A source whose UIDVALIDITY moved is refused before any UID command.
func TestMoveManyRefusesAStaleSourceBeforeMoving(t *testing.T) {
	h := connectedHarness(t, false, providertest.Options{})
	refs := h.deliverRefs("INBOX", 2)
	for index := range refs {
		refs[index].Mailbox.ExpectedUIDValidity++
	}
	mark := len(h.server.Commands())
	if _, err := h.mover(t).MoveMany(context.Background(), provider.MoveManyOperation{ID: "bulk", Refs: refs, Destination: h.ref("Archive")}); err == nil {
		t.Fatal("MoveMany() with a stale UIDVALIDITY succeeded")
	}
	for _, command := range h.mailboxCommands(mark) {
		if strings.HasPrefix(command, "UID ") {
			t.Fatalf("sent %q after a UIDVALIDITY mismatch", command)
		}
	}
}

func TestMoveManyRefusesAnInvalidBatch(t *testing.T) {
	h := connectedHarness(t, false, providertest.Options{})
	inbox := h.deliverRefs("INBOX", 1)[0]
	junk := h.deliverRefs("Junk", 1)[0]
	tooMany := make([]provider.ProviderMessageRef, provider.MaxMoveManyRefs+1)
	for index := range tooMany {
		tooMany[index] = provider.ProviderMessageRef{Mailbox: inbox.Mailbox, RawID: strconv.Itoa(index + 1)}
	}
	for name, move := range map[string]provider.MoveManyOperation{
		"no refs":     {ID: "bulk", Destination: h.ref("Archive")},
		"no id":       {Refs: []provider.ProviderMessageRef{inbox}, Destination: h.ref("Archive")},
		"two sources": {ID: "bulk", Refs: []provider.ProviderMessageRef{inbox, junk}, Destination: h.ref("Archive")},
		"bad raw id":  {ID: "bulk", Refs: []provider.ProviderMessageRef{{Mailbox: inbox.Mailbox, RawID: "1:*"}}, Destination: h.ref("Archive")},
		"too many":    {ID: "bulk", Refs: tooMany, Destination: h.ref("Archive")},
		"no mailbox":  {ID: "bulk", Refs: []provider.ProviderMessageRef{inbox}},
	} {
		mark := len(h.server.Commands())
		if _, err := h.mover(t).MoveMany(context.Background(), move); !errors.Is(err, provider.ErrInvalid) {
			t.Fatalf("%s: MoveMany() = %v, want ErrInvalid", name, err)
		}
		if got := h.mailboxCommands(mark); len(got) != 0 {
			t.Fatalf("%s: sent %q", name, got)
		}
	}
}
