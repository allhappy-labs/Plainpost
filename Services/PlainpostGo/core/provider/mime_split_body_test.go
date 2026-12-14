package provider

import (
	"strings"
	"testing"
)

// appleForward is the shape Apple Mail gives a forward with attachments: the
// HTML is cut into a part around each attachment, the last one holding nothing.
const appleForward = "Message-ID: <fwd-1@example.com>\r\nFrom: me@example.com\r\nTo: you@example.org\r\n" +
	"Subject: Fwd: Plan\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
	"--b\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<html><body><blockquote type=\"cite\">Greetings</blockquote></body></html>\r\n" +
	"--b\r\nContent-Type: image/png; name=logo.png\r\nContent-Disposition: inline; filename=logo.png\r\nContent-Transfer-Encoding: base64\r\n\r\nAAAA\r\n" +
	"--b\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<html><body><blockquote type=\"cite\">Signature</blockquote></body></html>\r\n" +
	"--b\r\nContent-Type: application/pdf; name=a.pdf\r\nContent-Disposition: inline; filename=a.pdf\r\nContent-Transfer-Encoding: base64\r\n\r\nAAAA\r\n" +
	"--b\r\nContent-Type: text/html; charset=us-ascii\r\n\r\n<html><head><meta charset=\"us-ascii\"></head><body dir=\"auto\"><blockquote type=\"cite\"><div dir=\"ltr\"></div></blockquote></body></html>\r\n" +
	"--b--\r\n"

func TestNormalizeMIMEMessageKeepsEveryPartOfASplitHTMLBody(t *testing.T) {
	message, err := NormalizeMIMEMessage(strings.NewReader(appleForward))
	if err != nil {
		t.Fatalf("NormalizeMIMEMessage() = %v", err)
	}
	if message.HTMLBody.State != BodyComplete {
		t.Fatalf("HTML state = %v", message.HTMLBody.State)
	}
	greetings := strings.Index(message.HTMLBody.Value, "Greetings")
	signature := strings.Index(message.HTMLBody.Value, "Signature")
	if greetings < 0 || signature < greetings {
		t.Fatalf("HTML = %q, want both parts in order", message.HTMLBody.Value)
	}
	if strings.Contains(message.HTMLBody.Value, `dir="ltr"`) {
		t.Fatalf("HTML = %q, want the empty part left out", message.HTMLBody.Value)
	}
	if len(message.Parts) != 2 {
		t.Fatalf("Parts = %#v, want the two attachments", message.Parts)
	}
}

func TestSynchronizedSplitHTMLBodyKeepsEveryPart(t *testing.T) {
	message := NormalizedMessage{TextBody: BodyValue{State: BodyAbsent}, HTMLBody: BodyValue{State: BodyAbsent}}
	for _, html := range []string{"<p>Greetings</p>", "<p>Signature</p>", `<div dir="ltr"></div>`} {
		mergeFetchedBody(&message, "text/html", BodyValue{State: BodyComplete, Value: html})
	}
	if message.HTMLBody.Value != "<p>Greetings</p>\n<p>Signature</p>" {
		t.Fatalf("HTML = %q", message.HTMLBody.Value)
	}
}

func TestMergedBodyKeepsReadablePartsPastAFailedOne(t *testing.T) {
	readable := BodyValue{State: BodyComplete, Value: "<p>Readable</p>"}
	for _, failed := range []BodyState{BodyMalformed, BodyOmittedOversized} {
		other := BodyValue{State: failed}
		if got := mergedBody(readable, other, "text/html"); got != readable {
			t.Fatalf("readable then %v = %#v", failed, got)
		}
		if got := mergedBody(other, readable, "text/html"); got != readable {
			t.Fatalf("%v then readable = %#v", failed, got)
		}
	}
	big := BodyValue{State: BodyComplete, Value: strings.Repeat("x", maxTextBytes)}
	if got := mergedBody(big, BodyValue{State: BodyComplete, Value: "more"}, "text/plain"); got != big {
		t.Fatal("a join past the bound should keep the first part")
	}
}

