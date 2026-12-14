package wire

import (
	"context"
	"fmt"
	"strconv"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The account catalog (GET /v1/mail/accounts) has one decoder: wire/mailmode's forward-compatible
// ReadMailAccountsResultV1. This file turns its accounts into the client's MailAccount (the encoder's ownership and
// epoch checks, the router's stale-epoch check, the switcher's admission and planning all read this one type).

// MailAccountState is a catalog account's state (mailmode's): a state this client doesn't know reads as
// MailAccountUnknown for that account only.
type MailAccountState = mailmode.MailAccountState

const (
	MailAccountReady                  = mailmode.MailAccountReady
	MailAccountDegraded               = mailmode.MailAccountDegraded
	MailAccountAuthenticationRequired = mailmode.MailAccountAuthenticationRequired
	MailAccountUnknown                = mailmode.MailAccountUnknown
)

// MailAccount is one /v1/mail/accounts entry (Swift NodeMailAccount).
type MailAccount struct {
	Logical          identity.LogicalMailboxID
	Primary          bool
	ProviderIdentity string
	// ProviderKind is gmail or generic.
	ProviderKind string
	State        MailAccountState
	// Reason says why a degraded or authentication_required account isn't ready ("" when absent, "unknown" when
	// this client doesn't know it).
	Reason      string
	Assignments []Assignment
}

// AuthorityEpoch is the highest authority epoch the account's own folders carry (0: none sent).
func (a MailAccount) AuthorityEpoch() uint64 {
	var epoch uint64
	for _, assignment := range a.Assignments {
		if assignment.Logical != nil && *assignment.Logical == a.Logical {
			epoch = max(epoch, assignment.AuthorityEpoch)
		}
	}
	return epoch
}

// DecodeMailAccounts reads GET /v1/mail/accounts' answer through mailmode.ReadMailAccountsResultV1: members a newer
// Node adds are set aside, an account state or reason this client doesn't know reads as unknown for that account
// only, anything else the reader refuses is ErrInvalid.
func DecodeMailAccounts(raw []byte) ([]MailAccount, error) {
	catalog, err := DecodeMailCatalog(raw)
	return catalog.Accounts, err
}

// MailCatalog is GET /v1/mail/accounts' whole answer: the accounts it describes, and the ones it only names.
type MailCatalog struct {
	Accounts []MailAccount
	// Removed: accounts removed from the Node. Only this lets a device let go of its copy of an account.
	Removed []identity.LogicalMailboxID
	// Unavailable: accounts the Node holds but does not describe (or serve) now. A device keeps its copy.
	Unavailable []identity.LogicalMailboxID
}

// DecodeMailCatalog is DecodeMailAccounts with the accounts the answer names without describing. A Node before
// those members names none: an account it leaves out is then simply unknown to the answer.
func DecodeMailCatalog(raw []byte) (MailCatalog, error) {
	result, err := mailmode.ReadMailAccountsResultV1(raw)
	if err != nil {
		return MailCatalog{}, fmt.Errorf("%w: mail accounts result: %v", ErrInvalid, err)
	}
	accounts, err := describedMailAccounts(result)
	if err != nil {
		return MailCatalog{}, err
	}
	return MailCatalog{Accounts: accounts, Removed: result.Removed, Unavailable: result.Unavailable}, nil
}

func describedMailAccounts(result mailmode.MailAccountsResult) ([]MailAccount, error) {
	accounts := make([]MailAccount, 0, len(result.Accounts))
	for _, item := range result.Accounts {
		account := MailAccount{Logical: item.LogicalMailboxID, Primary: item.Primary, ProviderIdentity: item.ProviderIdentity,
			ProviderKind: item.ProviderKind, State: item.State, Reason: string(item.Reason),
			Assignments: make([]Assignment, 0, len(item.Assignments))}
		for _, mailbox := range item.Assignments {
			assignment := Assignment{DisplayName: mailbox.DisplayName, Logical: mailbox.LogicalMailboxID,
				MailboxHandle: mailbox.MailboxHandle, Role: mailbox.Role}
			if mailbox.AuthorityEpoch != "" {
				epoch, err := strconv.ParseUint(mailbox.AuthorityEpoch, 10, 64)
				if err != nil {
					return nil, invalid("mailbox authority epoch")
				}
				assignment.AuthorityEpoch = epoch
			}
			account.Assignments = append(account.Assignments, assignment)
		}
		accounts = append(accounts, account)
	}
	return accounts, nil
}

// ReadMailAccounts is GET /v1/mail/accounts (NodeSyncClient.mailAccounts): every provider account of the
// session's Node account, decoded by DecodeMailAccounts. It installs each listed assignment's authority epoch on
// the session. A Node before mail mode answers 404: a *ResponseError of Kind notFound (the encoder then reads the
// legacy assignments, ReadMailboxAssignments); an answer the reader refuses is a *ResponseError of Kind
// invalidResponse. It makes exactly one request (no retry: the lane owns that).
func ReadMailAccounts(ctx context.Context, session Session) ([]MailAccount, error) {
	response, err := get(ctx, session, "/v1/mail/accounts")
	if err != nil {
		return nil, err
	}
	accounts, err := DecodeMailAccounts(response.Body)
	if err != nil {
		return nil, invalidResponse(response)
	}
	for _, account := range accounts {
		installEpochs(session, account.Assignments)
	}
	return accounts, nil
}
