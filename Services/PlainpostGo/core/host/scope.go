package host

import "context"

// AccountScope names the account namespace a call runs in. On the Sync Node it is the tenant (two
// tenants may hold the same account ID); on a device there is one namespace, the zero scope. The core
// keys its process-wide state (session owners, credential write lanes) by it.
type AccountScope [16]byte

// IsZero reports whether s is the zero (unnamed) scope.
func (s AccountScope) IsZero() bool { return s == AccountScope{} }

type accountScopeKey struct{}

// WithAccountScope returns a context carrying scope. The Node's tenant.WithID calls it, so every
// tenant context carries its scope.
func WithAccountScope(ctx context.Context, scope AccountScope) context.Context {
	return context.WithValue(ctx, accountScopeKey{}, scope)
}

// AccountScopeFrom returns the scope in ctx. It reports false when absent or zero; callers then key as
// the zero scope.
func AccountScopeFrom(ctx context.Context) (AccountScope, bool) {
	scope, ok := ctx.Value(accountScopeKey{}).(AccountScope)
	if !ok || scope.IsZero() {
		return AccountScope{}, false
	}
	return scope, true
}

// CalendarScope is the calendar's namespace in a device account's secrets (phase 7 plan, decision 8; P7-e1): a
// Direct account's CalDAV password is kept per calendar connection, apart from the account's mail credentials, so a
// calendar disconnect or a switch to the Node deletes it without touching mail, and mail never reads it. Its value
// is the connection's canonical UUID.
type CalendarScope string

// Valid reports whether s names a connection: a canonical, lowercase UUID.
func (s CalendarScope) Valid() bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
				return false
			}
		}
	}
	return s != "00000000-0000-0000-0000-000000000000"
}
