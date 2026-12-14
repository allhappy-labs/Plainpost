package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantadmin"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
)

// adminCreated is a 201 tenant-created answer.
type adminCreated struct {
	Bootstrap struct {
		Capability       string `json:"capability"`
		CapabilityID     string `json:"capabilityID"`
		CanonicalOrigin  string `json:"canonicalOrigin"`
		Kind             string `json:"kind"`
		NodeDeviceID     string `json:"nodeDeviceID"`
		Purpose          string `json:"purpose"`
		SigningKeyDigest string `json:"signingKeyDigest"`
	} `json:"bootstrap"`
	Kind   string `json:"kind"`
	Tenant struct {
		ID              string `json:"id"`
		GenesisComplete bool   `json:"genesisComplete"`
	} `json:"tenant"`
}

func adminRequest(t *testing.T, handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(method, path, strings.NewReader(body)))
	return recorder
}

func adminCreate(t *testing.T, handler http.Handler, origin string) (adminCreated, tenant.ID, enrollment.BootstrapCredential) {
	t.Helper()
	response := adminRequest(t, handler, http.MethodPost, "/admin/v1/tenants", `{"kind":"node-admin.tenant-create.v1","origin":"`+origin+`"}`)
	if response.Code != http.StatusCreated {
		t.Fatalf("admin create = %d %s", response.Code, response.Body)
	}
	var created adminCreated
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	id, err := tenant.ParseID(created.Tenant.ID)
	if err != nil {
		t.Fatal(err)
	}
	var credential enrollment.BootstrapCredential
	capabilityID, idErr := base64.RawURLEncoding.DecodeString(created.Bootstrap.CapabilityID)
	capability, capabilityErr := base64.RawURLEncoding.DecodeString(created.Bootstrap.Capability)
	if idErr != nil || capabilityErr != nil || len(capabilityID) != 16 || len(capability) != 32 {
		t.Fatalf("bootstrap capability = %q.%q", created.Bootstrap.CapabilityID, created.Bootstrap.Capability)
	}
	copy(credential.CapabilityID[:], capabilityID)
	copy(credential.Capability[:], capability)
	if created.Bootstrap.CanonicalOrigin != origin || created.Bootstrap.Purpose != "genesis" || created.Bootstrap.Kind != "sync-node.bootstrap-profile.v3" {
		t.Fatalf("bootstrap = %+v", created.Bootstrap)
	}
	return created, id, credential
}

// tenantIdentity reads the tenant's installation identity, as only a test
// may: the device signs its genesis with the Node's presentation.
func (f *multiTenantLive) tenantIdentity(t *testing.T, id tenant.ID) enrollment.Identity {
	t.Helper()
	ctx := tenant.WithID(context.Background(), id)
	store, err := keyedSecretStoreFactory(f.runtime, f.keys)(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	installation, err := enrollment.NewPostgresInstallationStateStore(store)
	if err != nil {
		t.Fatal(err)
	}
	state, err := installation.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return state.Identity
}

// presentAndGenesis runs the device side through process: the bootstrap
// presentation must show the bootstrap's Node, then genesis succeeds.
func presentAndGenesis(t *testing.T, f *multiTenantLive, process *multiTenantProcessLive, created adminCreated, id tenant.ID, credential enrollment.BootstrapCredential, host string) {
	t.Helper()
	var response *http.Response
	waitForTenant(t, 60*time.Second, "the bootstrap presentation", func() bool {
		response = process.post(t, host, "/v1/bootstrap/enrollment-presentation", credential, nil)
		if response.StatusCode == http.StatusOK {
			return true
		}
		_ = response.Body.Close()
		return false
	})
	var presentation struct {
		CanonicalOrigin  string `json:"canonicalOrigin"`
		NodeDeviceID     string `json:"nodeDeviceID"`
		SigningPublicKey string `json:"signingPublicKey"`
	}
	if err := json.NewDecoder(response.Body).Decode(&presentation); err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	signing, err := base64.RawURLEncoding.DecodeString(presentation.SigningPublicKey)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(signing)
	if presentation.NodeDeviceID != created.Bootstrap.NodeDeviceID || base64.RawURLEncoding.EncodeToString(digest[:]) != created.Bootstrap.SigningKeyDigest || presentation.CanonicalOrigin != created.Bootstrap.CanonicalOrigin {
		t.Fatalf("presentation %+v does not match the bootstrap %+v", presentation, created.Bootstrap)
	}
	body, _ := nodeAccountGenesisBodyFor(t, f.tenantIdentity(t, id), credential.CapabilityID, created.Bootstrap.CanonicalOrigin)
	waitForTenant(t, 60*time.Second, "the genesis", func() bool {
		response = process.post(t, host, "/v1/bootstrap/genesis", credential, body)
		if response.StatusCode == http.StatusOK {
			return true
		}
		_ = response.Body.Close()
		return response.StatusCode != http.StatusNotFound && response.StatusCode != http.StatusServiceUnavailable
	})
	result, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("genesis = %d %s", response.StatusCode, result)
	}
}

