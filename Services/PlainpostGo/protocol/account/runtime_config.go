package account

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// ParseOfflineRootPublicKey accepts the public half of the shipped offline
// root. The matching private key is never represented by this package.
func ParseOfflineRootPublicKey(value []byte) ([]byte, error) {
	decoded, err := bytesExact(strings.TrimSpace(string(value)), 65)
	if err != nil || !validP256PublicKey(decoded) {
		return nil, errors.New("offline root public key is invalid")
	}
	return decoded, nil
}

// ParseOnlinePrivateKeys reads a mounted secret document of `{keyID: scalar}`
// entries. Scalars are 32-byte unpadded base64url P-256 secrets and are used
// only in-memory to sign their declared online-purpose transcripts.
func ParseOnlinePrivateKeys(document []byte, roots RootSet) (map[string]*ecdsa.PrivateKey, error) {
	if len(document) == 0 || len(document) > 16*1024 || roots.Len() == 0 || rejectDuplicateJSON(document) != nil {
		return nil, errors.New("online signing-key secret is invalid")
	}
	var raw map[string]string
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&raw); err != nil || len(raw) == 0 || len(raw) > maxManifestOverlap+1 {
		return nil, errors.New("online signing-key secret is invalid")
	}
	result := make(map[string]*ecdsa.PrivateKey, len(raw))
	for keyID, scalarText := range raw {
		if !validKeyID(keyID) {
			return nil, errors.New("online signing-key secret is invalid")
		}
		scalar, err := bytesExact(scalarText, 32)
		if err != nil {
			return nil, errors.New("online signing-key secret is invalid")
		}
		value := new(big.Int).SetBytes(scalar)
		if value.Sign() <= 0 || value.Cmp(p256Order) >= 0 {
			return nil, errors.New("online signing-key secret is invalid")
		}
		x, y := elliptic.P256().ScalarBaseMult(scalar)
		if roots.HoldsKey(elliptic.Marshal(elliptic.P256(), x, y)) {
			return nil, errors.New("online signing-key secret is invalid")
		}
		result[keyID] = &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}, D: value}
	}
	return result, nil
}

// ParseManifestResponse parses only public manifest material. Callers must
// authenticate it with NewManifestService before binding online scalars.
func ParseManifestResponse(document []byte) ([]SignedManifest, error) {
	if len(document) == 0 || len(document) > 64*1024 || rejectDuplicateJSON(document) != nil {
		return nil, errors.New("bootstrap manifest is invalid")
	}
	var response manifestResponseWire
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&response); err != nil || response.Kind != "central.bootstrap-key-manifest-response.v1" || len(response.Overlap) > maxManifestOverlap {
		return nil, errors.New("bootstrap manifest is invalid")
	}
	all := append([]manifestWire{response.Current}, response.Overlap...)
	result := make([]SignedManifest, len(all))
	for index, item := range all {
		manifest, err := item.manifest()
		if err != nil {
			return nil, errors.New("bootstrap manifest is invalid")
		}
		result[index] = manifest
	}
	return result, nil
}

// BindPurposePrivateKeys binds one operational key ring to exactly one
// already-root-authenticated purpose. Bootstrap, pagination, and recovery
// authorization rings stay separate.
func BindPurposePrivateKeys(manifests []SignedManifest, privateKeys map[string]*ecdsa.PrivateKey, purpose KeyPurpose) ([]SignedManifest, error) {
	if purpose != PurposeBootstrapChallenge && purpose != PurposeTrustPagination && purpose != PurposeRecoveryAuth {
		return nil, errors.New("online signing-key secret is invalid")
	}
	if len(manifests) == 0 || len(manifests) > maxManifestOverlap+1 || len(privateKeys) == 0 || len(privateKeys) > maxManifestOverlap+1 {
		return nil, errors.New("online signing-key secret is invalid")
	}
	type publicEntry struct {
		purpose KeyPurpose
		public  []byte
	}
	entries := make(map[string]publicEntry)
	publicOwners := make(map[string]string)
	for _, manifest := range manifests {
		for _, key := range manifest.Keys {
			if _, duplicate := entries[key.ID]; duplicate {
				return nil, errors.New("online signing-key secret is invalid")
			}
			encoded := string(key.PublicKey)
			if _, duplicate := publicOwners[encoded]; duplicate {
				return nil, errors.New("online signing-key secret is invalid")
			}
			entries[key.ID] = publicEntry{purpose: key.Purpose, public: key.PublicKey}
			publicOwners[encoded] = key.ID
		}
	}
	for keyID, privateKey := range privateKeys {
		entry, found := entries[keyID]
		if !found || entry.purpose != purpose || privateKey == nil {
			return nil, errors.New("online signing-key secret is invalid")
		}
		public := publicKeyBytes(&privateKey.PublicKey)
		owner, found := publicOwners[string(public)]
		if !found || owner != keyID || !bytes.Equal(public, entry.public) {
			return nil, errors.New("online signing-key secret is invalid")
		}
	}
	bound := append([]SignedManifest(nil), manifests...)
	consumed := 0
	for manifestIndex := range bound {
		bound[manifestIndex].Keys = append([]ManifestKey(nil), manifests[manifestIndex].Keys...)
		for keyIndex := range bound[manifestIndex].Keys {
			key := &bound[manifestIndex].Keys[keyIndex]
			if privateKey, found := privateKeys[key.ID]; found {
				key.PrivateKey = privateKey
				consumed++
			}
		}
	}
	if consumed != len(privateKeys) {
		return nil, errors.New("online signing-key secret is invalid")
	}
	return bound, nil
}

