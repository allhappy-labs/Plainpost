package router

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// mayFallBack (decision 5; Phase 7 interplay 9): an account may fall back to Direct only while this device holds a
// mail-scoped provider grant for it. A Google grant (P7-g0 keeps its granted scopes in the credential) qualifies by
// holding the Gmail mail scope; a missing calendar scope never refuses a mail change. The rule is core/provider's
// GrantHoldsMailScope, the one the token check reads a Google answer by (core/engine/accounts).

// GrantScopes reads the account's stored grant on this device: its provider and granted scopes. found is false
// when the device holds no grant for the account.
type GrantScopes func(ctx context.Context, account string) (providerName string, scopes []string, found bool, err error)

// ScopeGrants answers mayFallBack from the account's stored grant by GrantHoldsMailScope.
type ScopeGrants struct{ Read GrantScopes }

var _ Grants = ScopeGrants{}

func (g ScopeGrants) MayFallBack(ctx context.Context, account string) (bool, error) {
	name, scopes, found, err := g.Read(ctx, account)
	if err != nil || !found {
		return false, err
	}
	return provider.GrantHoldsMailScope(name, scopes), nil
}
