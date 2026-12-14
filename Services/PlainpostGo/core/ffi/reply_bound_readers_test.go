//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Issue 91 (AR-13 P3): the core's body readers on a store shaped like a phone's mail, as
// Tests/PlainpostUITests/CoreReplyBoundTests seeds it (300 newsletters of ~90 KB marketing HTML, 600 personal
// messages, a 150-message conversation whose replies quote up to ~40 KB of history, 4 newsletters with a ~1.5 MB
// inline image): the largest reply per reader read as the apps read it today, and read with the budgets, under the
// iPhone's 32 MiB reply bound. docs/plans/2026-11-21-core-api-cursors-design.md, P3, records the numbers.

// phoneStoreShape scales the phone store: scale 1 is CoreReplyBoundTests' store.
type phoneStoreShape struct{ newsletters, personal, conversation, oversized, newsletterHTML, imageRepeats int }

var fullPhoneStore = phoneStoreShape{newsletters: 300, personal: 600, conversation: 150, oversized: 4, newsletterHTML: 90_000, imageRepeats: 62_500}

// newsletterHTML is CoreReplyBoundTests.newsletterHTML: nested tables with inline styles, about bytes long.
func newsletterHTML(index, bytes int) string {
	block := fmt.Sprintf(`<tr><td style="padding:16px 24px;font-family:Helvetica,Arial,sans-serif;font-size:15px;line-height:22px;color:#333333;">`+
		`<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0"><tr>`+
		`<td width="120" valign="top"><a href="https://news.example/item/%d?utm_source=newsletter&amp;utm_medium=email">`+
		`<img src="https://cdn.news.example/img/%d.jpg" width="120" height="80" alt="Offer %d" style="display:block;border:0;"></a></td>`+
		`<td style="padding-left:12px;"><h3 style="margin:0 0 6px 0;font-size:17px;">This week's offer &amp; picks</h3>`+
		`<p style="margin:0;">Save on everything you love — limited time only. Shop the collection &gt; and see what's new.</p></td>`+
		`</tr></table></td></tr>`, index, index, index)
	var html strings.Builder
	html.WriteString(`<!DOCTYPE html><html><head><meta charset="utf-8"><style>body{margin:0}</style></head><body><table width="100%">`)
	for html.Len() < bytes {
		html.WriteString(block)
	}
	return html.String() + "</table></body></html>"
}

