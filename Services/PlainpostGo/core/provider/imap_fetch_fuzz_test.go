package provider

import (
	"strings"
	"testing"
)

// imapFetchSeeds are FETCH lines the parsers meet: a plain envelope and BODYSTRUCTURE, a multipart, a message/rfc822
// part, Gmail's labels, and the hostile shapes (PRV-1's nesting, unterminated lists and quotes, control bytes). More
// seeds sit in testdata/fuzz/FuzzIMAPFetchResponse.
var imapFetchSeeds = []string{
	`* 1 FETCH (UID 1 FLAGS (\Seen) INTERNALDATE "10-Aug-2026 12:34:56 +0000" BODYSTRUCTURE ("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "8BIT" 4 1 NIL NIL NIL))`,
	`* 2 FETCH (UID 2 FLAGS () INTERNALDATE "10-Aug-2026 12:34:56 +0000" BODYSTRUCTURE (("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "8BIT" 4 1 NIL NIL NIL) ("APPLICATION" "PDF" ("NAME" "a.pdf") NIL NIL "BASE64" 10 NIL ("ATTACHMENT" ("FILENAME" "a.pdf")) NIL) "MIXED"))`,
	`* 3 FETCH (UID 3 FLAGS (\Flagged) INTERNALDATE "10-Aug-2026 12:34:56 +0000" BODYSTRUCTURE ("MESSAGE" "RFC822" NIL NIL NIL "7BIT" 120 ("Mon, 10 Aug 2026 12:00:00 +0000" "inner" (("A" NIL "a" "example.invalid")) NIL NIL NIL NIL NIL NIL "<i@example.invalid>") ("TEXT" "PLAIN" NIL NIL NIL "7BIT" 4 1) 6))`,
	`* 4 FETCH (UID 4 X-GM-THRID 1234567890 X-GM-LABELS ("\\Inbox" "work") FLAGS (\Seen))`,
	`* 5 FETCH (UID 5 FLAGS (\Seen \Answered \Draft \Deleted $Forwarded))`,
	`* 6 FETCH (UID 6 BODYSTRUCTURE ` + strings.Repeat("(", maxIMAPValueDepth+1) + `)`,
	`* 7 FETCH (UID 7 BODYSTRUCTURE ("TEXT" "PLAIN"`,
	`* 8 FETCH (UID 8 BODYSTRUCTURE ("TEXT" "PL\`,
	"* 9 FETCH (UID 9 BODYSTRUCTURE (\"TEXT\" \"PLAIN\" (\"NAME\" \"a\x01b\") NIL NIL \"8BIT\" 4 1 NIL NIL NIL))",
	`* 10 FETCH (UID)`,
	`* FETCH (`,
	`* 4294967296 FETCH (UID 1)`,
	``,
}

// FuzzIMAPFetchResponse feeds arbitrary FETCH lines to the parsers the sync runs on a server's answer (PRV-1, PRV-2's
// IMAP twin): the attribute parser, the envelope and BODYSTRUCTURE reader and the flags reader must fail, never panic
// or recurse without bound.
func FuzzIMAPFetchResponse(f *testing.F) {
	for _, seed := range imapFetchSeeds {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, line string) {
		if len(line) > 1<<20 {
			return
		}
		attributes, isFetch, err := parseIMAPFetchResponse(line)
		if !isFetch && (err != nil || attributes != nil) {
			t.Fatalf("parseIMAPFetchResponse(%q): not a FETCH, yet %v %v", line, attributes, err)
		}
		_, _ = parseSyncEnvelope([]string{line}, ProviderGeneric, "1")
		_, _ = parseSyncEnvelope([]string{line}, ProviderGmail, "1")
		_, _ = parseSyncMinimalEnvelope([]string{line}, ProviderGeneric, "1")
		_, _ = parseCurrentIMAPFlags([]string{line})
		_, _, _ = imapFetchValue(line, "BODYSTRUCTURE")
	})
}