func TestMergedBodyKeepsAnImageOnlyHTMLPart(t *testing.T) {
	first := BodyValue{State: BodyComplete, Value: "<p>Text</p>"}
	image := BodyValue{State: BodyComplete, Value: `<div><img src="cid:a"></div>`}
	if got := mergedBody(first, image, "text/html"); !strings.Contains(got.Value, "cid:a") {
		t.Fatalf("HTML = %q", got.Value)
	}
}

func TestMergedBodyKeepsAWhollyBlankBody(t *testing.T) {
	blank := BodyValue{State: BodyComplete, Value: "<div></div>"}
	if got := mergedBody(BodyValue{State: BodyAbsent}, blank, "text/html"); got != blank {
		t.Fatalf("got %#v", got)
	}
}

// multipart/alternative holds versions of one body, so joining them would show
// it twice; the last version of a type wins, as the app's parser picks it. A
// split body inside the winning version still joins.
const alternativeVersions = "MIME-Version: 1.0\r\nSubject: x\r\nContent-Type: multipart/alternative; boundary=a\r\n\r\n" +
	"--a\r\nContent-Type: text/plain\r\n\r\nPlain one\r\n" +
	"--a\r\nContent-Type: text/plain\r\n\r\nPlain two\r\n" +
	"--a\r\nContent-Type: text/html\r\n\r\n<p>Html one</p>\r\n" +
	"--a\r\nContent-Type: multipart/mixed; boundary=m\r\n\r\n" +
	"--m\r\nContent-Type: text/html\r\n\r\n<p>Html two</p>\r\n" +
	"--m\r\nContent-Type: text/html\r\n\r\n<p>Html three</p>\r\n" +
	"--m--\r\n--a--\r\n"

func TestNormalizeMIMEMessagePicksOneVersionOfAnAlternative(t *testing.T) {
	message, err := NormalizeMIMEMessage(strings.NewReader(alternativeVersions))
	if err != nil {
		t.Fatalf("NormalizeMIMEMessage() = %v", err)
	}
	if message.TextBody.Value != "Plain two" {
		t.Fatalf("text = %q, want the last version alone", message.TextBody.Value)
	}
	if message.HTMLBody.Value != "<p>Html two</p>\n<p>Html three</p>" {
		t.Fatalf("HTML = %q, want the last version, its split parts joined", message.HTMLBody.Value)
	}
}

func TestSynchronizedAlternativeFetchesOnlyTheLastVersion(t *testing.T) {
	line := `* 1 FETCH (UID 1 FLAGS () INTERNALDATE "10-Aug-2026 12:34:56 +0000" BODYSTRUCTURE (` +
		`("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "7BIT" 3 1 NIL NIL NIL)` +
		`("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "7BIT" 3 1 NIL NIL NIL)` +
		`("TEXT" "HTML" ("CHARSET" "utf-8") NIL NIL "7BIT" 3 1 NIL NIL NIL)` +
		`(("TEXT" "HTML" ("CHARSET" "utf-8") NIL NIL "7BIT" 3 1 NIL NIL NIL)("TEXT" "HTML" ("CHARSET" "utf-8") NIL NIL "7BIT" 3 1 NIL NIL NIL) "MIXED" ("BOUNDARY" "m") NIL NIL)` +
		` "ALTERNATIVE" ("BOUNDARY" "a") NIL NIL))`
	envelope, err := parseSyncEnvelope([]string{line}, ProviderGeneric, "1")
	if err != nil {
		t.Fatal(err)
	}
	var fetched []string
	for _, leaf := range envelope.displayLeaves {
		if leaf.fetchedForDisplay() {
			fetched = append(fetched, leaf.descriptor.Path)
		}
	}
	if got := strings.Join(fetched, " "); got != "2 4.1 4.2" {
		t.Fatalf("display leaves = %q, want the last version of each type", got)
	}
}