// seedPhoneStore seeds the shape through DebugSeedConversation (200 messages a call), files the newsletters as
// newsletter, and indexes every message for KnowledgeSearch. It answers the conversation's last message ID.
func seedPhoneStore(t *testing.T, handle int64, shape phoneStoreShape) string {
	t.Helper()
	var messages []map[string]any
	at := 1_790_000_000
	add := func(id, thread, body string, html *string) {
		at += 60
		m := map[string]any{"id": id, "threadID": thread, "sentAt": at, "body": body, "attachments": []any{}}
		if html != nil {
			m["bodyHTML"] = *html
		}
		messages = append(messages, m)
	}
	for i := 0; i < shape.newsletters; i++ {
		html := newsletterHTML(i, shape.newsletterHTML)
		add(fmt.Sprintf("msg_news_%04d", i), fmt.Sprintf("thr_news_%d", i), strings.Repeat("Save on everything you love. ", 140), &html)
	}
	for i := 0; i < shape.personal; i++ {
		add(fmt.Sprintf("msg_personal_%04d", i), fmt.Sprintf("thr_personal_%d", i),
			strings.Repeat("Are we still on for the offer we talked about? ", 60), nil)
	}
	history, last := "", ""
	for i := 0; i < shape.conversation; i++ {
		reply := fmt.Sprintf("Reply %d: ", i) + strings.Repeat("Thanks, the offer and the timeline look right to me. ", 12)
		history = reply + "\n\n> " + strings.ReplaceAll(history, "\n", "\n> ")
		if len(history) > 40_000 {
			history = history[:40_000]
		}
		last = fmt.Sprintf("msg_long_%04d", i)
		html := `<div dir="ltr">` + strings.ReplaceAll(history, "\n", "<br>") + `</div>`
		add(last, "thr_long", history, &html)
	}
	for i := 0; i < shape.oversized; i++ {
		html := newsletterHTML(i, 20_000) + `<img src="data:image/png;base64,` + strings.Repeat("iVBORw0KGgoAAAANSUhEUgAA", shape.imageRepeats) + `">`
		add(fmt.Sprintf("msg_big_%d", i), fmt.Sprintf("thr_big_%d", i), "See the offer in your browser.", &html)
	}
	for start := 0; start < len(messages); start += 200 {
		batch := messages[start:min(start+200, len(messages))]
		timedCall(t, handle, map[string]any{"kind": "DebugSeedConversation", "messages": batch, "drafts": []any{}})
	}
	script := `UPDATE messages SET smart_category = 'newsletter', subject = 'Weekly offer: newsletter picks ' || id
            WHERE id LIKE 'msg_news_%' OR id LIKE 'msg_big_%';
        UPDATE messages SET smart_category = 'personal', subject = 'Plans ' || id WHERE id LIKE 'msg_personal_%';
        UPDATE messages SET smart_category = 'personal', subject = 'Re: Project kickoff' WHERE id LIKE 'msg_long_%';
        UPDATE messages SET preview = substr((SELECT body_text FROM message_bodies WHERE message_id = messages.id), 1, 200);
        INSERT INTO mail_search_documents (message_id, thread_id, account_id, sent_at, sort_date, sender, sender_email,
            sender_display_name, to_value, subject, preview, body_text, labels, mailbox_ids, mailbox_names, is_seen,
            is_flagged, is_delegated, is_deleted, is_trash, is_inbox, is_sent, has_attachments, has_documents)
        SELECT m.id, m.thread_id, m.account_id, m.sent_at, m.sent_at, m.from_email, m.from_email, '', '', m.subject,
            m.preview, (SELECT body_text FROM message_bodies WHERE message_id = m.id), '', 'mb-inbox', 'Inbox',
            1, 0, 0, 0, 0, 1, 0, 0, 0
        FROM messages m;`
	if err := lookup(handle).sync.store.ExecScript(context.Background(), script); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return last
}

// readerRun is one reader's calls: how many, the largest reply and every reply's bytes, and any refusal.
type readerRun struct {
	calls, largest, total int
	refused               string
}

// replyReader sends requests through Call and records each reply, following a MessagesResult's next when page is set.
type replyReader struct {
	t      *testing.T
	handle int64
}

func (r replyReader) call(run *readerRun, request map[string]any) (api.ResponseEnvelope, []byte) {
	data, err := json.Marshal(map[string]any{"request": request})
	if err != nil {
		r.t.Fatal(err)
	}
	reply := Call(r.handle, data)
	run.calls++
	run.total += len(reply)
	run.largest = max(run.largest, len(reply))
	response := decodeResponse(r.t, reply)
	if !response.Ok && run.refused == "" {
		run.refused = string(response.Error.Code)
	}
	return response, reply
}

// pages reads request and the pages after it, at most wanted messages (0: all); with refs it also reads each part
// a page names by reference (MessageBody), as a caller that needs every body does.
func (r replyReader) pages(request map[string]any, wanted int, refs bool) readerRun {
	var run readerRun
	read := 0
	for {
		response, _ := r.call(&run, request)
		if !response.Ok {
			return run
		}
		result := response.Result.MessagesResult
		read += len(result.Messages)
		if refs {
			for _, ref := range result.BodyRefs {
				for _, part := range ref.Parts {
					r.call(&run, map[string]any{"kind": "MessageBody", "messageID": ref.MessageID, "part": part})
				}
			}
		}
		if result.Next == nil || (wanted > 0 && read >= wanted) {
			return run
		}
		request["after"] = *result.Next
	}
}

func knowledgeNewsletters(extra map[string]any) map[string]any {
	request := map[string]any{"kind": "MessagesQuery", "filter": map[string]any{"kind": "knowledge", "knowledge": map[string]any{
		"filter":            map[string]any{"unreadOnly": false, "mailbox": "any", "categories": []string{"newsletter"}},
		"excludedMailboxes": []any{}, "excludedLegacyMailboxes": []any{}}}, "order": "newestFirst", "limit": 200}
	for k, v := range extra {
		request[k] = v
	}
	return request
}

