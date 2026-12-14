package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/internal/node/convobject"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const liveConversationKey = "cv1_abababababababababababababababababababab"

// liveConversationPin is a person's pin on liveConversationKey in logical, under operation.
func liveConversationPin(logical identity.LogicalMailboxID, person, operation string) convobject.Write {
	scope := identity.EncodeLogicalMailboxID(logical)
	return convobject.Write{OperationID: operation, Writer: person, At: time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC), Object: convobjects.Write{
		ObjectID: convobjects.SingleObjectID(scope, "pin", person, liveConversationKey), Scope: scope, ConversationKey: liveConversationKey,
		Keys: []string{liveConversationKey}, ObjectKind: "pin", Owner: person, Visibility: convobjects.VisibilityOwner, BaseRevision: "0",
		Actor: json.RawMessage(`{"person":"` + person + `"}`), Payload: []byte(`{}`)}}
}

// liveConversationComment is a scope-visible comment by person carrying body.
func liveConversationComment(logical identity.LogicalMailboxID, person, operation, objectID, body string) convobject.Write {
	scope := identity.EncodeLogicalMailboxID(logical)
	return convobject.Write{OperationID: operation, Writer: person, At: time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC), Object: convobjects.Write{
		ObjectID: objectID, Scope: scope, ConversationKey: liveConversationKey, Keys: []string{liveConversationKey}, ObjectKind: "comment", Owner: person,
		Visibility: convobjects.VisibilityScope, BaseRevision: "0", Actor: json.RawMessage(`{}`), Payload: []byte(`{"bodyMarkdown":"` + body + `","mentions":[]}`)}}
}

func TestLiveConversationObjectRetryAndOperationReuse(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	pin := liveConversationPin(logical, "alice", "op-1")
	first, err := repository.ApplyConversationObjectWrite(ctx, liveAccount, pin)
	if err != nil || first.Revision != 1 {
		t.Fatalf("create = %+v, %v", first, err)
	}
	// An exact retry, later, answers the first result and writes nothing.
	retry := pin
	retry.At = pin.At.Add(time.Hour)
	again, err := repository.ApplyConversationObjectWrite(ctx, liveAccount, retry)
	if err != nil || again != first {
		t.Fatalf("retry = %+v, %v; want %+v", again, err, first)
	}
	// The same operation ID for another request is refused; another person's same ID is theirs.
	other := pin
	other.Object.Actor = json.RawMessage(`{"person":"someone else"}`)
	if _, err := repository.ApplyConversationObjectWrite(ctx, liveAccount, other); !errors.Is(err, convobject.ErrOperationConflict) {
		t.Fatalf("reused operation ID = %v", err)
	}
	bob := liveConversationPin(logical, "bob", "op-1")
	if result, err := repository.ApplyConversationObjectWrite(ctx, liveAccount, bob); err != nil || result.Revision != 2 {
		t.Fatalf("bob's op-1 = %+v, %v", result, err)
	}
	// A conflict uses up nothing: the operation ID still creates once the base is right.
	update := pin
	update.OperationID, update.Object.BaseRevision = "op-2", "7"
	var stale *convobject.RevisionConflict
	if _, err := repository.ApplyConversationObjectWrite(ctx, liveAccount, update); !errors.As(err, &stale) || stale.Current == nil || stale.Current.Revision != "1" {
		t.Fatalf("stale base = %v", err)
	}
	update.Object.BaseRevision = "1"
	update.At = pin.At.Add(time.Minute)
	if result, err := repository.ApplyConversationObjectWrite(ctx, liveAccount, update); err != nil || result.Revision != 3 || !result.CreatedAt.Equal(pin.At) || !result.UpdatedAt.Equal(update.At) {
		t.Fatalf("update = %+v, %v", result, err)
	}
}