type manifestResponseWire struct {
	Kind    string         `json:"kind"`
	Current manifestWire   `json:"current"`
	Overlap []manifestWire `json:"overlap"`
}
type manifestWire struct {
	Kind                   string            `json:"kind"`
	RootKeyID              string            `json:"rootKeyID"`
	ManifestVersion        string            `json:"manifestVersion"`
	NotBefore              string            `json:"notBefore"`
	ExpiresAt              string            `json:"expiresAt"`
	PreviousManifestDigest *string           `json:"previousManifestDigest"`
	Keys                   []manifestKeyWire `json:"keys"`
	RootSignature          string            `json:"rootSignature"`
}
type manifestKeyWire struct {
	KeyID     string     `json:"keyID"`
	Purpose   KeyPurpose `json:"purpose"`
	PublicKey string     `json:"publicKey"`
	NotBefore string     `json:"notBefore"`
	ExpiresAt string     `json:"expiresAt"`
	Status    KeyStatus  `json:"status"`
}

func (wire manifestWire) manifest() (SignedManifest, error) {
	return wire.parse(false)
}

// parse reads the wire; a draft (unsigned=true) must carry an empty
// rootSignature, every other manifest a 64-byte one.
func (wire manifestWire) parse(unsigned bool) (SignedManifest, error) {
	if wire.Kind != "central.bootstrap-key-manifest.v1" || !validKeyID(wire.RootKeyID) || len(wire.Keys) == 0 || len(wire.Keys) > maxManifestKeys {
		return SignedManifest{}, errors.New("manifest")
	}
	version, err := parsePositiveUInt64(wire.ManifestVersion)
	if err != nil {
		return SignedManifest{}, err
	}
	notBefore, err := canonicalTimestamp(wire.NotBefore)
	if err != nil {
		return SignedManifest{}, err
	}
	expiresAt, err := canonicalTimestamp(wire.ExpiresAt)
	if err != nil || !notBefore.Before(expiresAt) {
		return SignedManifest{}, errors.New("manifest time")
	}
	var rootSignature []byte
	if unsigned {
		if wire.RootSignature != "" {
			return SignedManifest{}, errors.New("manifest draft is signed")
		}
	} else if rootSignature, err = bytesExact(wire.RootSignature, 64); err != nil {
		return SignedManifest{}, err
	}
	var previous *[32]byte
	if wire.PreviousManifestDigest != nil {
		bytes, err := bytesExact(*wire.PreviousManifestDigest, 32)
		if err != nil {
			return SignedManifest{}, err
		}
		var digest [32]byte
		copy(digest[:], bytes)
		previous = &digest
	}
	keys := make([]ManifestKey, len(wire.Keys))
	for index, item := range wire.Keys {
		if !validKeyID(item.KeyID) {
			return SignedManifest{}, errors.New("manifest key")
		}
		public, err := bytesExact(item.PublicKey, 65)
		if err != nil || !validP256PublicKey(public) {
			return SignedManifest{}, errors.New("manifest key")
		}
		keyNotBefore, err := canonicalTimestamp(item.NotBefore)
		if err != nil {
			return SignedManifest{}, err
		}
		keyExpiresAt, err := canonicalTimestamp(item.ExpiresAt)
		if err != nil || !keyNotBefore.Before(keyExpiresAt) {
			return SignedManifest{}, errors.New("manifest key")
		}
		keys[index] = ManifestKey{ID: item.KeyID, Purpose: item.Purpose, PublicKey: public, NotBefore: keyNotBefore, ExpiresAt: keyExpiresAt, Status: item.Status}
	}
	return SignedManifest{RootKeyID: wire.RootKeyID, Version: version, NotBefore: notBefore, ExpiresAt: expiresAt, PreviousDigest: previous, Keys: keys, RootSignature: rootSignature}, nil
}

// BootstrapResponse renders only independently root-signed public manifests.
// It never serializes process-local private online keys.
func (service *ManifestService) BootstrapResponse(now time.Time) ([]byte, string, time.Time, error) {
	current, overlap, err := service.Distribution(now)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	response := manifestResponseOutput{Kind: "central.bootstrap-key-manifest-response.v1", Current: manifestOutputFrom(current), Overlap: make([]manifestOutput, len(overlap))}
	for index, manifest := range overlap {
		response.Overlap[index] = manifestOutputFrom(manifest)
	}
	body, err := json.Marshal(response)
	if err != nil || len(body) > 64*1024 {
		return nil, "", time.Time{}, errors.New("bootstrap manifest response is invalid")
	}
	digest := sha256.Sum256(body)
	return body, `"` + fmt.Sprintf("%x", digest[:]) + `"`, current.ExpiresAt, nil
}

