package enrollment

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
)

// bootstrapProfileKind is the owner's v3 Server Setup file, the pair of the
// v3 verifier (bootstrapDescriptorKind).
const bootstrapProfileKind = "sync-node.bootstrap-profile.v3"

// maxBootstrapRandomAttempts bounds the redraws of an all-zero capability ID
// or capability, as provision-owner-bootstrap.py does.
const maxBootstrapRandomAttempts = 16

// IssuedBootstrap is one genesis capability: the owner's Server Setup file
// (sync-node.bootstrap-profile.v3, newline-terminated) and its verifier
// (sync-node.bootstrap-verifier.v3), byte for byte what
// Deploy/sync-node/scripts/provision-owner-bootstrap.py writes for the same
// identity, origin and randomness. ProfileWire holds the raw capability:
// callers wipe it once delivered.
type IssuedBootstrap struct {
	ProfileWire, VerifierWire []byte
}

type bootstrapProfileDocument struct {
	Capability       string `json:"capability"`
	CapabilityID     string `json:"capabilityID"`
	CanonicalOrigin  string `json:"canonicalOrigin"`
	Kind             string `json:"kind"`
	NodeDeviceID     string `json:"nodeDeviceID"`
	Purpose          string `json:"purpose"`
	SigningKeyDigest string `json:"signingKeyDigest"`
}

// IssueGenesisBootstrap draws a new single-use genesis capability for the
// Node whose public identity is public, at origin, which must be a canonical
// public origin (CanonicalEndpoint). random supplies the capability ID (16
// bytes) and then the capability (32 bytes), each redrawn while all zero.
func IssueGenesisBootstrap(public PublicIdentity, origin string, random io.Reader) (IssuedBootstrap, error) {
	if canonical, err := CanonicalEndpoint(origin); err != nil || canonical != origin {
		return IssuedBootstrap{}, errors.New("bootstrap origin is not canonical")
	}
	if public.NodeID.IsZero() || len(public.SigningPublic) != 65 || public.SigningPublic[0] != 4 || random == nil {
		return IssuedBootstrap{}, ErrRejected
	}
	var id BootstrapCapabilityID
	if err := readNonzero(random, id[:]); err != nil {
		return IssuedBootstrap{}, err
	}
	capability := make([]byte, 32)
	defer wipe(capability)
	if err := readNonzero(random, capability); err != nil {
		return IssuedBootstrap{}, err
	}
	verifier, err := BootstrapCapabilityVerifier(id, capability)
	if err != nil {
		return IssuedBootstrap{}, err
	}
	digest := sha256.Sum256(public.SigningPublic)
	document := bootstrapDescriptorDocument{
		CapabilityID:       id.String(),
		CapabilityVerifier: base64.RawURLEncoding.EncodeToString(verifier[:]),
		CanonicalOrigin:    origin,
		Kind:               bootstrapDescriptorKind,
		NodeDeviceID:       public.NodeID.String(),
		Purpose:            BootstrapPurposeGenesis,
		SigningKeyDigest:   base64.RawURLEncoding.EncodeToString(digest[:]),
	}
	verifierWire, err := json.Marshal(document)
	if err != nil {
		return IssuedBootstrap{}, ErrRejected
	}
	// The profile's only copy of the capability is the returned wire: the
	// encoded string is built into it and the intermediate buffer wiped.
	encoded := make([]byte, base64.RawURLEncoding.EncodedLen(len(capability)))
	defer wipe(encoded)
	base64.RawURLEncoding.Encode(encoded, capability)
	rest, err := json.Marshal(bootstrapProfileDocument{
		CapabilityID: document.CapabilityID, CanonicalOrigin: origin, Kind: bootstrapProfileKind,
		NodeDeviceID: document.NodeDeviceID, Purpose: BootstrapPurposeGenesis, SigningKeyDigest: document.SigningKeyDigest,
	})
	// rest starts {"capability":"", (an empty capability): splice the
	// encoded capability in, so no Go string ever holds it.
	const prefix = `{"capability":"`
	if err != nil || !bytes.HasPrefix(rest, []byte(prefix+`",`)) {
		return IssuedBootstrap{}, ErrRejected
	}
	profile := make([]byte, 0, len(rest)+len(encoded)+1)
	profile = append(profile, prefix...)
	profile = append(profile, encoded...)
	profile = append(profile, rest[len(prefix):]...)
	profile = append(profile, '\n')
	return IssuedBootstrap{ProfileWire: profile, VerifierWire: verifierWire}, nil
}

// readNonzero fills value from random, redrawing an all-zero draw up to
// maxBootstrapRandomAttempts times.
func readNonzero(random io.Reader, value []byte) error {
	for range maxBootstrapRandomAttempts {
		if _, err := io.ReadFull(random, value); err != nil {
			return errors.New("bootstrap randomness is unavailable")
		}
		if !allZero(value) {
			return nil
		}
	}
	return errors.New("bootstrap randomness is unavailable")
}
