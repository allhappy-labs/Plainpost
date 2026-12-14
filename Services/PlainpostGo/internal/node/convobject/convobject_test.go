package convobject

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const testKey = "cv1_1111111111111111111111111111111111111111"

var (
	testAccount, _ = identity.ParseAccountID("10000000-0000-4000-8000-000000000801")
	testScope      = "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA"
)

func testWrite(kind, owner string, visibility convobjects.Visibility, payload string) convobjects.Write {
	return convobjects.Write{ObjectID: convobjects.SingleObjectID(testScope, kind, owner, testKey), Scope: testScope, ConversationKey: testKey, Keys: []string{testKey},
		ObjectKind: kind, Owner: owner, Visibility: visibility, BaseRevision: "0", Actor: json.RawMessage(`{}`), Payload: []byte(payload)}
}

type storeStub struct {
	writes []Write
	asked  []string
}

func (s *storeStub) ApplyConversationObjectWrite(_ context.Context, _ identity.AccountID, write Write) (convobjects.WriteResult, error) {
	s.writes = append(s.writes, write)
	return convobjects.WriteResult{ObjectID: write.Object.ObjectID, Revision: 1, CreatedAt: write.At, UpdatedAt: write.At}, nil
}

func (s *storeStub) ConversationObjectChanges(_ context.Context, _ identity.AccountID, principal string, _ convobjects.ChangesRequest) (convobjects.ChangesResult, error) {
	s.asked = append(s.asked, principal)
	return convobjects.ChangesResult{Objects: []convobjects.Object{}}, nil
}

func TestAskerOfNeedsAPerson(t *testing.T) {
	principal := sessionauth.Principal{AccountID: testAccount}
	if _, err := AskerOf(principal); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("no person = %v", err)
	}
	principal.PersonID = [16]byte{0xab, 1}
	asker, err := AskerOf(principal)
	if err != nil || asker.Person != "ab010000-0000-0000-0000-000000000000" || asker.Account != testAccount {
		t.Fatalf("asker = %+v, %v", asker, err)
	}
	if Team(testAccount) != "10000000-0000-4000-8000-000000000801" || asker.Person == Team(testAccount) {
		t.Fatal("the team principal is the account ID and differs from the person")
	}
}

func TestServiceOwnerRuleAndClock(t *testing.T) {
	store := &storeStub{}
	at := time.Date(2026, 11, 20, 9, 30, 15, 999, time.UTC)
	service := Service{Store: store, Now: func() time.Time { return at }}
	asker := Asker{Account: testAccount, Person: "ab010000-0000-0000-0000-000000000000"}
	for _, test := range []struct {
		name  string
		write convobjects.Write
		err   error
	}{
		{"own pin", testWrite("pin", asker.Person, convobjects.VisibilityOwner, `{}`), nil},
		{"own read state", testWrite("read", asker.Person, convobjects.VisibilityScope, `{"readThrough":"2026-11-20T09:00:00Z","unread":false}`), nil},
		{"team assignment", testWrite("assignment", Team(testAccount), convobjects.VisibilityScope, `{"assignee":null}`), nil},
		{"another person's read state", testWrite("read", "someone-else", convobjects.VisibilityScope, `{"readThrough":"2026-11-20T09:00:00Z","unread":false}`), ErrUnauthorized},
		{"an unknown owner-only kind of the team", testWrite("private_note", Team(testAccount), convobjects.VisibilityOwner, `{}`), ErrUnauthorized},
	} {
		before := len(store.writes)
		_, err := service.Write(context.Background(), asker, convobjects.WriteRequest{OperationID: "op", Write: test.write})
		if !errors.Is(err, test.err) || (err == nil) != (len(store.writes) == before+1) {
			t.Fatalf("%s = %v; want %v", test.name, err, test.err)
		}
	}
	for _, write := range store.writes {
		if write.Writer != asker.Person || !write.At.Equal(at.Truncate(time.Second)) {
			t.Fatalf("store write = %+v", write)
		}
	}
	if _, err := service.Write(context.Background(), asker, convobjects.WriteRequest{OperationID: "bad id", Write: store.writes[0].Object}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad operation ID = %v", err)
	}
	if _, err := service.Changes(context.Background(), asker, convobjects.ChangesRequest{Scope: testScope, Limit: 10}); err != nil || store.asked[0] != asker.Person {
		t.Fatalf("changes = %v, asked %v", err, store.asked)
	}
	if _, err := service.Changes(context.Background(), asker, convobjects.ChangesRequest{Scope: testScope, Limit: 0}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("limit 0 = %v", err)
	}
}

func TestDigestBindsTheRequest(t *testing.T) {
	write := Write{OperationID: "op", Writer: "p", At: time.Now(), Object: testWrite("pin", "p", convobjects.VisibilityOwner, `{}`)}
	other := write
	other.Object.Actor = json.RawMessage(`{"x":1}`)
	renamed := write
	renamed.OperationID = "op2"
	if write.Digest() == other.Digest() || write.Digest() == renamed.Digest() {
		t.Fatal("the digest does not bind the write and the operation ID")
	}
	later := write
	later.At = write.At.Add(time.Hour)
	if write.Digest() != later.Digest() {
		t.Fatal("an exact retry at another time has another digest")
	}
}

func TestRefusalMatchesItsCategory(t *testing.T) {
	if !errors.Is(&Refusal{Err: convobjects.Error{Category: "unauthorized", Reason: "owner"}}, ErrUnauthorized) {
		t.Fatal("an unauthorized refusal is not ErrUnauthorized")
	}
	if !errors.Is(&Refusal{Err: convobjects.Error{Category: "invalid_request", Reason: "immutable"}}, ErrInvalid) {
		t.Fatal("an invalid refusal is not ErrInvalid")
	}
	if !errors.Is(&RevisionConflict{}, ErrRevisionConflict) {
		t.Fatal("a revision conflict is not ErrRevisionConflict")
	}
}