type manifestResponseOutput struct {
	Kind    string           `json:"kind"`
	Current manifestOutput   `json:"current"`
	Overlap []manifestOutput `json:"overlap"`
}
type manifestOutput struct {
	Kind                   string              `json:"kind"`
	RootKeyID              string              `json:"rootKeyID"`
	ManifestVersion        string              `json:"manifestVersion"`
	NotBefore              string              `json:"notBefore"`
	ExpiresAt              string              `json:"expiresAt"`
	PreviousManifestDigest any                 `json:"previousManifestDigest"`
	Keys                   []manifestKeyOutput `json:"keys"`
	RootSignature          string              `json:"rootSignature"`
}
type manifestKeyOutput struct {
	KeyID     string     `json:"keyID"`
	Purpose   KeyPurpose `json:"purpose"`
	PublicKey string     `json:"publicKey"`
	NotBefore string     `json:"notBefore"`
	ExpiresAt string     `json:"expiresAt"`
	Status    KeyStatus  `json:"status"`
}

func (output manifestOutput) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any{
		"kind": output.Kind, "rootKeyID": output.RootKeyID,
		"manifestVersion": output.ManifestVersion, "notBefore": output.NotBefore,
		"expiresAt": output.ExpiresAt, "previousManifestDigest": output.PreviousManifestDigest,
		"keys": output.Keys, "rootSignature": output.RootSignature,
	})
}

func (output manifestKeyOutput) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any{
		"keyID": output.KeyID, "purpose": output.Purpose, "publicKey": output.PublicKey,
		"notBefore": output.NotBefore, "expiresAt": output.ExpiresAt, "status": output.Status,
	})
}

func manifestOutputFrom(manifest SignedManifest) manifestOutput {
	result := manifestOutput{Kind: "central.bootstrap-key-manifest.v1", RootKeyID: manifest.RootKeyID, ManifestVersion: fmt.Sprintf("%d", manifest.Version), NotBefore: string(canonicalTime(manifest.NotBefore)), ExpiresAt: string(canonicalTime(manifest.ExpiresAt)), RootSignature: base64.RawURLEncoding.EncodeToString(manifest.RootSignature), Keys: make([]manifestKeyOutput, len(manifest.Keys))}
	if manifest.PreviousDigest != nil {
		result.PreviousManifestDigest = base64.RawURLEncoding.EncodeToString(manifest.PreviousDigest[:])
	}
	for index, key := range manifest.Keys {
		result.Keys[index] = manifestKeyOutput{KeyID: key.ID, Purpose: key.Purpose, PublicKey: base64.RawURLEncoding.EncodeToString(key.PublicKey), NotBefore: string(canonicalTime(key.NotBefore)), ExpiresAt: string(canonicalTime(key.ExpiresAt)), Status: key.Status}
	}
	return result
}

// ParseManifestDocument reads one central.bootstrap-key-manifest.v1 document.
// A draft (unsigned=true) has an empty rootSignature: the root ceremony signs
// its ManifestTranscript outside this process. Callers authenticate a signed
// manifest with NewManifestService.
func ParseManifestDocument(document []byte, unsigned bool) (SignedManifest, error) {
	if len(document) == 0 || len(document) > 64*1024 || rejectDuplicateJSON(document) != nil {
		return SignedManifest{}, errors.New("bootstrap manifest is invalid")
	}
	var wire manifestWire
	if err := strictJSON(document, &wire); err != nil {
		return SignedManifest{}, errors.New("bootstrap manifest is invalid")
	}
	manifest, err := wire.parse(unsigned)
	if err != nil {
		return SignedManifest{}, errors.New("bootstrap manifest is invalid")
	}
	return manifest, nil
}

// EncodeManifestDocument writes one manifest's wire (an empty rootSignature
// for a draft).
func EncodeManifestDocument(manifest SignedManifest) ([]byte, error) {
	return json.Marshal(manifestOutputFrom(manifest))
}

// EncodeManifestResponse writes the central.bootstrap-key-manifest-response.v1
// document Central and the Node mount. It doesn't authenticate: run
// NewManifestService over the result.
func EncodeManifestResponse(current SignedManifest, overlap []SignedManifest) ([]byte, error) {
	if len(overlap) > maxManifestOverlap {
		return nil, errors.New("bootstrap manifest response is invalid")
	}
	response := manifestResponseOutput{Kind: "central.bootstrap-key-manifest-response.v1", Current: manifestOutputFrom(current), Overlap: make([]manifestOutput, len(overlap))}
	for index, manifest := range overlap {
		response.Overlap[index] = manifestOutputFrom(manifest)
	}
	return json.Marshal(response)
}
