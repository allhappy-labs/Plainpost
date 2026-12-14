package secrets

import (
	"crypto/rand"
	"crypto/sha256"
	"io"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// boundSingletonEnvelope is the encrypted envelope of an account- and
// Node-bound singleton (the trust head, the Central link).
type boundSingletonEnvelope installationEnvelope

// boundSingletonSpec names one account- and Node-bound encrypted singleton
// table's algorithm and domain-separation labels. Each singleton has its own
// spec so an envelope can never be opened as another singleton's.
type boundSingletonSpec struct {
	algorithm, payloadLabel, wrapLabel, wrapKeyLabel string
	// maxPlaintext bounds the sealed payload; its row's check (payload
	// plaintext plus the 16-byte tag) is the same bound.
	maxPlaintext int
}

func boundSingletonAAD(spec boundSingletonSpec, label string, revision uint64, account identity.AccountID, node identity.DeviceID, version *KeyVersion, value *boundSingletonEnvelope) []byte {
	b := lp(nil, []byte(label))
	b = lp(b, u16(1))
	b = lp(b, account[:])
	b = lp(b, node[:])
	b = lp(b, u64(revision))
	b = lp(b, []byte(spec.algorithm))
	if version != nil {
		b = lp(b, u64(uint64(*version)))
	}
	if value != nil {
		b = lp(b, value.payloadNonce)
		digest := sha256.Sum256(value.payloadCiphertext)
		b = lp(b, digest[:])
	}
	return b
}

func sealBoundSingletonEnvelope(spec boundSingletonSpec, revision uint64, plaintext []byte, account identity.AccountID, node identity.DeviceID, version KeyVersion, master *[32]byte, entropy io.Reader) (boundSingletonEnvelope, error) {
	if revision == 0 || account.IsZero() || node.IsZero() || !version.valid() || len(plaintext) == 0 || len(plaintext) > spec.maxPlaintext {
		return boundSingletonEnvelope{}, ErrInvalid
	}
	if entropy == nil {
		entropy = rand.Reader
	}
	var dataKey [32]byte
	defer wipe(wipeSealDataKey, dataKey[:])
	if _, err := io.ReadFull(entropy, dataKey[:]); err != nil {
		return boundSingletonEnvelope{}, ErrUnavailable
	}
	value := boundSingletonEnvelope{algorithm: spec.algorithm, revision: revision, keyVersion: version, payloadNonce: make([]byte, 12), wrapNonce: make([]byte, 12)}
	if _, err := io.ReadFull(entropy, value.payloadNonce); err != nil {
		return boundSingletonEnvelope{}, ErrUnavailable
	}
	payload, err := aesGCM(dataKey[:], value.payloadNonce, plaintext, boundSingletonAAD(spec, spec.payloadLabel, revision, account, node, nil, nil))
	if err != nil {
		return boundSingletonEnvelope{}, ErrUnavailable
	}
	value.payloadCiphertext = payload
	if _, err := io.ReadFull(entropy, value.wrapNonce); err != nil {
		return boundSingletonEnvelope{}, ErrUnavailable
	}
	wrapKey, err := derive(master, spec.wrapKeyLabel, version)
	if err != nil {
		return boundSingletonEnvelope{}, err
	}
	defer wipe(wipeSealWrappingKey, wrapKey[:])
	value.wrappedDataKey, err = aesGCM(wrapKey[:], value.wrapNonce, dataKey[:], boundSingletonAAD(spec, spec.wrapLabel, revision, account, node, &version, &value))
	if err != nil {
		return boundSingletonEnvelope{}, ErrUnavailable
	}
	return value, nil
}

func openBoundSingletonEnvelope(spec boundSingletonSpec, value boundSingletonEnvelope, account identity.AccountID, node identity.DeviceID, master *[32]byte) ([]byte, error) {
	if value.algorithm != spec.algorithm || value.revision == 0 || account.IsZero() || node.IsZero() || !value.keyVersion.valid() || len(value.payloadNonce) != 12 || len(value.payloadCiphertext) < 17 || len(value.payloadCiphertext) > spec.maxPlaintext+16 || len(value.wrapNonce) != 12 || len(value.wrappedDataKey) != 48 {
		return nil, ErrCorrupt
	}
	wrapKey, err := derive(master, spec.wrapKeyLabel, value.keyVersion)
	if err != nil {
		return nil, err
	}
	defer wipe(wipeOpenWrappingKey, wrapKey[:])
	dataKey, err := openGCM(wrapKey[:], value.wrapNonce, value.wrappedDataKey, boundSingletonAAD(spec, spec.wrapLabel, value.revision, account, node, &value.keyVersion, &value))
	if err != nil || len(dataKey) != 32 {
		return nil, ErrCorrupt
	}
	defer wipe(wipeOpenDataKey, dataKey)
	plain, err := openGCM(dataKey, value.payloadNonce, value.payloadCiphertext, boundSingletonAAD(spec, spec.payloadLabel, value.revision, account, node, nil, nil))
	if err != nil {
		return nil, ErrCorrupt
	}
	return plain, nil
}

func rewrapBoundSingletonEnvelope(spec boundSingletonSpec, value boundSingletonEnvelope, account identity.AccountID, node identity.DeviceID, oldMaster *[32]byte, target KeyVersion, newMaster *[32]byte, entropy io.Reader) (boundSingletonEnvelope, error) {
	if value.algorithm != spec.algorithm || account.IsZero() || node.IsZero() || !target.valid() {
		return boundSingletonEnvelope{}, ErrInvalid
	}
	oldWrap, err := derive(oldMaster, spec.wrapKeyLabel, value.keyVersion)
	if err != nil {
		return boundSingletonEnvelope{}, err
	}
	defer wipe(wipeRewrapOldWrappingKey, oldWrap[:])
	dataKey, err := openGCM(oldWrap[:], value.wrapNonce, value.wrappedDataKey, boundSingletonAAD(spec, spec.wrapLabel, value.revision, account, node, &value.keyVersion, &value))
	if err != nil || len(dataKey) != 32 {
		return boundSingletonEnvelope{}, ErrCorrupt
	}
	defer wipe(wipeRewrapDataKey, dataKey)
	if entropy == nil {
		entropy = rand.Reader
	}
	next := value
	next.keyVersion = target
	next.wrapNonce = make([]byte, 12)
	if _, err := io.ReadFull(entropy, next.wrapNonce); err != nil {
		return boundSingletonEnvelope{}, ErrUnavailable
	}
	wrapKey, err := derive(newMaster, spec.wrapKeyLabel, target)
	if err != nil {
		return boundSingletonEnvelope{}, err
	}
	defer wipe(wipeRewrapNewWrappingKey, wrapKey[:])
	next.wrappedDataKey, err = aesGCM(wrapKey[:], next.wrapNonce, dataKey, boundSingletonAAD(spec, spec.wrapLabel, next.revision, account, node, &target, &next))
	if err != nil {
		return boundSingletonEnvelope{}, ErrUnavailable
	}
	return next, nil
}
