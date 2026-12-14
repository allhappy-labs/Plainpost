package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/convobject"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Node's conversation-object store (0123) against Protocol/conversation-objects-v1: the fold
// (fold-v1.json) and the changes feed (changes-v1.json) give what the pure convobjects.Store gives,
// over a real database. Each case starts from empty tables; every scope a case names is made a
// logical mailbox of the account first (the scope check). Skips without TEST_POSTGRES_URL, and
// fails instead with PLAINPOST_REQUIRE_LIVE_POSTGRES=1 (liveSchema).

type conversationObjectVectorStep struct {
	Principal string          `json:"principal"`
	At        string          `json:"at"`
	Write     json.RawMessage `json:"write"`
}

type conversationObjectVectorInput struct {
	Seed  []json.RawMessage              `json:"seed"`
	Steps []conversationObjectVectorStep `json:"steps"`
	Views []struct {
		Principal string   `json:"principal"`
		Scope     string   `json:"scope"`
		KeySet    []string `json:"keySet"`
	} `json:"views"`
	Requests []struct {
		Principal string          `json:"principal"`
		Request   json.RawMessage `json:"request"`
	} `json:"requests"`
}

func TestVectorLiveConversationObjectFold(t *testing.T) {
	repository, _ := liveRepository(t)
	result := contracttest.Run(t, "conversation-objects-v1", "fold-v1.json", func(t *testing.T, c contracttest.Case) {
		var in conversationObjectVectorInput
		c.DecodeInput(t, &in)
		var expect struct {
			Results []json.RawMessage `json:"results"`
			Records []json.RawMessage `json:"records"`
			Views   [][]string        `json:"views"`
		}
		c.DecodeExpect(t, &expect)
		seedConversationObjectCase(t, repository, in)
		if len(expect.Results) != len(in.Steps) {
			t.Fatalf("%d results for %d steps", len(expect.Results), len(in.Steps))
		}
		for i, step := range in.Steps {
			got := applyConversationObjectStep(t, repository, c.ID, i, step)
			if !jsonValuesEqual(t, got, expect.Results[i]) {
				t.Fatalf("step %d: %s\nwant %s", i, got, expect.Results[i])
			}
		}
		records := allConversationObjects(t, repository)
		if got, want := mustJSON(t, records), mustJSON(t, expect.Records); !jsonValuesEqual(t, got, want) {
			t.Fatalf("records %s\nwant %s", got, want)
		}
		if len(expect.Views) != len(in.Views) {
			t.Fatalf("%d view results for %d views", len(expect.Views), len(in.Views))
		}
		for i, view := range in.Views {
			ids := []string{}
			for _, o := range convobjects.View(records, view.Principal, view.Scope, view.KeySet) {
				ids = append(ids, o.ObjectID)
			}
			if !reflect.DeepEqual(ids, expect.Views[i]) {
				t.Fatalf("view %d: %v, want %v", i, ids, expect.Views[i])
			}
		}
	})
	if result.Ran == 0 {
		t.Fatal("no fold-v1 case ran")
	}
}

func TestVectorLiveConversationObjectChanges(t *testing.T) {
	repository, _ := liveRepository(t)
	result := contracttest.Run(t, "conversation-objects-v1", "changes-v1.json", func(t *testing.T, c contracttest.Case) {
		var in conversationObjectVectorInput
		c.DecodeInput(t, &in)
		var expect struct {
			Pages []json.RawMessage `json:"pages"`
		}
		c.DecodeExpect(t, &expect)
		seedConversationObjectCase(t, repository, in)
		for i, step := range in.Steps {
			var answer struct {
				Status string `json:"status"`
			}
			if err := json.Unmarshal(applyConversationObjectStep(t, repository, c.ID, i, step), &answer); err != nil || answer.Status != "saved" {
				t.Fatalf("step %d: %s, %v; want saved", i, answer.Status, err)
			}
		}
		if len(expect.Pages) != len(in.Requests) {
			t.Fatalf("%d pages for %d requests", len(expect.Pages), len(in.Requests))
		}
		for i, request := range in.Requests {
			decoded, err := convobjects.DecodeChangesRequest(request.Request)
			if err != nil {
				t.Fatalf("request %d: %v", i, err)
			}
			page, err := repository.ConversationObjectChanges(context.Background(), liveAccount, request.Principal, decoded)
			var got []byte
			switch {
			case errors.Is(err, convobject.ErrStaleCursor):
				got = mustJSON(t, map[string]any{"error": convobjects.Error{Category: "stale_cursor", Reason: "since"}})
			case err != nil:
				t.Fatalf("request %d: %v", i, err)
			default:
				got = mustJSON(t, map[string]any{"page": page})
			}
			if !jsonValuesEqual(t, got, expect.Pages[i]) {
				t.Fatalf("request %d: %s\nwant %s", i, got, expect.Pages[i])
			}
		}
	})
	if result.Ran == 0 {
		t.Fatal("no changes-v1 case ran")
	}
}

