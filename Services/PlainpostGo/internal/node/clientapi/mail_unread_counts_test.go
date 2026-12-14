package clientapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type unreadCountReaderStub struct {
	account identity.AccountID
	rows    []postgres.MailboxUnreadCountRow
	err     error
	calls   int
}

func (stub *unreadCountReaderStub) MailboxUnreadCounts(_ context.Context, account identity.AccountID) ([]postgres.MailboxUnreadCountRow, error) {
	stub.calls++
	stub.account = account
	return stub.rows, stub.err
}

// GET /v1/mail/unread-counts groups the principal's own mailbox counts by
// provider account: a phone that mirrors only recent mail learns the 134
// unread messages of an account it holds 67 of.
func TestMailUnreadCountsRouteGroupsTheAccountsCountsByProviderAccount(t *testing.T) {
	principal := clientAPIHTTPPrincipal(t)
	gmail, purelymail := clientMailbox(t, 81), clientMailbox(t, 82)
	if bytes.Compare(gmail.Bytes(), purelymail.Bytes()) > 0 {
		gmail, purelymail = purelymail, gmail
	}
	stub := &unreadCountReaderStub{rows: []postgres.MailboxUnreadCountRow{
		{LogicalMailbox: gmail, MailboxPath: "INBOX", Inbox: true, Unread: 321},
		{LogicalMailbox: gmail, MailboxPath: "[Gmail]/All Mail", Unread: 540},
		{LogicalMailbox: purelymail, MailboxPath: "Archive", Unread: 0},
		{LogicalMailbox: purelymail, MailboxPath: "INBOX", Inbox: true, Unread: 134},
	}}
	service := &Service{unreadCounts: stub}
	serve := func(method string, body []byte) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, "/v1/mail/unread-counts", bytes.NewReader(body))
		response := httptest.NewRecorder()
		mailModeHTTPHandler(t, service, clientAPIHTTPReady).ServeHTTP(response, request)
		return response
	}

	response := serve(http.MethodGet, nil)
	result, err := DecodeMailUnreadCountsV1(response.Body.Bytes())
	if response.Code != http.StatusOK || err != nil || len(result.Accounts) != 2 {
		t.Fatalf("unread counts = %d %s (%v)", response.Code, response.Body.String(), err)
	}
	if stub.account != principal.AccountID {
		t.Fatalf("read account %v, want the principal's %v", stub.account, principal.AccountID)
	}
	first, second := result.Accounts[0], result.Accounts[1]
	if first.LogicalMailboxID != gmail || len(first.Mailboxes) != 2 || first.Mailboxes[0] != (MailboxUnreadCount{Inbox: true, MailboxPath: "INBOX", Unread: 321}) || first.Mailboxes[1].Unread != 540 {
		t.Fatalf("first account = %#v", first)
	}
	if second.LogicalMailboxID != purelymail || len(second.Mailboxes) != 2 || second.Mailboxes[0].Unread != 0 || second.Mailboxes[1] != (MailboxUnreadCount{Inbox: true, MailboxPath: "INBOX", Unread: 134}) {
		t.Fatalf("second account = %#v", second)
	}

	if response := serve(http.MethodPost, []byte(`{}`)); response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d", response.Code)
	}
	if response := serve(http.MethodGet, []byte(`{}`)); response.Code != http.StatusBadRequest {
		t.Fatalf("GET with a body = %d", response.Code)
	}
	stub.err = errors.New("database down")
	if response := serve(http.MethodGet, nil); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed read = %d %s", response.Code, response.Body.String())
	}
}