func TestLiveConversationObjectScopeCheckAndVisibility(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	foreign := logicalMailboxID(t, bytes.Repeat([]byte{0xfe}, 32))
	if _, err := repository.ApplyConversationObjectWrite(ctx, liveAccount, liveConversationPin(foreign, "alice", "op-foreign")); !errors.Is(err, convobject.ErrUnauthorized) {
		t.Fatalf("write to a scope that is no mailbox = %v", err)
	}
	request := convobjects.ChangesRequest{Scope: identity.EncodeLogicalMailboxID(foreign), Limit: 10}
	if _, err := repository.ConversationObjectChanges(ctx, liveAccount, "alice", request); !errors.Is(err, convobject.ErrUnauthorized) {
		t.Fatalf("changes of a scope that is no mailbox = %v", err)
	}
	// An owner-only object written by another principal is refused by the fold.
	theirs := liveConversationPin(logical, "alice", "op-theirs")
	theirs.Writer = "bob"
	var refusal *convobject.Refusal
	if _, err := repository.ApplyConversationObjectWrite(ctx, liveAccount, theirs); !errors.As(err, &refusal) || refusal.Err.Category != "unauthorized" || !errors.Is(err, convobject.ErrUnauthorized) {
		t.Fatalf("another's pin = %v", err)
	}
	if _, err := repository.ApplyConversationObjectWrite(ctx, liveAccount, liveConversationPin(logical, "alice", "op-pin")); err != nil {
		t.Fatal(err)
	}
	comment := liveConversationComment(logical, "alice", "op-comment", "a.6f1d2c3b-4a5e-4f60-8172-839405162738", "CANARY-comment")
	if _, err := repository.ApplyConversationObjectWrite(ctx, liveAccount, comment); err != nil {
		t.Fatal(err)
	}
	request.Scope = identity.EncodeLogicalMailboxID(logical)
	for _, test := range []struct {
		principal string
		kinds     []string
	}{{"alice", []string{"pin", "comment"}}, {"bob", []string{"comment"}}} {
		page, err := repository.ConversationObjectChanges(ctx, liveAccount, test.principal, request)
		if err != nil || page.Revision != 2 || page.More || len(page.Objects) != len(test.kinds) {
			t.Fatalf("%s's changes = %+v, %v", test.principal, page, err)
		}
		for i, kind := range test.kinds {
			if page.Objects[i].ObjectKind != kind {
				t.Fatalf("%s's changes = %+v; want %v", test.principal, page.Objects, test.kinds)
			}
		}
	}
	// The payload is sealed at rest: the comment's text is nowhere in the row.
	var stored []byte
	if err := repository.pool.QueryRow(ctx, "SELECT convert_to(row_to_json(o)::text,'UTF8') FROM node_conversation_objects o WHERE object_id=$1", comment.Object.ObjectID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored, []byte("CANARY")) || strings.Contains(string(stored), `"payload":"`) {
		t.Fatalf("stored row = %s; want the payload sealed", stored)
	}
	// A cursor past the head is stale.
	request.Since = 3
	if _, err := repository.ConversationObjectChanges(ctx, liveAccount, "alice", request); !errors.Is(err, convobject.ErrStaleCursor) {
		t.Fatalf("stale cursor = %v", err)
	}
}

// Concurrent creates of one single-valued object on two anchors that share a key: the scope's head
// lock orders them, so exactly one is saved and the other conflicts with it (design §2.3).
func TestLiveConversationObjectConcurrentSinglesOneWins(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	scope := identity.EncodeLogicalMailboxID(logical)
	shared := "cv1_" + strings.Repeat("9", 40)
	var wg sync.WaitGroup
	results := make([]error, 2)
	for i, anchor := range []string{"cv1_" + strings.Repeat("1", 40), "cv1_" + strings.Repeat("2", 40)} {
		wg.Add(1)
		go func(i int, anchor string) {
			defer wg.Done()
			write := convobject.Write{OperationID: "op-" + anchor[4:6], Writer: "alice", At: time.Now(), Object: convobjects.Write{
				ObjectID: convobjects.SingleObjectID(scope, "assignment", "team", anchor), Scope: scope, ConversationKey: anchor, Keys: []string{anchor, shared},
				ObjectKind: "assignment", Owner: "team", Visibility: convobjects.VisibilityScope, BaseRevision: "0", Actor: json.RawMessage(`{}`),
				Payload: []byte(`{"assignee":"alice"}`)}}
			_, results[i] = repository.ApplyConversationObjectWrite(ctx, liveAccount, write)
		}(i, anchor)
	}
	wg.Wait()
	saved, conflicts := 0, 0
	for _, err := range results {
		var stale *convobject.RevisionConflict
		switch {
		case err == nil:
			saved++
		case errors.As(err, &stale) && stale.Current != nil && stale.Current.ObjectKind == "assignment":
			conflicts++
		default:
			t.Fatalf("concurrent create = %v", err)
		}
	}
	if saved != 1 || conflicts != 1 {
		t.Fatalf("saved %d, conflicts %d; want one of each", saved, conflicts)
	}
}
