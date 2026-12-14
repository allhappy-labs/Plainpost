package userrecords

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// SessionTransport's answers, as NodeSyncClient.map sorts them: 404 is notFound whatever the body; stale_cursor
// starts over; invalid_request and a conflict without a reason are refusals; a conflict that names a reason, or any
// other answer, fails the pass.
func TestTheNodesAnswersAreSortedAsTheSwiftClientSortsThem(t *testing.T) {
	problem := func(category mailmode.NodeSyncProblem, reason mailmode.ProblemReason) []byte {
		raw, err := mailmode.EncodeProblemV1(mailmode.Problem{Category: category, Reason: reason})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for _, c := range []struct {
		name   string
		status int
		body   []byte
		want   error
	}{
		{"404", http.StatusNotFound, problem(mailmode.ProblemInvalidRequest, ""), ErrUnsupported},
		{"stale", http.StatusConflict, problem(mailmode.ProblemStaleCursor, ""), ErrStaleCursor},
		{"invalid", http.StatusBadRequest, problem(mailmode.ProblemInvalidRequest, ""), ErrRefused},
		{"conflict", http.StatusConflict, problem(mailmode.ProblemConflict, ""), ErrRefused},
		{"unreadable 409", http.StatusConflict, []byte("nope"), ErrRefused},
		{"unknown category on 409", http.StatusConflict, []byte(`{"category":"brand_new","kind":"node-sync.problem.v1"}`), ErrRefused},
		{"revision conflict", http.StatusConflict, []byte(`{"kind":"node-sync.user-record-conflict.v1"}`), ErrRevisionConflict},
		{"conflict body on 400", http.StatusBadRequest, []byte(`{"kind":"node-sync.user-record-conflict.v1"}`), nil},
		{"unavailable", http.StatusServiceUnavailable, problem(mailmode.ProblemUnavailable, ""), nil},
		{"unreadable 500", http.StatusInternalServerError, []byte("nope"), nil},
	} {
		err := classify(c.status, c.body)
		switch {
		case c.want == nil && (err == nil || errors.Is(err, ErrRefused) || errors.Is(err, ErrStaleCursor) || errors.Is(err, ErrUnsupported) || errors.Is(err, ErrRevisionConflict)):
			t.Errorf("%s: %v, want a failure", c.name, err)
		case c.want != nil && !errors.Is(err, c.want):
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
}

// scriptedSession answers each request with the next scripted response and records what was sent.
type scriptedSession struct {
	nodeclient.Session
	answers  []nodeclient.Response
	requests []nodeclient.Request
}

func (s *scriptedSession) Send(_ context.Context, request nodeclient.Request) (nodeclient.Response, error) {
	s.requests = append(s.requests, request)
	answer := s.answers[0]
	s.answers = s.answers[1:]
	return answer, nil
}

func (s *scriptedSession) SetAuthorityEpoch(identity.LogicalMailboxID, uint64) {}

func TestSessionTransportSendsTheRoutesSwiftSends(t *testing.T) {
	result := []byte(`{"deleted":false,"kind":"node-sync.user-record-result.v1","recordID":"r","recordKind":"mail_rule.v1","revision":"7"}`)
	page := []byte(`{"kind":"node-sync.user-record-changes-result.v1","more":false,"records":[],"revision":"7"}`)
	s := &scriptedSession{answers: []nodeclient.Response{{Status: 200, Body: page}, {Status: 200, Body: result}, {Status: 200,
		Body: bytes.Replace(result, []byte(`"deleted":false`), []byte(`"deleted":true`), 1)}}}
	transport := SessionTransport{Session: s}
	if got, err := transport.Changes(ctx, "", 3, 200); err != nil || got.Revision != 7 {
		t.Fatalf("changes %+v %v", got, err)
	}
	if got, err := transport.Put(ctx, "mail_rule.v1", "r", "op-1", []byte(`{"v":1}`), wire.UserRecordWriteOptions{}); err != nil || got.Revision != 7 {
		t.Fatalf("put %+v %v", got, err)
	}
	if got, err := transport.Delete(ctx, "mail_rule.v1", "r", "op-2", wire.UserRecordWriteOptions{}); err != nil || !got.Deleted {
		t.Fatalf("delete %+v %v", got, err)
	}
	want := []string{
		`POST /v1/user-records/changes {"kind":"node-sync.user-record-changes-request.v1","limit":200,"since":"3"}`,
		`PUT /v1/user-records/mail_rule.v1/r {"kind":"node-sync.user-record-put-request.v1","operationID":"op-1","payload":"eyJ2IjoxfQ"}`,
		`DELETE /v1/user-records/mail_rule.v1/r {"kind":"node-sync.user-record-delete-request.v1","operationID":"op-2"}`,
	}
	for i, r := range s.requests {
		if got := r.Method + " " + r.Path + " " + string(r.Body); got != want[i] {
			t.Errorf("request %d: %s, want %s", i, got, want[i])
		}
	}
	// A record ID that can't name a record is never sent.
	if _, err := transport.Put(ctx, "mail_rule.v1", "a/b", "op-3", []byte(`{}`), wire.UserRecordWriteOptions{}); !errors.Is(err, wire.ErrInvalid) || len(s.requests) != 3 {
		t.Fatalf("err %v, %d sent", err, len(s.requests))
	}
	if !strings.Contains(want[0], wire.UserRecordChangesPath) {
		t.Fatal("path")
	}
}

// A scope and an expected revision go on the wire as user_records_cas.v1 names them; a stale write answers the
// record the Node holds.
func TestSessionTransportSendsScopeAndExpectedRevisionAndReadsAConflict(t *testing.T) {
	page := []byte(`{"kind":"node-sync.user-record-changes-result.v1","more":false,"records":[],"revision":"2"}`)
	conflict := []byte(`{"kind":"node-sync.user-record-conflict.v1","userRecord":{"deleted":false,"payload":"eyJ2IjoyfQ","recordID":"t","recordKind":"template.v1","revision":"8"}}`)
	absent := []byte(`{"kind":"node-sync.user-record-conflict.v1"}`)
	s := &scriptedSession{answers: []nodeclient.Response{{Status: 200, Body: page}, {Status: 409, Body: conflict}, {Status: 409, Body: absent}}}
	transport := SessionTransport{Session: s}
	if _, err := transport.Changes(ctx, wire.UserRecordScopeTenant, 0, 50); err != nil {
		t.Fatal(err)
	}
	seven, five := uint64(7), uint64(5)
	_, err := transport.Put(ctx, "template.v1", "t", "op-1", []byte(`{"v":1}`), wire.UserRecordWriteOptions{Scope: wire.UserRecordScopeTenant, ExpectedRevision: &seven})
	var stale *RevisionConflictError
	if !errors.As(err, &stale) || !errors.Is(err, ErrRevisionConflict) || stale.Current == nil || stale.Current.Revision != 8 || string(stale.Current.Payload) != `{"v":2}` {
		t.Fatalf("put %v", err)
	}
	if refused(err) {
		t.Fatal("a revision conflict reads as a refusal: the sync would drop the change")
	}
	_, err = transport.Delete(ctx, "template.v1", "t", "op-2", wire.UserRecordWriteOptions{ExpectedRevision: &five})
	if !errors.As(err, &stale) || stale.Current != nil {
		t.Fatalf("delete %v", err)
	}
	want := []string{
		`POST /v1/user-records/changes {"kind":"node-sync.user-record-changes-request.v1","limit":50,"scope":"tenant","since":"0"}`,
		`PUT /v1/user-records/template.v1/t {"expectedRevision":"7","kind":"node-sync.user-record-put-request.v1","operationID":"op-1","payload":"eyJ2IjoxfQ","scope":"tenant"}`,
		`DELETE /v1/user-records/template.v1/t {"expectedRevision":"5","kind":"node-sync.user-record-delete-request.v1","operationID":"op-2"}`,
	}
	for i, r := range s.requests {
		if got := r.Method + " " + r.Path + " " + string(r.Body); got != want[i] {
			t.Errorf("request %d: %s, want %s", i, got, want[i])
		}
	}
}
