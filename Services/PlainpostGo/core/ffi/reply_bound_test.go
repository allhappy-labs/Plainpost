//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"runtime"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// seedBodies gives each seeded message a body of size characters (seedListMessages writes none).
func seedBodies(t *testing.T, handle int64, size int) {
	t.Helper()
	script := `UPDATE messages SET body_text = substr(hex(zeroblob(` + itoa(size) + `)), 1, ` + itoa(size) + `)`
	if err := lookup(handle).sync.store.ExecScript(context.Background(), script); err != nil {
		t.Fatalf("seed bodies: %v", err)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// seedEscapedBodies gives each seeded message a body of size '<' characters: json.Marshal writes each as <, so
// the encoded reply is about six times the bodies' bytes.
func seedEscapedBodies(t *testing.T, handle int64, size int) {
	t.Helper()
	script := `UPDATE messages SET body_text = replace(substr(hex(zeroblob(` + itoa(size) + `)), 1, ` + itoa(size) + `), '0', '<')`
	if err := lookup(handle).sync.store.ExecScript(context.Background(), script); err != nil {
		t.Fatalf("seed bodies: %v", err)
	}
}

// allocatedDuring is what the Go heap allocated while f ran, every allocation counted, freed or not (TotalAlloc):
// a reply built whole and refused after shows here as its size, however soon it was collected.
func allocatedDuring(f func()) uint64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// The phone's crash (2026-11-17): MessagesQuery for one account with every body answered 501 MB, and copying it to
// the host aborted the process. Over the reply bound the call answers reply_too_large instead, naming the kind and
// the size, and logs it; the same read without bodies (or under the bound) is answered as before.
func TestReplyOverTheBoundIsReplyTooLarge(t *testing.T) {
	recorder := newRecorder()
	handle, _ := openCore(t, map[string]any{"maxReplyBytes": 64 << 10}, recorder.host())
	seedListMessages(t, handle, 100)
	seedBodies(t, handle, 2000) // 200 KB of bodies: over 64 KiB with them, about 34 KB without
	// Every id in one Messages read: since issue 91 a MessagesQuery with bodies pages at three quarters of the bound
	// (TestMessagesQueryPagesUnderTheBound), and Messages without maxBytes is the read with no page.
	withBodies := messagesOfIDs(100)

	response := readCall(t, handle, withBodies)
	if response.Ok || response.Error == nil || response.Error.Code != api.CoreErrorCodeReplyTooLarge {
		t.Fatalf("a reply over the bound = %+v, want reply_too_large", response)
	}
	if message := response.Error.Message; !strings.HasPrefix(message, "Messages's reply is over the 65536-byte reply bound") {
		t.Fatalf("message %q names neither the kind nor the bound", message)
	}
	recorder.waitFor(t, "reply_too_large LogEvent", func(e api.EventEnvelope) bool {
		return e.Event.LogEvent != nil && e.Event.LogEvent.Level == api.LogEventLevelError &&
			strings.HasPrefix(e.Event.LogEvent.Message, "reply_too_large: Messages")
	})

	withoutBodies := `{"kind":"MessagesQuery","filter":{"kind":"account","accountID":"acc_me"},"order":"id","limit":1000,"bodies":false}`
	if got := readOK(t, handle, withoutBodies).MessagesResult; got == nil || len(got.Messages) != 100 {
		t.Fatalf("the read without bodies = %+v, want its 100 messages", got)
	}

	// A submit's CallResult is bounded the same way.
	Submit(handle, 7, []byte(`{"request":`+withBodies+`}`))
	if submitted := recorder.callResult(t, 7); submitted.Ok || submitted.Error == nil ||
		submitted.Error.Code != api.CoreErrorCodeReplyTooLarge {
		t.Fatalf("a submitted reply over the bound = %+v, want reply_too_large", submitted)
	}

	// The default bound (256 MiB) answers it.
	other, _ := openCore(t, nil, Host{})
	seedListMessages(t, other, 100)
	seedBodies(t, other, 2000)
	if got := readOK(t, other, withBodies).MessagesResult; got == nil || len(got.Messages) != 100 {
		t.Fatalf("under the default bound = %+v, want its 100 messages", got)
	}
}

// The bound holds before the peak (issue #7): a read whose rows pass the bound stops reading them, and an encoding
// that passes it stops writing, so a reply over the bound never costs much more than the bound. Measured as every
// byte the Go heap allocated during the call: before, a 20 MB MessagesQuery allocated its rows, then its encoding
// several times over (each generated MarshalJSON layer copies it), all to answer reply_too_large. Since issue 91 a
// MessagesQuery with bodies pages at three quarters of the bound instead (TestMessagesQueryPagesUnderTheBound), so
// the refusal is a Messages read of every id, which has no default budget.
func TestReplyOverTheBoundNeverBuildsIt(t *testing.T) {
	const bound = 1 << 20
	cases := []struct {
		name  string
		query string
		seed  func(t *testing.T, handle int64)
	}{
		// 20 MB of rows: the read itself passes the bound.
		{"rows over the bound", messagesOfIDs(400), func(t *testing.T, handle int64) {
			seedListMessages(t, handle, 400)
			seedBodies(t, handle, 50_000)
		}},
		// 200 KB of rows, under the bound, encoded as about 1.2 MB: the encoding passes it.
		{"encoding over the bound", messagesOfIDs(40), func(t *testing.T, handle int64) {
			seedListMessages(t, handle, 40)
			seedEscapedBodies(t, handle, 5_000)
		}},
	}
	for _, tc := range cases {
		query := tc.query
		t.Run(tc.name, func(t *testing.T) {
			recorder := newRecorder()
			handle, _ := openCore(t, map[string]any{"maxReplyBytes": bound}, recorder.host())
			tc.seed(t, handle)
			// TotalAlloc is the process's: the least of three calls leaves out what other goroutines (an earlier
			// test's, the runtime's) allocated meanwhile.
			var raw []byte
			allocated := uint64(1<<63 - 1)
			for range 3 {
				allocated = min(allocated, allocatedDuring(func() { raw = Call(handle, []byte(`{"request":`+query+`}`)) }))
			}
			t.Logf("the call allocated %d bytes (bound %d)", allocated, bound)
			response := decodeResponse(t, raw)
			if response.Ok || response.Error == nil || response.Error.Code != api.CoreErrorCodeReplyTooLarge ||
				!strings.HasPrefix(response.Error.Message, "Messages's reply is over the 1048576-byte reply bound") {
				t.Fatalf("a reply over the bound = %+v, want reply_too_large naming the kind and the bound", response.Error)
			}
			// What it may cost: the rows read (at most the bound in strings, about twice that as the driver scans
			// them) and the encoding written (at most the bound). Before: 412 MB and 47 MB.
			if limit := uint64(4 * bound); allocated > limit {
				t.Fatalf("the call allocated %d bytes for a refused reply, want at most %d (4 × the bound)", allocated, limit)
			}
			recorder.waitFor(t, "reply_too_large LogEvent", func(e api.EventEnvelope) bool {
				return e.Event.LogEvent != nil && strings.HasPrefix(e.Event.LogEvent.Message, "reply_too_large: Messages")
			})

			// A submit's CallResult is refused the same way.
			Submit(handle, 9, []byte(`{"request":`+query+`}`))
			if submitted := recorder.callResult(t, 9); submitted.Ok || submitted.Error == nil ||
				submitted.Error.Code != api.CoreErrorCodeReplyTooLarge {
				t.Fatalf("a submitted reply over the bound = %+v, want reply_too_large", submitted)
			}
		})
	}
}

// messagesOfIDs is a Messages request for seedListMessages' first n ids.
func messagesOfIDs(n int) string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf(`"msg_%d"`, i+1)
	}
	return `{"kind":"Messages","ids":[` + strings.Join(ids, ",") + `]}`
}

