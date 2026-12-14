package clientapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestNodeSyncV1SnapshotVector catches a changed field, nullability rule,
// collection ordering rule, or canonical JSON representation before a page can
// cross the signed node-session-v1 boundary.
func TestNodeSyncV1SnapshotVector(t *testing.T) {
	vector := loadSnapshotVector(t)
	request, err := DecodeSnapshotRequestV1(vector.Request)
	if err != nil {
		t.Fatal(err)
	}
	if request.After != "" || request.Limit != 2 {
		t.Fatalf("snapshot request = %#v", request)
	}
	if got, err := EncodeSnapshotRequestV1(request); err != nil || !bytes.Equal(got, vector.Request) {
		t.Fatalf("snapshot request did not retain its canonical bytes: %q, %v", got, err)
	}

	page, err := DecodeSnapshotPageV1(vector.Page)
	if err != nil {
		t.Fatal(err)
	}
	if page.Revision != "7" || page.NextCursor != "cursor-002" || len(page.Messages) != 1 {
		t.Fatalf("snapshot page = %#v", page)
	}
	message := page.Messages[0]
	if message.HTMLBody.State != BodyAbsent || message.HTMLBody.Value != nil || message.TextBody.State != BodyComplete || message.TextBody.Value == nil || *message.TextBody.Value != "Done" || message.SentAt != nil || message.Attachments[0].ContentID != nil {
		t.Fatalf("snapshot nullability changed: %#v", message)
	}
	if got, err := EncodeSnapshotPageV1(page); err != nil || !bytes.Equal(got, vector.Page) {
		t.Fatalf("snapshot page did not retain its canonical bytes: %q, %v", got, err)
	}
}

// TestNodeSyncV1VectorUnsignedOperationPreimage catches a signer that must
// fabricate a signature before it can derive its canonical bytes.
func TestNodeSyncV1VectorUnsignedOperationPreimage(t *testing.T) {
	logical, err := DecodeLogicalMailboxIDV1("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8")
	if err != nil {
		t.Fatal(err)
	}
	unsigned, err := NewUnsignedOperationV2(UnsignedOperation{Actor: activity.Human(),
		AccountID: "11111111-1111-4111-8111-111111111111", AuthorityEpoch: "2",
		ClientID: "22222222-2222-4222-8222-222222222222", IdempotencyKey: "mutation-unsigned",
		IssuedAt: "2026-08-20T12:34:56Z", LogicalMailboxID: logical,
		NodeID:  "33333333-3333-4333-8333-333333333333",
		Variant: OperationVariant{Kind: "archive", MessageIDs: []string{"message-001"}}, TrustEpoch: "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	preimage, err := CanonicalUnsignedOperationV2(unsigned)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := NewSignedOperationV2(unsigned, bytes.Repeat([]byte{0x42}, 64))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := CanonicalUnsignedOperationV2(signed.Unsigned); err != nil || !bytes.Equal(got, preimage) {
		t.Fatalf("signature changed unsigned preimage: %q, %v", got, err)
	}
	if _, err := DecodeLogicalMailboxIDV1("mailbox-001"); err == nil {
		t.Fatal("arbitrary logical mailbox spelling accepted")
	}
	if _, err := DecodeLogicalMailboxIDV1("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHg"); err == nil {
		t.Fatal("31-byte logical mailbox accepted")
	}
	if _, err := DecodeLogicalMailboxIDV1("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="); err == nil {
		t.Fatal("padded logical mailbox accepted")
	}
	if _, err := DecodeLogicalMailboxIDV1("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"); err == nil {
		t.Fatal("all-zero logical mailbox accepted")
	}
}

func TestNodeSyncV1OperationVariantVectors(t *testing.T) {
	signature := bytes.Repeat([]byte{0x42}, 64)
	variants := []OperationVariant{
		{Kind: "save_draft", DraftID: "draft-001", ExpectedRevision: "0", RFC5322: []byte("From: sender@example.test\r\nTo: recipient@example.test\r\n\r\nbody")},
		{Kind: "delete_draft", DraftID: "draft-001", ExpectedRevision: "1"},
		{Kind: "send", DraftID: "draft-001", ExpectedRevision: "1"},
		{Kind: "set_labels", MessageIDs: []string{"message-001"}, AddLabelIDs: []string{"label-001"}, RemoveLabelIDs: []string{"label-002"}},
		{Kind: "set_read", MessageIDs: []string{"message-001"}, Read: boolPointer(true)},
		{Kind: "archive", MessageIDs: []string{"message-001"}},
		{Kind: "delete", MessageIDs: []string{"message-001"}},
	}
	variants[0].RFC5322Bytes = uint32(len(variants[0].RFC5322))
	for _, variant := range variants {
		t.Run(variant.Kind, func(t *testing.T) {
			value := testOperation(t, variant, signature)
			wire, err := EncodeOperationV2(value)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := DecodeOperationV2(wire); err != nil || !bytes.Equal(wire, mustEncodeOperation(t, got)) {
				t.Fatalf("operation variant did not retain canonical bytes: %v", err)
			}
		})
	}
}

func TestNodeSyncV1SaveDraftBccIsEnvelopeOnlyAndCanonical(t *testing.T) {
	variant := OperationVariant{Kind: "save_draft", DraftID: "draft-bcc", ExpectedRevision: "0", RFC5322: []byte("Message-ID: <draft-bcc@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nbody"), BCC: []string{"blind@example.test"}}
	variant.RFC5322Bytes = uint32(len(variant.RFC5322))
	operation := testOperation(t, variant, bytes.Repeat([]byte{0x42}, 64))
	wire, err := EncodeOperationV2(operation)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(wire, []byte(`"bcc":["blind@example.test"]`)) || bytes.Contains(variant.RFC5322, []byte("Bcc:")) {
		t.Fatalf("bcc wire did not remain envelope-only: %s", wire)
	}
	decoded, err := DecodeOperationV2(wire)
	if err != nil || !reflect.DeepEqual(decoded.Unsigned.Variant.BCC, variant.BCC) {
		t.Fatalf("bcc variant round trip = %#v, %v", decoded.Unsigned.Variant.BCC, err)
	}
}

func TestNodeSyncV1VectorOperationRejectsContractBreaks(t *testing.T) {
	vector := loadMutationVector(t)
	cases := []struct {
		name string
		wire []byte
	}{
		{"missing signed field", bytes.Replace(vector.CanonicalOperation, []byte(",\"trustEpoch\":\"1\""), nil, 1)},
		{"signature tamper", bytes.Replace(vector.CanonicalOperation, []byte("\"signature\":\""), []byte("\"signature\":\"="), 1)},
		{"noncanonical signature tail", bytes.Replace(vector.CanonicalOperation, []byte("A\",\"trustEpoch"), []byte("E\",\"trustEpoch"), 1)},
		{"non-RFC UUID variant", bytes.Replace(vector.CanonicalOperation, []byte("-8111-111111111111"), []byte("-7111-111111111111"), 1)},
		{"missing variant required field", bytes.Replace(vector.CanonicalOperation, []byte("\"kind\":\"archive\""), []byte("\"kind\":\"set_labels\""), 1)},
		{"unsorted message IDs", bytes.Replace(vector.CanonicalOperation, []byte("[\"message-001\"]"), []byte("[\"message-002\",\"message-001\"]"), 1)},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if _, err := DecodeOperationV2(test.wire); err == nil {
				t.Fatal("out-of-contract operation accepted")
			}
		})
	}
	invalidVariants := []OperationVariant{
		{Kind: "set_labels", MessageIDs: []string{"message-001"}, AddLabelIDs: []string{"label-001"}, RemoveLabelIDs: []string{"label-001"}},
		{Kind: "delete_draft", DraftID: "draft-001", ExpectedRevision: "0"},
		{Kind: "save_draft", DraftID: "draft-001", ExpectedRevision: "0", RFC5322: bytes.Repeat([]byte{'x'}, maxRFC5322Bytes+1), RFC5322Bytes: maxRFC5322Bytes + 1},
	}
	for _, variant := range invalidVariants {
		if err := variant.validate(); err == nil {
			t.Fatal("invalid operation variant accepted")
		}
	}
}

