package provider

import (
	"bytes"
	"strings"
	"testing"
)

// forwardedMessageSource is an inline forward (a bare message/rfc822) that
// carries a body, two attachments named the two non-ASCII ways (RFC 2231
// continuations, an RFC 2047 encoded word) and an invitation.
const forwardedMessageSource = "Subject: fwd\r\nContent-Type: multipart/mixed; boundary=out\r\n\r\n" +
	"--out\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nouter\r\n" +
	"--out\r\nContent-Type: message/rfc822\r\n\r\n" +
	"Subject: inner\r\nContent-Type: multipart/mixed; boundary=in\r\n\r\n" +
	"--in\r\nContent-Type: text/plain; charset=utf-8\r\n\r\ninner\r\n" +
	"--in\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename*0*=utf-8''r%C3%A9; filename*1*=sum%C3%A9.pdf\r\nContent-Transfer-Encoding: base64\r\n\r\nUERG\r\n" +
	"--in\r\nContent-Type: text/calendar; method=REQUEST\r\n\r\nBEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n" +
	"--in\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=\"=?utf-8?q?caf=C3=A9.txt?=\"\r\n\r\nx\r\n" +
	"--in--\r\n" +
	"\r\n--out--\r\n"

// forwardedMessageStructure is forwardedMessageSource's BODYSTRUCTURE as a
// server that leaves parameters raw (Dovecot) answers it.
const forwardedMessageStructure = `* 1 FETCH (UID 1 BODYSTRUCTURE (` +
	`("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "7BIT" 5 1 NIL NIL NIL NIL) ` +
	`("MESSAGE" "RFC822" NIL NIL NIL "7BIT" 400 (NIL "inner" NIL NIL NIL NIL NIL NIL NIL NIL) (` +
	`("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "7BIT" 5 1 NIL NIL NIL NIL) ` +
	`("APPLICATION" "PDF" NIL NIL NIL "BASE64" 4 NIL ("ATTACHMENT" ("FILENAME*0*" "utf-8''r%C3%A9" "FILENAME*1*" "sum%C3%A9.pdf")) NIL NIL) ` +
	`("TEXT" "CALENDAR" ("METHOD" "REQUEST") NIL NIL "7BIT" 31 2 NIL NIL NIL NIL) ` +
	`("APPLICATION" "OCTET-STREAM" NIL NIL NIL "7BIT" 1 NIL ("ATTACHMENT" ("FILENAME" "=?utf-8?q?caf=C3=A9.txt?=")) NIL NIL) ` +
	`"MIXED" ("BOUNDARY" "in") NIL NIL) 12 NIL NIL NIL NIL) ` +
	`"MIXED" ("BOUNDARY" "out") NIL NIL))`

var forwardedMessageParts = []struct{ path, filename string }{{"2.2", "résumé.pdf"}, {"2.4", "café.txt"}}

// TestInlineForwardAgreesAcrossMIMEAndBODYSTRUCTURE pins the Node's two
// readings of one inline forward to the same leaves: its text joins the body,
// its attachments carry IMAP paths (what FetchPart asks the server for) and
// decoded filenames, and its invitation is not the message's own.
func TestInlineForwardAgreesAcrossMIMEAndBODYSTRUCTURE(t *testing.T) {
	normalized, err := NormalizeMIMEMessage(strings.NewReader(forwardedMessageSource))
	if err != nil {
		t.Fatal(err)
	}
	if normalized.TextBody.State != BodyComplete || normalized.TextBody.Value != "outer\n\ninner" {
		t.Fatalf("text body = %#v", normalized.TextBody)
	}
	if len(normalized.CalendarParts) != 0 {
		t.Fatalf("calendar parts = %#v, want none from the forward", normalized.CalendarParts)
	}
	decoded, err := DecodeMIMEAttachments(strings.NewReader(forwardedMessageSource))
	if err != nil {
		t.Fatal(err)
	}
	calendar, err := DecodeCalendarParts(strings.NewReader(forwardedMessageSource))
	if err != nil || len(calendar) != 0 {
		t.Fatalf("DecodeCalendarParts() = %#v, %v; want none from the forward", calendar, err)
	}

	attributes, _, err := parseIMAPFetchResponse(forwardedMessageStructure)
	if err != nil {
		t.Fatal(err)
	}
	leaves, structureParts, _, _, err := parseIMAPBodyStructure(attributes["BODYSTRUCTURE"])
	if err != nil {
		t.Fatal(err)
	}
	var display []string
	for _, leaf := range leaves {
		if leaf.fetchedForDisplay() {
			display = append(display, leaf.descriptor.Path)
		}
		if leaf.descriptor.MIMEType == "text/calendar" && !leaf.forwarded {
			t.Fatalf("calendar leaf %q is not marked forwarded", leaf.descriptor.Path)
		}
	}
	if strings.Join(display, ",") != "1,2.1" {
		t.Fatalf("display leaves = %v, want 1,2.1", display)
	}

	if len(normalized.Parts) != len(forwardedMessageParts) || len(decoded) != len(forwardedMessageParts) || len(structureParts) != len(forwardedMessageParts) {
		t.Fatalf("parts: normalized %#v, decoded %d, BODYSTRUCTURE %#v", normalized.Parts, len(decoded), structureParts)
	}
	for index, want := range forwardedMessageParts {
		for name, got := range map[string]PartDescriptor{"normalized": normalized.Parts[index], "decoded": decoded[index].Descriptor, "BODYSTRUCTURE": structureParts[index]} {
			if got.Path != want.path || got.Filename != want.filename || got.Disposition != DispositionAttachment {
				t.Fatalf("%s part %d = %#v, want %s %q", name, index, got, want.path, want.filename)
			}
		}
	}
	if !bytes.Equal(decoded[0].Bytes, []byte("PDF")) || !bytes.Equal(decoded[1].Bytes, []byte("x")) {
		t.Fatalf("decoded bytes = %q, %q", decoded[0].Bytes, decoded[1].Bytes)
	}
}

// TestBODYSTRUCTUREDecodesRawParameterFilenames: a server that answers the
// parameters as written leaves RFC 2231 to the client; the descriptor's name
// matches the MIME path's.
func TestBODYSTRUCTUREDecodesRawParameterFilenames(t *testing.T) {
	for raw, want := range map[string]string{
		`("FILENAME*" "utf-8''na%C3%AFve.txt")`:                    "naïve.txt",
		`("FILENAME*" "iso-8859-1'fr'na%EFve.txt")`:                "naïve.txt",
		`("FILENAME*0" "long-" "FILENAME*1" "name.txt")`:           "long-name.txt",
		`("FILENAME" "=?iso-8859-1?q?na=EFve.txt?=")`:              "naïve.txt",
		`("FILENAME*0*" "utf-8''na%C3" "FILENAME*1*" "%AFve.txt")`: "naïve.txt",
	} {
		line := `* 1 FETCH (UID 1 BODYSTRUCTURE ("APPLICATION" "OCTET-STREAM" NIL NIL NIL "BASE64" 4 NIL ("ATTACHMENT" ` + raw + `) NIL NIL))`
		attributes, _, err := parseIMAPFetchResponse(line)
		if err != nil {
			t.Fatal(err)
		}
		_, parts, _, _, err := parseIMAPBodyStructure(attributes["BODYSTRUCTURE"])
		if err != nil || len(parts) != 1 || parts[0].Filename != want {
			t.Fatalf("%s: parts = %#v, %v; want %q", raw, parts, err, want)
		}
	}
}
