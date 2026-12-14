package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestMailModeLiveMirrorCoordinatesExposeActiveMembershipsOnly(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	messageID := seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{
		RFCMessageID: "<m1@example.test>", Mailbox: "INBOX", UIDValidity: 7, UID: 42, Flags: []mail.MessageFlag{mail.FlagSeen},
	})
	rows, err := repository.MirrorCoordinates(ctx, liveAccount, []mail.MessageID{messageID, "missing"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
	got := rows[0]
	if got.RFCMessageID != "<m1@example.test>" || len(got.Memberships) != 1 || got.Memberships[0].MailboxPath != "INBOX" || got.Memberships[0].UIDValidity != 7 || got.Memberships[0].UID != 42 {
		t.Fatalf("coordinate = %+v", got)
	}
	if membership := got.Memberships[0]; got.MessageID != messageID || membership.LogicalMailbox != logical || fmt.Sprint(membership.Flags) != "[seen]" {
		t.Fatalf("coordinate identity = %+v", got)
	}
	other := freshLiveAccount(t, repository)
	foreign, err := repository.MirrorCoordinates(ctx, other, []mail.MessageID{messageID})
	if err != nil || len(foreign) != 0 {
		t.Fatalf("cross-account read %+v err=%v", foreign, err)
	}
}

// Every membership of a message is listed in (logical mailbox bytes, path
// bytes) order across provider accounts. A retired epoch (UIDVALIDITY
// change), a mailbox whose UIDVALIDITY was never observed, a raw ID that is
// not a canonical decimal UID, and a provider-confirmed tombstone never yield
// a coordinate, and a message left without any coordinate is omitted.
func TestMailModeLiveMirrorCoordinatesOmitRetiredEpochsAndUnaddressableRows(t *testing.T) {
	repository, logical := liveRepository(t)
	second := logicalMailboxID(t, []byte("mirror-second-logical-mailbox-01"))
	ctx := context.Background()
	shared := seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{
		MessageID: "shared", Mailbox: "[Gmail]/All Mail", UIDValidity: 3, UID: 9, Flags: []mail.MessageFlag{mail.FlagFlagged, mail.FlagSeen},
	})
	seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{MessageID: shared, Mailbox: "INBOX", UIDValidity: 7, UID: 42})
	seedLiveProjectedMessage(t, repository, liveAccount, second, liveProjectedMessage{MessageID: shared, Mailbox: "Archive", UIDValidity: 5, UID: 4294967295})
	inboxOnly := seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{RFCMessageID: "<inbox-only@example.test>", Mailbox: "INBOX", UIDValidity: 7, UID: 43})
	unobserved := seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{Mailbox: "Unobserved", UID: 1})
	for index, raw := range []string{"042", "0", "4294967296", "raw-uid", "+1"} {
		seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{MessageID: mail.MessageID(fmt.Sprintf("noncanonical-%d", index)), Mailbox: "Odd", UIDValidity: 2, RawID: raw})
	}
	tombstoned := seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{Mailbox: "Odd", UIDValidity: 2, UID: 77})
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_tombstones(account_id,message_id,purge_at,provider_confirmed,retained_until,confirmed_at) VALUES($1,$2,$3,true,$4,clock_timestamp())", liveAccount.String(), string(tombstoned), time.Now().Add(time.Hour), time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	all := []mail.MessageID{shared, inboxOnly, unobserved, tombstoned, "noncanonical-0", "noncanonical-1", "noncanonical-2", "noncanonical-3", "noncanonical-4"}
	rows, err := repository.MirrorCoordinates(ctx, liveAccount, all)
	if err != nil || len(rows) != 2 || rows[0].MessageID != inboxOnly || rows[1].MessageID != shared {
		t.Fatalf("rows=%+v err=%v; want only the two addressable messages in message ID byte order", rows, err)
	}
	if rows[0].RFCMessageID != "<inbox-only@example.test>" || rows[1].RFCMessageID != "" {
		t.Fatalf("RFC Message-IDs = %q, %q", rows[0].RFCMessageID, rows[1].RFCMessageID)
	}
	want := fmt.Sprintf("[{%v INBOX 7 42 []} {%v [Gmail]/All Mail 3 9 [flagged seen]} {%v Archive 5 4294967295 []}]", logical, logical, second)
	if logicalBytesLess(second, logical) {
		want = fmt.Sprintf("[{%v Archive 5 4294967295 []} {%v INBOX 7 42 []} {%v [Gmail]/All Mail 3 9 [flagged seen]}]", second, logical, logical)
	}
	if got := liveMembershipsString(rows[1].Memberships); got != want {
		t.Fatalf("shared memberships = %s, want %s", got, want)
	}

	// UIDVALIDITY changes on INBOX: its epoch retires. The shared message
	// keeps its other coordinates; the INBOX-only message has none left.
	checkpoint, err := repository.LoadMailboxCheckpoint(ctx, liveAccount, logical, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResetMailboxCheckpoint(ctx, liveAccount, checkpoint, 8); err != nil {
		t.Fatal(err)
	}
	rows, err = repository.MirrorCoordinates(ctx, liveAccount, all)
	if err != nil || len(rows) != 1 || rows[0].MessageID != shared || len(rows[0].Memberships) != 2 {
		t.Fatalf("rows after UIDVALIDITY change = %+v err=%v", rows, err)
	}
	for _, membership := range rows[0].Memberships {
		if membership.MailboxPath == "INBOX" {
			t.Fatalf("retired INBOX epoch still listed: %+v", rows[0].Memberships)
		}
	}

	for _, invalid := range [][]mail.MessageID{nil, make([]mail.MessageID, 201), {""}, {mail.MessageID(strings.Repeat("x", 513))}} {
		if _, err := repository.MirrorCoordinates(ctx, liveAccount, invalid); !errors.Is(err, mail.ErrConflict) {
			t.Fatalf("invalid request of %d IDs err=%v, want conflict", len(invalid), err)
		}
	}
	if _, err := repository.MirrorCoordinates(ctx, identity.AccountID{}, []mail.MessageID{shared}); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("zero account err=%v, want conflict", err)
	}
}

