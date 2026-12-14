package account

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"
	"time"
)

type KeyPurpose string

const (
	PurposeBootstrapChallenge KeyPurpose = "bootstrap_challenge"
	PurposeTrustPagination    KeyPurpose = "trust_pagination"
	PurposeRecoveryAuth       KeyPurpose = "recovery_authorization"
)

type KeyStatus string

const (
	KeyActive  KeyStatus = "active"
	KeyRevoked KeyStatus = "revoked"
)

// ManifestKey holds a public manifest entry plus a process-local online signer.
// PrivateKey is intentionally omitted from every wire format and cannot be an
// offline root key.
type ManifestKey struct {
	ID         string
	Purpose    KeyPurpose
	PublicKey  []byte
	NotBefore  time.Time
	ExpiresAt  time.Time
	Status     KeyStatus
	PrivateKey *ecdsa.PrivateKey
}

// SignedManifest is a directly offline-root-signed key manifest. It is not a
// chain: any higher root-signed version can be used after skipped versions.
type SignedManifest struct {
	RootKeyID      string
	Version        uint64
	NotBefore      time.Time
	ExpiresAt      time.Time
	PreviousDigest *[32]byte
	Keys           []ManifestKey
	RootSignature  []byte
}

// ManifestConfig pins the offline roots (one or two, equal authority: see
// RootSet) and lists the manifests to authenticate. Each manifest names the
// root that signed it.
type ManifestConfig struct {
	Roots     RootSet
	Manifests []SignedManifest
	Clock     func() time.Time
}

// ManifestService accepts only offline-root-authenticated manifests and uses
// purpose-isolated online signers. Root private material is never accepted.
type ManifestService struct {
	roots     RootSet
	manifests []SignedManifest
	clock     func() time.Time
}

func NewManifestService(config ManifestConfig) (*ManifestService, error) {
	if config.Roots.Len() == 0 {
		return nil, fmt.Errorf("offline root configuration is invalid")
	}
	if config.Clock == nil {
		config.Clock = time.Now
	}
	if len(config.Manifests) == 0 || len(config.Manifests) > maxManifestOverlap+1 {
		return nil, fmt.Errorf("current plus at most four manifests are required")
	}
	manifests := append([]SignedManifest(nil), config.Manifests...)
	versions := make(map[uint64][32]byte, len(manifests))
	publicKeys := make(map[string]struct{}, maxManifestKeys*len(manifests))
	for index := range manifests {
		manifest := &manifests[index]
		if err := validateManifest(*manifest, config.Roots); err != nil {
			return nil, err
		}
		for _, key := range manifest.Keys {
			if config.Roots.HoldsKey(key.PublicKey) {
				return nil, errors.New("offline root cannot be an online key")
			}
			encoded := string(key.PublicKey)
			if _, duplicate := publicKeys[encoded]; duplicate {
				return nil, errors.New("online public key is reused")
			}
			publicKeys[encoded] = struct{}{}
		}
		digest := ManifestDigest(*manifest)
		if _, found := versions[manifest.Version]; found {
			return nil, fmt.Errorf("duplicate manifest version")
		}
		versions[manifest.Version] = digest
	}
	sort.Slice(manifests, func(left, right int) bool { return manifests[left].Version > manifests[right].Version })
	return &ManifestService{roots: config.Roots, manifests: manifests, clock: config.Clock}, nil
}

func ManifestTranscript(manifest SignedManifest) []byte {
	parts := [][]byte{
		[]byte("Plainpost.CentralBootstrapKeyManifest.v1"), u16(1), []byte(manifest.RootKeyID), u64(manifest.Version),
		canonicalTime(manifest.NotBefore), canonicalTime(manifest.ExpiresAt),
	}
	if manifest.PreviousDigest == nil {
		parts = append(parts, nil)
	} else {
		parts = append(parts, manifest.PreviousDigest[:])
	}
	parts = append(parts, u16(uint16(len(manifest.Keys))))
	for _, key := range manifest.Keys {
		parts = append(parts, []byte(key.ID), []byte(key.Purpose), key.PublicKey, canonicalTime(key.NotBefore), canonicalTime(key.ExpiresAt), []byte(key.Status))
	}
	return transcript(parts...)
}

func ManifestDigest(manifest SignedManifest) [32]byte {
	return sha256.Sum256(appendTranscriptPart(ManifestTranscript(manifest), manifest.RootSignature))
}

