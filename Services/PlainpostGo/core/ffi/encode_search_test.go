//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// P5-S2c: the hand-written search page and CallResult event are json.Marshal's bytes, on the core's own pages and
// on hostile values (escapes, HTML, U+2028, invalid UTF-8, every float shape, nil and empty slices).

func requireMarshalBytes(t *testing.T, name string, response api.ResponseEnvelope) {
	t.Helper()
	want, err := json.Marshal(response)
	if err != nil {
		t.Fatalf("%s: json.Marshal: %v", name, err)
	}
	if got := encodeResponse(response); !bytes.Equal(got, want) {
		t.Fatalf("%s: encodeResponse differs from json.Marshal\n got: %s\nwant: %s", name, got, want)
	}
	for _, callID := range []uint64{0, 7, math.MaxInt64} {
		want, err := json.Marshal(api.EventEnvelope{Seq: 42, Event: callResult(callID, response)})
		if err != nil {
			t.Fatalf("%s: json.Marshal event: %v", name, err)
		}
		if got := callResultEvent(42, callID, response); !bytes.Equal(got, want) {
			t.Fatalf("%s: callResultEvent differs from json.Marshal\n got: %s\nwant: %s", name, got, want)
		}
	}
}

func TestSearchPagesEncodeAsJSONMarshal(t *testing.T) {
	writer, _ := openCore(t, nil, newRecorder().host())
	seedSearchDocuments(t, writer, 60)
	hostile := "Q\"uote\\ <b>&amp;</b> \u2028\u2029 \x01\x1f\t\n\r\b\f é 😀 \xff\xfe end"
	if err := lookup(writer).sync.store.ExecScript(context.Background(),
		`UPDATE mail_search_documents SET subject = 'Project '||char(1)||'<x>&'||char(8232)||' é 😀 "q" \ end',
		 sender_display_name = NULL WHERE message_id IN ('msg_3', 'msg_4');`); err != nil {
		t.Fatalf("update: %v", err)
	}
	for _, mode := range []string{"messages", "conversations"} {
		var cursor *string
		for page := 0; ; page++ {
			raw := Call(writer, searchRequest("project", mode, 25, cursor))
			response := decodeResponse(t, raw)
			if !response.Ok || response.Result.SearchResult == nil {
				t.Fatalf("%s page %d: %+v", mode, page, response.Error)
			}
			requireMarshalBytes(t, mode, response)
			cursor = response.Result.SearchResult.NextCursor
			if cursor == nil {
				break
			}
		}
	}
	// A refused search and an empty page.
	requireMarshalBytes(t, "refused", decodeResponse(t, Call(writer, searchRequest("from:", "messages", 25, nil))))
	requireMarshalBytes(t, "empty", decodeResponse(t, Call(writer, searchRequest("zzzznothing", "messages", 25, nil))))

	name, cursor := hostile, hostile
	floats := []float64{0, -0.5, 1e-7, 1.5e-9, 1e21, 1.7e9 + 0.123456789, 123456789012345678, -1e300, 5e-324}
	var hits []api.SearchHit
	for i, f := range floats {
		at := f
		hits = append(hits, api.SearchHit{MessageSearchHit: &api.MessageSearchHit{
			StableID: hostile, MessageID: "m", ThreadID: "t", AccountID: "a", Sender: hostile, SenderDisplayName: &name,
			Recipients: []string{hostile, ""}, Subject: hostile, SentAt: &at, IsUnread: i%2 == 0, IsDelegated: true,
			Snippet:        api.SearchSnippet{Text: hostile, Highlights: []api.SearchTextRange{{Location: 1, Length: 2}, {Location: -1, Length: math.MaxInt64}}},
			SubjectSnippet: &api.SearchSnippet{Text: "", Highlights: []api.SearchTextRange{}},
			MailboxIDs:     nil,
		}}, api.SearchHit{ConversationSearchHit: &api.ConversationSearchHit{
			StableID: "c", ThreadID: hostile, AccountID: "a", BestMatchingMessageID: "m", Subject: strings.Repeat("x", 300),
			Participants: []string{}, LatestActivity: &at, Snippet: api.SearchSnippet{Text: hostile},
			MatchingMessageCount: -1, TotalMessageCount: math.MaxInt64, BestMatchSender: &name, HasDocuments: true,
		}})
	}
	text := hostile
	requireMarshalBytes(t, "hostile", api.ResponseEnvelope{Ok: true, Result: &api.Result{SearchResult: &api.SearchResult{
		ParsedQuery: api.ParsedSearchQuery{Expression: api.SearchExpression{Type: "term", Text: &text}, CanonicalQuery: hostile},
		Mode:        "messages", Scope: api.SearchScope{AccountIDs: []string{hostile}}, Hits: hits, NextCursor: &cursor,
		IndexRevision: hostile,
	}}})
	requireMarshalBytes(t, "nil hits", api.ResponseEnvelope{Ok: true, Result: &api.Result{SearchResult: &api.SearchResult{}}})
	// A non-finite date takes json.Marshal's path, and its failure.
	nan := math.NaN()
	bad := api.ResponseEnvelope{Ok: true, Result: &api.Result{SearchResult: &api.SearchResult{
		Hits: []api.SearchHit{{MessageSearchHit: &api.MessageSearchHit{SentAt: &nan}}}}}}
	if got := encodeResponse(bad); !bytes.Contains(got, []byte(`"ok":false`)) {
		t.Fatalf("a NaN date encoded as %s", got)
	}
	// Other results keep the generic path.
	requireMarshalBytes(t, "pong", api.ResponseEnvelope{Ok: true, Result: &api.Result{Pong: &api.Pong{APIVersion: 1, Role: "reader"}}})
}

