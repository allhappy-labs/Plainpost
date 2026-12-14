//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// rowsCase is one case of query-fixture-rows-expected.json: a Swift store method's answer over
// query-fixture-rows-seed.sql (Tests/PlainpostDBTests/CoreRowsQueryFixtureTests.swift wrote it).
type rowsCase struct {
	Name         string          `json:"name"`
	Op           string          `json:"op"`
	Legacy       bool            `json:"legacy"`
	ID           string          `json:"id"`
	IDs          []string        `json:"ids"`
	MessageID    string          `json:"messageID"`
	MessageIDs   []string        `json:"messageIDs"`
	AccountID    *string         `json:"accountID"`
	ThreadID     string          `json:"threadID"`
	Path         string          `json:"path"`
	RFCMessageID string          `json:"rfcMessageID"`
	MailboxPath  *string         `json:"mailboxPath"`
	UIDValidity  int64           `json:"uidValidity"`
	UID          *int64          `json:"uid"`
	PartPath     string          `json:"partPath"`
	Offset       int64           `json:"offset"`
	Length       int64           `json:"length"`
	MaximumBytes int64           `json:"maximumBytes"`
	Accounts     *fixtureFilter  `json:"accounts"`
	After        *string         `json:"after"`
	Limit        int64           `json:"limit"`
	Membership   json.RawMessage `json:"membership"`
	Result       json.RawMessage `json:"result"`
	Error        string          `json:"error"`
}

// TestRowReadsMatchSwiftStoreThroughTheABI sends every case of the Swift dump through Call, on a writer seeded with
// the same rows, and compares the answer with what the Swift method answered, through the seam's own steps (P5-r1):
// each method's columns as it read them, its error for no row, the attachment checks it makes on the core's rows.
// The legacy cases run after the memberships are deleted, as Swift's did.
func TestRowReadsMatchSwiftStoreThroughTheABI(t *testing.T) {
	text, err := os.ReadFile("../store/sqlite/testdata/query-fixture-rows-expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []rowsCase `json:"cases"`
	}
	if err := json.Unmarshal(text, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) < 150 {
		t.Fatalf("the fixture has %d cases", len(fixture.Cases))
	}
	handle, dir := openCore(t, nil, Host{})
	seed, err := os.ReadFile("../store/sqlite/testdata/query-fixture-rows-seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := lookup(handle).sync.store.ExecAppScript(ctx, string(seed)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	call := func(t *testing.T, request api.Request) (api.Result, *api.CoreError) {
		t.Helper()
		data, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		response := readCall(t, handle, string(data))
		if !response.Ok || response.Result == nil {
			return api.Result{}, response.Error
		}
		return *response.Result, nil
	}
	legacy := false
	ops := map[string]int{}
	var caller rowsCaller = call
	for _, c := range fixture.Cases {
		if c.Legacy && !legacy {
			legacy = true
			if err := lookup(handle).sync.store.ExecScript(ctx, `DELETE FROM mailbox_messages`); err != nil {
				t.Fatal(err)
			}
		}
		t.Run(c.Name, func(t *testing.T) {
			got, gotErr := rowsAnswer(t, caller, dir, c)
			if c.Error != "" {
				if gotErr == "" {
					t.Fatalf("Swift threw %s; the core answered %v", c.Error, got)
				}
				return
			}
			if gotErr != "" {
				t.Fatalf("Swift answered %s; through the core: %s", c.Result, gotErr)
			}
			var want any
			if err := json.Unmarshal(c.Result, &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(normalized(got), normalized(want)) {
				gotJSON, _ := json.Marshal(normalized(got))
				t.Fatalf("got  %s\nwant %s", gotJSON, c.Result)
			}
		})
		ops[c.Op]++
	}
	if len(ops) != 27 {
		t.Fatalf("ran %d ops: %v", len(ops), ops)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, TmpDirName)); len(entries) != 0 {
		t.Fatalf("%d handed-over files left behind", len(entries))
	}
}

// rowsAnswer answers c through Call as the Swift seam does: the value it returns, or why it throws.
type rowsCaller func(*testing.T, api.Request) (api.Result, *api.CoreError)

// must is the call's result; any refusal fails the test.
func (call rowsCaller) must(t *testing.T, request api.Request) api.Result {
	t.Helper()
	result, refusal := call(t, request)
	if refusal != nil {
		t.Fatalf("%+v: %+v", request, refusal)
	}
	return result
}