func rankedSearch(extra map[string]any) map[string]any {
	ranked := map[string]any{"text": "newsletter offer", "scope": "all_mail",
		"filter": map[string]any{"unreadOnly": false, "mailbox": "any", "categories": []string{}}, "limit": 32}
	for k, v := range extra {
		ranked[k] = v
	}
	return map[string]any{"kind": "KnowledgeSearch", "ranked": ranked}
}

// readerReplies runs each reader as the apps read today (before) and with the budgets (after) on a core whose reply
// bound is bound (0: the core's default), on a fresh phone store of shape.
func readerReplies(t *testing.T, shape phoneStoreShape, bound int, budget int64) (before, after map[string]readerRun) {
	config := map[string]any{"debugHooks": true}
	if bound > 0 {
		config["maxReplyBytes"] = bound
	}
	handle, _ := openCore(t, config, Host{})
	last := seedPhoneStore(t, handle, shape)
	r := replyReader{t: t, handle: handle}
	all := map[string]any{"all": true, "ids": []string{}}
	// The AI's picks: the first 200 messages by ID (newsletters, the heaviest), as wholeMessages batches them.
	var ids []string
	rows, _, _, err := lookup(handle).sync.store.MessagesPage(context.Background(), sqlite.MessagesFilter{Kind: sqlite.FilterAllMessages},
		sqlite.OrderByID, 1000, false, "", "fp", sqlite.PageBudget{})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range rows {
		ids = append(ids, m.ID)
	}
	batch := ids[:min(200, len(ids))]
	conversation := map[string]any{"kind": "conversation", "conversationKey": "thr_long"}
	before = map[string]readerRun{
		"Ask Mail list (MessagesQuery knowledge, 200/page, 1000)": r.pages(knowledgeNewsletters(nil), 1000, false),
		"AI whole messages (Messages, 200 ids)": func() readerRun {
			var run readerRun
			r.call(&run, map[string]any{"kind": "Messages", "ids": batch})
			return run
		}(),
		"Conversation open (ConversationOpen)": func() readerRun {
			var run readerRun
			r.call(&run, map[string]any{"kind": "ConversationOpen", "messageID": last, "scope": all})
			return run
		}(),
		"Thread summary / ReadThread (MessagesQuery conversation, 200/page)": r.pages(map[string]any{"kind": "MessagesQuery",
			"filter": conversation, "order": "sentAt", "limit": 200}, 0, false),
		"Ask Mail answer (KnowledgeSearch, 32 whole)": func() readerRun {
			var run readerRun
			r.call(&run, rankedSearch(nil))
			return run
		}(),
	}
	after = map[string]readerRun{
		"Ask Mail list (MessagesQuery knowledge, 200/page, 1000)": r.pages(knowledgeNewsletters(map[string]any{"maxBytes": budget}), 1000, false),
		"Ask Mail list, rows only (bodies false, 1000/page)":      r.pages(knowledgeNewsletters(map[string]any{"bodies": false, "limit": 1000}), 1000, false),
		"Ask Mail list, default budget (no maxBytes)":             r.pages(knowledgeNewsletters(nil), 1000, false),
		"AI whole messages (Messages, 200 ids)":                   r.pages(map[string]any{"kind": "Messages", "ids": batch, "maxBytes": budget}, 0, true),
		"Conversation open (ConversationOpen)": func() readerRun {
			var run readerRun
			r.call(&run, map[string]any{"kind": "ConversationOpen", "messageID": last, "scope": all, "maxBytes": budget, "inlineNewest": 10})
			return run
		}(),
		"Conversation open, maxBytes only": func() readerRun {
			var run readerRun
			r.call(&run, map[string]any{"kind": "ConversationOpen", "messageID": last, "scope": all, "maxBytes": budget})
			return run
		}(),
		"Thread summary / ReadThread (MessagesQuery conversation, 200/page)": r.pages(map[string]any{"kind": "MessagesQuery",
			"filter": conversation, "order": "sentAt", "limit": 200, "maxBytes": budget}, 0, true),
		"Thread summary, newest 20 (newestFirst)": r.pages(map[string]any{"kind": "MessagesQuery",
			"filter": conversation, "order": "newestFirst", "limit": 20, "maxBytes": budget}, 20, false),
		"Ask Mail answer (KnowledgeSearch, 32 whole)": func() readerRun {
			var run readerRun
			r.call(&run, rankedSearch(map[string]any{"bodyExcerptBytes": 8192, "maxBytes": budget}))
			return run
		}(),
	}
	return before, after
}