type liveProjectedMessage struct {
	// MessageID defaults to a unique ID; naming an existing message adds a
	// membership to it.
	MessageID    mail.MessageID
	RFCMessageID string
	Mailbox      string
	// UIDValidity 0 leaves the mailbox's observed UIDVALIDITY unset.
	UIDValidity uint32
	UID         uint32
	// RawID overrides the canonical decimal UID.
	RawID string
	Flags []mail.MessageFlag
	// ReceivedAt defaults to 2026-09-14 12:00 UTC.
	ReceivedAt time.Time
}

// seedLiveProjectedMessage commits one membership through CommitProjectionDelta
// exactly like a provider page, creating the provider mailbox at epoch 1 when
// it has none yet.
func seedLiveProjectedMessage(t *testing.T, repository *Repository, account identity.AccountID, logical identity.LogicalMailboxID, seed liveProjectedMessage) mail.MessageID {
	t.Helper()
	ctx := context.Background()
	checkpoint, err := repository.LoadMailboxCheckpoint(ctx, account, logical, seed.Mailbox)
	if errors.Is(err, mail.ErrNotFound) {
		if err := repository.EnsureProviderMailbox(ctx, account, logical, seed.Mailbox, 1); err != nil {
			t.Fatal(err)
		}
		checkpoint, err = repository.LoadMailboxCheckpoint(ctx, account, logical, seed.Mailbox)
	}
	if err != nil {
		t.Fatal(err)
	}
	rawID := seed.RawID
	if rawID == "" {
		rawID = fmt.Sprint(seed.UID)
	}
	id := seed.MessageID
	if id == "" {
		id = mail.MessageID(uuid.NewString())
	}
	delta := testDelta(logical, checkpoint.Provider.Epoch, string(id), "thread-"+string(id), rawID, "coordinates "+rawID, checkpoint.Revision)
	delta.Provider.ID, delta.Memberships[0].Provider.ID = seed.Mailbox, seed.Mailbox
	delta.ExpectedCursor, delta.Cursor = checkpoint.Cursor, checkpoint.Cursor+"+"+rawID
	delta.BaselineComplete, delta.ObservedUIDValidity = true, seed.UIDValidity
	delta.Messages[0].RFCMessageID = seed.RFCMessageID
	delta.Messages[0].ReceivedAt = time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	if !seed.ReceivedAt.IsZero() {
		delta.Messages[0].ReceivedAt = seed.ReceivedAt
	}
	delta.Memberships[0].Flags = seed.Flags
	if _, err := repository.CommitProjectionDelta(ctx, account, delta); err != nil {
		t.Fatal(err)
	}
	return id
}

