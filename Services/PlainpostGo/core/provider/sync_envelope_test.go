package provider

import (
	"errors"
	"testing"
)

const syncTestStructure = `("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "8BIT" 5 1 NIL NIL NIL)`

// A Gmail label is free text. Matching fields by substring found "UID " inside
// a label and mismatched the message's UID, which failed the page.
func TestSyncEnvelopeReadsFieldsByTokenNotSubstring(t *testing.T) {
	line := `* 1 FETCH (X-GM-LABELS ("UID 9" "BODYSTRUCTURE x" \Inbox) UID 2 FLAGS (\Seen) INTERNALDATE "10-Aug-2026 12:34:56 +0000" X-GM-MSGID 11 X-GM-THRID 12 BODYSTRUCTURE ` + syncTestStructure + `)`
	envelope, err := parseSyncEnvelope([]string{line}, ProviderGmail, "2")
	if err != nil {
		t.Fatalf("parseSyncEnvelope() = %v", err)
	}
	if envelope.providerStableID != "11" || envelope.providerThreadID != "12" || len(envelope.labels) != 3 || len(envelope.flags) != 1 || len(envelope.descriptors) != 1 {
		t.Fatalf("envelope = %#v", envelope)
	}
}

// Servers send unsolicited FETCH responses (another message's flags changed)
// and may split one message's data over two responses.
func TestSyncEnvelopeIgnoresUnsolicitedAndMergesDuplicateFetches(t *testing.T) {
	lines := []string{
		`* 7 FETCH (FLAGS (\Deleted))`,
		`* 3 FETCH (UID 30 FLAGS ())`,
		`* 1 FETCH (UID 2 FLAGS (\Seen) INTERNALDATE "10-Aug-2026 12:34:56 +0000")`,
		`* 1 FETCH (UID 2 BODYSTRUCTURE ` + syncTestStructure + `)`,
	}
	envelope, err := parseSyncEnvelope(lines, ProviderGeneric, "2")
	if err != nil {
		t.Fatalf("parseSyncEnvelope() = %v", err)
	}
	if len(envelope.flags) != 1 || len(envelope.descriptors) != 1 {
		t.Fatalf("envelope = %#v", envelope)
	}
}

// A UID expunged between SEARCH and FETCH has no FETCH response at all. That
// is an expunge, not a protocol failure.
func TestSyncEnvelopeReportsAMissingMessage(t *testing.T) {
	_, err := parseSyncEnvelope([]string{`* 7 FETCH (FLAGS (\Deleted))`}, ProviderGeneric, "2")
	if !errors.Is(err, errSyncMessageMissing) {
		t.Fatalf("parseSyncEnvelope() = %v, want errSyncMessageMissing", err)
	}
}

func TestSyncEnvelopeAcceptsANilBodySize(t *testing.T) {
	line := `* 1 FETCH (UID 2 FLAGS () INTERNALDATE "10-Aug-2026 12:34:56 +0000" BODYSTRUCTURE ("TEXT" "PLAIN" NIL NIL NIL "8BIT" NIL 1 NIL NIL NIL))`
	envelope, err := parseSyncEnvelope([]string{line}, ProviderGeneric, "2")
	if err != nil || len(envelope.descriptors) != 1 || envelope.descriptors[0].DeclaredSize != 0 {
		t.Fatalf("parseSyncEnvelope() = %#v, %v", envelope, err)
	}
}

// A malformed FETCH for the requested UID is a per-message protocol error,
// never mistaken for an expunge.
func TestSyncEnvelopeMalformedFetchIsNotAnExpunge(t *testing.T) {
	_, err := parseSyncEnvelope([]string{`* 1 FETCH (UID 2 FLAGS (\Seen) INTERNALDATE "unterminated)`}, ProviderGeneric, "2")
	if err == nil || errors.Is(err, errSyncMessageMissing) {
		t.Fatalf("parseSyncEnvelope() = %v, want a protocol error", err)
	}
}