func TestNodeSyncV1VectorCanonicalUnicodeAndTimestampBounds(t *testing.T) {
	vectors := loadProtocolVectors(t)
	message := vectors["messageResult"]
	for _, test := range []struct {
		name string
		wire []byte
	}{
		{"raw U+2028", bytes.Replace(message, []byte("\\u2028"), []byte(" "), 1)},
		{"raw U+2029", bytes.Replace(message, []byte("\\u2029"), []byte(" "), 1)},
		{"year zero", bytes.Replace(message, []byte("0001-01-01T00:00:00Z"), []byte("0000-01-01T00:00:00Z"), 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := DecodeMessageResultV1(test.wire); err == nil {
				t.Fatal("noncanonical peer bytes accepted")
			}
		})
	}
	search, err := DecodeSearchRequestV2(vectors["searchRequestV2"])
	if err != nil || len(search.LogicalMailboxIDs) != 2 || bytes.Compare(search.LogicalMailboxIDs[0].Bytes(), search.LogicalMailboxIDs[1].Bytes()) >= 0 {
		t.Fatalf("logical mailbox raw-byte ordering changed: %#v, %v", search.LogicalMailboxIDs, err)
	}
	if _, err := DecodeSearchRequestV2(bytes.Replace(vectors["searchRequestV2"], []byte("[\"aAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\",\"0AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\"]"), []byte("[\"0AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\",\"aAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\"]"), 1)); err == nil {
		t.Fatal("base64 lexical order accepted over raw mailbox bytes")
	}
	if _, err := EncodeMessageRequestV1(MessageRequest{MessageID: strings.Repeat("é", 257)}); err == nil {
		t.Fatal("514-byte identifier accepted")
	}
}

