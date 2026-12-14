package mirror

import (
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// cannedSession answers every request with one response, as a newer Node would.
type cannedSession struct {
	nodeclient.Session
	response nodeclient.Response
	requests []nodeclient.Request
	epochs   map[identity.LogicalMailboxID]uint64
}

func (s *cannedSession) Send(_ context.Context, request nodeclient.Request) (nodeclient.Response, error) {
	s.requests = append(s.requests, request)
	return s.response, nil
}

func (s *cannedSession) SetAuthorityEpoch(logical identity.LogicalMailboxID, epoch uint64) {
	if s.epochs == nil {
		s.epochs = map[identity.LogicalMailboxID]uint64{}
	}
	s.epochs[logical] = epoch
}

func canned(status int, body string) *cannedSession {
	return &cannedSession{response: nodeclient.Response{Status: status, Body: []byte(body)}}
}

// errors.md "Forward-compatible reading": a newer Node's account list is read, an account in a state this device
// doesn't know reads as unknown for that account only, and the listed epochs still reach the session.
func TestANewerNodesAccountListIsReadForwardCompatibly(t *testing.T) {
	session := canned(200, `{"accounts":[`+
		`{"assignments":[{"authorityEpoch":"3","displayName":"Inbox","logicalMailboxID":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc","mailboxHandle":"handle-inbox","role":"inbox","unread":"4"}],"logicalMailboxID":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc","primary":true,"providerIdentity":"ada@example.test","providerKind":"gmail","state":"ready","syncDetail":{"progress":"40"}},`+
		`{"assignments":[],"logicalMailboxID":"CAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAg","primary":false,"providerIdentity":"grace@example.test","providerKind":"generic","reason":"provider_on_fire","state":"importing"}`+
		`],"kind":"node-sync.mail-accounts-result.v1","primaryState":"available","tenant":"t"}`)
	result, err := NewClient(session).MailAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Accounts) != 2 || result.Accounts[0].State != mailmode.MailAccountReady ||
		result.Accounts[1].State != mailmode.MailAccountUnknown || result.Accounts[1].Reason != mailmode.ReasonUnknown {
		t.Fatalf("accounts %#v", result.Accounts)
	}
	if len(session.epochs) != 1 {
		t.Fatalf("epochs %v, want the listed one", session.epochs)
	}
}

func TestANewerNodesCapabilitiesAreReadForwardCompatibly(t *testing.T) {
	session := canned(200, `{"features":["mail_deltas_wait.v1"],"kind":"node-sync.capabilities.v1","limits":{"wait":"25000"}}`)
	supported, err := NewClient(session).SupportsMailDeltasWait(context.Background())
	if err != nil || !supported {
		t.Fatalf("supports wait = %v, %v", supported, err)
	}
}

// A problem category this device doesn't know is mapped by status code; its unknown reason reads as unknown.
func TestAnUnknownProblemCategoryIsMappedByStatusCode(t *testing.T) {
	for _, test := range []struct {
		status   int
		body     string
		kind     ErrorKind
		category string
		reason   string
		requests int
	}{
		{401, `{"category":"rate_limited","detail":{"retryAfter":"5"},"kind":"node-sync.problem.v1"}`, ErrorProblem, ProblemUnauthorized, "", 1},
		{409, `{"category":"rate_limited","kind":"node-sync.problem.v1"}`, ErrorConflict, "", "", 1},
		{429, `{"category":"rate_limited","kind":"node-sync.problem.v1","reason":"provider_rate_limited"}`, ErrorProblem, ProblemUnknown, "provider_rate_limited", 1},
		{400, `{"category":"invalid_request","kind":"node-sync.problem.v1","reason":"provider_on_fire"}`, ErrorProblem, ProblemInvalidRequest, "unknown", 1},
	} {
		session := canned(test.status, test.body)
		_, err := NewClient(session).MailAccounts(context.Background())
		var got *ClientError
		if !errors.As(err, &got) || got.Kind != test.kind || got.Category != test.category || got.Reason != test.reason {
			t.Fatalf("%d %s: error %#v, want %s/%s/%s", test.status, test.body, err, test.kind, test.category, test.reason)
		}
		if len(session.requests) != test.requests {
			t.Fatalf("%d: %d requests", test.status, len(session.requests))
		}
	}
}

// A held read answered 200 with a page this device can't read fails the read; long-polling stays on.
func TestAMalformedLongPollPageFailsTheReadAndKeepsLongPolling(t *testing.T) {
	session := canned(200, `{"changes":[],"kind":"node-sync.mail-delta-page.v1","nextCursor":"c","revision":"1","waitingAccounts":[],"zz":1}`)
	client := NewClient(session)
	client.features.Store(&[]string{mailmode.MailDeltasWaitCapability}) // a capability read listed the wait
	_, err := client.MailDeltasWaiting(context.Background(), "cursor", 10, 5000)
	if !IsKind(err, ErrorInvalidResponse) {
		t.Fatalf("error %v, want invalidResponse", err)
	}
	if client.WaitRefused() || len(session.requests) != 1 {
		t.Fatalf("wait refused %v after %d requests; want one request and long-polling kept", client.WaitRefused(), len(session.requests))
	}
}

// MR-7: no failed held read turns long-polling off, a refusal of the wait field included: whether the Node holds
// delta reads is its capability read's (mail_deltas_wait.v1, the version handshake), so a reverse proxy's 408 or 429
// on a held read is a failed poll and the next one waits again.
func TestAFailedHeldReadKeepsLongPolling(t *testing.T) {
	for _, test := range []struct {
		status int
		body   string
	}{
		{400, ``},
		{400, `{"category":"invalid_request","kind":"node-sync.problem.v1"}`},
		{408, `<html>Request Timeout</html>`},
		{413, ``},
		{429, `Too Many Requests`},
	} {
		session := canned(test.status, test.body)
		client := NewClient(session)
		client.features.Store(&[]string{mailmode.MailDeltasWaitCapability})
		if _, err := client.MailDeltasWaiting(context.Background(), "cursor", 10, 5000); err == nil {
			t.Fatalf("%d %q: the failed held read succeeded", test.status, test.body)
		}
		if client.WaitRefused() || len(session.requests) != 1 {
			t.Fatalf("%d %q: long-polling refused = %v after %d requests, want kept after one",
				test.status, test.body, client.WaitRefused(), len(session.requests))
		}
	}
}
