package bodytext

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go reader of Protocol/body-text-v1. Its Swift twin is Tests/PlainpostCoreTests/BodyTextVectorTests.swift.

type textExpect struct {
	Text string `json:"text"`
}

func runBodyText(t *testing.T, file string, fn func(t *testing.T, c contracttest.Case) (got, want string)) {
	t.Helper()
	result := contracttest.Run(t, "body-text-v1", file, func(t *testing.T, c contracttest.Case) {
		if got, want := fn(t, c); got != want {
			t.Fatalf("[%s]\n got %q\nwant %q", c.ID, got, want)
		}
	})
	if result.Ran == 0 {
		t.Fatalf("no body-text-v1/%s case ran", file)
	}
}

func TestVectorBodyTextPreview(t *testing.T) {
	runBodyText(t, "preview-v1.json", func(t *testing.T, c contracttest.Case) (string, string) {
		var in struct {
			Text  string `json:"text"`
			Limit *int   `json:"limit"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			Preview string `json:"preview"`
		}
		c.DecodeExpect(t, &expect)
		limit := DefaultPreviewLimit
		if in.Limit != nil {
			limit = *in.Limit
		}
		return Preview(in.Text, limit), expect.Preview
	})
}

func TestVectorBodyTextHTML(t *testing.T) {
	runBodyText(t, "html-text-v1.json", func(t *testing.T, c contracttest.Case) (string, string) {
		var in struct {
			HTML string `json:"html"`
		}
		c.DecodeInput(t, &in)
		var expect textExpect
		c.DecodeExpect(t, &expect)
		return HTMLText(in.HTML), expect.Text
	})
}

func TestVectorBodyTextPlain(t *testing.T) {
	runBodyText(t, "plain-text-v1.json", func(t *testing.T, c contracttest.Case) (string, string) {
		var in struct {
			Text string `json:"text"`
		}
		c.DecodeInput(t, &in)
		var expect textExpect
		c.DecodeExpect(t, &expect)
		return PlainText(in.Text), expect.Text
	})
}

func TestVectorBodyTextSearchable(t *testing.T) {
	runBodyText(t, "searchable-v1.json", func(t *testing.T, c contracttest.Case) (string, string) {
		var in struct {
			BodyText string  `json:"bodyText"`
			BodyHTML *string `json:"bodyHTML"`
		}
		c.DecodeInput(t, &in)
		var expect textExpect
		c.DecodeExpect(t, &expect)
		html := ""
		if in.BodyHTML != nil {
			html = *in.BodyHTML
		}
		return SearchableBodyText(in.BodyText, html), expect.Text
	})
}