func TestNodeSyncV1VectorDeltaAndGoogleBounds(t *testing.T) {
	vectors := loadProtocolVectors(t)
	request, err := DecodeDeltaRequestV1(vectors["deltaRequest"])
	if err != nil || request.After != "opaque-delta-tail-001" || request.Limit != 1 {
		t.Fatalf("delta request vector = %#v, %v", request, err)
	}
	delta, err := DecodeDeltaPageV1(vectors["deltaPage"])
	if err != nil || delta.NextCursor != "opaque-delta-tail-002" || len(delta.Changes) != 5 {
		t.Fatalf("delta shapes = %#v, %v", delta, err)
	}
	for _, test := range []struct{ name, from, to string }{
		{"membership IDs", "\"kind\":\"membership_removed\",\"logicalMailboxID\":\"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8\",\"messageID\":null,\"threadID\":null", "\"kind\":\"membership_removed\",\"logicalMailboxID\":\"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8\",\"messageID\":\"message-003\",\"threadID\":null"},
		{"tombstone thread", "\"kind\":\"tombstoned\",\"logicalMailboxID\":\"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8\",\"messageID\":\"message-002\",\"threadID\":null", "\"kind\":\"tombstoned\",\"logicalMailboxID\":\"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8\",\"messageID\":\"message-002\",\"threadID\":\"thread-002\""},
	} {
		if _, err := DecodeDeltaPageV1(bytes.Replace(vectors["deltaPage"], []byte(test.from), []byte(test.to), 1)); err == nil {
			t.Fatalf("%s accepted", test.name)
		}
	}
	validVerifier := strings.Repeat("a", 43)
	if _, err := EncodeGoogleProvisionRequestV1(GoogleProvisionRequest{AuthorizationCode: strings.Repeat("a", 4096), ClientID: "client-001", CodeVerifier: validVerifier, RedirectURI: "https://" + strings.Repeat("u", 2048-len("https://"))}); err != nil {
		t.Fatal(err)
	}
	for _, value := range []GoogleProvisionRequest{{AuthorizationCode: "", ClientID: "client-001", CodeVerifier: validVerifier, RedirectURI: "u"}, {AuthorizationCode: strings.Repeat("a", 4097), ClientID: "client-001", CodeVerifier: validVerifier, RedirectURI: "u"}, {AuthorizationCode: "a", ClientID: "client-001", CodeVerifier: strings.Repeat("a", 42), RedirectURI: "u"}, {AuthorizationCode: "a", ClientID: "client-001", CodeVerifier: strings.Repeat("a", 129), RedirectURI: "u"}, {AuthorizationCode: "a", ClientID: "client-001", CodeVerifier: strings.Repeat("a", 43) + "!", RedirectURI: "u"}, {AuthorizationCode: "a", ClientID: "client-001", CodeVerifier: validVerifier, RedirectURI: ""}, {AuthorizationCode: "a", ClientID: "client-001", CodeVerifier: validVerifier, RedirectURI: strings.Repeat("u", 2049)}} {
		if _, err := EncodeGoogleProvisionRequestV1(value); err == nil {
			t.Fatal("invalid Google request accepted")
		}
	}
}

func TestNodeSyncV1VectorOperationCeilingsAndRequiredMessageIDs(t *testing.T) {
	for _, variant := range []OperationVariant{{Kind: "set_labels", MessageIDs: []string{}, AddLabelIDs: []string{"label-001"}}, {Kind: "set_read", MessageIDs: []string{}, Read: boolPointer(true)}, {Kind: "archive", MessageIDs: []string{}}, {Kind: "delete", MessageIDs: []string{}}} {
		if err := variant.validate(); err == nil {
			t.Fatal("empty message IDs accepted")
		}
	}
	largest := OperationVariant{Kind: "save_draft", DraftID: strings.Repeat("\x01", maxIdentifierBytes), ExpectedRevision: "0", RFC5322: bytes.Repeat([]byte{'x'}, maxRFC5322Bytes), RFC5322Bytes: maxRFC5322Bytes}
	logical, err := DecodeLogicalMailboxIDV1("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8")
	if err != nil {
		t.Fatal(err)
	}
	unsigned, err := NewUnsignedOperationV2(UnsignedOperation{Actor: activity.Human(), AccountID: "11111111-1111-4111-8111-111111111111", AuthorityEpoch: "2", ClientID: "22222222-2222-4222-8222-222222222222", IdempotencyKey: strings.Repeat("\x01", maxIdentifierBytes), IssuedAt: "2026-08-20T12:34:56Z", LogicalMailboxID: logical, NodeID: "33333333-3333-4333-8333-333333333333", TrustEpoch: "1", Variant: largest})
	if err != nil {
		t.Fatal(err)
	}
	operation, err := NewSignedOperationV2(unsigned, bytes.Repeat([]byte{0x42}, 64))
	if err != nil {
		t.Fatal(err)
	}
	if wire, err := EncodeOperationV2(operation); err != nil || len(wire) > maxCanonicalOperationBytes {
		t.Fatalf("signed size closure = %d, %v", len(wire), err)
	}
	tooLarge := largest
	tooLarge.RFC5322 = append(tooLarge.RFC5322, 'x')
	tooLarge.RFC5322Bytes++
	if err := tooLarge.validate(); err == nil {
		t.Fatal("over-cap RFC5322 accepted")
	}
}

// TestNodeSyncV1VectorSearchReferenceAndRouteBounds catches a search service
// seam that accepts blank/control/overlong queries or treats message RFC
// references as generic 512-byte identifiers. It also pins route limits.
func TestNodeSyncV1VectorSearchReferenceAndRouteBounds(t *testing.T) {
	bounds := loadProtocolBounds(t)
	valid := SearchRequest{
		After:             strings.Repeat("c", bounds.Cursor.AcceptedBytes),
		Limit:             uint16(bounds.PageLimit.Accepted),
		LogicalMailboxIDs: []identity.LogicalMailboxID{},
		Query:             strings.Repeat("q", bounds.SearchQuery.AcceptedBytes),
	}
	if _, err := EncodeSearchRequestV2(valid); err != nil {
		t.Fatalf("maximum valid search request rejected: %v", err)
	}
	for _, query := range []string{"", "query\x01control", strings.Repeat("q", bounds.SearchQuery.RejectedBytes)} {
		invalid := valid
		invalid.Query = query
		if _, err := EncodeSearchRequestV2(invalid); err == nil {
			t.Fatalf("invalid search query accepted: %q", query)
		}
	}
	invalidCursor := valid
	invalidCursor.After = strings.Repeat("c", bounds.Cursor.RejectedBytes)
	if _, err := EncodeSearchRequestV2(invalidCursor); err == nil {
		t.Fatal("4097-byte cursor accepted")
	}
	invalidLimit := valid
	invalidLimit.Limit = uint16(bounds.PageLimit.Rejected)
	if _, err := EncodeSearchRequestV2(invalidLimit); err == nil {
		t.Fatal("page limit 201 accepted")
	}

	page, err := DecodeSnapshotPageV1(loadSnapshotVector(t).Page)
	if err != nil {
		t.Fatal(err)
	}
	message := page.Messages[0]
	message.InReplyTo = []string{strings.Repeat("i", bounds.MessageReference.AcceptedBytes)}
	message.References = []string{strings.Repeat("r", bounds.MessageReference.AcceptedBytes)}
	if err := message.validate(); err != nil {
		t.Fatalf("998-byte message references rejected: %v", err)
	}
	message.InReplyTo = []string{strings.Repeat("i", bounds.MessageReference.RejectedBytes)}
	if err := message.validate(); err == nil {
		t.Fatal("999-byte in-reply-to reference accepted")
	}
	message.InReplyTo = []string{strings.Repeat("i", bounds.MessageReference.AcceptedBytes)}
	message.References = []string{strings.Repeat("r", bounds.MessageReference.RejectedBytes)}
	if err := message.validate(); err == nil {
		t.Fatal("999-byte reference accepted")
	}
}