// Issue 91: the reads TestReplyOverTheBoundNeverBuildsIt refuses as one Messages reply answer as MessagesQuery pages
// under the bound (the default budget, three quarters of it): every page within the bound, together every message.
func TestMessagesQueryPagesUnderTheBound(t *testing.T) {
	const bound = 1 << 20
	for _, c := range []struct {
		n    int
		seed func(t *testing.T, handle int64)
	}{
		{400, func(t *testing.T, handle int64) { seedBodies(t, handle, 50_000) }},
		{40, func(t *testing.T, handle int64) { seedEscapedBodies(t, handle, 5_000) }},
	} {
		handle, _ := openCore(t, map[string]any{"maxReplyBytes": bound}, Host{})
		seedListMessages(t, handle, c.n)
		c.seed(t, handle)
		request := map[string]any{"kind": "MessagesQuery", "filter": map[string]any{"kind": "account", "accountID": "acc_me"},
			"order": "id", "limit": 1000}
		read, pages := map[string]bool{}, 0
		for {
			data, _ := json.Marshal(map[string]any{"request": request})
			raw := Call(handle, data)
			response := decodeResponse(t, raw)
			if !response.Ok || len(raw) > bound {
				t.Fatalf("page %d = %d bytes, %+v", pages, len(raw), response.Error)
			}
			pages++
			for _, m := range response.Result.MessagesResult.Messages {
				read[m.ID] = true
			}
			next := response.Result.MessagesResult.Next
			if next == nil {
				break
			}
			request["after"] = *next
		}
		if len(read) != c.n || pages < 2 {
			t.Fatalf("%d messages in %d pages, want %d in several", len(read), pages, c.n)
		}
	}
}