func rowsAnswer(t *testing.T, caller rowsCaller, dir string, c rowsCase) (any, string) {
	t.Helper()
	call := caller.must
	messages := func(r api.Result, strip string) any {
		out := []any{}
		for _, m := range r.MessagesResult.Messages {
			out = append(out, strippedSummary(m, strip))
		}
		return out
	}
	// Every message the filter picks, a page of 2 at a time (client-runtime C1: limit is required), joined.
	query := func(filter api.MessagesFilter, order api.MessagesQueryOrder, strip string) any {
		all := api.Result{MessagesResult: &api.MessagesResult{Messages: []api.MessageSummary{}}}
		var after *string
		for {
			page := call(t, api.Request{MessagesQuery: &api.MessagesQuery{Filter: filter, Order: order, Limit: 2, After: after}})
			all.MessagesResult.Messages = append(all.MessagesResult.Messages, page.MessagesResult.Messages...)
			if after = page.MessagesResult.Next; after == nil {
				return messages(all, strip)
			}
		}
	}
	memberships := func(m api.Memberships) []api.MailboxMembership {
		return call(t, api.Request{Memberships: &m}).MembershipsResult.Memberships
	}
	first := func(rows []api.MailboxMembership, err string) (any, string) {
		if len(rows) == 0 {
			return nil, err
		}
		return rows[0], ""
	}
	switch c.Op {
	case "mailboxesAll":
		return call(t, api.Request{Mailboxes: &api.Mailboxes{Accounts: api.AccountFilter{All: true, Ids: []string{}},
			Limit: api.MailboxesLimitMaximum}}).MailboxesResult.Mailboxes, ""
	case "mailboxes":
		return call(t, api.Request{Mailboxes: &api.Mailboxes{Accounts: c.Accounts.api(), Limit: c.Limit}}).MailboxesResult.Mailboxes, ""
	case "mailboxPaths":
		rows := call(t, api.Request{Mailboxes: &api.Mailboxes{Accounts: api.AccountFilter{Ids: []string{*c.AccountID}},
			Limit: api.MailboxesLimitMaximum}}).MailboxesResult.Mailboxes
		paths := []string{}
		for _, m := range rows {
			paths = append(paths, m.Path)
		}
		return sortedNoCase(paths), ""
	case "messagesAll":
		return query(api.MessagesFilter{Kind: api.MessagesFilterKindAll}, api.MessagesQueryOrderID, "bcc+unsubscribe"), ""
	case "message":
		list := call(t, api.Request{Messages: &api.Messages{Ids: []string{c.ID}}}).MessagesResult.Messages
		if len(list) == 0 {
			return nil, ""
		}
		return strippedSummary(list[0], ""), ""
	case "messagesForAccount":
		return query(api.MessagesFilter{Kind: api.MessagesFilterKindAccount, AccountID: c.AccountID}, api.MessagesQueryOrderID,
			"bcc+unsubscribe"), ""
	case "messageSummaries":
		return messages(call(t, api.Request{Messages: &api.Messages{Ids: c.IDs}}), "bcc"), ""
	case "threadMessages":
		return query(api.MessagesFilter{Kind: api.MessagesFilterKindThread, ThreadID: &c.ThreadID, AccountID: c.AccountID},
			api.MessagesQueryOrderOldestFirst, "bcc"), ""
	case "mailboxMessages":
		return query(api.MessagesFilter{Kind: api.MessagesFilterKindMailbox, Path: &c.Path, AccountID: c.AccountID},
			api.MessagesQueryOrderID, "bcc+unsubscribe"), ""
	case "rfcMessageID":
		list := call(t, api.Request{MessagesQuery: &api.MessagesQuery{Filter: api.MessagesFilter{
			Kind: api.MessagesFilterKindRfcMessageID, AccountID: c.AccountID, RfcMessageID: &c.RFCMessageID,
		}, Order: api.MessagesQueryOrderID, Limit: 1}}).MessagesResult.Messages
		if len(list) == 0 {
			return nil, ""
		}
		return list[0].ID, ""
	case "threadsAll":
		return call(t, api.Request{Threads: &api.Threads{}}).ThreadsResult.Threads, ""
	case "notificationMessageIDs":
		limit := min(c.Limit, api.NotificationMessagesLimitMaximum)
		return call(t, api.Request{NotificationMessages: &api.NotificationMessages{Accounts: c.Accounts.api(), After: c.After,
			Limit: limit}}).NotificationMessagesResult.MessageIDs, ""
	case "activeMessageCount":
		ids := []string{}
		if c.AccountID != nil {
			ids = append(ids, *c.AccountID)
		}
		r := call(t, api.Request{MessageCounts: &api.MessageCounts{AccountIDs: ids}}).MessageCountsResult
		if c.AccountID != nil {
			return r.Accounts[0].Active, ""
		}
		return r.Active, ""
	case "messageAccount":
		return call(t, api.Request{MessageAccount: &api.MessageAccount{MessageID: c.MessageID}}).MessageAccountResult.AccountID, ""
	case "desiredSeen":
		intents := call(t, api.Request{SeenIntents: &api.SeenIntents{MessageIDs: []string{c.MessageID}}}).SeenIntentsResult.Intents
		if len(intents) == 0 {
			return nil, ""
		}
		return intents[0].DesiredSeen, ""
	case "messageMailboxPaths":
		paths := []string{}
		for _, m := range memberships(api.Memberships{Pick: api.MembershipsPickCopies, MessageID: &c.MessageID}) {
			if len(paths) == 0 || paths[len(paths)-1] != m.MailboxPath {
				paths = append(paths, m.MailboxPath)
			}
		}
		return paths, ""
	case "membership":
		return first(memberships(api.Memberships{Pick: api.MembershipsPickFirst, MessageID: &c.MessageID}), "not found")
	case "actionMembership":
		m := api.Memberships{Pick: api.MembershipsPickAction, MessageID: &c.MessageID, MailboxPath: c.MailboxPath, UID: c.UID}
		if c.MailboxPath != nil && strings.EqualFold(*c.MailboxPath, "INBOX") {
			inbox := "INBOX"
			m.MailboxPath = &inbox
		}
		return first(memberships(m), "no longer there")
	case "duplicateCopyUIDs":
		var key api.MailboxMembership
		if err := json.Unmarshal(c.Membership, &key); err != nil {
			t.Fatal(err)
		}
		uids := []int64{}
		for _, m := range memberships(api.Memberships{Pick: api.MembershipsPickDuplicates, MessageID: &key.MessageID,
			AccountID: &key.AccountID, MailboxPath: &key.MailboxPath, UIDValidity: &key.UIDValidity, UID: &key.UID}) {
			uids = append(uids, m.UID)
		}
		return uids, ""
	case "accountMembership":
		return first(memberships(api.Memberships{Pick: api.MembershipsPickAccount, MessageID: &c.MessageID, AccountID: c.AccountID}),
			"not found for the account")
	case "exactMembership":
		uid := *c.UID
		return first(memberships(api.Memberships{Pick: api.MembershipsPickExact, MessageID: &c.MessageID, AccountID: c.AccountID,
			MailboxPath: c.MailboxPath, UIDValidity: &c.UIDValidity, UID: &uid}), "changed")
	case "hasInboxMembership":
		return len(memberships(api.Memberships{Pick: api.MembershipsPickInbox, MessageID: &c.MessageID, AccountID: c.AccountID})) > 0, ""
	case "cachedUIDs":
		uids := []int64{}
		for _, m := range memberships(api.Memberships{Pick: api.MembershipsPickMailbox, AccountID: c.AccountID,
			MailboxPath: c.MailboxPath, UIDValidity: &c.UIDValidity}) {
			uids = append(uids, m.UID)
		}
		return uids, ""
	case "inlineImageParts":
		parts := call(t, api.Request{InlineImageParts: &api.InlineImageParts{MessageID: c.MessageID,
			MaximumBytes: c.MaximumBytes}}).InlineImagePartsResult.Parts
		out := []any{}
		for _, p := range parts {
			var contentID any
			if p.ContentID != nil {
				contentID = *p.ContentID
			}
			out = append(out, map[string]any{"contentID": contentID, "filename": p.Filename, "mimeType": p.MimeType,
				"data": bytesDigest(t, dir, p.Bytes)})
		}
		return out, ""
	case "attachmentPayloads", "attachmentChunk":
		return attachmentAnswer(t, caller, dir, c)
	case "messageArrivals":
		return call(t, api.Request{MessageArrivals: &api.MessageArrivals{MessageIDs: c.MessageIDs}}).MessageArrivalsResult.Arrivals, ""
	}
	t.Fatalf("unknown op %s", c.Op)
	return nil, ""
}