// TestNodeSyncV1VectorMutationIdentifierArrayBounds covers every operation
// array branch so Go and Swift cannot diverge from schema's 200-item limit.
func TestNodeSyncV1VectorMutationIdentifierArrayBounds(t *testing.T) {
	bounds := loadProtocolBounds(t)
	acceptedMessages := testIdentifiers("message", bounds.MutationIdentifierArray.AcceptedItems)
	if err := (OperationVariant{Kind: "set_labels", MessageIDs: acceptedMessages, AddLabelIDs: []string{"label-000"}}).validate(); err != nil {
		t.Fatalf("200-item message array rejected: %v", err)
	}
	rejectedMessages := testIdentifiers("message", bounds.MutationIdentifierArray.RejectedItems)
	rejectedLabels := testIdentifiers("label", bounds.MutationIdentifierArray.RejectedItems)
	for _, variant := range []OperationVariant{
		{Kind: "set_labels", MessageIDs: rejectedMessages, AddLabelIDs: []string{"label-000"}},
		{Kind: "set_labels", MessageIDs: []string{"message-000"}, AddLabelIDs: rejectedLabels},
		{Kind: "set_labels", MessageIDs: []string{"message-000"}, RemoveLabelIDs: rejectedLabels},
		{Kind: "set_read", MessageIDs: rejectedMessages, Read: boolPointer(true)},
		{Kind: "archive", MessageIDs: rejectedMessages},
		{Kind: "delete", MessageIDs: rejectedMessages},
	} {
		if err := variant.validate(); err == nil {
			t.Fatalf("201-item mutation array accepted: %#v", variant)
		}
	}
}

// TestNodeSyncV1VectorCanonicalFamilyEnvelopeBounds catches a codec that can
// create a canonical JSON family too large for the fixed Node transport.
func TestNodeSyncV1VectorCanonicalFamilyEnvelopeBounds(t *testing.T) {
	bounds := loadProtocolBounds(t)
	vectors := loadProtocolVectors(t)
	atLimit := resizedCanonicalFamily(t, vectors["messageResult"], bounds.CanonicalFamily.AcceptedBytes)
	result, err := DecodeMessageResultV1(atLimit)
	if err != nil {
		t.Fatalf("1048576-byte family rejected: %v", err)
	}
	if got, err := EncodeMessageResultV1(result); err != nil || !bytes.Equal(got, atLimit) {
		t.Fatalf("1048576-byte family did not round-trip: %d, %v", len(got), err)
	}
	overLimit := resizedCanonicalFamily(t, vectors["messageResult"], bounds.CanonicalFamily.RejectedBytes)
	if _, err := DecodeMessageResultV1(overLimit); err == nil {
		t.Fatal("1048577-byte message result accepted")
	}
	text := *result.Message.TextBody.Value + "x"
	tooLargeResult := result
	tooLargeResult.Message.TextBody.Value = &text
	if _, err := EncodeMessageResultV1(tooLargeResult); err == nil {
		t.Fatal("1048577-byte message result encoded")
	}
	overLimitPage := resizedCanonicalFamily(t, loadSnapshotVector(t).Page, bounds.CanonicalFamily.RejectedBytes)
	if _, err := DecodeSnapshotPageV1(overLimitPage); err == nil {
		t.Fatal("oversized snapshot page accepted")
	}
}

func boolPointer(value bool) *bool { return &value }

