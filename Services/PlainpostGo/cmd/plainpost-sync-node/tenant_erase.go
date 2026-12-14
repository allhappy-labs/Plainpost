package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenanterase"
)

// tenantEraseHTTPTimeout bounds one Calendar token revocation.
const tenantEraseHTTPTimeout = 30 * time.Second

// newTenantEraseSaga is the multi-mode process's erase saga: it runs every
// tenant erase this process claims, with the process's repository, key
// provider, keyed secret stores, attachment backend and tenant directory.
// PLAINPOST_NODE_TENANT_KEY_DESTROYER selects the destroyer: "node" (the
// default) destroys the key through the key provider, "external" waits for
// the operator's destroyer and Sync Control's confirmation.
func newTenantEraseSaga(process *nodeProcess) (*tenanterase.Saga, error) {
	if process == nil || process.repository == nil || process.keys == nil {
		return nil, errors.New("tenant erase saga dependencies are unavailable")
	}
	cfg := process.cfg
	opener, err := provider.NewOpenerWithClients(eraseGoogleOAuthRuntimes(cfg))
	if err != nil {
		return nil, errors.New("tenant erase provider opener is unavailable")
	}
	// The Node's provider HTTP is http.DefaultClient (it honours the environment's proxy settings),
	// as before the core got its own environment-free client.
	opener.SetHTTPClient(http.DefaultClient)
	// The drain empties an Outlook account's snoozes through a session like any other.
	if clientID, loader, ok := cfg.MicrosoftOAuthRuntime(); ok {
		microsoft := provider.MicrosoftOAuthRuntimeConfig{ClientID: clientID}
		if loader != nil {
			microsoft.ClientSecretLoader = loader
		}
		if opener, err = opener.WithMicrosoftOAuth(microsoft); err != nil {
			return nil, errors.New("tenant erase provider opener is unavailable")
		}
	}
	destroyer := tenanterase.NodeKeyDestroyer(process.keys)
	if cfg.TenantKeyDestroyer == config.TenantKeyDestroyerExternal {
		destroyer = tenanterase.ExternalKeyDestroyer(process.keys, process.repository)
	}
	saga := &tenanterase.Saga{
		Repository: process.repository, Keys: process.keys, Destroyer: destroyer, Opener: opener,
		SecretStore: process.secretStores, HTTP: &http.Client{Timeout: tenantEraseHTTPTimeout},
		Holder: process.holder, Now: time.Now,
		Blobs: func(ctx context.Context, id tenant.ID) (attachment.BlobStore, error) {
			backend, err := openNodeAttachmentBackend(ctx, cfg, attachment.TenantNamespace(id))
			if err != nil {
				return nil, err
			}
			return closingBlobStore{BlobStore: backend.store, closer: backend.close}, nil
		},
	}
	if process.directory != nil {
		saga.Directory = process.directory
	}
	return saga, nil
}

// eraseGoogleOAuthRuntimes are the OAuth clients the tenant runtimes open
// Gmail sessions with (newNodeRuntimeAssembly), so the erase can refresh
// an OAuth Gmail session too.
func eraseGoogleOAuthRuntimes(cfg config.Config) (web, desktop provider.GoogleOAuthRuntimeConfig) {
	var loader provider.GoogleClientSecretLoader
	if cfg.GoogleOAuthClientSecretFile != "" {
		loader = cfg.LoadGoogleOAuthClientSecret
	}
	web = provider.GoogleOAuthRuntimeConfig{ClientID: cfg.GoogleOAuthClientID, ClientSecretLoader: loader}
	if clientID, desktopLoader, ok := cfg.GoogleDesktopOAuthRuntime(); ok {
		desktop.ClientID = clientID
		if desktopLoader != nil {
			desktop.ClientSecretLoader = desktopLoader
		}
	}
	return web, desktop
}

// closingBlobStore closes the attachment backend the saga opened.
type closingBlobStore struct {
	attachment.BlobStore
	closer io.Closer
}

func (store closingBlobStore) Close() error {
	if store.closer == nil {
		return nil
	}
	return store.closer.Close()
}
