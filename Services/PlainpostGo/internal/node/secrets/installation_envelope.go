package secrets

import (
	"crypto/rand"
	"crypto/sha256"
	"io"
)

// installationAlgorithm is deliberately separate from the account/mailbox
// secret envelope. Installation identity exists before an account does.
const installationAlgorithm = "aes-256-gcm+hkdf-sha256-installation-envelope-v1"

const installationSingletonID uint16 = 1

type installationEnvelope struct {
	algorithm                       string
	revision                        uint64
	payloadNonce, payloadCiphertext []byte
	keyVersion                      KeyVersion
	wrapNonce, wrappedDataKey       []byte
}

func installationAAD(label string, revision uint64, version *KeyVersion, value *installationEnvelope) []byte {
	b := lp(nil, []byte(label))
	b = lp(b, u16(1))
	b = lp(b, u16(installationSingletonID))
	b = lp(b, u64(revision))
	b = lp(b, []byte(installationAlgorithm))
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

func sealInstallationEnvelope(revision uint64, plaintext []byte, version KeyVersion, master *[32]byte, entropy io.Reader) (installationEnvelope, error) {
	var result installationEnvelope
	if revision == 0 || !version.valid() || len(plaintext) < 1 || len(plaintext) > 131072 {
		return result, ErrInvalid
	}
	if entropy == nil {
		entropy = rand.Reader
	}
	var dataKey [32]byte
	defer wipe(wipeSealDataKey, dataKey[:])
	if _, err := io.ReadFull(entropy, dataKey[:]); err != nil {
		return result, ErrUnavailable
	}
	result.payloadNonce = make([]byte, 12)
	if _, err := io.ReadFull(entropy, result.payloadNonce); err != nil {
		return result, ErrUnavailable
	}
	payload, err := aesGCM(dataKey[:], result.payloadNonce, plaintext, installationAAD("Plainpost.NodeInstallationState.Payload.v1", revision, nil, nil))
	if err != nil {
		return result, ErrUnavailable
	}
	result.algorithm = installationAlgorithm
	result.revision = revision
	result.payloadCiphertext = payload
	result.keyVersion = version
	result.wrapNonce = make([]byte, 12)
	if _, err := io.ReadFull(entropy, result.wrapNonce); err != nil {
		return installationEnvelope{}, ErrUnavailable
	}
	wrapKey, err := derive(master, "Plainpost.NodeInstallationState.WrapKey.v1", version)
	if err != nil {
		return installationEnvelope{}, err
	}
	defer wipe(wipeSealWrappingKey, wrapKey[:])
	wrapped, err := aesGCM(wrapKey[:], result.wrapNonce, dataKey[:], installationAAD("Plainpost.NodeInstallationState.Wrap.v1", revision, &version, &result))
	if err != nil {
		return installationEnvelope{}, ErrUnavailable
	}
	result.wrappedDataKey = wrapped
	return result, nil
}

func openInstallationEnvelope(value installationEnvelope, master *[32]byte) ([]byte, error) {
	if value.algorithm != installationAlgorithm || value.revision == 0 || !value.keyVersion.valid() || len(value.payloadNonce) != 12 || len(value.payloadCiphertext) < 17 || len(value.payloadCiphertext) > 131088 || len(value.wrapNonce) != 12 || len(value.wrappedDataKey) != 48 {
		return nil, ErrCorrupt
	}
	wrapKey, err := derive(master, "Plainpost.NodeInstallationState.WrapKey.v1", value.keyVersion)
	if err != nil {
		return nil, err
	}
	defer wipe(wipeOpenWrappingKey, wrapKey[:])
	dataKey, err := openGCM(wrapKey[:], value.wrapNonce, value.wrappedDataKey, installationAAD("Plainpost.NodeInstallationState.Wrap.v1", value.revision, &value.keyVersion, &value))
	if err != nil || len(dataKey) != 32 {
		return nil, ErrCorrupt
	}
	defer wipe(wipeOpenDataKey, dataKey)
	plaintext, err := openGCM(dataKey, value.payloadNonce, value.payloadCiphertext, installationAAD("Plainpost.NodeInstallationState.Payload.v1", value.revision, nil, nil))
	if err != nil {
		return nil, ErrCorrupt
	}
	return plaintext, nil
}

func rewrapInstallationEnvelope(value installationEnvelope, oldMaster *[32]byte, target KeyVersion, newMaster *[32]byte, entropy io.Reader) (installationEnvelope, error) {
	if value.algorithm != installationAlgorithm || !target.valid() {
		return installationEnvelope{}, ErrInvalid
	}
	oldWrap, err := derive(oldMaster, "Plainpost.NodeInstallationState.WrapKey.v1", value.keyVersion)
	if err != nil {
		return installationEnvelope{}, err
	}
	defer wipe(wipeRewrapOldWrappingKey, oldWrap[:])
	dataKey, err := openGCM(oldWrap[:], value.wrapNonce, value.wrappedDataKey, installationAAD("Plainpost.NodeInstallationState.Wrap.v1", value.revision, &value.keyVersion, &value))
	if err != nil || len(dataKey) != 32 {
		return installationEnvelope{}, ErrCorrupt
	}
	defer wipe(wipeRewrapDataKey, dataKey)
	if entropy == nil {
		entropy = rand.Reader
	}
	next := cloneInstallationEnvelope(value)
	next.keyVersion = target
	next.wrapNonce = make([]byte, 12)
	if _, err := io.ReadFull(entropy, next.wrapNonce); err != nil {
		return installationEnvelope{}, ErrUnavailable
	}
	newWrap, err := derive(newMaster, "Plainpost.NodeInstallationState.WrapKey.v1", target)
	if err != nil {
		return installationEnvelope{}, err
	}
	defer wipe(wipeRewrapNewWrappingKey, newWrap[:])
	next.wrappedDataKey, err = aesGCM(newWrap[:], next.wrapNonce, dataKey, installationAAD("Plainpost.NodeInstallationState.Wrap.v1", next.revision, &target, &next))
	if err != nil {
		return installationEnvelope{}, ErrUnavailable
	}
	return next, nil
}

func cloneInstallationEnvelope(value installationEnvelope) installationEnvelope {
	value.payloadNonce = append([]byte(nil), value.payloadNonce...)
	value.payloadCiphertext = append([]byte(nil), value.payloadCiphertext...)
	value.wrapNonce = append([]byte(nil), value.wrapNonce...)
	value.wrappedDataKey = append([]byte(nil), value.wrappedDataKey...)
	return value
}