func logRuns(t *testing.T, title string, runs map[string]readerRun) {
	names := make([]string, 0, len(runs))
	for name := range runs {
		names = append(names, name)
	}
	sort.Strings(names)
	t.Logf("%s:", title)
	for _, name := range names {
		run := runs[name]
		t.Logf("  %-70s largest %7.2f MiB  calls %3d  total %7.2f MiB  %s", name, float64(run.largest)/(1<<20), run.calls,
			float64(run.total)/(1<<20), run.refused)
	}
}

// TestReplyBoundReadersMeasure logs the largest reply per reader on the full phone store: today's reads under the
// core's default bound, and the budgeted reads (4 MiB) under the iPhone's 32 MiB, which every one must answer.
func TestReplyBoundReadersMeasure(t *testing.T) {
	if raceEnabled || testing.Short() {
		t.Skip("a measurement on a 60 MB store: go test -tags \"libsqlite3 sqlite_omit_load_extension\" -run TestReplyBoundReadersMeasure -v ./core/ffi")
	}
	before, _ := readerReplies(t, fullPhoneStore, 0, 4<<20)
	logRuns(t, "today, under the default 256 MiB bound", before)
	_, after := readerReplies(t, fullPhoneStore, 32<<20, 4<<20)
	logRuns(t, "budgeted (maxBytes 4 MiB), under a 32 MiB bound", after)
	for name, run := range after {
		limit := 4<<20 + 64<<10
		if name == "Ask Mail list, default budget (no maxBytes)" {
			limit = 32 << 20 / 4 * 3 // three quarters of the bound
		}
		if run.refused != "" || run.largest > limit {
			t.Errorf("%s under 32 MiB: largest %d, refused %q", name, run.largest, run.refused)
		}
	}
}

// TestBudgetedReadersAnswerUnderASmallBound is the measurement at a tenth of the store under a 1 MiB reply bound
// (as 32 MiB is to the phone): today's Messages, ConversationOpen and KnowledgeSearch reads are refused, today's
// MessagesQuery reads now page at the default budget (three quarters of the bound), and the budgeted reads
// (256 KiB) answer every reader, each reply within its budget.
func TestBudgetedReadersAnswerUnderASmallBound(t *testing.T) {
	shape := phoneStoreShape{newsletters: 30, personal: 60, conversation: 40, oversized: 1, newsletterHTML: 90_000, imageRepeats: 6_250}
	before, after := readerReplies(t, shape, 1<<20, 256<<10)
	for _, name := range []string{"AI whole messages (Messages, 200 ids)", "Conversation open (ConversationOpen)",
		"Ask Mail answer (KnowledgeSearch, 32 whole)"} {
		if before[name].refused != string(api.CoreErrorCodeReplyTooLarge) {
			t.Errorf("today's %s under 1 MiB = %+v, want reply_too_large", name, before[name])
		}
	}
	for _, name := range []string{"Ask Mail list (MessagesQuery knowledge, 200/page, 1000)",
		"Thread summary / ReadThread (MessagesQuery conversation, 200/page)"} {
		if run := before[name]; run.refused != "" || run.calls < 2 || run.largest > 1<<20 {
			t.Errorf("today's %s under 1 MiB = %+v, want pages at the default budget", name, run)
		}
	}
	for name, run := range after {
		limit := 256<<10 + 16<<10
		if name == "Ask Mail list, default budget (no maxBytes)" || name == "Ask Mail list, rows only (bodies false, 1000/page)" {
			limit = 1 << 20
		}
		if run.refused != "" || run.largest > limit || run.calls == 0 {
			t.Errorf("%s under 1 MiB = %+v, want every reply within %d", name, run, limit)
		}
	}
	if run := after["Ask Mail list (MessagesQuery knowledge, 200/page, 1000)"]; run.calls < 2 {
		t.Errorf("the budgeted list read in %d call(s), want pages", run.calls)
	}
}
