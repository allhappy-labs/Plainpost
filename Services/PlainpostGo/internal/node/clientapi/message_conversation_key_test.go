package clientapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"
)

// portableKey is conversation-key-v1's cv1_ formula, worked out here rather than taken from convkey.
func portableKey(root string) string {
	sum := sha256.Sum256([]byte("plainpost.conversation-key.v1\x00" + root))
	return "cv1_" + hex.EncodeToString(sum[:])[:40]
}

// A message carries the key node_messages stores for it (the conversation-state design, §2.2, D7).
func TestMapMessageServesTheStoredConversationKey(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000051")
	item := clientProjectionMessage("message-51", time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC), clientMailbox(t, 51))
	item.Message.RFCMessageID = "<own@example.test>"
	item.ConversationKey = portableKey("<stored-root@example.test>")
	service := newContentService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(51)}, &clientContentCapabilities{}, &clientContentSearch{account: principal.AccountID})
	message, err := service.mapMessage(context.Background(), principal.AccountID, item)
	if err != nil || message.ConversationKey != item.ConversationKey {
		t.Fatalf("mapMessage() = %q, %v; want the stored key %q", message.ConversationKey, err, item.ConversationKey)
	}
}

// A row stored before 0106 that the backfill hasn't reached has no stored key: the message is keyed from the same
// stored headers, before the wire narrows them. Its References root is the first of 201 entries, one more than the
// wire carries (conformMessageLists keeps the last 200), so the device could not compute this key from what it
// receives; the Node's key is the one it stores.
func TestMapMessageKeysARowTheBackfillHasNotReachedFromItsFullHeaders(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000052")
	item := clientProjectionMessage("message-52", time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC), clientMailbox(t, 52))
	item.Message.RFCMessageID = "<own@example.test>"
	item.Message.References = []string{"<root@example.test>"}
	for index := 1; index <= int(MaxPageSize); index++ {
		item.Message.References = append(item.Message.References, fmt.Sprintf("<reply-%03d@example.test>", index))
	}
	service := newContentService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(52)}, &clientContentCapabilities{}, &clientContentSearch{account: principal.AccountID})
	message, err := service.mapMessage(context.Background(), principal.AccountID, item)
	if err != nil {
		t.Fatal(err)
	}
	if len(message.References) != int(MaxPageSize) || message.References[0] != "<reply-001@example.test>" {
		t.Fatalf("wire references = %d starting %q; want the last %d", len(message.References), message.References[0], MaxPageSize)
	}
	if want := portableKey("<root@example.test>"); message.ConversationKey != want {
		t.Fatalf("conversation key = %q, want the full References root's %q", message.ConversationKey, want)
	}
}

// The bare envelope a message the strict family can't carry is served as keeps its key.
func TestMinimalWireMessageKeepsTheConversationKey(t *testing.T) {
	full := clientAPIHTTPMessage("<envelope@example.test>")
	full.ConversationKey = portableKey("<envelope@example.test>")
	if minimal := minimalWireMessage(full); minimal.ConversationKey != full.ConversationKey || minimal.validate() != nil {
		t.Fatalf("minimal envelope key = %q (valid: %v), want %q", minimal.ConversationKey, minimal.validate(), full.ConversationKey)
	}
}

// protocol-v1.json's messageResult reader vectors, on the Node's strict codec: an accept round-trips byte for byte.
func TestMessageResultReaderVectorsMatchTheStrictCodec(t *testing.T) {
	var fixture struct {
		ReaderVectors []struct{ Name, Family, Expect, Wire string }
	}
	loadFixture(t, "protocol-v1.json", &fixture)
	seen := 0
	for _, vector := range fixture.ReaderVectors {
		if vector.Family != "messageResult" {
			continue
		}
		seen++
		decoded, err := DecodeMessageResultV1([]byte(vector.Wire))
		accepted := err == nil
		if accepted {
			encoded, encodeErr := EncodeMessageResultV1(decoded)
			accepted = encodeErr == nil && string(encoded) == vector.Wire
		}
		if accepted != (vector.Expect == "accept") {
			t.Fatalf("%s: strict codec accepted = %t (%v), want %s", vector.Name, accepted, err, vector.Expect)
		}
	}
	if seen < 10 {
		t.Fatalf("messageResult reader vectors = %d, want the conversation key vectors", seen)
	}
}