// attachmentAnswer is incomingMessageAttachments and incomingMessageAttachmentChunk over MessageAttachments and
// AttachmentBytes, with the checks the Swift seam makes.
func attachmentAnswer(t *testing.T, caller rowsCaller, dir string, c rowsCase) (any, string) {
	t.Helper()
	call := caller.must
	var metadata []api.AttachmentMetadata
	refusal := ""
	result, refused := caller(t, api.Request{MessageAttachments: &api.MessageAttachments{MessageID: c.MessageID}})
	if refused != nil {
		refusal = refused.Message
	} else {
		metadata = result.MessageAttachmentsResult.Attachments
	}
	if c.Op == "attachmentChunk" {
		if c.Offset < 0 || c.Offset > 50<<20 || c.Length < 1 || c.Length > 512<<10 || refusal != "" {
			if refusal != "" {
				return nil, refusal
			}
			return nil, ""
		}
		var part *api.AttachmentMetadata
		for i := range metadata {
			if metadata[i].PartPath == c.PartPath {
				part = &metadata[i]
			}
		}
		if part == nil || c.Offset > part.ByteCount {
			return nil, ""
		}
		r := call(t, api.Request{AttachmentBytes: &api.AttachmentBytes{MessageID: c.MessageID, PartPath: c.PartPath,
			Offset: c.Offset, Length: c.Length}}).AttachmentBytesResult
		if r.Bytes == nil {
			return nil, ""
		}
		data := readBytes(t, dir, *r.Bytes)
		if int64(len(data)) > c.Length || c.Offset+int64(len(data)) > part.ByteCount {
			return nil, "invalid chunk"
		}
		return map[string]any{"offset": c.Offset, "partPath": part.PartPath, "byteCount": part.ByteCount,
			"data": digest(data)}, ""
	}
	if refusal != "" {
		return nil, refusal
	}
	out := []any{}
	for _, m := range metadata {
		r := call(t, api.Request{AttachmentBytes: &api.AttachmentBytes{MessageID: c.MessageID, PartPath: m.PartPath,
			Offset: 0, Length: max(m.ByteCount, 1)}}).AttachmentBytesResult
		data := readBytes(t, dir, *r.Bytes)
		sum := sha256.Sum256(data)
		if int64(len(data)) != m.ByteCount || hex.EncodeToString(sum[:]) != m.Sha256 {
			return nil, "invalid payload"
		}
		var mime, contentID any
		if m.MimeType != nil {
			mime = *m.MimeType
		}
		if m.ContentID != nil {
			// IncomingMessageAttachmentPayload keeps a Content-ID without its angle brackets.
			contentID = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(*m.ContentID), "<"), ">")
		}
		out = append(out, map[string]any{"partPath": m.PartPath, "filename": m.Filename, "mimeType": mime,
			"contentID": contentID, "byteCount": m.ByteCount, "sha256": m.Sha256, "data": digest(data)})
	}
	return out, ""
}

