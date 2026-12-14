package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"runtime"
	"strings"

	"golang.org/x/crypto/hkdf"
)

const algorithm = "aes-256-gcm+hkdf-sha256-envelope-v1"

type envelope struct {
	algorithm                       string
	revision                        uint64
	payloadNonce, payloadCiphertext []byte
	keyVersion                      KeyVersion
	wrapNonce, wrappedDataKey       []byte
}

func lp(dst []byte, value []byte) []byte {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(value)))
	dst = append(dst, n[:]...)
	return append(dst, value...)
}
func u16(v uint16) []byte { var b [2]byte; binary.BigEndian.PutUint16(b[:], v); return b[:] }
func u64(v uint64) []byte { var b [8]byte; binary.BigEndian.PutUint64(b[:], v); return b[:] }
func refAAD(label string, r SecretRef, revision uint64, version *KeyVersion, e *envelope) []byte {
	b := lp(nil, []byte(label))
	b = lp(b, u16(1))
	a := identityBytes(r)
	b = lp(b, a)
	b = lp(b, []byte(r.scope))
	mb := []byte{}
	if r.scope == "mailbox" {
		mb = r.mailbox.Bytes()
	} else if r.scope == "calendar" {
		mb = r.connection[:]
	}
	b = lp(b, mb)
	b = lp(b, []byte(r.kind))
	b = lp(b, u64(revision))
	if version != nil {
		b = lp(b, u64(uint64(*version)))
	}
	b = lp(b, []byte(algorithm))
	if e != nil {
		b = lp(b, e.payloadNonce)
		digest := sha256.Sum256(e.payloadCiphertext)
		b = lp(b, digest[:])
	}
	return b
}
func identityBytes(r SecretRef) []byte {
	value, _ := hex.DecodeString(strings.ReplaceAll(r.account.String(), "-", ""))
	return value
}
func derive(master *[32]byte, label string, version KeyVersion) ([32]byte, error) {
	var out [32]byte
	info := lp(nil, []byte(label))
	info = lp(info, u64(uint64(version)))
	if master == nil {
		return out, ErrKeyUnavailable
	}
	if _, err := io.ReadFull(hkdf.New(sha256.New, master[:], nil, info), out[:]); err != nil {
		return out, ErrUnavailable
	}
	return out, nil
}
func sealEnvelope(r SecretRef, revision uint64, plaintext []byte, version KeyVersion, master *[32]byte, entropy io.Reader) (envelope, error) {
	var e envelope
	if r.validate() != nil || revision == 0 || !version.valid() || len(plaintext) < 1 || len(plaintext) > 65536 {
		return e, ErrInvalid
	}
	if entropy == nil {
		entropy = rand.Reader
	}
	var dek [32]byte
	defer wipe(wipeSealDataKey, dek[:])
	e.payloadNonce = make([]byte, 12)
	e.wrapNonce = make([]byte, 12)
	if _, err := io.ReadFull(entropy, dek[:]); err != nil {
		return e, ErrUnavailable
	}
	if _, err := io.ReadFull(entropy, e.payloadNonce); err != nil {
		return e, ErrUnavailable
	}
	w, err := derive(master, "Plainpost.NodeSecret.WrapKey.v1", version)
	if err != nil {
		return e, err
	}
	defer wipe(wipeSealWrappingKey, w[:])
	payload, err := aesGCM(dek[:], e.payloadNonce, plaintext, refAAD("Plainpost.NodeSecret.Payload.v1", r, revision, nil, nil))
	if err != nil {
		return e, ErrUnavailable
	}
	e.algorithm = algorithm
	e.revision = revision
	e.payloadCiphertext = payload
	e.keyVersion = version
	if _, err := io.ReadFull(entropy, e.wrapNonce); err != nil {
		return envelope{}, ErrUnavailable
	}
	e.wrappedDataKey, err = aesGCM(w[:], e.wrapNonce, dek[:], refAAD("Plainpost.NodeSecret.Wrap.v1", r, revision, &version, &e))
	if err != nil {
		return envelope{}, ErrUnavailable
	}
	return e, nil
}
func aesGCM(key, nonce, plain, aad []byte) ([]byte, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(b)
	if err != nil {
		return nil, err
	}
	if len(nonce) != g.NonceSize() {
		return nil, ErrCorrupt
	}
	return g.Seal(nil, nonce, plain, aad), nil
}
func openEnvelope(r SecretRef, e envelope, master *[32]byte) ([]byte, error) {
	if r.validate() != nil || e.algorithm != algorithm || e.revision == 0 || !e.keyVersion.valid() || len(e.payloadNonce) != 12 || len(e.wrapNonce) != 12 || len(e.wrappedDataKey) != 48 || len(e.payloadCiphertext) < 17 || len(e.payloadCiphertext) > 65552 {
		return nil, ErrCorrupt
	}
	w, err := derive(master, "Plainpost.NodeSecret.WrapKey.v1", e.keyVersion)
	if err != nil {
		return nil, err
	}
	defer wipe(wipeOpenWrappingKey, w[:])
	dek, err := openGCM(w[:], e.wrapNonce, e.wrappedDataKey, refAAD("Plainpost.NodeSecret.Wrap.v1", r, e.revision, &e.keyVersion, &e))
	if err != nil || len(dek) != 32 {
		return nil, ErrCorrupt
	}
	defer wipe(wipeOpenDataKey, dek)
	p, err := openGCM(dek, e.payloadNonce, e.payloadCiphertext, refAAD("Plainpost.NodeSecret.Payload.v1", r, e.revision, nil, nil))
	if err != nil {
		return nil, ErrCorrupt
	}
	return p, nil
}