// seedConversationObjectCase empties the tables, makes every scope the case names a logical
// mailbox of the account, and inserts the seed records with their own revisions and times; each
// scope's head is its highest seeded revision.
func seedConversationObjectCase(t *testing.T, repository *Repository, in conversationObjectVectorInput) {
	t.Helper()
	ctx := context.Background()
	for _, table := range []string{"node_conversation_object_operations", "node_conversation_objects", "node_conversation_object_heads"} {
		if _, err := repository.pool.Exec(ctx, "DELETE FROM "+table); err != nil {
			t.Fatal(err)
		}
	}
	scopes := map[string]bool{}
	collect := func(raw json.RawMessage) {
		var envelope struct {
			Scope string `json:"scope"`
		}
		if json.Unmarshal(raw, &envelope) == nil && envelope.Scope != "" {
			scopes[envelope.Scope] = true
		}
	}
	for _, raw := range in.Seed {
		collect(raw)
	}
	for _, step := range in.Steps {
		collect(step.Write)
	}
	for _, view := range in.Views {
		scopes[view.Scope] = true
	}
	for _, request := range in.Requests {
		collect(request.Request)
	}
	for scope := range scopes {
		logical, err := identity.ParseLogicalMailboxID(scope)
		if err != nil {
			continue // an invalid write's scope: the store never reaches it
		}
		if _, err := repository.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2) ON CONFLICT DO NOTHING", liveAccount.String(), logical.Bytes()); err != nil {
			t.Fatal(err)
		}
	}
	for i, raw := range in.Seed {
		o, err := convobjects.DecodeObject(raw)
		if err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
		logical, _ := identity.ParseLogicalMailboxID(o.Scope)
		var sealed []byte
		if !o.Deleted {
			if sealed, err = repository.sealBytes(ctx, contentseal.ConversationObjectPayload, conversationObjectRow(liveAccount.String(), logical.Bytes(), o.ObjectID), o.Payload); err != nil {
				t.Fatal(err)
			}
		}
		revision, _ := strconv.ParseInt(o.Revision, 10, 64)
		base, _ := strconv.ParseInt(o.BaseRevision, 10, 64)
		if _, err := repository.pool.Exec(ctx, `INSERT INTO node_conversation_objects(account_id,scope_id,object_id,conversation_key,keys,object_kind,owner,visibility,revision,base_revision,
			payload_sealed,actor,deleted,created_at,updated_at,writer) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,'seed')`,
			liveAccount.String(), logical.Bytes(), o.ObjectID, o.ConversationKey, o.Keys, o.ObjectKind, o.Owner, string(o.Visibility), revision, base,
			sealed, []byte(o.Actor), o.Deleted, o.CreatedAt, o.UpdatedAt); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
		if _, err := repository.pool.Exec(ctx, `INSERT INTO node_conversation_object_heads(account_id,scope_id,revision) VALUES($1,$2,$3)
			ON CONFLICT(tenant_id,account_id,scope_id) DO UPDATE SET revision=GREATEST(node_conversation_object_heads.revision,EXCLUDED.revision)`,
			liveAccount.String(), logical.Bytes(), revision); err != nil {
			t.Fatal(err)
		}
	}
}

// applyConversationObjectStep is fold-v1's step answer from the Node's store: a write the
// envelope refuses never reaches it.
func applyConversationObjectStep(t *testing.T, repository *Repository, caseID string, index int, step conversationObjectVectorStep) []byte {
	t.Helper()
	type answer struct {
		Status   convobjects.Status `json:"status"`
		Revision string             `json:"revision,omitempty"`
		Current  json.RawMessage    `json:"current,omitempty"`
		Error    *convobjects.Error `json:"error,omitempty"`
	}
	w, err := convobjects.DecodeWrite(step.Write)
	if err != nil {
		var refusal *convobjects.Error
		if !errors.As(err, &refusal) {
			t.Fatal(err)
		}
		return mustJSON(t, answer{Status: convobjects.StatusRefused, Error: refusal})
	}
	at, err := time.Parse(time.RFC3339, step.At)
	if err != nil {
		t.Fatal(err)
	}
	result, err := repository.ApplyConversationObjectWrite(context.Background(), liveAccount, convobject.Write{
		OperationID: fmt.Sprintf("op-%s-%d", caseID, index), Writer: step.Principal, At: at, Object: w})
	var stale *convobject.RevisionConflict
	var refusal *convobject.Refusal
	switch {
	case errors.As(err, &stale):
		current := json.RawMessage("null")
		if stale.Current != nil {
			current = mustJSON(t, stale.Current)
		}
		return mustJSON(t, answer{Status: convobjects.StatusConflict, Current: current})
	case errors.As(err, &refusal):
		return mustJSON(t, answer{Status: convobjects.StatusRefused, Error: &refusal.Err})
	case err != nil:
		t.Fatalf("step %d: %v", index, err)
	}
	return mustJSON(t, answer{Status: convobjects.StatusSaved, Revision: strconv.FormatUint(result.Revision, 10)})
}

// allConversationObjects is every record of the account, tombstones included, by scope (its wire
// form) then object ID, as convobjects.Store.Records orders them.
func allConversationObjects(t *testing.T, repository *Repository) []convobjects.Object {
	t.Helper()
	rows, err := repository.pool.Query(context.Background(), `SELECT scope_id,`+conversationObjectColumns+` FROM node_conversation_objects WHERE account_id=$1`, liveAccount.String())
	if err != nil {
		t.Fatal(err)
	}
	records, err := repository.scanConversationObjects(context.Background(), liveAccount, nil, rows, -1)
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(records, func(a, b int) bool {
		if records[a].Scope != records[b].Scope {
			return records[a].Scope < records[b].Scope
		}
		return records[a].ObjectID < records[b].ObjectID
	})
	if records == nil {
		records = []convobjects.Object{}
	}
	return records
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func jsonValuesEqual(t *testing.T, got, want []byte) bool {
	t.Helper()
	var a, b any
	if err := json.Unmarshal(got, &a); err != nil {
		t.Fatalf("got is not JSON: %v", err)
	}
	if err := json.Unmarshal(want, &b); err != nil {
		t.Fatalf("want is not JSON: %v", err)
	}
	return reflect.DeepEqual(a, b)
}
