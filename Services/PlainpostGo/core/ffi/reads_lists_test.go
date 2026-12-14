//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// listsCase is one case of query-fixture-lists-expected.json: a request the Swift store sends and the result today's
// Swift SQL answered over query-fixture-lists-seed.sql (Tests/PlainpostDBTests/CoreListsQueryFixtureTests.swift
// wrote it).
type listsCase struct {
	Name    string          `json:"name"`
	Legacy  bool            `json:"legacy"`
	Request json.RawMessage `json:"request"`
	Result  json.RawMessage `json:"result"`
}

// TestListReadsMatchSwiftStoreThroughTheABI sends every case of the Swift dump through Call, on a writer seeded with
// the same rows, and compares the result with what Swift answered (P5-r2). The legacy cases run after the
// memberships are deleted, as Swift's did. The seam's own step is applied: the Contact pane's attachment messages
// never read bcc (Swift's statement doesn't select it; the store drops it).
func TestListReadsMatchSwiftStoreThroughTheABI(t *testing.T) {
	text, err := os.ReadFile("../store/sqlite/testdata/query-fixture-lists-expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []listsCase `json:"cases"`
	}
	if err := json.Unmarshal(text, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) < 140 {
		t.Fatalf("the fixture has %d cases", len(fixture.Cases))
	}
	dir := t.TempDir()
	writer, _ := openCore(t, map[string]any{"dataDir": dir}, Host{})
	seed, err := os.ReadFile("../store/sqlite/testdata/query-fixture-lists-seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := lookup(writer).sync.store.ExecAppScript(ctx, string(seed)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	legacy := false
	kinds := map[string]int{}
	for _, c := range fixture.Cases {
		if c.Legacy && !legacy {
			legacy = true
			if err := lookup(writer).sync.store.ExecScript(ctx, `DELETE FROM mailbox_messages`); err != nil {
				t.Fatal(err)
			}
		}
		var request struct {
			Kind   string `json:"kind"`
			Filter *struct {
				Kind string `json:"kind"`
			} `json:"filter"`
			Query *struct {
				List string `json:"list"`
			} `json:"query"`
		}
		if err := json.Unmarshal(c.Request, &request); err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		kind := request.Kind
		if request.Query != nil {
			kind += "/" + request.Query.List
		}
		kinds[kind]++
		for _, role := range []string{"writer", "reader"} {
			handle := map[string]int64{"writer": writer, "reader": reader}[role]
			t.Run(c.Name+"/"+role, func(t *testing.T) {
				response := readCall(t, handle, string(messagesQueryWithLimit(t, c.Request)))
				if response.Result != nil && response.Result.MessagesResult != nil {
					response.Result.MessagesResult.Next = nil // Swift's capture read with no page: it has no cursor
				}
				if !response.Ok || response.Result == nil {
					t.Fatalf("%s: %+v", c.Request, response.Error)
				}
				if request.Filter != nil && request.Filter.Kind == "attachmentsFrom" {
					for i := range response.Result.MessagesResult.Messages {
						response.Result.MessagesResult.Messages[i].Bcc = []string{}
					}
				}
				var want any
				if err := json.Unmarshal(c.Result, &want); err != nil {
					t.Fatal(err)
				}
				got := normalized(response.Result)
				if !reflect.DeepEqual(got, dropNulls(want)) {
					gotJSON, _ := json.Marshal(got)
					t.Fatalf("got  %s\nwant %s", gotJSON, c.Result)
				}
			})
		}
	}
	if len(kinds) != 10 {
		t.Fatalf("ran %d kinds: %v", len(kinds), kinds)
	}
}

// TestListReadsRefuseMembersTheyDontRead checks the lists' member rules.
func TestListReadsRefuseMembersTheyDontRead(t *testing.T) {
	handle, _ := openCore(t, nil, Host{})
	all := `"accounts":{"all":true,"ids":[]}`
	for _, request := range []string{
		`{"kind":"MailboxPage","query":{"list":"label",` + all + `,"limit":1}}`,
		`{"kind":"MailboxPage","query":{"list":"label","labelID":"l","roots":[],` + all + `,"limit":1}}`,
		`{"kind":"MailboxPage","query":{"list":"muted",` + all + `,"limit":1}}`,
		`{"kind":"MailboxPage","query":{"list":"contact","ownAddresses":[],` + all + `,"limit":1}}`,
		`{"kind":"MailboxPage","query":{"list":"mailbox","path":"INBOX","labelID":"l",` + all + `,"limit":1}}`,
		`{"kind":"MailboxPage","query":{"list":"mailbox","path":"INBOX","ownAddresses":["a"],` + all + `,"limit":1}}`,
		`{"kind":"MailboxPage","query":{"list":"smartInbox","accounts":{"all":false,"ids":["a"]},"limit":1}}`,
		`{"kind":"MailboxCount","query":{"list":"label","labelID":"l",` + all + `,"limit":1}}`,
		`{"kind":"ConversationSiblings","messageIDs":["a"],"copies":{"kind":"mailbox","path":"INBOX"}}`,
		`{"kind":"ConversationSiblings","messageIDs":["a"],"copies":{"kind":"ownMailbox","path":"INBOX"}}`,
		`{"kind":"ConversationSiblings","messageIDs":["a"],"copies":{"kind":"done","done":[]}}`,
		`{"kind":"ConversationSiblings","messageIDs":["a"],"copies":{"kind":"mailbox","path":"INBOX","requireMember":true,"includingSent":true}}`,
		`{"kind":"MessagesQuery","filter":{"kind":"attachmentsFrom","sender":"a"},"order":"newestFirst","limit":1000}`,
		`{"kind":"MessagesQuery","filter":{"kind":"attachmentsFrom","sender":"a","accountIDs":[],"accountID":"a"},"order":"newestFirst","limit":1000}`,
		`{"kind":"MessagesQuery","filter":{"kind":"all","sender":"a"},"order":"id","limit":1000}`,
		`{"kind":"MessagesQuery","filter":{"kind":"owned","accountID":"a","accountIDs":["a"]},"order":"id","limit":1000}`,
		`{"kind":"Correspondents","accountID":"a","scanLimit":100001}`,
		`{"kind":"InboxOlderThan","cutoff":1,"keepUnread":false,"keepStarred":false,"accounts":{"all":true}}`,
	} {
		response := readCall(t, handle, request)
		if response.Ok || response.Error == nil || response.Error.Code != api.CoreErrorCodeInvalidRequest {
			t.Errorf("%s answered %+v", request, response)
		}
	}
}
