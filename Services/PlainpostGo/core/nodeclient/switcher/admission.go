package switcher

import (
	"strings"
	"unicode"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// propose is NodeAttachAdmission.propose: the Node-backed source a Direct account switches to, or the first
// check that refused it. source is the stored source (Direct; generation 0 with no row).
func propose(account LocalAccount, source sqlite.AccountMailSource, nodeID string, copy wire.MailAccount) (sqlite.AccountMailSource, error) {
	if source.AccountID != account.ID || source.Kind != "direct" || source.Generation < 0 || source.Generation == 1<<63-1 {
		return sqlite.AccountMailSource{}, RefusalSourceChanged
	}
	if copy.State != wire.MailAccountReady {
		return sqlite.AccountMailSource{}, RefusalNodeAccountNotReady
	}
	if copy.ProviderKind != "gmail" && copy.ProviderKind != "generic" {
		return sqlite.AccountMailSource{}, RefusalProviderKind
	}
	if copy.ProviderIdentity == "" || !sameAddress(copy.ProviderIdentity, account.Email) {
		return sqlite.AccountMailSource{}, RefusalIdentityMismatch
	}
	if problem := mailboxProblem(copy.Assignments, copy.Logical); problem != "" {
		return sqlite.AccountMailSource{}, InvalidMailboxes(problem)
	}
	mode, node := "node", strings.ToLower(nodeID)
	logical, provider := identity.EncodeLogicalMailboxID(copy.Logical), copy.ProviderIdentity
	return sqlite.AccountMailSource{AccountID: account.ID, Kind: "node_backed", Mode: &mode, NodeID: &node,
		LogicalMailboxID: &logical, ProviderIdentity: &provider, Generation: source.Generation + 1}, nil
}

// mailboxProblem is NodeAttachAdmission.mailboxProblem: the first problem with the Node's folder list ("" when
// it can be switched to).
func mailboxProblem(mailboxes []wire.Assignment, owner identity.LogicalMailboxID) MailboxProblem {
	allowed := map[string]bool{"inbox": true, "sent": true, "drafts": true, "trash": true, "junk": true, "archive": true, "all": true, "other": true}
	if len(mailboxes) == 0 || len(mailboxes) > nodesyncv1.SyncPageLimitMaximum {
		return MailboxCount
	}
	for _, mailbox := range mailboxes {
		if mailbox.Logical == nil || *mailbox.Logical != owner {
			return MailboxOwner
		}
	}
	for _, mailbox := range mailboxes {
		if !allowed[mailbox.Role] {
			return MailboxRole
		}
	}
	for _, mailbox := range mailboxes {
		handle := mailbox.MailboxHandle
		if handle == "" || handle != strings.TrimFunc(handle, unicode.IsSpace) || len(handle) > nodesyncv1.SyncIdentifierMaxUTF8Bytes ||
			strings.ContainsRune(handle, 0) {
			return MailboxHandle
		}
	}
	handles := map[string]bool{}
	for _, mailbox := range mailboxes {
		if handles[mailbox.MailboxHandle] {
			return MailboxDuplicateHandle
		}
		handles[mailbox.MailboxHandle] = true
	}
	inboxes, roles := 0, map[string]bool{}
	duplicateRole := false
	for _, mailbox := range mailboxes {
		if mailbox.Role == "other" {
			continue
		}
		if mailbox.Role == "inbox" {
			inboxes++
		}
		if roles[mailbox.Role] {
			duplicateRole = true
		}
		roles[mailbox.Role] = true
	}
	if inboxes != 1 {
		return MailboxInbox
	}
	if duplicateRole {
		return MailboxDuplicateRole
	}
	return ""
}

// matchCopy is NodeAccountSwitch.nodeAccount(for:in:): the one catalog account with the address.
func matchCopy(email string, catalog []wire.MailAccount) (wire.MailAccount, error) {
	address := normalized(email)
	var matches []wire.MailAccount
	for _, candidate := range catalog {
		if normalized(candidate.ProviderIdentity) == address {
			matches = append(matches, candidate)
		}
	}
	switch len(matches) {
	case 0:
		return wire.MailAccount{}, ErrAccountNotOnNode
	case 1:
		return matches[0], nil
	}
	return wire.MailAccount{}, ErrAmbiguousAccount
}

// StableAccountID is the account ID this device gives the Node's mailbox at email: AccountID.stableAccountID(email:
// scope:) in the personal scope (rules.StableAccountID; Protocol/message-identity-v1 account-ids-v2). A device's
// membership of a Node tenant is personal until team tenants exist (team-foundations design).
func StableAccountID(email string) string { return rules.StableAccountID(rules.PersonalScope, email) }
