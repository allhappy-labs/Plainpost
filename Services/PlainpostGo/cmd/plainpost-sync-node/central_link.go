package main

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/centrallink"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
)

// centralLinkHTTPClient is the HTTP client the Central link uses; tests
// replace it to reach a local TLS server.
var centralLinkHTTPClient = func() *http.Client {
	client, err := newCentralHTTPClient()
	if err != nil || client == nil {
		return &http.Client{Timeout: 15 * time.Second, CheckRedirect: centrallink.RefuseRedirects}
	}
	return client
}

// centralLinkGates are the erase fences of this process's Central link
// managers, one per Node database (its secret store): the erase closes it
// before it deletes the link at Central.
var centralLinkGates sync.Map

func centralLinkGate(secretStore *secrets.PostgresSecretStore) *centrallink.Gate {
	gate, _ := centralLinkGates.LoadOrStore(secretStore, centrallink.NewGate())
	return gate.(*centrallink.Gate)
}

// forgetCentralLinkGate drops a secret store's gate once nothing of this process uses the store any more. Each
// tenant activation builds its own store, so without it the map kept one gate, and one closed store, for every
// activation the process ever ran: every restart after a failure, rebalance and re-lease (NL-8).
func forgetCentralLinkGate(secretStore *secrets.PostgresSecretStore) {
	centralLinkGates.Delete(secretStore)
}

// centralLinkOrigin is the Node's configured Central as a link origin, or "".
func centralLinkOrigin(cfg config.Config) string {
	origin := strings.TrimRight(cfg.CentralAPIURL, "/")
	if !linkwire.ValidOrigin(origin) {
		return ""
	}
	return origin
}

// centralLinkManifests reads Central's root-authenticated manifests when
// the Node has them mounted; nil when it has none.
func centralLinkManifests(cfg config.Config) func(time.Time) ([]account.SignedManifest, error) {
	if cfg.AccountBootstrapManifestFile == "" || cfg.AccountOfflineRootKeyID == "" || cfg.AccountOfflineRootPublicKeyFile == "" {
		return nil
	}
	return cfg.LoadCentralManifests
}

func newCentralLinkClient(state enrollment.InstallationState) (*centrallink.Client, accounttrust.NodeKeys, error) {
	keys := nodeKeys(state.Identity)
	client, err := centrallink.NewClient(centralLinkHTTPClient(), keys.Sign, cryptorand.Reader, nil)
	return client, keys, err
}

// newCentralLinkManager assembles the Node's Central link (Batch 7).
// Failure leaves the Node serving without the link: it is optional.
func newCentralLinkManager(resources nodeResources, cfg config.Config, state enrollment.InstallationState, trustStore accounttrust.Store) *centrallink.Manager {
	if resources.repository == nil || resources.secretStore == nil || state.Active == nil || trustStore == nil {
		return nil
	}
	active := state.Active
	store, err := centrallink.NewPostgresStore(resources.secretStore, active.AccountID, active.NodeID)
	if err != nil {
		return nil
	}
	client, keys, err := newCentralLinkClient(state)
	if err != nil {
		return nil
	}
	origin := centralLinkOrigin(cfg)
	linkConfig := centrallink.Config{Account: active.AccountID, Keys: keys, Store: store, Trust: trustStore, Repo: resources.repository, Sync: resources.secretStore, Client: client, CentralOrigin: origin, Manifests: centralLinkManifests(cfg)}
	if cfg.Tenancy == tenant.Multi {
		// Only this process writes a held tenant's link, its trust head and
		// its push tokens, and each such write wakes the manager.
		linkConfig.Idle = centralLinkMultiIdle
	}
	linkConfig.Gate = centralLinkGate(resources.secretStore)
	repository := resources.repository
	linkConfig.Erasing = func(ctx context.Context) bool {
		underway, err := repository.EraseUnderway(ctx)
		// A journal that can't be read counts as an erase: nothing is sent.
		return err != nil || underway
	}
	manager, err := centrallink.NewManager(linkConfig)
	if err != nil {
		slog.Warn("central link is unavailable", "error", err)
		return nil
	}
	resources.notifications.setLinkRefused(manager.RelayRefused)
	return manager
}

// centralLinkMultiIdle is a multi-mode tenant's longest wait between link
// passes when nothing is due sooner (jittered).
const centralLinkMultiIdle = 30 * time.Minute

// withCentralLink starts the link's upkeep beside follow.
func withCentralLink(follow func(context.Context), link *centrallink.Manager) func(context.Context) {
	if link == nil {
		return follow
	}
	return func(ctx context.Context) {
		link.Start(ctx)
		if follow != nil {
			follow(ctx)
		}
	}
}

// deleteCentralLinkBeforePurge deletes the Node's link at Central once an
// erase can no longer be undone, bounded; it never stops the erase. When
// Central can't be reached it returns the Node's signed deletion order
// (linkwire.DeletionOrderResult wire) for the operator's command to print:
// the purge removes the link record with everything else and an erased Node
// never starts again, so nothing on the Node can retry it later. A member
// device that asked for the erase carries its own order (fetched first).
func deleteCentralLinkBeforePurge(ctx context.Context, secretStore *secrets.PostgresSecretStore, installation installationStateReader) []byte {
	// No link manager of this process makes another Central call or maps
	// the installation again from here on (it waits for a pass in flight);
	// the erase journal fences every other process.
	if secretStore == nil || installation == nil {
		return nil
	}
	centralLinkGate(secretStore).Close()
	if installation == nil {
		return nil
	}
	state, err := installation.Load(ctx)
	if err != nil || state.Active == nil {
		return nil
	}
	store, err := centrallink.NewPostgresStore(secretStore, state.Active.AccountID, state.Active.NodeID)
	if err != nil {
		return nil
	}
	record, _, found, err := store.Load(ctx)
	if err != nil || !found || record.State == linkwire.StateOff {
		return nil
	}
	client, keys, err := newCentralLinkClient(state)
	if err != nil {
		return nil
	}
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), centralLinkEraseBound)
	defer cancel()
	if err := centrallink.DeleteLink(bounded, client, keys, state.Active.AccountID, record); err == nil {
		slog.Info("central link deleted before erase")
		return nil
	} else {
		slog.Warn("central link delete before erase failed; the deletion order goes to whoever asked for the erase", "error", errors.Join(err))
	}
	payload, err := linkwire.DeletionOrder{IssuedAt: time.Now().UTC().Truncate(time.Second), LinkID: record.LinkID, NodeID: keys.NodeID}.Encode()
	if err != nil {
		return nil
	}
	order, err := linkwire.SignNodeDocument(linkwire.DeletionOrderKind, payload, keys.Sign)
	if err != nil {
		return nil
	}
	wire, err := linkwire.DeletionOrderResult{Order: order, Origin: record.Origin}.Encode()
	if err != nil {
		return nil
	}
	return wire
}

// centralLinkDeletionInstruction is what the operator's erase prints when
// the Node couldn't delete its Central link: the request that deletes it.
func centralLinkDeletionInstruction(orderWire []byte) string {
	result, err := linkwire.DecodeDeletionOrderResult(orderWire)
	if err != nil {
		return ""
	}
	body, err := linkwire.EncodeLinkDeleteRequest(result.Order)
	if err != nil {
		return ""
	}
	return "Plainpost's push service couldn't be reached, so its link to this Sync Node is still there. To remove it within 30 days, run:\n  curl -X POST -H 'Content-Type: application/json' --data '" + string(body) + "' " + result.Origin + "/v1/links/delete\n"
}

var centralLinkEraseBound = 5 * time.Second