// GET /v1/mail/unread-counts/conversations is the same family with each inbox's
// unread conversations (the scroll-past-window design, decision 5); the plain
// route never carries them, so an older app's strict reader is never sent them.
func TestMailUnreadConversationsRouteCarriesTheInboxsConversations(t *testing.T) {
	logical := clientMailbox(t, 84)
	stub := &unreadCountReaderStub{rows: []postgres.MailboxUnreadCountRow{
		{LogicalMailbox: logical, MailboxPath: "Archive", Unread: 4, UnreadConversations: 2},
		{LogicalMailbox: logical, MailboxPath: "INBOX", Inbox: true, Unread: 374, UnreadConversations: 321},
	}}
	service := &Service{unreadCounts: stub}
	serve := func(path string) MailUnreadCounts {
		response := httptest.NewRecorder()
		mailModeHTTPHandler(t, service, clientAPIHTTPReady).ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		result, err := DecodeMailUnreadCountsV1(response.Body.Bytes())
		if response.Code != http.StatusOK || err != nil || len(result.Accounts) != 1 || len(result.Accounts[0].Mailboxes) != 2 {
			t.Fatalf("%s = %d %s (%v)", path, response.Code, response.Body.String(), err)
		}
		return result
	}
	withConversations := serve("/v1/mail/unread-counts/conversations").Accounts[0].Mailboxes
	if withConversations[0].UnreadConversations != nil || withConversations[1].UnreadConversations == nil || *withConversations[1].UnreadConversations != 321 {
		t.Fatalf("conversations route = %+v; want only the Inbox's 321", withConversations)
	}
	for _, mailbox := range serve("/v1/mail/unread-counts").Accounts[0].Mailboxes {
		if mailbox.UnreadConversations != nil {
			t.Fatalf("plain route carries %s's conversations", mailbox.MailboxPath)
		}
	}
	// The family refuses conversations on a folder, or more conversations than messages.
	three, four := uint64(3), uint64(4)
	for _, mailbox := range []MailboxUnreadCount{
		{MailboxPath: "Archive", Unread: 4, UnreadConversations: &three},
		{Inbox: true, MailboxPath: "INBOX", Unread: 3, UnreadConversations: &four},
	} {
		if _, err := EncodeMailUnreadCountsV1(MailUnreadCounts{Accounts: []AccountUnreadCounts{{LogicalMailboxID: logical, Mailboxes: []MailboxUnreadCount{mailbox}}}}); err == nil {
			t.Fatalf("encoded %+v", mailbox)
		}
	}
}

// A service without the reader answers unavailable, and a Node service that
// does not implement the capability at all keeps the route unavailable too.
func TestMailUnreadCountsRouteIsUnavailableWithoutAReader(t *testing.T) {
	response := httptest.NewRecorder()
	mailModeHTTPHandler(t, &Service{}, clientAPIHTTPReady).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/mail/unread-counts", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("no reader = %d %s", response.Code, response.Body.String())
	}
}

// An account with more mailboxes than the family carries lists only its inbox
// and the mailboxes with unread mail; a path the family cannot carry is left
// out.
func TestMailUnreadCountsBoundsAnAccountsMailboxes(t *testing.T) {
	principal := clientAPIHTTPPrincipal(t)
	logical := clientMailbox(t, 83)
	rows := []postgres.MailboxUnreadCountRow{{LogicalMailbox: logical, MailboxPath: "INBOX", Inbox: true}, {LogicalMailbox: logical, MailboxPath: "bad\x00path", Unread: 4}}
	for index := 0; index < maxUnreadCountMailboxes; index++ {
		unread := uint64(0)
		if index == 7 {
			unread = 3
		}
		rows = append(rows, postgres.MailboxUnreadCountRow{LogicalMailbox: logical, MailboxPath: "Label " + strings.Repeat("x", 4) + string(rune('a'+index%26)) + string(rune('a'+index/26%26)) + string(rune('a'+index/676)), Unread: unread})
	}
	// Rows arrive sorted by path bytes from the repository.
	sortUnreadRows(rows)
	result, err := (&Service{unreadCounts: &unreadCountReaderStub{rows: rows}}).MailUnreadCounts(context.Background(), principal)
	if err != nil || len(result.Accounts) != 1 || len(result.Accounts[0].Mailboxes) != 2 {
		t.Fatalf("bounded counts = %#v, %v", result, err)
	}
	for _, mailbox := range result.Accounts[0].Mailboxes {
		if !(mailbox.Inbox || mailbox.Unread == 3) {
			t.Fatalf("kept %#v", mailbox)
		}
	}
}

func sortUnreadRows(rows []postgres.MailboxUnreadCountRow) {
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0 && rows[j].MailboxPath < rows[j-1].MailboxPath; j-- {
			rows[j], rows[j-1] = rows[j-1], rows[j]
		}
	}
}