func mustEncodeOperation(t *testing.T, value Operation) []byte {
	t.Helper()
	wire, err := EncodeOperationV2(value)
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

func testOperation(t *testing.T, variant OperationVariant, signature []byte) Operation {
	t.Helper()
	logical, err := DecodeLogicalMailboxIDV1("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8")
	if err != nil {
		t.Fatal(err)
	}
	unsigned, err := NewUnsignedOperationV2(UnsignedOperation{Actor: activity.Human(), AccountID: "11111111-1111-4111-8111-111111111111", AuthorityEpoch: "2", ClientID: "22222222-2222-4222-8222-222222222222", IdempotencyKey: "mutation-variant", IssuedAt: "2026-08-20T12:34:56Z", LogicalMailboxID: logical, NodeID: "33333333-3333-4333-8333-333333333333", TrustEpoch: "1", Variant: variant})
	if err != nil {
		t.Fatal(err)
	}
	value, err := NewSignedOperationV2(unsigned, signature)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// TestNodeSyncV1RejectsNonCanonicalWire names the protocol breaks the codecs
// must reject rather than normalize: widened objects, duplicate keys, invalid
// text/encodings, and disallowed scalar/collection boundary values.
func TestNodeSyncV1VectorRejectsNonCanonicalWire(t *testing.T) {
	snapshot := loadSnapshotVector(t)
	mutation := loadMutationVector(t)
	cases := []struct {
		name string
		wire []byte
		read func([]byte) error
	}{
		{"unknown snapshot field", []byte("{\"after\":\"\",\"extra\":true,\"kind\":\"node-sync.snapshot-request.v1\",\"limit\":2}"), func(raw []byte) error { _, err := DecodeSnapshotRequestV1(raw); return err }},
		{"duplicate snapshot field", []byte("{\"after\":\"\",\"after\":\"\",\"kind\":\"node-sync.snapshot-request.v1\",\"limit\":2}"), func(raw []byte) error { _, err := DecodeSnapshotRequestV1(raw); return err }},
		{"noncanonical whitespace", append(append([]byte(nil), snapshot.Request...), '\n'), func(raw []byte) error { _, err := DecodeSnapshotRequestV1(raw); return err }},
		{"invalid utf8", []byte{'{', '"', 'a', 'f', 't', 'e', 'r', '"', ':', '"', 0xff, '"', '}'}, func(raw []byte) error { _, err := DecodeSnapshotRequestV1(raw); return err }},
		{"nul identifier", bytes.Replace(snapshot.Page, []byte("\"id\":\"message-001\""), []byte("\"id\":\"message\\u0000-001\""), 1), func(raw []byte) error { _, err := DecodeSnapshotPageV1(raw); return err }},
		{"overlong identifier", bytes.Replace(snapshot.Page, []byte("\"id\":\"message-001\""), []byte(fmt.Sprintf("\"id\":\"%s\"", strings.Repeat("m", 513))), 1), func(raw []byte) error { _, err := DecodeSnapshotPageV1(raw); return err }},
		{"zero revision", bytes.Replace(snapshot.Page, []byte("\"revision\":\"7\""), []byte("\"revision\":\"0\""), 1), func(raw []byte) error { _, err := DecodeSnapshotPageV1(raw); return err }},
		{"fractional timestamp", bytes.Replace(snapshot.Page, []byte("\"receivedAt\":\"2026-08-20T12:34:56Z\""), []byte("\"receivedAt\":\"2026-08-20T12:34:56.1Z\""), 1), func(raw []byte) error { _, err := DecodeSnapshotPageV1(raw); return err }},
		{"unsorted flags", bytes.Replace(snapshot.Page, []byte("\"flags\":[\"answered\",\"seen\"]"), []byte("\"flags\":[\"seen\",\"answered\"]"), 1), func(raw []byte) error { _, err := DecodeSnapshotPageV1(raw); return err }},
		{"oversized cursor", bytes.Replace(snapshot.Request, []byte("\"after\":\"\""), []byte(fmt.Sprintf("\"after\":\"%s\"", strings.Repeat("c", 4097))), 1), func(raw []byte) error { _, err := DecodeSnapshotRequestV1(raw); return err }},
		{"padded base64url", bytes.Replace(mutation.Request, []byte("\"canonicalOperation\":\""), []byte("\"canonicalOperation\":\"="), 1), func(raw []byte) error { _, err := DecodeMutationRequestV1(raw); return err }},
		{"mismatched canonical-operation size", bytes.Replace(mutation.Request, []byte(fmt.Sprintf("\"canonicalOperationBytes\":%d", len(mutation.CanonicalOperation))), []byte(fmt.Sprintf("\"canonicalOperationBytes\":%d", len(mutation.CanonicalOperation)-1)), 1), func(raw []byte) error { _, err := DecodeMutationRequestV1(raw); return err }},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if err := test.read(test.wire); err == nil {
				t.Fatal("out-of-contract wire accepted")
			}
		})
	}
}

// TestNodeSyncV1AllFamilyVectors freezes every declared closed route family.
// A route may be path/query-bound at HTTP integration time, but this test
// makes its semantic request representation a peer-reviewed wire contract now.
func TestNodeSyncV1AllFamilyVectors(t *testing.T) {
	vectors := loadProtocolVectors(t)
	roundTripVector(t, vectors["snapshotRequest"], DecodeSnapshotRequestV1, EncodeSnapshotRequestV1)
	roundTripVector(t, vectors["deltaRequest"], DecodeDeltaRequestV1, EncodeDeltaRequestV1)
	roundTripVector(t, vectors["searchRequestV2"], DecodeSearchRequestV2, EncodeSearchRequestV2)
	roundTripVector(t, vectors["messageRequest"], DecodeMessageRequestV1, EncodeMessageRequestV1)
	roundTripVector(t, vectors["attachmentRequest"], DecodeAttachmentRequestV1, EncodeAttachmentRequestV1)
	roundTripVector(t, vectors["googleProvisionRequest"], DecodeGoogleProvisionRequestV1, EncodeGoogleProvisionRequestV1)
	roundTripVector(t, vectors["mailboxAssignmentsRequest"], DecodeMailboxAssignmentsRequestV1, EncodeMailboxAssignmentsRequestV1)
	roundTripVector(t, vectors["statusRequest"], DecodeStatusRequestV1, EncodeStatusRequestV1)
	roundTripVector(t, vectors["snapshotPage"], DecodeSnapshotPageV1, EncodeSnapshotPageV1)
	roundTripVector(t, vectors["deltaPage"], DecodeDeltaPageV1, EncodeDeltaPageV1)
	roundTripVector(t, vectors["messageResult"], DecodeMessageResultV1, EncodeMessageResultV1)
	roundTripVector(t, vectors["attachmentResult"], DecodeAttachmentResultV1, EncodeAttachmentResultV1)
	roundTripVector(t, vectors["mutationResult"], DecodeMutationResultV1, EncodeMutationResultV1)
	roundTripVector(t, vectors["googleProvisionResult"], DecodeGoogleProvisionResultV1, EncodeGoogleProvisionResultV1)
	roundTripVector(t, vectors["mailboxAssignmentsResult"], DecodeMailboxAssignmentsResultV1, EncodeMailboxAssignmentsResultV1)
	roundTripVector(t, vectors["statusResult"], DecodeStatusResultV1, EncodeStatusResultV1)
	roundTripVector(t, vectors["problem"], DecodeProblemV1, EncodeProblemV1)
	for _, wire := range loadProblemVectors(t) {
		roundTripVector(t, wire, DecodeProblemV1, EncodeProblemV1)
	}
}