// The bounded encoding writes exactly encodeResponse's bytes when the reply fits, for every result it writes item by
// item (with an empty and an absent list, and strings json.Marshal escapes), and refuses it a byte under its size.
func TestBoundedEncodingMatchesEncodeResponse(t *testing.T) {
	hostile := "<a href=\"x\">&amp;</a>    \x01 \xff tab\t \"quote\" back\\slash é 😀"
	html := hostile
	sentAt := 1700000000.25
	message := api.MessageSummary{ID: "msg_1", From: "a@example.com", Subject: hostile, Preview: hostile, Body: hostile,
		BodyHTML: &html, SmartCategory: "primary", Labels: []string{hostile}, Bcc: []string{}, MailboxPath: "INBOX",
		SentAt: &sentAt, References: []string{}, To: []string{"b@example.com"}, Cc: []string{},
		ConversationKey: new("cv1_0123456789abcdef0123456789abcdef01234567")}
	other := message
	other.ID, other.BodyHTML, other.SentAt = "msg_2", nil, nil
	results := []api.Result{
		{MessagesResult: &api.MessagesResult{Messages: []api.MessageSummary{message, other}}},
		{MessagesResult: &api.MessagesResult{Messages: []api.MessageSummary{message, other}, Next: &html,
			BodyRefs: []api.MessageBodyRef{{MessageID: "msg_2", Parts: []api.BodyPart{api.BodyPartPlain, api.BodyPartHtml}}}}},
		{MessagesResult: &api.MessagesResult{Messages: []api.MessageSummary{}}},
		{MessagesResult: &api.MessagesResult{}},
		{ThreadDetailResult: &api.ThreadDetailResult{Messages: []api.MessageSummary{message, other},
			Drafts: []api.ThreadDraft{{Message: other, AccountID: "acc_me", MailboxPath: "Drafts", UID: 4, DraftID: &html}}}},
		{ThreadDetailResult: &api.ThreadDetailResult{Messages: []api.MessageSummary{}, Drafts: []api.ThreadDraft{}}},
		{ThreadDetailResult: &api.ThreadDetailResult{}},
		{ConversationOpenResult: &api.ConversationOpenResult{AccountID: &html, SourceGeneration: new(int64(3)),
			Thread: &api.MailThread{ID: "t", AccountID: hostile, SubjectNormalized: hostile, ParticipantEmails: []string{hostile}},
			Anchor: new("cv1_0123456789abcdef0123456789abcdef01234567"),
			KeySet: []string{"cv1_0123456789abcdef0123456789abcdef01234567", "cv1s_0123456789abcdef0123456789abcdef01234567"},
			Messages: []api.OpenedMessage{{Message: message, Attachments: []api.AttachmentMetadata{{PartPath: "2", Filename: hostile,
				ByteCount: 4, Sha256: "ab"}}, BodyRefs: []api.BodyPart{api.BodyPartHtml}}, {Message: other, Attachments: []api.AttachmentMetadata{}}},
			Drafts: []api.ThreadDraft{{Message: other, AccountID: "acc_me", MailboxPath: "Drafts", UID: 4}}}},
		{ConversationOpenResult: &api.ConversationOpenResult{Messages: []api.OpenedMessage{}, Drafts: []api.ThreadDraft{}}},
		{ConversationOpenResult: &api.ConversationOpenResult{}},
		{Pong: &api.Pong{APIVersion: 1, Role: api.CoreRoleWriter}},
	}
	for _, result := range results {
		response := okResponse(result)
		want := encodeResponse(response)
		got, ok := encodeBoundedResponse(response, len(want))
		if !ok || string(got) != string(want) {
			t.Fatalf("encodeBoundedResponse = %s (%v), want %s", got, ok, want)
		}
		if got, ok := encodeBoundedResponse(response, len(want)-1); ok || got != nil && len(got) < len(want) {
			t.Fatalf("encodeBoundedResponse a byte under its size = %s (%v), want refused", got, ok)
		}
	}
	// A summary json.Marshal refuses (a NaN) answers encodeResponse's internal failure, as before.
	nan := math.NaN()
	broken := message
	broken.SentAt = &nan
	response := okResponse(api.Result{MessagesResult: &api.MessagesResult{Messages: []api.MessageSummary{broken}}})
	if got, ok := encodeBoundedResponse(response, 1<<20); !ok || string(got) != string(encodeResponse(response)) ||
		decodeResponse(t, got).Error.Code != api.CoreErrorCodeInternal {
		t.Fatalf("a NaN summary = %s (%v), want encodeResponse's internal failure", got, ok)
	}
}

