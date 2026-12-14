//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Issue 91: a budgeted page counts each message at no less than its JSON in the reply (the core-api
// MessageSummary as encodeBoundedResponse writes it), and at most the summary overhead (512 bytes) beyond it plus
// what newer encoders shorten, so a page under maxBytes by the estimate is under it on the wire.
func TestSummaryWireBytesIsAnUpperBound(t *testing.T) {
	random := rand.New(rand.NewSource(91))
	pieces := []string{"a", "é", "😀", "<", ">", "&", `"`, `\`, "\n", "\t", "\x01", " ", " ", "word"}
	text := func(n int) string {
		var b strings.Builder
		for i := random.Intn(n + 1); i > 0; i-- {
			b.WriteString(pieces[random.Intn(len(pieces))])
		}
		return b.String()
	}
	optional := func(n int) *string {
		if random.Intn(3) == 0 {
			return nil
		}
		s := text(n)
		return &s
	}
	list := func() []string {
		out := []string{}
		for i := random.Intn(5); i > 0; i-- {
			out = append(out, text(20))
		}
		return out
	}
	for i := 0; i < 2000; i++ {
		sent := random.Float64() * 2e9
		m := store.MessageSummary{ID: text(30), ThreadID: optional(30), From: text(30), FromDisplayName: optional(30),
			Subject: text(60), Preview: text(80), Body: text(400), BodyHTML: optional(400), SmartCategory: text(10),
			Labels: list(), IsSeen: random.Intn(2) == 0, IsFlagged: true, Bcc: list(), MailboxPath: text(20),
			IsDeleted: true, SentAt: &sent, RFCMessageID: optional(40), InReplyTo: optional(40), References: list(),
			ReplyTo: optional(30), To: list(), Cc: list(), ConversationKey: optional(45)}
		if random.Intn(2) == 0 {
			m.ListUnsubscribe = &store.ListUnsubscribe{HTTPSURL: optional(60), Mailto: optional(30), OneClick: true}
		}
		encoded, err := json.Marshal(messageSummary(m))
		if err != nil {
			t.Fatal(err)
		}
		estimate := sqlite.SummaryWireBytes(m)
		if estimate < len(encoded) || estimate > len(encoded)+512 {
			t.Fatalf("SummaryWireBytes = %d, the reply's encoding is %d bytes: %s", estimate, len(encoded), encoded)
		}
	}
}

// readBodyPart is a MessageBody part's text (inline or the core's tmp file, which the host then owns).
func readBodyPart(t *testing.T, handle int64, id string, part api.BodyPart) string {
	t.Helper()
	response := decodeResponse(t, callRaw(t, handle, map[string]any{"kind": "MessageBody", "messageID": id, "part": part}))
	if !response.Ok || response.Result.MessageBodyResult.Bytes == nil {
		t.Fatalf("MessageBody %s %s = %+v", id, part, response.Error)
	}
	b := response.Result.MessageBodyResult.Bytes
	if b.InlineBase64 != nil {
		data, err := base64.StdEncoding.DecodeString(*b.InlineBase64)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	data, err := os.ReadFile(*b.Path)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(*b.Path)
	return string(data)
}

func callRaw(t *testing.T, handle int64, request map[string]any) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"request": request})
	if err != nil {
		t.Fatal(err)
	}
	return Call(handle, data)
}

// Issue 91: a budgeted read loses nothing and cuts nothing: its pages, in order, with each part bodyRefs names read
// by MessageBody, are the unbudgeted read's messages exactly, every reply within the budget but a lone message's.
func TestBudgetedPagesAreTheWholeRead(t *testing.T) {
	handle, _ := openCore(t, map[string]any{"debugHooks": true}, Host{})
	shape := phoneStoreShape{newsletters: 12, personal: 20, conversation: 30, oversized: 2, newsletterHTML: 90_000, imageRepeats: 20_000}
	seedPhoneStore(t, handle, shape)
	ids := []string{}
	for i := 0; i < 12; i++ {
		ids = append(ids, fmt.Sprintf("msg_news_%04d", i))
	}
	ids = append(ids, "msg_big_0", "msg_big_1", "msg_long_0029", "msg_personal_0003", "msg_absent")
	for _, c := range []struct {
		name    string
		request map[string]any
	}{
		{"Messages", map[string]any{"kind": "Messages", "ids": ids}},
		{"MessagesQuery conversation", map[string]any{"kind": "MessagesQuery", "filter": map[string]any{"kind": "conversation",
			"conversationKey": "thr_long"}, "order": "newestFirst", "limit": 1000}},
		{"MessagesQuery knowledge", knowledgeNewsletters(map[string]any{"limit": 1000})},
	} {
		whole := decodeResponse(t, callRaw(t, handle, c.request))
		if !whole.Ok || whole.Result.MessagesResult.Next != nil {
			t.Fatalf("%s whole = %+v", c.name, whole.Error)
		}
		for _, budget := range []int64{1024, 64 << 10, 300 << 10} {
			request := map[string]any{}
			for k, v := range c.request {
				request[k] = v
			}
			request["maxBytes"] = budget
			var got []api.MessageSummary
			for pages := 0; ; pages++ {
				reply := callRaw(t, handle, request)
				page := decodeResponse(t, reply)
				if !page.Ok || pages > 200 {
					t.Fatalf("%s page %d under %d = %+v", c.name, pages, budget, page.Error)
				}
				result := page.Result.MessagesResult
				if len(result.Messages) == 0 {
					t.Fatalf("%s under %d: an empty page", c.name, budget)
				}
				if len(result.Messages) > 1 && int64(len(reply)) > budget {
					t.Fatalf("%s under %d: a %d-byte page of %d messages", c.name, budget, len(reply), len(result.Messages))
				}
				refs := map[string][]api.BodyPart{}
				for _, ref := range result.BodyRefs {
					refs[ref.MessageID] = ref.Parts
				}
				for _, m := range result.Messages {
					for _, part := range refs[m.ID] {
						text := readBodyPart(t, handle, m.ID, part)
						if part == api.BodyPartHtml {
							m.BodyHTML = &text
						} else {
							m.Body = text
						}
					}
					got = append(got, m)
				}
				if result.Next == nil {
					break
				}
				request["after"] = *result.Next
			}
			want, _ := json.Marshal(whole.Result.MessagesResult.Messages)
			have, _ := json.Marshal(got)
			if string(want) != string(have) {
				t.Fatalf("%s under %d: %d messages read in pages differ from the %d read whole", c.name, budget, len(got),
					len(whole.Result.MessagesResult.Messages))
			}
		}
	}
}
