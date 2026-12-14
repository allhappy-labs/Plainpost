package clientapi

import (
	"crypto/sha256"
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestAccountDeltaCursorBindsEachAccountOnItsOwn(t *testing.T) {
	var key [sha256.Size]byte
	key[0] = 7
	a, b := clientMailbox(t, 1), clientMailbox(t, 2)
	scope := []projectionScope{
		{LogicalMailbox: a, ProviderMailboxID: "INBOX", ProviderEpoch: 1, LogicalCreatedAt: 10},
		{LogicalMailbox: b, ProviderMailboxID: "INBOX", ProviderEpoch: 1, LogicalCreatedAt: 20},
	}
	entries, _, ok := accountScopes(key, scope)
	if !ok || len(entries) != 2 {
		t.Fatalf("entries %v %v", entries, ok)
	}
	cursor := accountDeltaCursor{restoreGeneration: 3, base: 5, limit: 50, afterRevision: 5, afterOrdinal: -1, accounts: entries}
	sealed, err := encodeAccountDeltaCursor(key, cursor)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := decodeAccountDeltaCursor(key, sealed)
	if err != nil || opened.restoreGeneration != 3 || opened.base != 5 || !slices.Equal(opened.accounts, entries) {
		t.Fatalf("round trip %+v, %v", opened, err)
	}
	if _, err := decodeDeltaCursor(key, sealed); err == nil {
		t.Fatal("a per-account cursor read as a whole-scope one")
	}
	var other [sha256.Size]byte
	if _, err := decodeAccountDeltaCursor(other, sealed); err == nil {
		t.Fatal("a cursor sealed under another key opened")
	}

	for _, c := range []struct {
		name  string
		scope []projectionScope
		want  []identity.LogicalMailboxID
	}{
		{"unchanged", scope, nil},
		{"a folder joins b", append(slices.Clone(scope), projectionScope{LogicalMailbox: b, ProviderMailboxID: "Snoozed", ProviderEpoch: 1, LogicalCreatedAt: 20}), []identity.LogicalMailboxID{b}},
		{"b's UIDVALIDITY changes", []projectionScope{scope[0], {LogicalMailbox: b, ProviderMailboxID: "INBOX", ProviderEpoch: 2, LogicalCreatedAt: 20}}, []identity.LogicalMailboxID{b}},
		{"b removed and added again", []projectionScope{scope[0], {LogicalMailbox: b, ProviderMailboxID: "INBOX", ProviderEpoch: 1, LogicalCreatedAt: 30}}, []identity.LogicalMailboxID{b}},
		{"b removed", scope[:1], nil},
		{"c added", append(slices.Clone(scope), projectionScope{LogicalMailbox: clientMailbox(t, 3), ProviderMailboxID: "INBOX", ProviderEpoch: 1, LogicalCreatedAt: 40}), []identity.LogicalMailboxID{clientMailbox(t, 3)}},
	} {
		reset, err := opened.resetAccounts(key, c.scope)
		if err != nil || !slices.Equal(reset, c.want) {
			t.Fatalf("%s: reset %v, %v; want %v", c.name, reset, err, c.want)
		}
	}
}

func TestAccountDeltaCursorRefusesMoreAccountsThanItBinds(t *testing.T) {
	var key [sha256.Size]byte
	var scope []projectionScope
	for index := range maxCursorAccounts + 1 {
		raw := make([]byte, 32)
		raw[0], raw[1], raw[31] = byte(index>>8), byte(index), 1
		logical, err := identity.NewLogicalMailboxID(raw)
		if err != nil {
			t.Fatal(err)
		}
		scope = append(scope, projectionScope{LogicalMailbox: logical, ProviderMailboxID: "INBOX", ProviderEpoch: 1})
	}
	entries, _, _ := accountScopes(key, scope)
	if _, err := encodeAccountDeltaCursor(key, accountDeltaCursor{base: 1, limit: 200, afterRevision: 1, afterOrdinal: -1, accounts: entries}); err == nil {
		t.Fatal("a cursor of more accounts than it binds was sealed")
	}
	sealed, err := encodeAccountDeltaCursor(key, accountDeltaCursor{base: 1, limit: 200, afterRevision: 1, afterOrdinal: -1, accounts: entries[:maxCursorAccounts]})
	if err != nil || len(sealed) > maxCursorBytes {
		t.Fatalf("the largest cursor is %d bytes, %v; want at most %d", len(sealed), err, maxCursorBytes)
	}
	service := &Service{}
	next, err := service.nextDeltaCursor(key, deltaCursor{base: 1, limit: 200, afterRevision: 1, afterOrdinal: -1}, true, postgres.ClientProjectionDeltaPage{Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeDeltaCursor(key, next); err != nil {
		t.Fatalf("over the bound the cursor isn't the whole-scope one: %v", err)
	}
}
