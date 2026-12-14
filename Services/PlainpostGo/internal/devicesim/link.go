package devicesim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/eraseauth"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
)

// LinkChallenge asks the Node for a Central link challenge
// (POST /v1/central/link-challenge) and returns the Node's whole answer
// (node.central-link-challenge-result.v1: the challenge and the Node's
// Central origin). The origin is kept for InstallLink.
func (d *Device) LinkChallenge(ctx context.Context) (json.RawMessage, error) {
	response, err := d.expect(ctx, http.StatusOK, http.MethodPost, "/v1/central/link-challenge", nil)
	if err != nil {
		return nil, err
	}
	result, err := linkwire.DecodeChallengeResult(response.Body)
	if err != nil {
		return nil, fmt.Errorf("devicesim: link challenge answer: %s", response.Body)
	}
	d.mu.Lock()
	d.state.CentralOrigin = result.CentralOrigin
	err = d.saveLocked()
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return json.RawMessage(response.Body), nil
}

// InstallLink hands the Node Central's answer to the link request
// (central.link-result.v1) with PUT /v1/central/link, under the Central
// origin of the last challenge. As the apps do, the device first checks the
// link names its account and Node and verifies Central's signature with the
// key Config.CentralManifest lists (the manifest authenticated against the
// configured offline root, as the Node authenticates its own), which it pins
// in the install.
func (d *Device) InstallLink(ctx context.Context, link json.RawMessage) error {
	d.mu.Lock()
	origin := d.state.CentralOrigin
	nodeSigning := mustDecode(d.state.NodeSigningPublicKey)
	d.mu.Unlock()
	if origin == "" {
		return errors.New("devicesim: no link challenge named a Central origin")
	}
	manifests, err := d.centralManifests()
	if err != nil {
		return err
	}
	result, err := linkwire.DecodeLinkResult(link)
	if err != nil {
		return fmt.Errorf("devicesim: not a Central link result: %w", err)
	}
	if !result.Link.VerifyWithManifests(manifests, d.now()) {
		return errors.New("devicesim: Central's link does not verify under the manifest")
	}
	document, err := linkwire.DecodeLinkDocument(result.Link.Payload)
	if err != nil {
		return fmt.Errorf("devicesim: Central link document: %w", err)
	}
	membership := d.Membership()
	if document.AccountID != membership.AccountID || document.NodeID != membership.NodeID || document.NodeSigningKeyDigest != linkwire.NodeSigningKeyDigest(nodeSigning) {
		return errors.New("devicesim: Central's link names another account or Node")
	}
	var key account.ManifestKey
	for _, manifest := range manifests {
		for _, candidate := range manifest.Keys {
			if candidate.ID == result.Link.ServerKeyID {
				key = candidate
			}
		}
	}
	body, err := linkwire.LinkInstall{CentralKey: linkwire.PinnedKey{PublicKey: key.PublicKey, ServerKeyID: key.ID}, Link: result.Link, Origin: origin, SealedCredential: result.SealedCredential}.Encode()
	if err != nil {
		return fmt.Errorf("devicesim: link install: %w", err)
	}
	_, err = d.expect(ctx, http.StatusOK, http.MethodPut, "/v1/central/link", body)
	return err
}

// DeletionOrder asks the Node for a signed order to delete its Central link
// (POST /v1/central/link/deletion-order) and returns the order document
// (node.central-link-delete.v1), which Central and the account erase take.
func (d *Device) DeletionOrder(ctx context.Context) (json.RawMessage, error) {
	response, err := d.expect(ctx, http.StatusOK, http.MethodPost, "/v1/central/link/deletion-order", nil)
	if err != nil {
		return nil, err
	}
	result, err := linkwire.DecodeDeletionOrderResult(response.Body)
	if err != nil {
		return nil, fmt.Errorf("devicesim: deletion order answer: %s", response.Body)
	}
	order, err := result.Order.Encode()
	if err != nil {
		return nil, err
	}
	return json.RawMessage(order), nil
}

// EraseAuthorization asks the Node to sign an erase authorization
// (POST /v1/account/erase-authorization) and returns the document.
func (d *Device) EraseAuthorization(ctx context.Context) (json.RawMessage, error) {
	body := []byte(`{"kind":"` + eraseauth.RequestKind + `"}`)
	response, err := d.expect(ctx, http.StatusOK, http.MethodPost, "/v1/account/erase-authorization", body)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(response.Body), nil
}

// centralManifests parses Config.CentralManifest and checks every
// manifest's root signature against the configured offline root, as the
// Node's LoadCentralManifests does.
func (d *Device) centralManifests() ([]account.SignedManifest, error) {
	if len(d.config.CentralManifest) == 0 {
		return nil, errors.New("devicesim: no Central manifest is configured")
	}
	if d.config.CentralRootKeyID == "" || len(d.config.CentralRootPublicKey) == 0 {
		return nil, errors.New("devicesim: no Central offline root is configured")
	}
	manifests, err := account.ParseManifestResponse(d.config.CentralManifest)
	if err != nil {
		return nil, fmt.Errorf("devicesim: Central manifest: %w", err)
	}
	roots, err := account.SingleRoot(d.config.CentralRootKeyID, d.config.CentralRootPublicKey)
	if err != nil {
		return nil, errors.New("devicesim: Central offline root is invalid")
	}
	now := d.now().UTC().Truncate(time.Second)
	if _, err := account.NewManifestService(account.ManifestConfig{Roots: roots, Manifests: manifests, Clock: func() time.Time { return now }}); err != nil {
		return nil, errors.New("devicesim: Central manifest is not authenticated by the offline root")
	}
	return manifests, nil
}