func readBytes(t *testing.T, dir string, b api.CoreBytes) []byte {
	t.Helper()
	if b.InlineBase64 != nil {
		data, err := base64.StdEncoding.DecodeString(*b.InlineBase64)
		if err != nil {
			t.Fatal(err)
		}
		if len(data) > inlineBytesMaximum {
			t.Fatalf("%d bytes inline", len(data))
		}
		return data
	}
	if b.Path == nil || filepath.Dir(*b.Path) != filepath.Join(dir, TmpDirName) ||
		!strings.HasPrefix(filepath.Base(*b.Path), "writer-") {
		t.Fatalf("bytes: %+v", b)
	}
	data, err := os.ReadFile(*b.Path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) <= inlineBytesMaximum {
		t.Fatalf("%d bytes in a file", len(data))
	}
	if err := os.Remove(*b.Path); err != nil {
		t.Fatal(err)
	}
	return data
}

func bytesDigest(t *testing.T, dir string, b api.CoreBytes) map[string]any {
	return digest(readBytes(t, dir, b))
}

func digest(data []byte) map[string]any {
	sum := sha256.Sum256(data)
	return map[string]any{"count": len(data), "sha256": hex.EncodeToString(sum[:])}
}

// strippedSummary is a core row with the columns a Swift method didn't read emptied: bcc, and List-Unsubscribe.
func strippedSummary(m api.MessageSummary, strip string) api.MessageSummary {
	if strings.Contains(strip, "bcc") {
		m.Bcc = []string{}
	}
	if strings.Contains(strip, "unsubscribe") {
		m.ListUnsubscribe = nil
	}
	return m
}

// sortedNoCase is SQLite's ORDER BY path COLLATE NOCASE, path over distinct paths.
func sortedNoCase(paths []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, p := range paths {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := asciiLower(out[i]), asciiLower(out[j])
		if a != b {
			return a < b
		}
		return out[i] < out[j]
	})
	return out
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// normalized is v as plain JSON values without null members, so a Go value and Swift's JSON compare.
func normalized(v any) any {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		panic(err)
	}
	return dropNulls(out)
}

func dropNulls(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, value := range x {
			if value == nil {
				delete(x, k)
			} else {
				x[k] = dropNulls(value)
			}
		}
	case []any:
		for i := range x {
			x[i] = dropNulls(x[i])
		}
	}
	return v
}