// validateManifest checks a manifest under the pinned root it names. Either
// root of the set may sign; a root the set doesn't pin signs nothing.
func validateManifest(manifest SignedManifest, roots RootSet) error {
	root, pinned := roots.Root(manifest.RootKeyID)
	if !pinned || root.Suite != SuiteP256V1 || manifest.Version == 0 || manifest.NotBefore.IsZero() || manifest.ExpiresAt.IsZero() || !manifest.NotBefore.Before(manifest.ExpiresAt) || len(manifest.Keys) == 0 || len(manifest.Keys) > maxManifestKeys || !sortedManifestKeys(manifest.Keys) || !VerifyProtocolSignature(OperationManifestVerify, RoleRoot, root.PublicKey, ManifestTranscript(manifest), manifest.RootSignature) {
		return errors.New("invalid root-signed key manifest")
	}
	seen := make(map[string]struct{}, len(manifest.Keys))
	for _, key := range manifest.Keys {
		if !validKeyID(key.ID) || key.NotBefore.IsZero() || key.ExpiresAt.IsZero() || !key.NotBefore.Before(key.ExpiresAt) || key.NotBefore.Before(manifest.NotBefore) || key.ExpiresAt.After(manifest.ExpiresAt) || !validP256PublicKey(key.PublicKey) || (key.Purpose != PurposeBootstrapChallenge && key.Purpose != PurposeTrustPagination && key.Purpose != PurposeRecoveryAuth) || (key.Status != KeyActive && key.Status != KeyRevoked) {
			return errors.New("invalid manifest key")
		}
		if _, duplicate := seen[key.ID]; duplicate {
			return errors.New("duplicate manifest key")
		}
		seen[key.ID] = struct{}{}
		if key.PrivateKey != nil && !bytes.Equal(publicKeyBytes(&key.PrivateKey.PublicKey), key.PublicKey) {
			return errors.New("online key does not match manifest public key")
		}
	}
	return nil
}

func (service *ManifestService) ChallengeSigner(now time.Time) (ManifestKey, error) {
	manifest, err := service.current(now)
	if err != nil {
		return ManifestKey{}, err
	}
	for _, key := range manifest.Keys {
		if key.Purpose == PurposeBootstrapChallenge && key.Status == KeyActive && key.PrivateKey != nil && !now.Before(key.NotBefore) && now.Before(key.ExpiresAt) {
			return key, nil
		}
	}
	return ManifestKey{}, errors.New("no active bootstrap signing key")
}

func (service *ManifestService) PaginationSigner(now time.Time) (ManifestKey, error) {
	manifest, err := service.current(now)
	if err != nil {
		return ManifestKey{}, err
	}
	for _, key := range manifest.Keys {
		if key.Purpose == PurposeTrustPagination && key.Status == KeyActive && key.PrivateKey != nil && !now.Before(key.NotBefore) && now.Before(key.ExpiresAt) {
			return key, nil
		}
	}
	return ManifestKey{}, errors.New("no active pagination signing key")
}

func (service *ManifestService) RecoverySigner(now time.Time) (ManifestKey, error) {
	manifest, err := service.current(now)
	if err != nil {
		return ManifestKey{}, err
	}
	for _, key := range manifest.Keys {
		if key.Purpose == PurposeRecoveryAuth && key.Status == KeyActive && key.PrivateKey != nil && !now.Before(key.NotBefore) && now.Before(key.ExpiresAt) {
			return key, nil
		}
	}
	return ManifestKey{}, errors.New("no active recovery-authorization signing key")
}

// RecoveryVerificationKey selects an offline-root-authenticated recovery
// authority that was active at the signed authorization's issue time. The
// private scalar is not required for verification and may already have rotated
// out of the current online ring.
func (service *ManifestService) RecoveryVerificationKey(keyID string, at time.Time) (ManifestKey, error) {
	for _, manifest := range service.manifests {
		if at.Before(manifest.NotBefore) || !at.Before(manifest.ExpiresAt) {
			continue
		}
		for _, key := range manifest.Keys {
			if key.ID == keyID && key.Purpose == PurposeRecoveryAuth && key.Status == KeyActive && !at.Before(key.NotBefore) && at.Before(key.ExpiresAt) {
				return key, nil
			}
		}
	}
	return ManifestKey{}, errors.New("no authenticated recovery verification key")
}

func (service *ManifestService) current(now time.Time) (SignedManifest, error) {
	for _, manifest := range service.manifests {
		if !now.Before(manifest.NotBefore) && now.Before(manifest.ExpiresAt) {
			return manifest, nil
		}
	}
	return SignedManifest{}, errors.New("no currently valid key manifest")
}

// Distribution returns the highest valid manifest followed by independently
// verifiable valid overlaps, each preserving version-descending stable order.
func (service *ManifestService) Distribution(now time.Time) (SignedManifest, []SignedManifest, error) {
	current, err := service.current(now)
	if err != nil {
		return SignedManifest{}, nil, err
	}
	overlap := make([]SignedManifest, 0, maxManifestOverlap)
	for _, manifest := range service.manifests {
		if manifest.Version == current.Version || now.Before(manifest.NotBefore) || !now.Before(manifest.ExpiresAt) {
			continue
		}
		overlap = append(overlap, manifest)
		if len(overlap) == maxManifestOverlap {
			break
		}
	}
	return current, overlap, nil
}

func publicKeyBytes(key *ecdsa.PublicKey) []byte {
	return elliptic.Marshal(elliptic.P256(), key.X, key.Y)
}
