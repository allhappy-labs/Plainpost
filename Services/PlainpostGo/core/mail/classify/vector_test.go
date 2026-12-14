package classify

import (
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail/bodytext"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go readers of Protocol/classifier-v1. The Swift twin is Tests/PlainpostCoreTests/ClassifierVectorTests.swift.

func TestVectorImportCategory(t *testing.T) {
	result := contracttest.Run(t, "classifier-v1", "import-category-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			From    string `json:"from"`
			Subject string `json:"subject"`
			Headers string `json:"headers"`
			Body    string `json:"body"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			Category string `json:"category"`
			Preview  string `json:"preview"`
		}
		c.DecodeExpect(t, &expect)
		header := "From: " + in.From + "\r\nSubject: " + in.Subject + "\r\n" + in.Headers +
			"MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n"
		// The import's plain body is the decoded text trimmed (IMAPMessageParser.decodedBodyContent).
		preview := bodytext.Preview(strings.TrimFunc(in.Body, isWhitespaceOrNewline), bodytext.DefaultPreviewLimit)
		if preview != expect.Preview {
			t.Fatalf("[%s] preview %q, want %q", c.ID, preview, expect.Preview)
		}
		if got := Category(in.From, in.Subject, header, preview); string(got) != expect.Category {
			t.Fatalf("[%s] category %q, want %q", c.ID, got, expect.Category)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no import-category-v1 case ran")
	}
}

func TestVectorVerification(t *testing.T) {
	result := contracttest.Run(t, "classifier-v1", "verification-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Header       string `json:"header"`
			Body         string `json:"body"`
			AccountEmail string `json:"accountEmail"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			Recognized bool `json:"recognized"`
		}
		c.DecodeExpect(t, &expect)
		if got := IsAccountVerification(in.Header, in.Body, in.AccountEmail); got != expect.Recognized {
			t.Fatalf("[%s] recognized %v, want %v", c.ID, got, expect.Recognized)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no verification-v1 case ran")
	}
}
