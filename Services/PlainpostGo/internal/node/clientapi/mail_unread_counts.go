package clientapi

import (
	"bytes"
	"context"
	"log/slog"
	"math"
	"net/http"
	"strconv"

	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// MailUnreadCountsCapability is the /v1/capabilities feature a Node lists when
// it answers GET /v1/mail/unread-counts.
const MailUnreadCountsCapability = "mail_unread_counts.v1"

// MailUnreadConversationsCapability is the /v1/capabilities feature a Node
// lists when it answers GET /v1/mail/unread-counts/conversations: the same
// family, each inbox carrying unreadConversations (the scroll-past-window
// design, decision 5). A reader that doesn't ask never sees the member, so an
// older app's strict reader is never sent it.
const MailUnreadConversationsCapability = "mail_unread_conversations.v1"

const (
	mailUnreadCountsPath             = "/v1/mail/unread-counts"
	mailUnreadConversationCountsPath = "/v1/mail/unread-counts/conversations"
	mailUnreadCountsKind             = "node-sync.mail-unread-counts.v1"

	maxUnreadCountAccounts  = nodesyncv1.PlatformMailUnreadCountsAccountsMaxItems
	maxUnreadCountMailboxes = nodesyncv1.PlatformAccountUnreadCountsMailboxesMaxItems
)

// MailboxUnreadCount is one active provider mailbox's unread message count.
// MailboxPath is the provider mailbox ID exactly as mirror coordinates carry
// it, so a device keys it like the mail it mirrors. UnreadConversations is the
// inbox's unread conversations (distinct conversation keys among its unread
// messages, a message without one counting alone), at most Unread: only an
// inbox carries it, and only on the conversations route.
type MailboxUnreadCount struct {
	Inbox               bool
	MailboxPath         string
	Unread              uint64
	UnreadConversations *uint64
}

// AccountUnreadCounts is one provider account's mailboxes, sorted by mailbox
// path bytes, at most one of them the inbox.
type AccountUnreadCounts struct {
	LogicalMailboxID identity.LogicalMailboxID
	Mailboxes        []MailboxUnreadCount
}

// MailUnreadCounts is node-sync.mail-unread-counts.v1: the server's unread
// count of every provider account of the authenticated Plainpost account,
// sorted by logical mailbox bytes. It is the count the app badge is the inbox
// sum of, so a device that mirrors only recent mail can still show the true
// number.
type MailUnreadCounts struct {
	Accounts []AccountUnreadCounts
}

// MailUnreadCountsService is an optional HTTPService capability.
type MailUnreadCountsService interface {
	MailUnreadCounts(context.Context, sessionauth.Principal) (MailUnreadCounts, error)
}

// mailUnreadCountReader reads the per-mailbox counts; *postgres.Repository
// implements it.
type mailUnreadCountReader interface {
	MailboxUnreadCounts(context.Context, identity.AccountID) ([]postgres.MailboxUnreadCountRow, error)
}

type mailboxUnreadCountWire struct {
	Inbox               bool    `json:"inbox"`
	MailboxPath         string  `json:"mailboxPath"`
	Unread              string  `json:"unread"`
	UnreadConversations *string `json:"unreadConversations,omitempty"`
}

type accountUnreadCountsWire struct {
	LogicalMailboxID string                   `json:"logicalMailboxID"`
	Mailboxes        []mailboxUnreadCountWire `json:"mailboxes"`
}

type mailUnreadCountsWire struct {
	Accounts []accountUnreadCountsWire `json:"accounts"`
	Kind     string                    `json:"kind"`
}

func (value MailUnreadCounts) validate() error {
	if len(value.Accounts) > maxUnreadCountAccounts {
		return invalid("mail unread counts")
	}
	for index, account := range value.Accounts {
		if account.LogicalMailboxID == (identity.LogicalMailboxID{}) || len(account.Mailboxes) > maxUnreadCountMailboxes {
			return invalid("mail unread counts account")
		}
		if index > 0 && bytes.Compare(value.Accounts[index-1].LogicalMailboxID.Bytes(), account.LogicalMailboxID.Bytes()) >= 0 {
			return invalid("mail unread counts account order")
		}
		inboxes := 0
		for position, mailbox := range account.Mailboxes {
			if !validIdentifier(mailbox.MailboxPath) || mailbox.Unread > math.MaxInt64 {
				return invalid("mailbox unread count")
			}
			if conversations := mailbox.UnreadConversations; conversations != nil && (!mailbox.Inbox || *conversations > mailbox.Unread) {
				return invalid("mailbox unread conversations")
			}
			if position > 0 && account.Mailboxes[position-1].MailboxPath >= mailbox.MailboxPath {
				return invalid("mailbox unread count order")
			}
			if mailbox.Inbox {
				inboxes++
			}
		}
		if inboxes > 1 {
			return invalid("mailbox unread count inbox")
		}
	}
	return nil
}

func EncodeMailUnreadCountsV1(value MailUnreadCounts) ([]byte, error) {
	if err := value.validate(); err != nil {
		return nil, err
	}
	wire := mailUnreadCountsWire{Accounts: make([]accountUnreadCountsWire, len(value.Accounts)), Kind: mailUnreadCountsKind}
	for index, account := range value.Accounts {
		logical, err := encodeLogicalMailboxIDV1(account.LogicalMailboxID)
		if err != nil {
			return nil, err
		}
		mailboxes := make([]mailboxUnreadCountWire, len(account.Mailboxes))
		for position, mailbox := range account.Mailboxes {
			mailboxes[position] = mailboxUnreadCountWire{Inbox: mailbox.Inbox, MailboxPath: mailbox.MailboxPath, Unread: strconv.FormatUint(mailbox.Unread, 10)}
			if conversations := mailbox.UnreadConversations; conversations != nil {
				text := strconv.FormatUint(*conversations, 10)
				mailboxes[position].UnreadConversations = &text
			}
		}
		wire.Accounts[index] = accountUnreadCountsWire{LogicalMailboxID: logical, Mailboxes: mailboxes}
	}
	return encodePlatformFamily(mailUnreadCountsKind, wire)
}

func DecodeMailUnreadCountsV1(raw []byte) (MailUnreadCounts, error) {
	var wire mailUnreadCountsWire
	if err := decodePlatformFamily(raw, mailUnreadCountsKind, &wire); err != nil || wire.Kind != mailUnreadCountsKind {
		return MailUnreadCounts{}, invalid("mail unread counts")
	}
	value := MailUnreadCounts{Accounts: make([]AccountUnreadCounts, len(wire.Accounts))}
	for index, account := range wire.Accounts {
		logical, err := DecodeLogicalMailboxIDV1(account.LogicalMailboxID)
		if err != nil {
			return MailUnreadCounts{}, err
		}
		mailboxes := make([]MailboxUnreadCount, len(account.Mailboxes))
		for position, mailbox := range account.Mailboxes {
			if !validDecimal(mailbox.Unread, true) {
				return MailUnreadCounts{}, invalid("mailbox unread count")
			}
			unread, _ := strconv.ParseUint(mailbox.Unread, 10, 64)
			mailboxes[position] = MailboxUnreadCount{Inbox: mailbox.Inbox, MailboxPath: mailbox.MailboxPath, Unread: unread}
			if text := mailbox.UnreadConversations; text != nil {
				if !validDecimal(*text, true) {
					return MailUnreadCounts{}, invalid("mailbox unread conversations")
				}
				conversations, _ := strconv.ParseUint(*text, 10, 64)
				mailboxes[position].UnreadConversations = &conversations
			}
		}
		value.Accounts[index] = AccountUnreadCounts{LogicalMailboxID: logical, Mailboxes: mailboxes}
	}
	return value, value.validate()
}

// MailUnreadCounts reports the unread count of every active provider mailbox
// of the principal's own Plainpost account, each inbox with its unread
// conversations, the count the push badge sums (GET /v1/mail/unread-counts
// leaves those out: withoutConversations). A mailbox path the family cannot carry is left out (the device keeps
// its own count for it); an account with more mailboxes than the family
// holds lists only its inbox and the mailboxes with unread mail.
func (service *Service) MailUnreadCounts(ctx context.Context, principal sessionauth.Principal) (MailUnreadCounts, error) {
	if err := validatePrincipal(principal); err != nil {
		return MailUnreadCounts{}, err
	}
	if service == nil || service.unreadCounts == nil {
		return MailUnreadCounts{}, serviceProblem(ProblemUnavailable)
	}
	rows, err := service.unreadCounts.MailboxUnreadCounts(ctx, principal.AccountID)
	if err != nil {
		return MailUnreadCounts{}, serviceProblem(ProblemUnavailable)
	}
	result := MailUnreadCounts{Accounts: []AccountUnreadCounts{}}
	for _, row := range rows {
		if !validIdentifier(row.MailboxPath) || row.Unread > math.MaxInt64 {
			continue
		}
		last := len(result.Accounts) - 1
		if last < 0 || result.Accounts[last].LogicalMailboxID != row.LogicalMailbox {
			result.Accounts = append(result.Accounts, AccountUnreadCounts{LogicalMailboxID: row.LogicalMailbox, Mailboxes: []MailboxUnreadCount{}})
			last++
		}
		mailbox := MailboxUnreadCount{Inbox: row.Inbox, MailboxPath: row.MailboxPath, Unread: row.Unread}
		if row.Inbox {
			conversations := min(row.UnreadConversations, row.Unread)
			mailbox.UnreadConversations = &conversations
		}
		result.Accounts[last].Mailboxes = append(result.Accounts[last].Mailboxes, mailbox)
	}
	for index, account := range result.Accounts {
		if len(account.Mailboxes) <= maxUnreadCountMailboxes {
			continue
		}
		kept := make([]MailboxUnreadCount, 0, maxUnreadCountMailboxes)
		for _, mailbox := range account.Mailboxes {
			if mailbox.Inbox || mailbox.Unread > 0 {
				kept = append(kept, mailbox)
			}
		}
		result.Accounts[index].Mailboxes = kept
	}
	if err := result.validate(); err != nil {
		return MailUnreadCounts{}, serviceProblem(ProblemConflict)
	}
	if encoded, err := EncodeMailUnreadCountsV1(result); err != nil || len(encoded) > maxCanonicalFamilyBytes {
		return MailUnreadCounts{}, serviceProblem(ProblemConflict)
	}
	return result, nil
}

var _ MailUnreadCountsService = (*Service)(nil)

// withoutConversations is value as GET /v1/mail/unread-counts serves it: no
// mailbox carries unreadConversations, which an older app's reader refuses.
func withoutConversations(value MailUnreadCounts) MailUnreadCounts {
	accounts := make([]AccountUnreadCounts, len(value.Accounts))
	for index, account := range value.Accounts {
		mailboxes := make([]MailboxUnreadCount, len(account.Mailboxes))
		for position, mailbox := range account.Mailboxes {
			mailbox.UnreadConversations = nil
			mailboxes[position] = mailbox
		}
		accounts[index] = AccountUnreadCounts{LogicalMailboxID: account.LogicalMailboxID, Mailboxes: mailboxes}
	}
	return MailUnreadCounts{Accounts: accounts}
}

// serveMailUnreadCountsHTTP is GET /v1/mail/unread-counts, and with
// conversations GET /v1/mail/unread-counts/conversations (each inbox's
// unreadConversations too). Like the other frequent mail reads, only a
// failure is logged, in fixed vocabulary.
func serveMailUnreadCountsHTTP(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, principal sessionauth.Principal, conversations bool) {
	if !requireHTTPMethod(writer, request, http.MethodGet) || !requireEmptyHTTPBody(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
		return
	}
	service, ok := dependencies.Service.(MailUnreadCountsService)
	if !ok {
		writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
		return
	}
	result, err := service.MailUnreadCounts(request.Context(), principal)
	if err != nil {
		slog.Warn("sync node mail unread counts route", "route", "mail_unread_counts", "outcome", "failed", "category", string(ProblemCategory(err)))
	} else if !conversations {
		result = withoutConversations(result)
	}
	writeHTTPJSONResult(writer, result, err, EncodeMailUnreadCountsV1)
}
