package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
)

func TestParseOperationsTenantKey(t *testing.T) {
	for _, action := range []string{"rewrap", "rotate"} {
		if got, id, err := parseOperationsTenantKey([]string{action}); err != nil || got != action || id != nil {
			t.Fatalf("%s = %q, %v, %v", action, got, id, err)
		}
		const value = "11111111-2222-4333-8444-555555555555"
		got, id, err := parseOperationsTenantKey([]string{action, "--tenant", value})
		if err != nil || got != action || id == nil || id.String() != value {
			t.Fatalf("%s --tenant = %q, %v, %v", action, got, id, err)
		}
	}
	for _, args := range [][]string{nil, {"retire"}, {"rewrap", "--tenant"}, {"rotate", "--tenant", "nope"}, {"rewrap", "--all"}, {"--tenant", "11111111-2222-4333-8444-555555555555"}} {
		if _, _, err := parseOperationsTenantKey(args); err == nil || err.Error() != operationsTenantKeyUsage {
			t.Fatalf("%v = %v, want the usage", args, err)
		}
	}
}

type fakeRewrapProvider struct {
	tenantkeys.Provider
	rewrapped bool
	err       error
}

func (p fakeRewrapProvider) RewrapTenantKey(context.Context, tenant.ID) (bool, error) {
	return p.rewrapped, p.err
}

// The command reports each outcome in fixed text that names no tenant.
func TestRewrapTenantKeyOutcomes(t *testing.T) {
	id := tenant.ID{0x77}
	for _, tc := range []struct {
		provider tenantkeys.Provider
		want     string
		failure  bool
	}{
		{fakeRewrapProvider{rewrapped: true}, "tenant key rewrapped", false},
		{fakeRewrapProvider{}, "already under the latest", false},
		{fakeRewrapProvider{err: tenantkeys.ErrDestroyed}, "destroyed", true},
		{fakeRewrapProvider{err: tenantkeys.ErrConflict}, "run it again", true},
		{fakeRewrapProvider{err: errors.New("transit 503 for " + id.String())}, "unavailable", true},
		{struct{ tenantkeys.Provider }{}, "requires PLAINPOST_NODE_KEY_PROVIDER=openbao", true},
	} {
		var out bytes.Buffer
		err := rewrapTenantKey(context.Background(), tc.provider, id, &out)
		text := out.String()
		if err != nil {
			text = err.Error()
		}
		if (err != nil) != tc.failure || !strings.Contains(text, tc.want) || strings.Contains(text, id.String()) {
			t.Fatalf("outcome = %q (err %v), want %q failure=%t without the tenant", text, err, tc.want, tc.failure)
		}
	}
}

type fakeRotateProvider struct {
	tenantkeys.Provider
	err error
}

func (p fakeRotateProvider) RotateTenantKey(context.Context, tenant.ID) (tenantkeys.KeyRotation, error) {
	return tenantkeys.KeyRotation{}, p.err
}

func (p fakeRotateProvider) RetirePreviousKey(context.Context, tenant.ID, uint64) (bool, error) {
	return false, p.err
}

// rotate refuses a provider without rotation and maps the provider's
// refusals onto fixed text that names no tenant.
func TestRotateTenantDataKeyRefusals(t *testing.T) {
	id := tenant.ID{0x78}
	for _, tc := range []struct {
		provider tenantkeys.Provider
		want     string
	}{
		{struct{ tenantkeys.Provider }{}, "requires PLAINPOST_NODE_KEY_PROVIDER=openbao"},
		{fakeRotateProvider{err: tenantkeys.ErrDestroyed}, "destroyed"},
		{fakeRotateProvider{err: tenantkeys.ErrNotProvisioned}, "has no key"},
		{fakeRotateProvider{err: tenantkeys.ErrConflict}, "run it again"},
		{fakeRotateProvider{err: errors.New("transit 503 for " + id.String())}, "unavailable"},
	} {
		var out bytes.Buffer
		err := rotateTenantDataKey(context.Background(), tc.provider, nil, id, &out, sleepWithContext)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), id.String()) {
			t.Fatalf("rotate = %v, want %q without the tenant", err, tc.want)
		}
	}
}

type versionedKeys struct {
	tenantkeys.Provider
	key tenantkeys.DataKey
	err error
}

func (k versionedKeys) DataKey(context.Context, tenant.ID) (tenantkeys.DataKey, error) {
	return k.key, k.err
}

// A running tenant's key check reports errTenantKeyRotated once the
// provider's key is newer than the one its secret store was opened under;
// the multi-mode check ends the tenant for it (it restarts on its tenure).
func TestCheckTenantKeyReportsARotation(t *testing.T) {
	id := tenant.NewID()
	t.Cleanup(func() { openedKeyVersions.Delete(id) })
	keys := tenantkeystest.NewEphemeral()
	if err := keys.Create(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := longLivedMasterKeySource(context.Background(), keys, id); err != nil {
		t.Fatal(err)
	}
	if err := checkTenantKey(context.Background(), keys, id); err != nil {
		t.Fatalf("check of the opened key = %v", err)
	}
	openedKeyVersions.Store(id, uint64(7))
	err := checkTenantKey(context.Background(), keys, id)
	if !errors.Is(err, errTenantKeyRotated) || !keyEndsMultiTenant(err) || keyEndsTenant(err) || classifyStartupError(err) != startupErrorKeyRotated {
		t.Fatalf("check after a rotation = %v", err)
	}
	if err := checkTenantKey(context.Background(), versionedKeys{err: tenantkeys.ErrDestroyed}, id); !errors.Is(err, tenantkeys.ErrDestroyed) {
		t.Fatalf("check of a destroyed key = %v", err)
	}
	// A tenant whose store was never opened here is not reported rotated.
	other := tenant.NewID()
	if err := keys.Create(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	if err := checkTenantKey(context.Background(), keys, other); err != nil {
		t.Fatalf("check of an unopened tenant = %v", err)
	}
}
