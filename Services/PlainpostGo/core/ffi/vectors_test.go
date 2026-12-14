package ffi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// TestVectorCoreAPICalls sends each case of Protocol/core-api-v1/fixtures/calls.json, and of every
// calls-<domain>.json beside it (P5-r0a: each batch that adds requests adds its own file), through Call or Submit.
// The Swift twin, through the C archive, is Tests/PlainpostCoreBridgeTests/CoreAPICallVectorTests.swift.
func TestVectorCoreAPICalls(t *testing.T) {
	files := callFixtureFiles(t)
	ran := 0
	for _, file := range files {
		t.Run(file, func(t *testing.T) {
			result := contracttest.Run(t, "core-api-v1", file, runCallCase)
			if result.Ran == 0 {
				t.Fatalf("%s: no cases ran", file)
			}
			ran += result.Ran
		})
	}
	if ran == 0 {
		t.Fatal("no cases ran")
	}
}

// callFixtureNames are the call fixture files: calls.json and calls-<domain>.json (kebab-case).
var callFixtureNames = regexp.MustCompile(`^calls(-[a-z0-9]+)*\.json$`)

// callFixtureFiles lists core-api-v1's call fixture files (callFixtureFilesIn).
func callFixtureFiles(t *testing.T) []string {
	t.Helper()
	protocolDir, err := contracttest.ProtocolDir()
	if err != nil {
		t.Fatal(err)
	}
	files, err := callFixtureFilesIn(filepath.Join(protocolDir, "core-api-v1", "fixtures"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// callFixtureFilesIn lists the call fixture files in dir, calls.json first, then the others by name. A JSON file
// whose name starts "calls" but doesn't follow the convention is an error, so a misnamed file isn't silently skipped.
func callFixtureFilesIn(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case entry.IsDir() || !strings.HasPrefix(name, "calls") || !strings.HasSuffix(name, ".json"):
		case !callFixtureNames.MatchString(name):
			return nil, fmt.Errorf("%s: a call fixture is calls.json or calls-<domain>.json", name)
		default:
			files = append(files, name)
		}
	}
	sort.Slice(files, func(i, j int) bool {
		if (files[i] == "calls.json") != (files[j] == "calls.json") {
			return files[i] == "calls.json"
		}
		return files[i] < files[j]
	})
	if len(files) == 0 || files[0] != "calls.json" {
		return nil, fmt.Errorf("call fixtures = %v, want calls.json among them", files)
	}
	return files, nil
}

func TestCallFixtureFilesConvention(t *testing.T) {
	dir := t.TempDir()
	write := func(names ...string) {
		for _, name := range names {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	write("calls-triage.json", "calls.json", "calls-search.json", "messages.json", "open.json")
	files, err := callFixtureFilesIn(dir)
	if err != nil || !reflect.DeepEqual(files, []string{"calls.json", "calls-search.json", "calls-triage.json"}) {
		t.Fatalf("files = %v, %v", files, err)
	}
	write("calls_rows.json")
	if _, err := callFixtureFilesIn(dir); err == nil {
		t.Fatal("a misnamed call fixture was skipped")
	}
}

func runCallCase(t *testing.T, c contracttest.Case) {
	var input struct {
		Config      map[string]any    `json:"config"`
		Via         string            `json:"via"`
		Before      []json.RawMessage `json:"before"`
		Request     json.RawMessage   `json:"request"`
		RequestText *string           `json:"requestText"`
	}
	var expect struct {
		Ok         bool            `json:"ok"`
		Result     json.RawMessage `json:"result"`
		ErrorCode  string          `json:"errorCode"`
		AnyStrings []string        `json:"anyStrings"`
		AnyNumbers []string        `json:"anyNumbers"`
		Events     []string        `json:"events"`
	}
	c.DecodeInput(t, &input)
	c.DecodeExpect(t, &expect)
	request := []byte(input.Request)
	if input.RequestText != nil {
		request = []byte(*input.RequestText)
	}
	events := newRecorder()
	handle, dir := openCore(t, input.Config, events.host())
	// $DATA is the case's data directory (a destination the host names, client-runtime C2), as in open.json.
	input.Request = json.RawMessage(strings.ReplaceAll(string(input.Request), "$DATA", dir))
	request = []byte(strings.ReplaceAll(string(request), "$DATA", dir))
	check := func(response api.ResponseEnvelope, sent json.RawMessage) {
		if projected := openProjection(t, c.ID, response, sent, expect.Result); projected != nil && expect.Ok && response.Ok {
			var got, want any
			_ = json.Unmarshal(projected, &got)
			_ = json.Unmarshal(expect.Result, &want)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("[%s] result = %s, want %s", c.ID, projected, expect.Result)
			}
			return
		}
		checkResponse(t, c.ID, response, expect.Ok, expect.Result, expect.ErrorCode, expect.AnyNumbers, expect.AnyStrings...)
	}
	// The seeding requests (client-runtime B1): each through call, each must answer ok.
	for i, before := range input.Before {
		if seeded := decodeResponse(t, Call(handle, before)); !seeded.Ok {
			t.Fatalf("[%s] before[%d] = %+v", c.ID, i, seeded.Error)
		}
	}
	var response api.ResponseEnvelope
	if paged := pagesRequest(t, c.ID, input.Request); paged != nil {
		if input.Via != "call" {
			t.Fatalf("[%s] a seeded or paged case is a call", c.ID)
		}
		response, pages := paged.run(t, c.ID, handle)
		if pages != nil && expect.Ok {
			var got, want any
			_ = json.Unmarshal(pages, &got)
			_ = json.Unmarshal(expect.Result, &want)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("[%s] pages = %s, want %s", c.ID, pages, expect.Result)
			}
		} else {
			sent, _ := json.Marshal(map[string]any{"request": paged.Request})
			check(response, sent)
		}
		Close(handle)
		return
	}
	switch input.Via {
	case "call":
		response = decodeResponse(t, Call(handle, request))
	case "submit":
		Submit(handle, 41, request)
		response = events.callResult(t, 41)
	default:
		t.Fatalf("unknown via %q", input.Via)
	}
	check(response, request)
	for _, kind := range expect.Events {
		events.waitFor(t, kind, func(e api.EventEnvelope) bool { return eventKind(e) == kind })
	}
	Close(handle)
	for _, event := range events.snapshot() {
		kind := eventKind(event)
		if kind != "CallResult" && !contains(expect.Events, kind) {
			raw, _ := json.Marshal(event)
			t.Errorf("[%s] unexpected %s event: %s", c.ID, kind, raw)
		}
	}
}

// TestVectorCoreAPIOpen opens a core with each config of Protocol/core-api-v1/fixtures/open.json.
func TestVectorCoreAPIOpen(t *testing.T) {
	result := contracttest.Run(t, "core-api-v1", "open.json", func(t *testing.T, c contracttest.Case) {
		var input struct {
			Config json.RawMessage `json:"config"`
		}
		var expect struct {
			Opened    bool  `json:"opened"`
			OpenError int64 `json:"openError"`
		}
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &expect)
		config := []byte(input.Config)
		var text string
		if json.Unmarshal(input.Config, &text) == nil {
			config = []byte(text)
		}
		config = []byte(strings.ReplaceAll(string(config), "$DATA", t.TempDir()))
		handle := Open(config, Host{})
		if handle > 0 {
			Close(handle)
		}
		switch {
		case expect.Opened && handle <= 0:
			t.Fatalf("[%s] Open = %d, want a handle", c.ID, handle)
		case !expect.Opened && handle != expect.OpenError:
			t.Fatalf("[%s] Open = %d, want %d", c.ID, handle, expect.OpenError)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no cases ran")
	}
}

// checkResponse compares response with the case's expect. Each member of the result named in anyStrings (a dotted
// path for a nested one, "run.runID") must be a non-empty string and is then not compared (a random value, such as
// an epoch); each named in anyNumbers (a dotted path, "undo.expiresAt") must be a number and is not compared either
// (a time the core read from its clock).
func checkResponse(t *testing.T, id string, response api.ResponseEnvelope, ok bool, result json.RawMessage, code string, anyNumbers []string, anyStrings ...string) {
	t.Helper()
	if response.Ok != ok {
		t.Fatalf("[%s] ok = %v, want %v (error %+v)", id, response.Ok, ok, response.Error)
	}
	if !ok {
		if response.Error == nil || string(response.Error.Code) != code {
			t.Fatalf("[%s] error = %+v, want code %s", id, response.Error, code)
		}
		return
	}
	got, err := json.Marshal(response.Result)
	if err != nil {
		t.Fatal(err)
	}
	var left, right any
	_ = json.Unmarshal(got, &left)
	_ = json.Unmarshal(result, &right)
	for _, path := range anyStrings {
		// A dotted path ("run.runID", #82) names a nested member, as anyNumbers' do.
		gotObject, wantObject, name := memberParents(left, right, path)
		if value, isString := gotObject[name].(string); !isString || value == "" || wantObject == nil {
			t.Fatalf("[%s] result member %s = %v, want a non-empty string", id, path, gotObject[name])
		}
		gotObject[name] = wantObject[name]
	}
	for _, path := range anyNumbers {
		gotObject, wantObject, name := memberParents(left, right, path)
		if _, isNumber := gotObject[name].(float64); !isNumber || wantObject == nil {
			t.Fatalf("[%s] result member %s = %v, want a number", id, path, gotObject[name])
		}
		gotObject[name] = wantObject[name]
	}
	if !reflect.DeepEqual(left, right) {
		t.Fatalf("[%s] result = %s, want %s", id, got, result)
	}
}

// memberParents are the objects holding a dotted path's last member in got and want, and its name (nil when a step
// along the path isn't an object).
func memberParents(got, want any, path string) (map[string]any, map[string]any, string) {
	steps := strings.Split(path, ".")
	for _, step := range steps[:len(steps)-1] {
		g, _ := got.(map[string]any)
		w, _ := want.(map[string]any)
		got, want = g[step], w[step]
	}
	g, _ := got.(map[string]any)
	w, _ := want.(map[string]any)
	return g, w, steps[len(steps)-1]
}

func eventKind(e api.EventEnvelope) string {
	switch {
	case e.Event.CallResult != nil:
		return "CallResult"
	case e.Event.CoreFault != nil:
		return "CoreFault"
	case e.Event.LogEvent != nil:
		return "Log"
	case e.Event.MailboxChanged != nil:
		return "MailboxChanged"
	case e.Event.CalendarChanged != nil:
		return "CalendarChanged"
	}
	return "?"
}

func contains(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// pagesCase is calls-pages.json's wrapper of a request (client-runtime C1): the members it adds beside the wire
// request (the file's description says what each does).
type pagesCase struct {
	Seed *struct {
		Messages         []json.RawMessage `json:"messages"`
		LabelAssignments []json.RawMessage `json:"labelAssignments"`
		OlderMail        []json.RawMessage `json:"olderMail"`
		Conversation     *struct {
			Messages []json.RawMessage `json:"messages"`
			Drafts   []json.RawMessage `json:"drafts"`
		} `json:"conversation"`
	} `json:"seed"`
	Request     map[string]any `json:"request"`
	PageThrough bool           `json:"pageThrough"`
	CursorFrom  *struct {
		Request map[string]any `json:"request"`
	} `json:"cursorFrom"`
	WriteBetween *struct {
		Messages []json.RawMessage `json:"messages"`
	} `json:"writeBetween"`
}

// pagesRequest is raw's wrapper when it has one of its members, else nil (a plain request envelope).
func pagesRequest(t *testing.T, id string, raw json.RawMessage) *pagesCase {
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) != nil {
		return nil
	}
	_, seed := members["seed"]
	_, pages := members["pageThrough"]
	_, from := members["cursorFrom"]
	_, between := members["writeBetween"]
	if !seed && !pages && !from && !between {
		return nil
	}
	var p pagesCase
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&p); err != nil {
		t.Fatalf("[%s] request wrapper: %v", id, err)
	}
	return &p
}

func (p *pagesCase) seed(t *testing.T, id string, handle int64, messages, labels, older []json.RawMessage) {
	seed := map[string]any{"kind": "DebugSeedMailbox", "messages": messages}
	if labels != nil {
		seed["labelAssignments"] = labels
	}
	if older != nil {
		seed["olderMail"] = older
	}
	request, _ := json.Marshal(map[string]any{"request": seed})
	if seeded := decodeResponse(t, Call(handle, request)); !seeded.Ok {
		t.Fatalf("[%s] seed: %+v", id, seeded.Error)
	}
}

func (p *pagesCase) call(t *testing.T, request map[string]any, handle int64) api.ResponseEnvelope {
	data, err := json.Marshal(map[string]any{"request": request})
	if err != nil {
		t.Fatal(err)
	}
	return decodeResponse(t, Call(handle, data))
}

// run seeds, runs cursorFrom, writes between, then the request; with pageThrough it follows next and answers the
// projection {"pages": [[row IDs]…]} too.
func (p *pagesCase) run(t *testing.T, id string, handle int64) (api.ResponseEnvelope, json.RawMessage) {
	if p.Seed != nil && p.Seed.Messages != nil {
		p.seed(t, id, handle, p.Seed.Messages, p.Seed.LabelAssignments, p.Seed.OlderMail)
	}
	if p.Seed != nil && p.Seed.Conversation != nil {
		conversation := p.Seed.Conversation
		drafts := conversation.Drafts
		if drafts == nil {
			drafts = []json.RawMessage{}
		}
		seeded := p.call(t, map[string]any{"kind": "DebugSeedConversation", "messages": conversation.Messages, "drafts": drafts}, handle)
		if !seeded.Ok {
			t.Fatalf("[%s] seed conversation: %+v", id, seeded.Error)
		}
	}
	if p.CursorFrom != nil {
		first := p.call(t, p.CursorFrom.Request, handle)
		next := pageNext(first)
		if next == nil {
			t.Fatalf("[%s] cursorFrom answered no next: %+v", id, first)
		}
		for key, value := range p.Request {
			if value == "$cursorFrom.next" {
				p.Request[key] = *next
			}
		}
	}
	if p.WriteBetween != nil {
		p.seed(t, id, handle, p.WriteBetween.Messages, nil, nil)
	}
	if !p.PageThrough {
		return p.call(t, p.Request, handle), nil
	}
	pages := [][]string{}
	for len(pages) <= 100 {
		response := p.call(t, p.Request, handle)
		if !response.Ok {
			return response, nil
		}
		page := []string{}
		if rows := response.Result.MailboxRowsResult; rows != nil {
			for _, row := range rows.Rows {
				page = append(page, row.ID)
			}
		}
		if messages := response.Result.MessagesResult; messages != nil { // issue 91: Messages and MessagesQuery pages
			for _, m := range messages.Messages {
				page = append(page, m.ID)
			}
		}
		pages = append(pages, page)
		next := pageNext(response)
		if next == nil {
			projection := map[string]any{"pages": pages}
			// Scroll past the window: the last page's older mail, when it has some.
			if rows := response.Result.MailboxRowsResult; rows != nil && rows.Older != nil {
				projection["older"] = rows.Older
			}
			raw, _ := json.Marshal(projection)
			return response, raw
		}
		p.Request["after"] = *next
	}
	t.Fatalf("[%s] more than 100 pages", id)
	return api.ResponseEnvelope{}, nil
}

// pageNext is a paged result's next: MailboxRowsResult's, or MessagesResult's (issue 91); nil when it has none.
func pageNext(response api.ResponseEnvelope) *string {
	switch {
	case !response.Ok || response.Result == nil:
		return nil
	case response.Result.MailboxRowsResult != nil:
		return response.Result.MailboxRowsResult.Next
	case response.Result.MessagesResult != nil:
		return response.Result.MessagesResult.Next
	}
	return nil
}

// openProjection is calls-pages.json's projection of a C2 result (its description names the members):
// ConversationOpenResult as messageIDs, inlineBodies (a message's inline plain body, by ID), bodyRefs (its parts by
// reference, joined by commas), attachmentPartPaths, draftIDs, accountID, sourceGeneration and threadID (null when
// absent); MessageBodyResult as inlineText (the inline bytes
// as text), byteCount and fileText (the destination's contents). It keeps kind and the members want names; nil for
// any other result. Issue 91: a MessagesResult whose wanted result names messageIDs is projected as messageIDs,
// inlineBodies, bodyRefs (MessagesResult.bodyRefs, by message ID) and hasNext.
func openProjection(t *testing.T, id string, response api.ResponseEnvelope, sent, want json.RawMessage) json.RawMessage {
	if !response.Ok || response.Result == nil {
		return nil
	}
	all := map[string]any{}
	var wantedMembers map[string]json.RawMessage
	_ = json.Unmarshal(want, &wantedMembers)
	switch {
	case response.Result.MessagesResult != nil:
		if _, projected := wantedMembers["messageIDs"]; !projected {
			return nil
		}
		result := response.Result.MessagesResult
		refs := map[string]string{}
		for _, ref := range result.BodyRefs {
			names := []string{}
			for _, part := range ref.Parts {
				names = append(names, string(part))
			}
			refs[ref.MessageID] = strings.Join(names, ",")
		}
		ids, inline := []string{}, map[string]string{}
		for _, m := range result.Messages {
			ids = append(ids, m.ID)
			if !strings.Contains(refs[m.ID], "plain") {
				inline[m.ID] = m.Body
			}
		}
		all = map[string]any{"kind": "MessagesResult", "messageIDs": ids, "inlineBodies": inline, "bodyRefs": refs,
			"hasNext": result.Next != nil}
	case response.Result.ConversationOpenResult != nil:
		open := response.Result.ConversationOpenResult
		ids, inline, refs, parts, drafts := []string{}, map[string]string{}, map[string]string{}, map[string][]string{}, []string{}
		for _, m := range open.Messages {
			ids = append(ids, m.Message.ID)
			names := []string{}
			for _, ref := range m.BodyRefs {
				names = append(names, string(ref))
			}
			if len(names) > 0 {
				refs[m.Message.ID] = strings.Join(names, ",")
			}
			if !contains(names, "plain") {
				inline[m.Message.ID] = m.Message.Body
			}
			paths := []string{}
			for _, a := range m.Attachments {
				paths = append(paths, a.PartPath)
			}
			parts[m.Message.ID] = paths
		}
		for _, d := range open.Drafts {
			drafts = append(drafts, d.Message.ID)
		}
		var threadID *string
		if open.Thread != nil {
			threadID = &open.Thread.ID
		}
		all = map[string]any{"kind": "ConversationOpenResult", "messageIDs": ids, "inlineBodies": inline, "bodyRefs": refs,
			"attachmentPartPaths": parts, "draftIDs": drafts, "accountID": open.AccountID,
			"sourceGeneration": open.SourceGeneration, "threadID": threadID}
	case response.Result.MessageBodyResult != nil:
		body := response.Result.MessageBodyResult
		all = map[string]any{"kind": "MessageBodyResult", "byteCount": body.ByteCount}
		if body.Bytes != nil && body.Bytes.InlineBase64 != nil {
			decoded, err := base64.StdEncoding.DecodeString(*body.Bytes.InlineBase64)
			if err != nil {
				t.Fatalf("[%s] inlineBase64: %v", id, err)
			}
			all["inlineText"] = string(decoded)
		}
		var envelope struct {
			Request struct {
				Destination *string `json:"destination"`
			} `json:"request"`
		}
		_ = json.Unmarshal(sent, &envelope)
		if envelope.Request.Destination != nil {
			text, err := os.ReadFile(*envelope.Request.Destination)
			if err != nil {
				t.Fatalf("[%s] destination: %v", id, err)
			}
			all["fileText"] = string(text)
		}
	default:
		return nil
	}
	var wanted map[string]json.RawMessage
	_ = json.Unmarshal(want, &wanted)
	kept := map[string]any{}
	for name := range wanted {
		if value, ok := all[name]; ok {
			kept[name] = value
		}
	}
	raw, _ := json.Marshal(kept)
	return raw
}
