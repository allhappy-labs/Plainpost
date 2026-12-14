package compose_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail/compose"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// What Render writes, the incoming decoder (core/provider, the Node's) reads back: the same body text, attachment
// names and bytes. The Swift twin is OutgoingMIMERoundTripTests (Tests/PlainpostCoreTests).
func TestRenderDecodesBack(t *testing.T) {
	binary := make([]byte, 3000)
	for i := range binary {
		binary[i] = byte(i * 7)
	}
	markdown := "Hi **Anna**,\n\nSee [the plan](https://example.test/*a*?x=1&y=2).\n\n> " + strings.Repeat("quoted ", 200)
	cases := []struct {
		name        string
		draft       compose.Draft
		html        string // a substring the HTML body holds
		attachments []compose.Attachment
	}{
		{name: "ascii", draft: compose.Draft{BodyPlain: "Hi Anna,\nSee you.\n"}},
		{name: "unicode", draft: compose.Draft{BodyPlain: "Grüße aus Köln 🇩🇪 — до встречи \nzweite Zeile\t\n= gleich"}},
		{name: "long-line", draft: compose.Draft{BodyPlain: strings.Repeat("x", 1200) + "\n" + strings.Repeat("é", 700)}},
		{name: "cr-only", draft: compose.Draft{BodyPlain: "one\rtwo\r\nthree"}},
		{name: "markdown", draft: compose.Draft{BodyPlain: "Hi Anna,\n\nSee the plan <https://example.test/*a*?x=1&y=2>.", BodyMarkdown: &markdown},
			html: `<a href="https://example.test/*a*?x=1&amp;y=2">the plan</a>`},
		{name: "attachments", draft: compose.Draft{BodyPlain: "Anbei für März."}, attachments: []compose.Attachment{
			{ID: "a1", Filename: "Rechnung März 2026 – Kopie.pdf", MIMEType: "application/pdf", Data: []byte("%PDF-1.4\n%%EOF\n")},
			{ID: "a2", Filename: "Überweisungsbestätigung für die Jahresabrechnung der Wohnungseigentümergemeinschaft Köln-Süd 2026 (endgültig).pdf", MIMEType: "application/pdf", Data: binary},
			{ID: "a3", Filename: strings.Repeat("ä", 125) + ".pdf", MIMEType: "application/pdf", Data: []byte{0, 1, 2}},
			{ID: "a4", Filename: "🎉 party.png", MIMEType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}},
			{ID: "a5", Filename: `Café "Zur Post".txt`, MIMEType: "text/plain", Data: []byte("hi")},
			{ID: "a6", Filename: `say "hi".txt`, MIMEType: "text/plain", Data: []byte("hi")},
			{ID: "a7", Filename: "empty.txt", MIMEType: "text/plain", Data: nil},
		}},
		{name: "markdown-attachments", draft: compose.Draft{BodyPlain: "See attached ü", BodyMarkdown: &markdown},
			html: "the plan", attachments: []compose.Attachment{{ID: "a1", Filename: "Plan März.pdf", MIMEType: "application/pdf", Data: binary}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			draft := tc.draft
			draft.ID = "draft-1"
			draft.From = "me@example.test"
			draft.To = []string{"anna@example.test"}
			draft.Subject = "Grüße"
			draft.Attachments = tc.attachments
			message, err := compose.Render(draft, compose.StableSaveDateHeader)
			if err != nil {
				t.Fatal(err)
			}
			raw := message.Bytes()
			assertSevenBitCRLF(t, raw)

			normalized, err := provider.NormalizeMIMEMessage(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			if normalized.Subject != "Grüße" {
				t.Errorf("subject %q", normalized.Subject)
			}
			if normalized.TextBody.State != provider.BodyComplete || lf(normalized.TextBody.Value) != lf(draft.BodyPlain) {
				t.Errorf("text body %q (%s), want %q", normalized.TextBody.Value, normalized.TextBody.State, lf(draft.BodyPlain))
			}
			if tc.html != "" && !strings.Contains(normalized.HTMLBody.Value, tc.html) {
				t.Errorf("HTML body %q lacks %q", normalized.HTMLBody.Value, tc.html)
			}

			parts, err := provider.DecodeMIMEAttachments(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			if len(parts) != len(tc.attachments) {
				t.Fatalf("%d attachments, want %d", len(parts), len(tc.attachments))
			}
			for i, part := range parts {
				want := tc.attachments[i]
				if part.Descriptor.Filename != want.Filename {
					t.Errorf("attachment %d name %q, want %q", i, part.Descriptor.Filename, want.Filename)
				}
				if part.Descriptor.MIMEType != want.MIMEType {
					t.Errorf("attachment %d type %q, want %q", i, part.Descriptor.MIMEType, want.MIMEType)
				}
				if !bytes.Equal(part.Bytes, want.Data) {
					t.Errorf("attachment %d bytes differ (%d, want %d)", i, len(part.Bytes), len(want.Data))
				}
			}
		})
	}
}

// assertSevenBitCRLF: every byte 7-bit, every line ended by CRLF and at most 998 bytes, no bare CR or LF.
func assertSevenBitCRLF(t *testing.T, raw []byte) {
	t.Helper()
	for i, c := range raw {
		if c == 0 || c > 127 {
			t.Fatalf("byte %d is %#x: not 7-bit", i, c)
		}
		if c == '\n' && (i == 0 || raw[i-1] != '\r') || c == '\r' && (i+1 >= len(raw) || raw[i+1] != '\n') {
			t.Fatalf("bare CR or LF at %d", i)
		}
	}
	for _, line := range bytes.Split(raw, []byte("\r\n")) {
		if len(line) > 998 {
			t.Fatalf("a %d-byte line", len(line))
		}
	}
}

// lf is s with LF line endings and no trailing ones (the decoder's text body drops those).
func lf(s string) string {
	return strings.TrimRight(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n"), "\n")
}
