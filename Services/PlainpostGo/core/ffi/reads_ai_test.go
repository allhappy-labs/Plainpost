//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// aiCase is one case of query-fixture-ai-expected.json: a request the Swift store sends and the result today's Swift
// SQL answered over query-fixture-ai-seed.sql (Tests/PlainpostDBTests/CoreAIInputsQueryFixtureTests.swift wrote it).
type aiCase struct {
	Name    string          `json:"name"`
	Legacy  bool            `json:"legacy"`
	Request json.RawMessage `json:"request"`
	Result  json.RawMessage `json:"result"`
}

// TestAIReadsMatchSwiftStoreThroughTheABI sends every case of the Swift dump through Call, on a writer seeded with the
// same rows, and compares the result with what Swift answered (P5-r6). The legacy cases run after the memberships are
// deleted, as Swift's did.
func TestAIReadsMatchSwiftStoreThroughTheABI(t *testing.T) {
	text, err := os.ReadFile("../store/sqlite/testdata/query-fixture-ai-expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []aiCase `json:"cases"`
	}
	if err := json.Unmarshal(text, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) < 160 {
		t.Fatalf("the fixture has %d cases", len(fixture.Cases))
	}
	handle, _ := openCore(t, nil, Host{})
	seed, err := os.ReadFile("../store/sqlite/testdata/query-fixture-ai-seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := lookup(handle).sync.store.ExecAppScript(ctx, string(seed)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	legacy := false
	kinds := map[string]int{}
	for _, c := range fixture.Cases {
		if c.Legacy && !legacy {
			legacy = true
			if err := lookup(handle).sync.store.ExecScript(ctx, `DELETE FROM mailbox_messages`); err != nil {
				t.Fatal(err)
			}
		}
		var request struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(c.Request, &request); err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		kinds[request.Kind]++
		t.Run(c.Name, func(t *testing.T) {
			response := readCall(t, handle, string(messagesQueryWithLimit(t, c.Request)))
			if !response.Ok || response.Result == nil {
				t.Fatalf("%s: %+v", c.Request, response.Error)
			}
			if r := response.Result.MessagesResult; r != nil {
				r.Next = nil // Swift's capture read with no page: it has no cursor
			}
			var want any
			if err := json.Unmarshal(c.Result, &want); err != nil {
				t.Fatal(err)
			}
			got := compacted(normalized(response.Result))
			if !reflect.DeepEqual(got, dropNulls(want)) {
				gotJSON, _ := json.Marshal(got)
				t.Fatalf("got  %s\nwant %s", gotJSON, c.Result)
			}
		})
	}
	if len(kinds) != 9 {
		t.Fatalf("ran %d kinds: %v", len(kinds), kinds)
	}
}

// compacted is the capture's own step: a string longer than 512 UTF-8 bytes as its length and digest.
func compacted(v any) any {
	switch x := v.(type) {
	case string:
		if len(x) > 512 {
			digest := sha256.Sum256([]byte(x))
			return map[string]any{"utf8Count": float64(len(x)), "sha256": hex.EncodeToString(digest[:])}
		}
	case map[string]any:
		for k, value := range x {
			x[k] = compacted(value)
		}
	case []any:
		for i := range x {
			x[i] = compacted(x[i])
		}
	}
	return v
}

// TestAIReadsRefuseMembersTheyDontRead checks the requests' and filters' member rules.
func TestAIReadsRefuseMembersTheyDontRead(t *testing.T) {
	handle, _ := openCore(t, nil, Host{})
	for _, request := range []string{
		`{"kind":"SmartInboxInputs","messageID":"m1","accountID":"a"}`,
		`{"kind":"SmartInboxInputs","messageID":"m1","since":1}`,
		`{"kind":"ConversationReference"}`,
		`{"kind":"ConversationReference","messageID":"m1","threadID":"t1"}`,
		`{"kind":"MessagesQuery","filter":{"kind":"owned"},"order":"id","limit":1000}`,
		`{"kind":"MessagesQuery","filter":{"kind":"owned","accountID":"a","threadID":"t"},"order":"id","limit":1000}`,
		`{"kind":"MessagesQuery","filter":{"kind":"conversation"},"order":"sentAt","limit":1000}`,
		`{"kind":"MessagesQuery","filter":{"kind":"knowledge"},"order":"newestFirst","limit":1000}`,
		`{"kind":"MessagesQuery","filter":{"kind":"account","accountID":"a","conversationKey":"k"},"order":"id","limit":1000}`,
		`{"kind":"MessagesQuery","filter":{"kind":"knowledge","knowledge":{"filter":{"unreadOnly":false,"mailbox":"any","categories":[]}}},"order":"newestFirst","limit":1000}`,
		`{"kind":"KnowledgeCounts","knowledge":{"filter":{"unreadOnly":false,"mailbox":"inbox","categories":[]},"excludedMailboxes":[],"excludedLegacyMailboxes":[]}}`,
		`{"kind":"KnowledgeCounts","knowledge":{"filter":{"unreadOnly":false,"mailbox":"any","categories":[]},"excludedMailboxes":[]}}`,
		`{"kind":"AutoDraftMarkers","drafts":[{"messageID":"` + strings.Repeat("x", 1025) + `","accountID":"a","threadKey":"k"}]}`,
	} {
		response := readCall(t, handle, request)
		if response.Ok || response.Error == nil || response.Error.Code != api.CoreErrorCodeInvalidRequest {
			t.Errorf("%s answered %+v", request, response)
		}
	}
}

// TestBodiesFalseLeavesTheBodiesOut checks Messages' and MessagesQuery's bodies member.
func TestBodiesFalseLeavesTheBodiesOut(t *testing.T) {
	handle, _ := openCore(t, nil, Host{})
	if err := lookup(handle).sync.store.ExecScript(context.Background(), `INSERT INTO messages (id, from_email, subject,
            preview, body_text, body_html, smart_category, is_seen, mailbox_path, is_deleted, sent_at)
            VALUES ('m1', 'a@example.com', 'S', 'P', 'Body', '<p>Body</p>', 'personal', 0, 'INBOX', 0, 1)`); err != nil {
		t.Fatal(err)
	}
	for _, request := range []string{
		`{"kind":"Messages","ids":["m1"],"bodies":false}`,
		`{"kind":"MessagesQuery","filter":{"kind":"all"},"order":"id","limit":1000,"bodies":false}`,
	} {
		got := readOK(t, handle, request).MessagesResult.Messages
		if len(got) != 1 || got[0].Body != "" || got[0].BodyHTML != nil || got[0].Preview != "P" || got[0].Subject != "S" {
			t.Errorf("%s = %+v", request, got)
		}
	}
	got := readOK(t, handle, `{"kind":"Messages","ids":["m1"]}`).MessagesResult.Messages
	if len(got) != 1 || got[0].Body != "Body" || got[0].BodyHTML == nil {
		t.Errorf("bodies absent = %+v", got)
	}
}

// messagesQueryWithLimit is request with limit 1000 when it is a MessagesQuery without one: Swift's captures read
// "all" before client-runtime C1 made the limit required.
func messagesQueryWithLimit(t *testing.T, request json.RawMessage) json.RawMessage {
	var members map[string]any
	if err := json.Unmarshal(request, &members); err != nil {
		t.Fatal(err)
	}
	if _, has := members["limit"]; members["kind"] != "MessagesQuery" || has {
		return request
	}
	members["limit"] = 1000
	out, _ := json.Marshal(members)
	return out
}
