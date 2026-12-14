package compose

import (
	netmail "net/mail"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDateHeaderUTC(t *testing.T) {
	berlin := time.FixedZone("CET", 3600)
	got := DateHeader(time.Date(2026, 11, 8, 10, 30, 5, 0, berlin))
	if want := "Sun, 08 Nov 2026 09:30:05 +0000"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Render applies OwnRecipientNames itself, so names already kept give the same message.
func TestOwnRecipientNamesIdempotent(t *testing.T) {
	names := map[string]string{"ANNA@example.test": " Anna\n Berg ", "zed@example.test": "Zed", "ben@example.test": "ben@EXAMPLE.test"}
	recipients := []string{"anna@example.test", " ben@example.test"}
	once := OwnRecipientNames(names, recipients)
	if want := map[string]string{"anna@example.test": "Anna Berg"}; !reflect.DeepEqual(once, want) {
		t.Fatalf("got %v, want %v", once, want)
	}
	if twice := OwnRecipientNames(once, recipients); !reflect.DeepEqual(once, twice) {
		t.Fatalf("not idempotent: %v then %v", once, twice)
	}
}

func FuzzRender(f *testing.F) {
	f.Add("a@x.test", "Ünïcødé 👩‍💻 subject", "**hi** [l](https://x.test/?a=1&b=2)\n> q", "Name, \"x\"", "<a@x>", "d", StableSaveDateHeader)
	f.Add("", "", "", "", "", "", "")
	f.Add("a@x.test", "s", "b", "", "<a@x>", "d\r\nBcc: evil@x.test", "Thu, 08 Jul 2026 20:00:00 +0000\r\nBcc: evil@x.test")
	f.Add("a@x.test", "s", "b", "", "<a@x>", `d">x`, "tomorrow")
	f.Add("a@x.test", "s", "b", "", "<a@x>", "drf_ai_msg_acc_1_entwürfe_1_2", DateHeader(time.Unix(0, 0)))
	f.Fuzz(func(t *testing.T, to, subject, markdown, name, reference, id, dateHeader string) {
		draft := Draft{
			ID: id, From: "me@x.test", To: []string{to}, Subject: subject, BodyPlain: markdown, BodyMarkdown: &markdown,
			References: []string{reference}, RecipientNames: map[string]string{to: name},
		}
		message, err := Render(draft, dateHeader)
		if err != nil {
			if !IsValidationError(err) {
				t.Fatalf("unexpected error %v", err)
			}
			return
		}
		header := message.Headers
		if strings.Contains(strings.ReplaceAll(strings.ReplaceAll(header, "\r\n ", ""), "\r\n", "\x00"), "\r") {
			t.Fatalf("bare CR in headers: %q", header)
		}
		// PRV-9: the ID and the Date can't add a header or end the Message-ID or a boundary early.
		parsed, parseErr := netmail.ReadMessage(strings.NewReader(header + "\r\n\r\n"))
		if parseErr != nil {
			t.Fatalf("headers don't parse: %v\n%q", parseErr, header)
		}
		if got := parsed.Header.Get("Message-Id"); got != "<"+id+"@plainpost.local>" {
			t.Fatalf("Message-ID %q from ID %q", got, id)
		}
		if got := parsed.Header.Get("Date"); got != dateHeader {
			t.Fatalf("Date %q, want %q", got, dateHeader)
		}
		if len(parsed.Header["Bcc"]) != 0 {
			t.Fatalf("a Bcc header got in: %q", header)
		}
		if strings.ContainsAny(id, "\"\\<>@ ") {
			t.Fatalf("Render took the ID %q", id)
		}
	})
}

// A server copy's revision header follows its Message-ID; the rest of the message is as rendered.
func TestWithDraftRevision(t *testing.T) {
	m, err := Render(Draft{ID: "drf_rev", From: "me@example.test", To: []string{"you@example.test"}, Subject: "Hi", BodyPlain: "Body"},
		StableSaveDateHeader)
	if err != nil {
		t.Fatal(err)
	}
	got := WithDraftRevision(m, 12)
	if !strings.Contains(got.Headers, "Message-ID: <drf_rev@plainpost.local>\r\nX-Plainpost-Draft-Revision: 12\r\nMIME-Version: 1.0") {
		t.Fatalf("headers %q", got.Headers)
	}
	if got.Body != m.Body || strings.Count(got.Headers, "\r\n") != strings.Count(m.Headers, "\r\n")+1 {
		t.Fatal("more than the header changed")
	}
	if strings.Contains(m.Headers, DraftRevisionHeader) {
		t.Fatal("WithDraftRevision changed its input")
	}
	if bare := WithDraftRevision(Message{Headers: "From: a@example.test"}, 3); bare.Headers != "From: a@example.test\r\nX-Plainpost-Draft-Revision: 3" {
		t.Fatalf("no Message-ID: %q", bare.Headers)
	}
}
