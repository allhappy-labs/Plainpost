package compose

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go reader of Protocol/draft-render-v1. Its Swift twin is Tests/PlainpostCoreTests/DraftRenderVectorTests.swift.

const family = "draft-render-v1"

func run(t *testing.T, file string, fn func(t *testing.T, c contracttest.Case) (got, want any)) {
	t.Helper()
	result := contracttest.Run(t, family, file, func(t *testing.T, c contracttest.Case) {
		got, want := fn(t, c)
		if !reflect.DeepEqual(got, want) {
			g, _ := json.MarshalIndent(got, "", "  ")
			w, _ := json.MarshalIndent(want, "", "  ")
			t.Fatalf("[%s]\n got %s\nwant %s", c.ID, g, w)
		}
	})
	if result.Ran == 0 {
		t.Fatalf("no %s/%s case ran", family, file)
	}
}

type renderExpect struct {
	Headers            string   `json:"headers,omitempty"`
	Body               string   `json:"body,omitempty"`
	EnvelopeRecipients []string `json:"envelopeRecipients,omitempty"`
	Error              string   `json:"error,omitempty"`
}

func TestVectorDraftRender(t *testing.T) {
	run(t, "render-v1.json", func(t *testing.T, c contracttest.Case) (any, any) {
		var in struct {
			Draft struct {
				ID             string            `json:"id"`
				From           string            `json:"from"`
				To             []string          `json:"to"`
				Cc             []string          `json:"cc"`
				Bcc            []string          `json:"bcc"`
				Subject        string            `json:"subject"`
				BodyPlain      string            `json:"bodyPlain"`
				BodyMarkdown   *string           `json:"bodyMarkdown"`
				InReplyTo      *string           `json:"inReplyTo"`
				References     []string          `json:"references"`
				RecipientNames map[string]string `json:"recipientNames"`
				Attachments    []struct {
					ID       string `json:"id"`
					Filename string `json:"filename"`
					MIMEType string `json:"mimeType"`
					Data     []byte `json:"data"`
				} `json:"attachments"`
			} `json:"draft"`
			DateHeader *string `json:"dateHeader"`
			Now        *string `json:"now"`
		}
		c.DecodeInput(t, &in)
		var want renderExpect
		c.DecodeExpect(t, &want)
		d := in.Draft
		draft := Draft{
			ID: d.ID, From: d.From, To: d.To, Cc: d.Cc, Bcc: d.Bcc, Subject: d.Subject, BodyPlain: d.BodyPlain,
			BodyMarkdown: d.BodyMarkdown, InReplyTo: d.InReplyTo, References: d.References, RecipientNames: d.RecipientNames,
		}
		for _, a := range d.Attachments {
			draft.Attachments = append(draft.Attachments, Attachment{ID: a.ID, Filename: a.Filename, MIMEType: a.MIMEType, Data: a.Data})
		}
		var date string
		switch {
		case in.DateHeader != nil && in.Now == nil:
			date = *in.DateHeader
		case in.Now != nil && in.DateHeader == nil:
			now, err := time.Parse(time.RFC3339, *in.Now)
			if err != nil {
				t.Fatal(err)
			}
			date = DateHeader(now)
		default:
			t.Fatal("needs exactly one of dateHeader and now")
		}
		message, err := Render(draft, date)
		if err != nil {
			if !IsValidationError(err) {
				t.Fatalf("not a validation error: %v", err)
			}
			return renderExpect{Error: err.Error()}, want
		}
		if got := string(message.Bytes()); got != message.Headers+"\r\n\r\n"+message.Body {
			t.Fatalf("Bytes: %q", got)
		}
		return renderExpect{Headers: message.Headers, Body: message.Body, EnvelopeRecipients: message.EnvelopeRecipients}, want
	})
}

func TestVectorDraftRenderMarkdown(t *testing.T) {
	type expect struct {
		Canonical string `json:"canonical"`
		PlainText string `json:"plainText"`
		HTML      string `json:"html"`
	}
	run(t, "markdown-v1.json", func(t *testing.T, c contracttest.Case) (any, any) {
		var in struct {
			Markdown string `json:"markdown"`
		}
		c.DecodeInput(t, &in)
		var want expect
		c.DecodeExpect(t, &want)
		return expect{Canonicalize(in.Markdown), MarkdownPlainText(in.Markdown), MarkdownHTML(in.Markdown)}, want
	})
}

func TestVectorDraftRenderMailbox(t *testing.T) {
	type expect struct {
		CleanedName    *string `json:"cleanedName"`
		QuotedIfNeeded *string `json:"quotedIfNeeded"`
		DisplayForm    string  `json:"displayForm"`
		HeaderMailbox  string  `json:"headerMailbox"`
	}
	run(t, "mailbox-v1.json", func(t *testing.T, c contracttest.Case) (any, any) {
		var in struct {
			Address string  `json:"address"`
			Name    *string `json:"name"`
		}
		c.DecodeInput(t, &in)
		var want expect
		c.DecodeExpect(t, &want)
		got := expect{DisplayForm: DisplayForm(in.Address, in.Name), HeaderMailbox: HeaderMailbox(in.Address, in.Name)}
		if in.Name != nil {
			cleaned := CleanedName(*in.Name)
			quoted := QuotedIfNeeded(cleaned)
			got.CleanedName, got.QuotedIfNeeded = &cleaned, &quoted
		}
		return got, want
	})
}

func TestVectorDraftRenderParts(t *testing.T) {
	type expect struct {
		Address string  `json:"address"`
		Name    *string `json:"name"`
	}
	run(t, "parts-v1.json", func(t *testing.T, c contracttest.Case) (any, any) {
		var in struct {
			Value string `json:"value"`
		}
		c.DecodeInput(t, &in)
		var want expect
		c.DecodeExpect(t, &want)
		parts := Parts(in.Value)
		return expect{parts.Address, parts.Name}, want
	})
}

func TestVectorDraftRenderAddressList(t *testing.T) {
	type expect struct {
		Lines []string `json:"lines"`
	}
	run(t, "address-list-v1.json", func(t *testing.T, c contracttest.Case) (any, any) {
		var in struct {
			Header    string `json:"header"`
			Mailboxes []struct {
				Address string  `json:"address"`
				Name    *string `json:"name"`
			} `json:"mailboxes"`
		}
		c.DecodeInput(t, &in)
		var want expect
		c.DecodeExpect(t, &want)
		mailboxes := make([]Mailbox, len(in.Mailboxes))
		for i, m := range in.Mailboxes {
			mailboxes[i] = Mailbox{Address: m.Address, Name: m.Name}
		}
		return expect{AddressListLines(in.Header, mailboxes)}, want
	})
}