func rewrapEnvelope(r SecretRef, e envelope, oldMaster *[32]byte, target KeyVersion, newMaster *[32]byte, entropy io.Reader) (envelope, error) {
	if target == 0 || e.algorithm != algorithm {
		return envelope{}, ErrInvalid
	}
	oldWrap, err := derive(oldMaster, "Plainpost.NodeSecret.WrapKey.v1", e.keyVersion)
	if err != nil {
		return envelope{}, err
	}
	defer wipe(wipeRewrapOldWrappingKey, oldWrap[:])
	dataKey, err := openGCM(oldWrap[:], e.wrapNonce, e.wrappedDataKey, refAAD("Plainpost.NodeSecret.Wrap.v1", r, e.revision, &e.keyVersion, &e))
	if err != nil || len(dataKey) != 32 {
		return envelope{}, ErrCorrupt
	}
	defer wipe(wipeRewrapDataKey, dataKey)
	if entropy == nil {
		entropy = rand.Reader
	}
	next := e
	next.keyVersion = target
	next.wrapNonce = make([]byte, 12)
	if _, err = io.ReadFull(entropy, next.wrapNonce); err != nil {
		return envelope{}, ErrUnavailable
	}
	newWrap, err := derive(newMaster, "Plainpost.NodeSecret.WrapKey.v1", target)
	if err != nil {
		return envelope{}, err
	}
	defer wipe(wipeRewrapNewWrappingKey, newWrap[:])
	next.wrappedDataKey, err = aesGCM(newWrap[:], next.wrapNonce, dataKey, refAAD("Plainpost.NodeSecret.Wrap.v1", r, next.revision, &target, &next))
	if err != nil {
		return envelope{}, ErrUnavailable
	}
	return next, nil
}
func openGCM(key, nonce, ciphertext, aad []byte) ([]byte, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(b)
	if err != nil || len(nonce) != 12 {
		return nil, ErrCorrupt
	}
	return g.Open(nil, nonce, ciphertext, aad)
}

type wipeBuffer string

const (
	wipeSealDataKey               wipeBuffer = "seal-data-key"
	wipeSealWrappingKey           wipeBuffer = "seal-wrapping-key"
	wipeOpenWrappingKey           wipeBuffer = "open-wrapping-key"
	wipeOpenDataKey               wipeBuffer = "open-data-key"
	wipeRewrapOldWrappingKey      wipeBuffer = "rewrap-old-wrapping-key"
	wipeRewrapDataKey             wipeBuffer = "rewrap-data-key"
	wipeRewrapNewWrappingKey      wipeBuffer = "rewrap-new-wrapping-key"
	wipeFileReadBuffer            wipeBuffer = "file-read-buffer"
	wipeFileReadKey               wipeBuffer = "file-read-key"
	wipeFileSourceCurrent         wipeBuffer = "file-source-current-key"
	wipeFileSourcePrevious        wipeBuffer = "file-source-previous-key"
	wipeFileSourceOutputCurrent   wipeBuffer = "file-source-output-current-key"
	wipeFileSourceOutputPrevious  wipeBuffer = "file-source-output-previous-key"
	wipeKeyCheckSealDerived       wipeBuffer = "key-check-seal-derived-key"
	wipeKeyCheckOpenDerived       wipeBuffer = "key-check-open-derived-key"
	wipeKeyCheckPlaintext         wipeBuffer = "key-check-plaintext"
	wipeStoreConstructorCurrent   wipeBuffer = "store-constructor-current-key"
	wipeStoreConstructorPrevious  wipeBuffer = "store-constructor-previous-key"
	wipeStoreInitializeNonce      wipeBuffer = "store-initialize-key-check-nonce"
	wipeStoreInitializeCiphertext wipeBuffer = "store-initialize-key-check-ciphertext"
	wipeStoreRetiredPrevious      wipeBuffer = "store-retired-previous-key"
	wipeStorePutPlaintext         wipeBuffer = "store-put-plaintext-copy"
	wipeStorePutPayloadNonce      wipeBuffer = "store-put-payload-nonce"
	wipeStorePutPayloadCiphertext wipeBuffer = "store-put-payload-ciphertext"
	wipeStorePutWrapNonce         wipeBuffer = "store-put-wrap-nonce"
	wipeStorePutWrappedKey        wipeBuffer = "store-put-wrapped-data-key"
	wipeStoreGetPlaintext         wipeBuffer = "store-get-invalid-plaintext"
	wipeStoreRotationNonce        wipeBuffer = "store-rotation-key-check-nonce"
	wipeStoreRotationCiphertext   wipeBuffer = "store-rotation-key-check-ciphertext"
	wipeStoreRotationWrapNonce    wipeBuffer = "store-rotation-wrap-nonce"
	wipeStoreRotationWrappedKey   wipeBuffer = "store-rotation-wrapped-data-key"
	wipeStoreCloseCurrent         wipeBuffer = "store-close-current-key"
	wipeStoreClosePrevious        wipeBuffer = "store-close-previous-key"
)

func wipe(name wipeBuffer, value []byte) {
	for i := range value {
		value[i] = 0
	}
	runtime.KeepAlive(value)
	if wipeObserver != nil {
		wipeObserver(name, value)
	}
}

// wipeObserver is an in-package test seam. Production leaves it nil.
var wipeObserver func(wipeBuffer, []byte)