func TestMailboxAssignmentsCarryAuthenticatedAuthorityEpoch(t *testing.T) {
	logical := identity.LogicalMailboxID{}
	copy(logical[:], bytes.Repeat([]byte{9}, 32))
	value := MailboxAssignmentsResult{Assignments: []DiscoveredMailbox{{
		DisplayName: "Inbox", LogicalMailboxID: &logical,
		MailboxHandle: strings.Repeat("B", 43), Role: "inbox", AuthorityEpoch: "12",
	}}}
	raw, err := EncodeMailboxAssignmentsResultV1(value)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeMailboxAssignmentsResultV1(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := decoded.Assignments[0].AuthorityEpoch; got != "12" {
		t.Fatalf("authority epoch = %q, want 12", got)
	}
}

func roundTripVector[T any](t *testing.T, wire []byte, decode func([]byte) (T, error), encode func(T) ([]byte, error)) {
	t.Helper()
	value, err := decode(wire)
	if err != nil {
		t.Fatal(err)
	}
	got, err := encode(value)
	if err != nil || !bytes.Equal(got, wire) {
		t.Fatalf("canonical family did not round-trip: %q, %v", got, err)
	}
}

type snapshotVector struct {
	Request []byte
	Page    []byte
}

func loadSnapshotVector(t *testing.T) snapshotVector {
	t.Helper()
	var fixture struct {
		Kind, SnapshotPage, SnapshotRequest string
		SchemaVersion                       int
	}
	loadFixture(t, "snapshot-v1.json", &fixture)
	if fixture.Kind != "node-sync-v1.snapshot-vector" || fixture.SchemaVersion != 1 {
		t.Fatal("snapshot vector header is invalid")
	}
	return snapshotVector{Request: vectorBase64URL(t, fixture.SnapshotRequest), Page: vectorBase64URL(t, fixture.SnapshotPage)}
}

type mutationVector struct {
	CanonicalOperation []byte
	Request            []byte
	Transcript         []byte
	Operations         []mutationOperationVector
}

type mutationOperationVector struct {
	Name                           string
	CanonicalOperation, Transcript []byte
}

// loadMutationVector reads mutation-v2.json: the person's archive case
// (operation-v2-transcript-human) and every kind-* case.
func loadMutationVector(t *testing.T) mutationVector {
	t.Helper()
	vectors, err := contracttest.Load("node-sync-v1", "mutation-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector mutationVector
	for _, c := range vectors.Cases {
		var input mutationV2Input
		var expect mutationV2Expect
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &expect)
		switch {
		case c.ID == "operation-v2-transcript-human":
			vector.CanonicalOperation, vector.Request, vector.Transcript = []byte(input.Operation), []byte(expect.MutationRequest), vectorBase64URL(t, expect.Transcript)
			if !bytes.Equal(vector.Request, mustCanonicalMutationRequest(t, vector.CanonicalOperation)) {
				t.Fatal("mutation request is not canonical")
			}
		case strings.HasPrefix(c.ID, "kind-"):
			vector.Operations = append(vector.Operations, mutationOperationVector{Name: c.ID, CanonicalOperation: []byte(input.Operation), Transcript: vectorBase64URL(t, expect.Transcript)})
		}
	}
	if vector.CanonicalOperation == nil || len(vector.Operations) != 14 {
		t.Fatalf("mutation-v2.json: %d kind cases", len(vector.Operations))
	}
	return vector
}

func mustCanonicalMutationRequest(t *testing.T, operation []byte) []byte {
	t.Helper()
	request, err := EncodeMutationRequestV1(MutationRequest{CanonicalOperation: operation})
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func loadProtocolVectors(t *testing.T) map[string][]byte {
	t.Helper()
	var fixture struct {
		Families      map[string]string
		Kind          string
		SchemaVersion int
	}
	loadFixture(t, "protocol-v1.json", &fixture)
	if fixture.Kind != "node-sync-v1.protocol-vectors" || fixture.SchemaVersion != 1 || len(fixture.Families) != 18 {
		t.Fatal("protocol vector header is invalid")
	}
	result := make(map[string][]byte, len(fixture.Families))
	for name, wire := range fixture.Families {
		result[name] = []byte(wire)
	}
	return result
}

func loadProblemVectors(t *testing.T) [][]byte {
	t.Helper()
	var fixture struct{ Problems []string }
	loadFixture(t, "protocol-v1.json", &fixture)
	if len(fixture.Problems) != 5 {
		t.Fatal("problem vectors are incomplete")
	}
	result := make([][]byte, len(fixture.Problems))
	for index, value := range fixture.Problems {
		result[index] = []byte(value)
	}
	return result
}

type protocolBounds struct {
	CanonicalFamily         struct{ AcceptedBytes, RejectedBytes int }
	Cursor                  struct{ AcceptedBytes, RejectedBytes int }
	MessageReference        struct{ AcceptedBytes, RejectedBytes int }
	MutationIdentifierArray struct{ AcceptedItems, RejectedItems int }
	PageLimit               struct{ Accepted, Rejected int }
	SearchQuery             struct{ AcceptedBytes, RejectedBytes int }
}

func loadProtocolBounds(t *testing.T) protocolBounds {
	t.Helper()
	var fixture struct{ Bounds protocolBounds }
	loadFixture(t, "protocol-v1.json", &fixture)
	bounds := fixture.Bounds
	if bounds.CanonicalFamily.AcceptedBytes != 1048576 || bounds.CanonicalFamily.RejectedBytes != 1048577 || bounds.Cursor.AcceptedBytes != 4096 || bounds.Cursor.RejectedBytes != 4097 || bounds.MessageReference.AcceptedBytes != 998 || bounds.MessageReference.RejectedBytes != 999 || bounds.MutationIdentifierArray.AcceptedItems != 200 || bounds.MutationIdentifierArray.RejectedItems != 201 || bounds.PageLimit.Accepted != 200 || bounds.PageLimit.Rejected != 201 || bounds.SearchQuery.AcceptedBytes != 4096 || bounds.SearchQuery.RejectedBytes != 4097 {
		t.Fatal("protocol boundary fixture is invalid")
	}
	return bounds
}

func testIdentifiers(prefix string, count int) []string {
	values := make([]string, count)
	for index := range values {
		values[index] = fmt.Sprintf("%s-%03d", prefix, index)
	}
	return values
}

func resizedCanonicalFamily(t *testing.T, raw []byte, length int) []byte {
	t.Helper()
	emptyBody := bytes.Replace(raw, []byte(`"value":"Done"`), []byte(`"value":""`), 1)
	replacementLength := length - len(emptyBody)
	if replacementLength < 0 {
		t.Fatal("canonical family fixture is already too large")
	}
	replacement := []byte(`"value":"` + strings.Repeat("x", replacementLength) + `"`)
	result := bytes.Replace(emptyBody, []byte(`"value":""`), replacement, 1)
	if len(result) != length {
		t.Fatalf("canonical family length = %d, want %d", len(result), length)
	}
	return result
}

func loadFixture(t *testing.T, name string, destination any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "node-sync-v1", "fixtures", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, destination); err != nil {
		t.Fatal(err)
	}
}

func vectorBase64URL(t *testing.T, value string) []byte {
	t.Helper()
	result, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || base64.RawURLEncoding.EncodeToString(result) != value {
		t.Fatal("vector value is not canonical raw base64url")
	}
	return result
}

func TestDecodeStatusResultV1AcceptsLegacyShape(t *testing.T) {
	raw := []byte(`{"kind":"node-sync.status-result.v1","revision":"2","state":"ready"}`)
	value, err := DecodeStatusResultV1(raw)
	if err != nil {
		t.Fatalf("legacy status decode: %v", err)
	}
	if value.Revision != "2" || value.State != "ready" || value.SyncLag != "unknown" || value.Reachability != "unknown" || value.Assignments == nil {
		t.Fatalf("legacy status defaults = %#v", value)
	}
}

func TestDecodeStatusResultV1RejectsPartialRichShape(t *testing.T) {
	raw := []byte(`{"assignments":[],"kind":"node-sync.status-result.v1","revision":"2","state":"ready","version":"node-sync-v1"}`)
	if _, err := DecodeStatusResultV1(raw); err == nil {
		t.Fatal("partial rich status was accepted")
	}
}

func TestDraftStateV1CarriesOnlyDurableLocalRevision(t *testing.T) {
	want := DraftState{DraftID: "existing-draft", Revision: "4", State: "appended"}
	raw, err := EncodeDraftStateV1(want)
	if err != nil {
		t.Fatalf("encode draft state: %v", err)
	}
	got, err := DecodeDraftStateV1(raw)
	if err != nil {
		t.Fatalf("decode draft state: %v", err)
	}
	if got != want {
		t.Fatalf("draft state = %#v, want %#v", got, want)
	}
	if bytes.Contains(raw, []byte("subject")) || bytes.Contains(raw, []byte("body")) {
		t.Fatal("draft state must not expose draft content")
	}
}

// The problem reader vectors pin the strict codec's answer for the optional
// closed reason: a known reason round-trips byte for byte, anything else
// (unknown, empty, null) is rejected. The app's reader answers are pinned on
// the Swift side.
func TestProblemReasonVectorsMatchTheStrictCodec(t *testing.T) {
	var fixture struct {
		ReaderVectors []struct{ Name, Family, Expect, Wire string }
	}
	loadFixture(t, "protocol-v1.json", &fixture)
	seen := 0
	for _, vector := range fixture.ReaderVectors {
		if vector.Family != "problem" {
			continue
		}
		seen++
		decoded, err := DecodeProblemV1([]byte(vector.Wire))
		if (err == nil) != (vector.Expect == "accept") {
			t.Fatalf("%s: DecodeProblemV1() = %#v, %v; want %s", vector.Name, decoded, err, vector.Expect)
		}
		if err != nil {
			continue
		}
		encoded, err := EncodeProblemV1(decoded)
		if err != nil || string(encoded) != vector.Wire {
			t.Fatalf("%s: re-encoded %s, %v; want %s", vector.Name, encoded, err, vector.Wire)
		}
	}
	if seen < 10 {
		t.Fatalf("problem reader vectors = %d, want the reason vectors too", seen)
	}
	if _, err := EncodeProblemV1(Problem{Category: ProblemUnavailable, Reason: "provider_on_fire"}); err == nil {
		t.Fatal("EncodeProblemV1 accepted a reason outside the closed vocabulary")
	}
}

// The hosted reasons are problem reasons, not categories: a hosted Node that cannot
// offer a provider method refuses with invalid_request, and a paused or suspended
// hosted Node with unavailable. /v1/mail/accounts never reports them.
func TestProblemReasonsRoundTripNewHostedReasons(t *testing.T) {
	reasons := map[ProblemReason]string{
		ReasonProviderMethodUnavailable: "provider_method_unavailable",
		ReasonHostedPaused:              "hosted_paused",
		ReasonHostedSuspended:           "hosted_suspended",
	}
	for reason, wire := range reasons {
		if string(reason) != wire {
			t.Fatalf("reason %q, want %q", reason, wire)
		}
		for _, category := range []NodeSyncProblem{ProblemInvalidRequest, ProblemUnavailable} {
			want := `{"category":"` + string(category) + `","kind":"node-sync.problem.v1","reason":"` + wire + `"}`
			encoded, err := EncodeProblemV1(Problem{Category: category, Reason: reason})
			if err != nil || string(encoded) != want {
				t.Fatalf("EncodeProblemV1(%s, %s) = %s, %v; want %s", category, reason, encoded, err, want)
			}
			decoded, err := DecodeProblemV1(encoded)
			if err != nil || decoded != (Problem{Category: category, Reason: reason}) {
				t.Fatalf("DecodeProblemV1(%s) = %#v, %v", encoded, decoded, err)
			}
		}
		if reason.validForAccount() {
			t.Fatalf("%s is valid for an account; /v1/mail/accounts never reports it", reason)
		}
	}
}

func TestStatusResultCarriesAnOptionalTrustHead(t *testing.T) {
	base := StatusResult{Revision: "3", State: "ready", Assignments: []DiscoveredMailbox{}}
	plain, err := EncodeStatusResultV1(base)
	if err != nil || bytes.Contains(plain, []byte("trustHead")) {
		t.Fatalf("status without a head = %s, %v", plain, err)
	}
	if decoded, err := DecodeStatusResultV1(plain); err != nil || decoded.TrustHead != nil {
		t.Fatalf("decode without a head = %+v, %v", decoded, err)
	}
	withHead := base
	withHead.TrustHead = &TrustHeadCheckpoint{Epoch: "1", Revision: "4", CommitDigest: base64.RawURLEncoding.EncodeToString(make([]byte, 32))}
	wire, err := EncodeStatusResultV1(withHead)
	if err != nil || !bytes.Contains(wire, []byte(`"trustHead":{"commitDigest":`)) {
		t.Fatalf("status with a head = %s, %v", wire, err)
	}
	decoded, err := DecodeStatusResultV1(wire)
	if err != nil || decoded.TrustHead == nil || *decoded.TrustHead != *withHead.TrustHead {
		t.Fatalf("decode with a head = %+v, %v", decoded.TrustHead, err)
	}
	bad := withHead
	bad.TrustHead = &TrustHeadCheckpoint{Epoch: "0", Revision: "4", CommitDigest: withHead.TrustHead.CommitDigest}
	if _, err := EncodeStatusResultV1(bad); err == nil {
		t.Fatal("encoded a zero epoch")
	}
}

// A Gmail account already on the Node with the other sign-in is a conflict that
// names the clash, so the app can offer to remove that account.
func TestProblemReasonProviderSignInMismatchIsAConflictReason(t *testing.T) {
	want := `{"category":"conflict","kind":"node-sync.problem.v1","reason":"provider_sign_in_mismatch"}`
	encoded, err := EncodeProblemV1(Problem{Category: ProblemConflict, Reason: ReasonProviderSignInMismatch})
	if err != nil || string(encoded) != want {
		t.Fatalf("EncodeProblemV1 = %s, %v", encoded, err)
	}
	if decoded, err := DecodeProblemV1(encoded); err != nil || decoded != (Problem{Category: ProblemConflict, Reason: ReasonProviderSignInMismatch}) {
		t.Fatalf("DecodeProblemV1 = %#v, %v", decoded, err)
	}
	if ReasonProviderSignInMismatch.validForAccount() {
		t.Fatal("/v1/mail/accounts never reports a sign-in mismatch")
	}
	mismatch := provider.NewError(provider.TagConflict, provider.RetryNever, 0, nil)
	mismatch.Detail = provider.DetailSignInMismatch
	for _, mapped := range []error{mapGoogleSetupError(mismatch), mapGoogleImportError(mismatch, false)} {
		if ProblemCategory(mapped) != ProblemConflict || ProblemReasonOf(mapped) != ReasonProviderSignInMismatch {
			t.Fatalf("mapped = %v", mapped)
		}
	}
	if mapped := mapGoogleSetupError(provider.NewError(provider.TagConflict, provider.RetryNever, 0, nil)); ProblemReasonOf(mapped) != "" {
		t.Fatalf("a plain conflict carried reason %q", ProblemReasonOf(mapped))
	}
}