// fillEvery sets every field of v (a struct, through pointers, slices and nested structs) to a non-zero value, so
// an omitempty member is written too. skip names fields left as they are.
func fillEvery(t *testing.T, v reflect.Value, skip map[string]bool) {
	t.Helper()
	switch v.Kind() {
	case reflect.String:
		v.SetString("s")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(3)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(3)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1.5)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillEvery(t, v.Elem(), skip)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillEvery(t, v.Index(0), skip)
	case reflect.Struct:
		for i := range v.NumField() {
			if field := v.Type().Field(i); field.IsExported() && !skip[field.Name] {
				fillEvery(t, v.Field(i), skip)
			}
		}
	default:
		t.Fatalf("fillEvery: no value for %s; teach it this kind", v.Type())
	}
}

// TestSearchEncoderWritesEveryMember: a member added to the search page's generated types (the result, either hit, a
// snippet, a range) that the hand-written encoder doesn't write fails here. Every field, omitempty ones included, is
// set; the bytes must still be json.Marshal's, and every JSON member name must be on the page.
func TestSearchEncoderWritesEveryMember(t *testing.T) {
	var message api.MessageSearchHit
	fillEvery(t, reflect.ValueOf(&message).Elem(), nil)
	var conversation api.ConversationSearchHit
	fillEvery(t, reflect.ValueOf(&conversation).Elem(), nil)
	var result api.SearchResult
	// The parsed query and scope go through json.Marshal; the hits union is set by hand, one variant each.
	fillEvery(t, reflect.ValueOf(&result).Elem(), map[string]bool{"ParsedQuery": true, "Scope": true, "Hits": true})
	result.Hits = []api.SearchHit{{MessageSearchHit: &message}, {ConversationSearchHit: &conversation}}
	response := api.ResponseEnvelope{Ok: true, Result: &api.Result{SearchResult: &result}}
	requireMarshalBytes(t, "every member", response)
	page := encodeResponse(response)
	for _, typ := range []reflect.Type{reflect.TypeFor[api.MessageSearchHit](), reflect.TypeFor[api.ConversationSearchHit](),
		reflect.TypeFor[api.SearchResult](), reflect.TypeFor[api.SearchSnippet](), reflect.TypeFor[api.SearchTextRange]()} {
		for i := range typ.NumField() {
			name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
			if name == "" || name == "-" {
				t.Errorf("%s.%s has no JSON name; the encoder can't be checked against it", typ.Name(), typ.Field(i).Name)
				continue
			}
			if !bytes.Contains(page, []byte(`"`+name+`":`)) {
				t.Errorf("%s.%s (%q) is not on the encoded page", typ.Name(), typ.Field(i).Name, name)
			}
		}
	}
}

// BenchmarkEncodeSearchPage: a 50-hit page by hand against json.Marshal.
func BenchmarkEncodeSearchPage(b *testing.B) {
	hits := make([]api.SearchHit, 50)
	for i := range hits {
		name, at := "Sender Name", 1.7e9+float64(i)
		hits[i] = api.SearchHit{MessageSearchHit: &api.MessageSearchHit{
			StableID: "message|" + strings.Repeat("61", 18) + "|" + strings.Repeat("6D", 30), MessageID: strings.Repeat("m", 30),
			ThreadID: strings.Repeat("t", 30), AccountID: strings.Repeat("a", 18), Sender: "sender@example.com", SenderDisplayName: &name,
			Recipients: []string{"me@example.com"}, Subject: "Project update for the quarterly review", SentAt: &at,
			Snippet:    api.SearchSnippet{Text: strings.Repeat("lorem ipsum project dolor ", 7), Highlights: []api.SearchTextRange{{Location: 12, Length: 7}}},
			MailboxIDs: []string{strings.Repeat("b", 30)},
		}}
	}
	response := api.ResponseEnvelope{Ok: true, Result: &api.Result{SearchResult: &api.SearchResult{
		Mode: "messages", Scope: api.SearchScope{AccountIDs: []string{}, MailboxIDs: []string{}}, Hits: hits}}}
	b.Run("hand", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = encodeResponse(response)
		}
	})
	b.Run("json.Marshal", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = json.Marshal(response)
		}
	})
}