// freshLiveAccount returns another Plainpost account ID. A Node schema holds
// exactly one account (node_account_singleton), so the foreign account cannot
// be registered beside liveAccount; the read must still be scoped by account
// alone and never fall back to the Node's own account.
func freshLiveAccount(t *testing.T, repository *Repository) identity.AccountID {
	t.Helper()
	account := mustAccountID(uuid.NewString())
	var registered bool
	if err := repository.pool.QueryRow(context.Background(), "SELECT EXISTS(SELECT 1 FROM node_accounts WHERE id=$1)", account.String()).Scan(&registered); err != nil || registered {
		t.Fatalf("fresh account registered=%v err=%v", registered, err)
	}
	return account
}

func liveMembershipsString(memberships []MirrorMembershipRow) string {
	parts := make([]string, 0, len(memberships))
	for _, membership := range memberships {
		parts = append(parts, fmt.Sprintf("{%v %s %d %d %v}", membership.LogicalMailbox, membership.MailboxPath, membership.UIDValidity, membership.UID, membership.Flags))
	}
	return "[" + strings.Join(parts, " ") + "]"
}

func logicalBytesLess(left, right identity.LogicalMailboxID) bool {
	return string(left.Bytes()) < string(right.Bytes())
}

// Migration 0043 indexes memberships by message, the access path of mirror
// coordinates, search membership probes and the node_messages cascade. The
// repository runs as the non-bypass owner, so the plan carries the tenant
// predicate RLS adds (0072, inlined from plainpost_current_tenant()) as the
// leading index condition 0071 made possible.
func TestMailModeLiveMembershipMessageIndexServesMessageLookups(t *testing.T) {
	repository := liveOwnerRoleRepository(t, 0)
	ctx := context.Background()
	if err := repository.EnsureAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	logical := logicalMailboxID(t, []byte("01234567890123456789012345678901"))
	messageID := seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{
		RFCMessageID: "<indexed@example.test>", Mailbox: "INBOX", UIDValidity: 7, UID: 43,
	})
	// More memberships of the account, analyzed, so the planner weighs the
	// indexes on real statistics: on a one-row table every index costs the
	// same and the tie goes to whichever index has the lowest OID.
	for uid := uint32(100); uid < 140; uid++ {
		seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{
			RFCMessageID: fmt.Sprintf("<filler-%d@example.test>", uid), Mailbox: "INBOX", UIDValidity: 7, UID: uid,
		})
	}
	if _, err := repository.raw.Exec(ctx, "ANALYZE node_memberships"); err != nil {
		t.Fatal(err)
	}
	var definition string
	if err := repository.pool.QueryRow(ctx, "SELECT indexdef FROM pg_indexes WHERE schemaname=current_schema() AND tablename='node_memberships' AND indexname='node_memberships_message'").Scan(&definition); err != nil {
		t.Fatalf("node_memberships_message index: %v", err)
	}
	if !strings.Contains(definition, "(tenant_id, account_id, message_id)") {
		t.Fatalf("node_memberships_message definition = %q, want (tenant_id, account_id, message_id)", definition)
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN SELECT 1 FROM node_memberships WHERE account_id=$1 AND message_id=$2", liveAccount.String(), string(messageID))
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "node_memberships_message") || !strings.Contains(plan.String(), "Index Cond: ((tenant_id = ") {
		t.Fatalf("membership lookup by message does not use node_memberships_message:\n%s", plan.String())
	}
}