func assertGenesisComplete(t *testing.T, handler http.Handler, id tenant.ID) {
	t.Helper()
	response := adminRequest(t, handler, http.MethodGet, "/admin/v1/tenants/"+id.String(), "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"genesisComplete":true`) || !strings.Contains(response.Body.String(), `"lifecycle":"active"`) {
		t.Fatalf("admin GET after genesis = %d %s", response.Code, response.Body)
	}
}

// The admin API's create hands back a working genesis bootstrap: a device
// presents it to the tenant's origin on a running multi process, sees the
// bootstrap's Node, and its genesis succeeds.
func TestLiveAdminCreateReturnsAWorkingGenesisBootstrap(t *testing.T) {
	f := newMultiTenantLive(t)
	process := f.startProcess(t, f.config(t), nil)
	process.waitReady(t)
	const host = "abcdefghijklmnop.eu.sync.plainpost.dev:443"
	origin := "https://" + host
	// This process has a cached miss for the origin before the create.
	miss := process.post(t, host, "/v1/bootstrap/enrollment-presentation", enrollment.BootstrapCredential{}, nil)
	_ = miss.Body.Close()
	if miss.StatusCode != http.StatusNotFound {
		t.Fatalf("presentation before create = %d, want 404", miss.StatusCode)
	}
	handler := tenantadmin.NewHandler(tenantAdminDependencies(process.process))
	created, id, credential := adminCreate(t, handler, origin)
	if created.Tenant.GenesisComplete {
		t.Fatal("a new tenant reports genesis complete")
	}
	// The create dropped the cached miss: the process resolves the origin.
	if _, found, err := process.process.directory.ByHost(context.Background(), origin); err != nil || !found {
		t.Fatalf("process directory ByHost after create = %t, %v", found, err)
	}
	presentAndGenesis(t, f, process, created, id, credential, host)
	assertGenesisComplete(t, handler, id)
}

// notProvisionedKeys refuses a tenant's data key until its Create, as
// OpenBao does (ErrNotProvisioned), and lets a test hold Create.
type notProvisionedKeys struct {
	tenantkeys.Provider
	mu           sync.Mutex
	provisioned  map[tenant.ID]bool
	beforeCreate func(id tenant.ID)
}

func (k *notProvisionedKeys) Create(ctx context.Context, id tenant.ID) error {
	k.mu.Lock()
	hold := k.beforeCreate
	k.mu.Unlock()
	if hold != nil {
		hold(id)
	}
	if err := k.Provider.Create(ctx, id); err != nil {
		return err
	}
	k.mu.Lock()
	k.provisioned[id] = true
	k.mu.Unlock()
	return nil
}

func (k *notProvisionedKeys) DataKey(ctx context.Context, id tenant.ID) (tenantkeys.DataKey, error) {
	k.mu.Lock()
	provisioned := k.provisioned[id]
	k.mu.Unlock()
	if !provisioned {
		return tenantkeys.DataKey{}, tenantkeys.ErrNotProvisioned
	}
	return k.Provider.DataKey(ctx, id)
}

// A running multi process claims the new tenant between its row and its
// key (the leaser claims any active tenant): its activation fails at the
// data key and retries, and once the create finished, genesis succeeds
// through that process.
func TestLiveAdminCreateConvergesWhileTheCellClaimsTheTenant(t *testing.T) {
	f := newMultiTenantLive(t)
	keys := &notProvisionedKeys{Provider: tenantkeystest.NewEphemeral(), provisioned: map[tenant.ID]bool{}}
	f.useKeys(keys, func(*nodepostgres.Repository) tenantkeys.Provider { return keys })
	process := f.startProcess(t, f.config(t), nil)
	process.waitReady(t)
	claimed := false
	keys.beforeCreate = func(id tenant.ID) {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			var holder string
			err := f.base.QueryRow(context.Background(), "SELECT holder FROM "+schemaOf(t, f.ownerURL)+".node_tenant_runtime_leases WHERE tenant_id = $1 AND expires_at > now()", id.String()).Scan(&holder)
			if err == nil && holder == process.process.holder {
				claimed = true
				return
			}
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("lease query: %v", err)
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	const host = "qrstuvwxyz234567.eu.sync.plainpost.dev:443"
	handler := tenantadmin.NewHandler(tenantAdminDependencies(process.process))
	created, id, credential := adminCreate(t, handler, "https://"+host)
	if !claimed {
		t.Fatal("the process did not claim the tenant before its key existed")
	}
	presentAndGenesis(t, f, process, created, id, credential, host)
	assertGenesisComplete(t, handler, id)
}