func TestReplyBoundConfigRange(t *testing.T) {
	for _, value := range []int64{0, -1, api.ConfigMaxReplyBytesMaximum + 1} {
		raw, _ := json.Marshal(map[string]any{"apiVersion": APIVersion, "role": "writer", "dataDir": t.TempDir(), "maxReplyBytes": value})
		if handle := Open(raw, Host{}); handle != OpenInvalidConfig {
			Close(handle)
			t.Fatalf("maxReplyBytes %d opened %d, want %d", value, handle, OpenInvalidConfig)
		}
	}
	for _, value := range []int64{1, api.ConfigMaxReplyBytesMaximum} {
		openCore(t, map[string]any{"maxReplyBytes": value}, Host{})
	}
	if DefaultMaxReplyBytes != 256<<20 {
		t.Fatalf("DefaultMaxReplyBytes = %d", DefaultMaxReplyBytes)
	}
}

// The reply the C archive answers when the host's malloc refuses a reply's copy is a reply_too_large envelope.
func TestAllocationFailedReplyIsReplyTooLarge(t *testing.T) {
	response := decodeResponse(t, AllocationFailedReply(501_784_196))
	if response.Ok || response.Error == nil || response.Error.Code != api.CoreErrorCodeReplyTooLarge ||
		!strings.Contains(response.Error.Message, "501784196-byte reply") {
		t.Fatalf("AllocationFailedReply = %+v", response)
	}
}

// The event the C archive delivers when the host's malloc refuses a CallResult's copy: the same call answered
// reply_too_large under its seq and callID, so the submitter isn't left waiting. Any other event has no stand-in
// (nil: the archive drops it).
func TestAllocationFailedEventAnswersTheCall(t *testing.T) {
	body := encodeResponse(okResponse(api.Result{Pong: &api.Pong{APIVersion: 1, Role: api.CoreRoleWriter}}))
	stand := AllocationFailedEvent(callResultEventBody(41, 7, body))
	var event api.EventEnvelope
	if err := json.Unmarshal(stand, &event); err != nil {
		t.Fatalf("AllocationFailedEvent = %s: %v", stand, err)
	}
	result := event.Event.CallResult
	if event.Seq != 41 || result == nil || result.CallID != 7 || result.Response.Ok || result.Response.Error == nil ||
		result.Response.Error.Code != api.CoreErrorCodeReplyTooLarge {
		t.Fatalf("AllocationFailedEvent = %s", stand)
	}
	logEvent, _ := json.Marshal(api.EventEnvelope{Seq: 3, Event: api.CoreEvent{LogEvent: &api.LogEvent{
		Level: api.LogEventLevelInfo, Message: "x"}}})
	for _, other := range [][]byte{logEvent, nil, []byte(`{"seq":`), []byte(`{"seq":1,"event":{"kind":"CallResult","callID":x`)} {
		if got := AllocationFailedEvent(other); got != nil {
			t.Fatalf("AllocationFailedEvent(%s) = %s, want nil", other, got)
		}
	}
}
