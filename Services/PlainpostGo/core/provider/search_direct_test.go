package provider_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

func directMsg(id int, from, subject, body string, internalDate time.Time) providertest.Message {
	return providertest.Message{
		Raw: []byte(fmt.Sprintf(
			"Message-ID: <dm%d@example.test>\r\nFrom: %s\r\nTo: Me <me@example.test>\r\nSubject: %s\r\nDate: %s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n",
			id, from, subject, internalDate.UTC().Format(time.RFC1123Z), body,
		)),
		InternalDate: internalDate,
	}
}

func TestSearchDirectIMAPAndFetchUIDs(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	msgs := []providertest.Message{
		directMsg(1, "Foletti <orders@foletti.ch>", "Order #100", "Your laptop shipped", now.AddDate(0, -6, 0)),
		directMsg(2, "Other <news@shop.test>", "Weekly deals", "Nothing here", now.AddDate(0, -5, 0)),
		directMsg(3, "Foletti <orders@foletti.ch>", "Order #200", "GPU delivered", now.AddDate(0, -2, 0)),
		directMsg(4, "Foletti <orders@foletti.ch>", "Order #300", "Recent order in local window", now.AddDate(0, 0, -2)),
	}
	h := startSearchHarness(t, false, providertest.Options{
		Mailboxes: []providertest.Mailbox{{Name: "INBOX", Messages: msgs}},
	})
	ds, ok := h.session.(provider.DirectSearcher)
	if !ok {
		t.Fatalf("%T does not implement DirectSearcher", h.session)
	}
	fetcher, ok := h.session.(provider.UIDFetcher)
	if !ok {
		t.Fatalf("%T does not implement UIDFetcher", h.session)
	}
	parsed, err := searchquery.Parse(`from:foletti`, now, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	// Floor = 3 means UID 4 is already on the device; only UID 1..3 should be searched.
	ref := provider.MailboxRef{
		Logical:             h.logical,
		Provider:            mail.ProviderMailbox{ID: "INBOX", Epoch: 1},
		ExpectedUIDValidity: h.server.UIDValidity("INBOX"),
	}
	res, err := ds.SearchDirect(context.Background(), provider.DirectSearch{
		Query: parsed,
		Limit: 10,
		Mailboxes: []provider.DirectSearchMailbox{
			{Ref: ref, Role: provider.SpecialUseInbox, Floor: 3},
		},
	})
	if err != nil {
		t.Fatalf("SearchDirect = %v", err)
	}
	if res.Truncated {
		t.Fatalf("Truncated = true, want false")
	}
	if len(res.Refs) != 2 || res.Refs[0].RawID != "3" || res.Refs[1].RawID != "1" {
		t.Fatalf("Refs = %+v, want UIDs 3, 1 (UID 4 is above floor)", res.Refs)
	}

	// Unsupported clause on standard IMAP returns ErrSearchUnsupported (so caller shows notice).
	unsupported, err := searchquery.Parse(`has:attachment`, now, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ds.SearchDirect(context.Background(), provider.DirectSearch{
		Query:     unsupported,
		Limit:     10,
		Mailboxes: []provider.DirectSearchMailbox{{Ref: ref, Role: provider.SpecialUseInbox, Floor: 3}},
	}); !errors.Is(err, provider.ErrSearchUnsupported) {
		t.Fatalf("SearchDirect(has:attachment on plain IMAP) = %v, want ErrSearchUnsupported", err)
	}

	// FetchMailboxUIDs fetches only the requested UIDs read-only.
	page, err := fetcher.FetchMailboxUIDs(context.Background(), ref, []uint32{3, 1})
	if err != nil {
		t.Fatalf("FetchMailboxUIDs = %v", err)
	}
	if len(page.Changes) != 2 {
		t.Fatalf("FetchMailboxUIDs returned %d changes, want 2", len(page.Changes))
	}
}

func TestSyncBaselineAndOlderWithSince(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	msgs := []providertest.Message{
		directMsg(1, "A <a@test>", "1 year old", "body 1", now.AddDate(-1, 0, 0)),
		directMsg(2, "A <a@test>", "4 months old", "body 2", now.AddDate(0, -4, 0)),
		directMsg(3, "A <a@test>", "2 months old", "body 3", now.AddDate(0, -2, 0)),
		directMsg(4, "A <a@test>", "10 days old", "body 4", now.AddDate(0, 0, -10)),
		directMsg(5, "A <a@test>", "1 day old", "body 5", now.AddDate(0, 0, -1)),
	}
	h := startSearchHarness(t, false, providertest.Options{
		Mailboxes: []providertest.Mailbox{{Name: "INBOX", Messages: msgs}},
	})
	ref := provider.MailboxRef{Logical: h.logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}

	// First sync with 30-day cutoff: only UIDs 4 and 5 should be fetched; floor = 3.
	cutoff30 := now.AddDate(0, 0, -30)
	first, err := h.session.Synchronize(context.Background(), provider.SyncRequest{
		Mailbox:  ref,
		Mode:     provider.SyncBaseline,
		PageSize: 50,
		Since:    &cutoff30,
	})
	if err != nil {
		t.Fatalf("SyncBaseline(Since 30d) = %v", err)
	}
	if len(first.Changes) != 2 || first.Floor != 3 {
		t.Fatalf("SyncBaseline(Since 30d) changes=%d floor=%d, want 2 and 3", len(first.Changes), first.Floor)
	}

	// Widen window to 180 days (6 months): SyncOlder with Since fetches UIDs 2 and 3; floor drops to 1.
	cutoff180 := now.AddDate(0, 0, -180)
	widened, err := h.session.Synchronize(context.Background(), provider.SyncRequest{
		Mailbox:  ref,
		Mode:     provider.SyncOlder,
		Cursor:   first.NextCursor,
		Floor:    first.Floor,
		PageSize: 50,
		Since:    &cutoff180,
		Membership: func(context.Context) ([]string, error) {
			return []string{"4", "5"}, nil
		},
	})
	if err != nil {
		t.Fatalf("SyncOlder(Since 180d) = %v", err)
	}
	if len(widened.Changes) != 2 || widened.Floor != 1 || widened.HasMore {
		t.Fatalf("SyncOlder(Since 180d) changes=%d floor=%d hasMore=%v, want 2, 1, false", len(widened.Changes), widened.Floor, widened.HasMore)
	}

	// Widen to 400 days: covers UID 1 and sets Floor = 0 (mailbox whole).
	cutoff400 := now.AddDate(0, 0, -400)
	all, err := h.session.Synchronize(context.Background(), provider.SyncRequest{
		Mailbox:  ref,
		Mode:     provider.SyncOlder,
		Cursor:   first.NextCursor,
		Floor:    widened.Floor,
		PageSize: 50,
		Since:    &cutoff400,
		Membership: func(context.Context) ([]string, error) {
			return []string{"2", "3", "4", "5"}, nil
		},
	})
	if err != nil {
		t.Fatalf("SyncOlder(Since 400d) = %v", err)
	}
	if len(all.Changes) != 1 || all.Floor != 0 || all.HasMore {
		t.Fatalf("SyncOlder(Since 400d) changes=%d floor=%d hasMore=%v, want 1, 0, false", len(all.Changes), all.Floor, all.HasMore)
	}
}

func TestSearchDirectGmailFloorPrecedenceQuotingAndEpochDates(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	msgs := []providertest.Message{
		directMsg(1, "Foletti <orders@foletti.ch>", "Old Order #1", "laptop receipt", now.AddDate(0, -6, 0)),
		directMsg(2, "Foletti <orders@foletti.ch>", "New Order #2", "laptop receipt", now.AddDate(0, 0, -2)),
		directMsg(3, "Foletti <orders@foletti.ch>", "New Order #3", "laptop receipt", now.AddDate(0, 0, -1)),
	}
	h := startSearchHarness(t, true, providertest.Options{
		Gmail: true,
		Mailboxes: []providertest.Mailbox{
			{Name: "INBOX", SpecialUse: `\Inbox`},
			{Name: "[Gmail]/All Mail", SpecialUse: `\All`, Messages: msgs},
		},
	})
	ds := h.session.(provider.DirectSearcher)
	allRef := provider.MailboxRef{
		Logical:             h.logical,
		Provider:            mail.ProviderMailbox{ID: "[Gmail]/All Mail", Epoch: 1},
		ExpectedUIDValidity: h.server.UIDValidity("[Gmail]/All Mail"),
	}
	// H2: Limit=1 with Floor=1 must return UID 1 (below floor), NOT UID 3 (already on device).
	parsed, err := searchquery.Parse(`foletti`, now, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ds.SearchDirect(context.Background(), provider.DirectSearch{
		Query: parsed,
		Limit: 1,
		Mailboxes: []provider.DirectSearchMailbox{
			{Ref: allRef, Role: provider.SpecialUseAll, Floor: 1},
		},
	})
	if err != nil {
		t.Fatalf("Gmail SearchDirect = %v", err)
	}
	if res.Truncated || len(res.Refs) != 1 || res.Refs[0].RawID != "1" {
		t.Fatalf("Gmail floor search = %+v, want single UID 1 without truncation", res)
	}
	var sawUIDPrefix bool
	for _, cmd := range h.server.Commands() {
		if strings.Contains(cmd, "UID SEARCH CHARSET UTF-8 UID 1:1 X-GM-RAW") {
			sawUIDPrefix = true
		}
	}
	if !sawUIDPrefix {
		t.Fatalf("expected Gmail UID SEARCH to include UID 1:1 prefix, got commands: %v", h.server.Commands())
	}

	// H3, M4, L5: OR precedence wraps multi-clause branches, quotes terms, and emits epoch dates.
	complexQuery, err := searchquery.Parse(`(alpha beta) OR (after:2026-11-01 before:2026-12-01) OR -gamma`, now, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ds.SearchDirect(context.Background(), provider.DirectSearch{
		Query:     complexQuery,
		Limit:     10,
		Mailboxes: []provider.DirectSearchMailbox{{Ref: allRef, Role: provider.SpecialUseAll, Floor: 1}},
	}); err != nil {
		t.Fatalf("Gmail complex SearchDirect = %v", err)
	}
	lits := h.server.SearchLiterals()
	lastLit := lits[len(lits)-1]
	if !strings.Contains(lastLit, `("alpha" "beta") OR `) {
		t.Fatalf("Gmail OR precedence literal = %q, want wrapped (\"alpha\" \"beta\") branch", lastLit)
	}
	if !strings.Contains(lastLit, `(after:`) || !strings.Contains(lastLit, ` before:`) {
		t.Fatalf("Gmail date range literal = %q, want wrapped epoch (after:<unix> before:<unix>)", lastLit)
	}
}

func TestSearchDirectStrictIMAPGrammarAndMailboxResilience(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	msgs := []providertest.Message{
		directMsg(1, "Alice <alice@example.test>", "Budget Q1", "hello alice", now.AddDate(0, -4, 0)),
		directMsg(2, "Bob <bob@example.test>", "Invoice", "hello bob", now.AddDate(0, -3, 0)),
	}
	h := startSearchHarness(t, false, providertest.Options{
		Mailboxes: []providertest.Mailbox{
			{Name: "INBOX", Messages: msgs},
			{Name: "Archive", Messages: []providertest.Message{
				directMsg(1, "Alice <alice@example.test>", "Archived", "archived alice", now.AddDate(0, -5, 0)),
			}},
		},
	})
	ds := h.session.(provider.DirectSearcher)
	inboxRef := provider.MailboxRef{
		Logical:             h.logical,
		Provider:            mail.ProviderMailbox{ID: "INBOX", Epoch: 1},
		ExpectedUIDValidity: h.server.UIDValidity("INBOX"),
	}
	// M1: OR, NOT, and participants: must emit RFC 3501 parentheses with zero interior spaces.
	parsed, err := searchquery.Parse(`(from:alice OR participants:bob) -invoice`, now, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ds.SearchDirect(context.Background(), provider.DirectSearch{
		Query:     parsed,
		Limit:     10,
		Mailboxes: []provider.DirectSearchMailbox{{Ref: inboxRef, Role: provider.SpecialUseInbox, Floor: 2}},
	})
	if err != nil {
		t.Fatalf("strict IMAP SearchDirect = %v", err)
	}
	if len(res.Refs) != 1 || res.Refs[0].RawID != "1" {
		t.Fatalf("Refs = %+v, want UID 1", res.Refs)
	}
	for _, cmd := range h.server.Commands() {
		if strings.Contains(cmd, "( ") || strings.Contains(cmd, " )") {
			t.Fatalf("command violated RFC 3501 paren spacing: %q", cmd)
		}
	}

	// M8: A deleted/missing folder or mismatched UIDVALIDITY skips that folder, marks Partial=true, and keeps hits.
	missingRef := provider.MailboxRef{
		Logical:             h.logical,
		Provider:            mail.ProviderMailbox{ID: "DeletedFolder", Epoch: 1},
		ExpectedUIDValidity: 999,
	}
	staleArchiveRef := provider.MailboxRef{
		Logical:             h.logical,
		Provider:            mail.ProviderMailbox{ID: "Archive", Epoch: 1},
		ExpectedUIDValidity: h.server.UIDValidity("Archive") + 1,
	}
	simple, _ := searchquery.Parse(`alice`, now, time.UTC)
	partialRes, err := ds.SearchDirect(context.Background(), provider.DirectSearch{
		Query: simple,
		Limit: 10,
		Mailboxes: []provider.DirectSearchMailbox{
			{Ref: missingRef, Role: provider.SpecialUseNone, Floor: 10},
			{Ref: staleArchiveRef, Role: provider.SpecialUseArchive, Floor: 1},
			{Ref: inboxRef, Role: provider.SpecialUseInbox, Floor: 2},
		},
	})
	if err != nil {
		t.Fatalf("partial mailbox SearchDirect = %v", err)
	}
	if !partialRes.Partial {
		t.Fatalf("Partial = false, want true when missing/stale mailboxes were skipped")
	}
	if len(partialRes.Refs) != 1 || partialRes.Refs[0].Mailbox.Provider.ID != "INBOX" {
		t.Fatalf("Refs = %+v, want INBOX hit preserved despite other mailbox failures", partialRes.Refs)
	}
}

func TestSyncBaselineSinceOutlierGuardAndQuietFolderFallback(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	// M9: UID 1 has a corrupted future date, followed by 550 old messages (UID 2..551), followed by 2 recent (552..553).
	var msgs []providertest.Message
	msgs = append(msgs, directMsg(1, "Spam <s@test>", "Bad date", "outlier", now.AddDate(5, 0, 0)))
	for i := 2; i <= 551; i++ {
		msgs = append(msgs, directMsg(i, "Old <o@test>", fmt.Sprintf("Old %d", i), "old", now.AddDate(-2, 0, 0)))
	}
	msgs = append(msgs, directMsg(552, "New <n@test>", "Recent 1", "recent", now.AddDate(0, 0, -5)))
	msgs = append(msgs, directMsg(553, "New <n@test>", "Recent 2", "recent", now.AddDate(0, 0, -1)))

	// L7: Quiet folder with 25 old messages and 0 recent messages must download the newest 20 (not 0).
	var quietMsgs []providertest.Message
	for i := 1; i <= 25; i++ {
		quietMsgs = append(quietMsgs, directMsg(i, "Quiet <q@test>", fmt.Sprintf("Quiet %d", i), "quiet", now.AddDate(-1, 0, 0)))
	}

	h := startSearchHarness(t, false, providertest.Options{
		Mailboxes: []providertest.Mailbox{
			{Name: "INBOX", Messages: msgs},
			{Name: "Archive", Messages: quietMsgs},
		},
	})
	cutoff30 := now.AddDate(0, 0, -30)
	inboxPage, err := h.session.Synchronize(context.Background(), provider.SyncRequest{
		Mailbox:  provider.MailboxRef{Logical: h.logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}},
		Mode:     provider.SyncBaseline,
		PageSize: 50,
		Since:    &cutoff30,
	})
	if err != nil {
		t.Fatalf("INBOX SyncBaseline = %v", err)
	}
	if len(inboxPage.Changes) != 2 || inboxPage.Floor != 551 {
		t.Fatalf("M9 outlier guard: changes=%d floor=%d, want 2 changes and floor=551 (skipping UID 1 outlier)", len(inboxPage.Changes), inboxPage.Floor)
	}

	quietPage, err := h.session.Synchronize(context.Background(), provider.SyncRequest{
		Mailbox:  provider.MailboxRef{Logical: h.logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}},
		Mode:     provider.SyncBaseline,
		PageSize: 50,
		Since:    &cutoff30,
	})
	if err != nil {
		t.Fatalf("Archive SyncBaseline = %v", err)
	}
	if len(quietPage.Changes) != 20 || quietPage.Floor != 5 {
		t.Fatalf("L7 quiet folder fallback: changes=%d floor=%d, want 20 changes and floor=5", len(quietPage.Changes), quietPage.Floor)
	}
}
