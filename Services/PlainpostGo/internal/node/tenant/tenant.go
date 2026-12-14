// Package tenant defines the tenant identity, lifecycle, directory contract and
// Host-based resolution used by a tenant-aware Sync Node. It imports nothing
// under internal/; it imports the mail core's host ports, whose account scope a
// tenant context carries. The tenant ID is internal: it must not appear in app
// copy, logs at Info or above, or metric labels.
package tenant

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/google/uuid"
)

// ID is the opaque RFC 4122 UUID identity of a tenant.
type ID uuid.UUID

// NewID returns a fresh random tenant ID.
func NewID() ID { return ID(uuid.New()) }

// IsZero reports whether id is the zero ID.
func (id ID) IsZero() bool { return id == ID(uuid.Nil) }

func (id ID) String() string { return uuid.UUID(id).String() }

// ParseID accepts only a lowercase canonical RFC 4122 UUID spelling.
func ParseID(s string) (ID, error) {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return ID{}, errors.New("tenant ID is not canonical")
	}
	parsed, err := uuid.Parse(s)
	if err != nil {
		return ID{}, errors.New("tenant ID is invalid")
	}
	if parsed.String() != s {
		return ID{}, errors.New("tenant ID is not lowercase canonical")
	}
	return ID(parsed), nil
}

type ctxKey struct{}

// WithID returns a context carrying the tenant id. It also carries the id as
// the mail core's account scope (core/host), which keys the core's
// process-wide session and credential state per tenant.
func WithID(ctx context.Context, id ID) context.Context {
	return host.WithAccountScope(context.WithValue(ctx, ctxKey{}, id), host.AccountScope(id))
}

// IDFrom returns the tenant in ctx. It reports false when absent or zero.
func IDFrom(ctx context.Context) (ID, bool) {
	id, ok := ctx.Value(ctxKey{}).(ID)
	if !ok || id.IsZero() {
		return ID{}, false
	}
	return id, true
}

var (
	ErrNoTenant       = errors.New("tenant: no tenant in context")
	ErrTenantMismatch = errors.New("tenant: context tenant is not this installation's tenant")
)

// Lifecycle is the operational state of a tenant.
type Lifecycle string

const (
	Active    Lifecycle = "active"
	Paused    Lifecycle = "paused"
	Suspended Lifecycle = "suspended"
	Erasing   Lifecycle = "erasing"
)

// Valid reports whether l is a known lifecycle.
func (l Lifecycle) Valid() bool {
	switch l {
	case Active, Paused, Suspended, Erasing:
		return true
	}
	return false
}

// Mode selects single- or multi-tenant operation.
type Mode string

const (
	Single Mode = "single"
	Multi  Mode = "multi"
)

// ParseMode parses a mode; the empty string means Single.
func ParseMode(s string) (Mode, error) {
	switch s {
	case "", string(Single):
		return Single, nil
	case string(Multi):
		return Multi, nil
	}
	return "", errors.New("tenant: unknown mode")
}

// Record is a tenant directory entry.
type Record struct {
	ID        ID
	Origin    string // "" only for the single-mode installation tenant
	Lifecycle Lifecycle
	// Installation marks the single-mode installation tenant.
	Installation bool
	CreatedAt    time.Time
	// PausesAt and ErasesAt are the hosted tenant's scheduled pause and
	// erase, nil when unscheduled.
	PausesAt, ErasesAt *time.Time
	// EraseScheduledAt and EraseScheduleReason are the hosted tenant's
	// erase schedule in force (erase_schedule.v1): set only while one is
	// scheduled, nil and "" otherwise. Unrelated to ErasesAt.
	EraseScheduledAt    *time.Time
	EraseScheduleReason string
}

// Directory resolves tenants. host is already CanonicalOrigin(r.Host);
// implementations do not canonicalize again.
type Directory interface {
	ByHost(ctx context.Context, host string) (Record, bool, error)
	ByID(ctx context.Context, id ID) (Record, bool, error)
}

// CanonicalOrigin turns a Host header value into "https://host:port",
// lowercasing, dropping a trailing root dot and defaulting the port to 443.
func CanonicalOrigin(host string) (string, error) {
	errBad := errors.New("tenant: invalid host")
	if host == "" {
		return "", errBad
	}
	h, port := host, "443"
	if strings.HasPrefix(host, "[") {
		end := strings.Index(host, "]")
		if end < 0 {
			return "", errBad
		}
		h = host[:end+1]
		rest := host[end+1:]
		if rest != "" {
			if rest[0] != ':' {
				return "", errBad
			}
			port = rest[1:]
		}
		addr, err := netip.ParseAddr(h[1 : len(h)-1])
		if err != nil || addr.Zone() != "" {
			return "", errBad
		}
		h = "[" + addr.String() + "]"
	} else {
		if i := strings.LastIndexByte(host, ':'); i >= 0 {
			h, port = host[:i], host[i+1:]
		}
		h = strings.ToLower(strings.TrimSuffix(h, "."))
		if h == "" || len(h) > 253 {
			return "", errBad
		}
		for _, label := range strings.Split(h, ".") {
			if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				return "", errBad
			}
			for i := 0; i < len(label); i++ {
				c := label[i]
				if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
					return "", errBad
				}
			}
		}
	}
	if port == "" || len(port) > 5 {
		return "", errBad
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return "", errBad
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", errBad
	}
	return "https://" + net.JoinHostPort(strings.Trim(h, "[]"), strconv.Itoa(n)), nil
}
