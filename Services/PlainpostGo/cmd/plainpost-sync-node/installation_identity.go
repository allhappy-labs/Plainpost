package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
)

const installationIdentityCommand = "installation-identity"

type installationIdentityLoader interface {
	Load(context.Context) (enrollment.InstallationState, error)
}

type installationIdentityDocument struct {
	Kind             string `json:"kind"`
	NodeDeviceID     string `json:"nodeDeviceID"`
	SigningPublicKey string `json:"signingPublicKey"`
	SigningKeyDigest string `json:"signingKeyDigest"`
}

func runInstallationIdentity(ctx context.Context, cfg config.Config, output io.Writer) error {
	databaseURL, err := os.ReadFile(cfg.DatabaseURLFile)
	if err != nil {
		return errors.New("node installation identity is unavailable")
	}
	defer wipeBytes(databaseURL)
	repository, err := nodepostgres.Open(ctx, strings.TrimSpace(string(databaseURL)))
	if err != nil {
		return errors.New("node installation identity is unavailable")
	}
	defer repository.Close()
	source, release, err := installationMasterKeys(ctx, cfg, repository)
	if err != nil {
		return errors.New("node installation identity is unavailable")
	}
	// The store copies the keys when it opens; the provider's copy goes now.
	secretStore, err := repository.OpenSecretStoreReadOnly(ctx, source)
	release()
	if err != nil {
		return errors.New("node installation identity is unavailable")
	}
	defer secretStore.Close()
	store, err := enrollment.NewPostgresInstallationStateStore(secretStore)
	if err != nil {
		return errors.New("node installation identity is unavailable")
	}
	return writeInstallationIdentity(ctx, store, output)
}

func writeInstallationIdentity(ctx context.Context, store installationIdentityLoader, output io.Writer) error {
	if ctx == nil || store == nil || output == nil {
		return errors.New("node installation identity is unavailable")
	}
	state, err := store.Load(ctx)
	if err != nil {
		return errors.New("node installation identity is unavailable")
	}
	public, err := enrollment.InstallationPublicIdentity(state)
	if err != nil || len(public.SigningPublic) != 65 {
		return errors.New("node installation identity is unavailable")
	}
	digest := sha256.Sum256(public.SigningPublic)
	document, err := json.Marshal(installationIdentityDocument{Kind: "sync-node.installation-identity.v1", NodeDeviceID: public.NodeID.String(), SigningPublicKey: base64.RawURLEncoding.EncodeToString(public.SigningPublic), SigningKeyDigest: base64.RawURLEncoding.EncodeToString(digest[:])})
	if err != nil || len(document) == 0 || len(document) > 1023 {
		return errors.New("node installation identity is unavailable")
	}
	document = append(document, '\n')
	written, err := output.Write(document)
	if err != nil || written != len(document) {
		return errors.New("node installation identity is unavailable")
	}
	return nil
}

func wipeBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
