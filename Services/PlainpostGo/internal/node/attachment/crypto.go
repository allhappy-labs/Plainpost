package attachment

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"io"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
	"golang.org/x/crypto/hkdf"
)

const (
	// The locator subkey is derived from the locator key, which is never
	// rotated: blob IDs stay the same across wrap-root rotations.
	attachmentBlobLocatorLabel = "plainpost/attachment/blob-locator/v1"
	// The wrap subkeys are derived from one generation of the wrap root,
	// with info = label ‖ u64be(generation).
	attachmentBlobWrapLabel = "plainpost/attachment/blob-wrap/v2"
	attachmentRefWrapLabel  = "plainpost/attachment/ref-wrap/v2"

	// wrappedKeySize is a stored wrapper's ciphertext column:
	// u64be(wrap generation) ‖ AES-256-GCM(data key) (32 + 16 bytes).
	wrappedKeySize = 8 + 48
)

// wrapRoot is one generation of the account's attachment wrap root.
type wrapRoot struct {
	generation uint64
	key        [32]byte
}

// attachmentRoots is the account's attachment key material as stored: the
// locator key, and the wrap root's current generation and, while a rotation
// rewraps, the previous one (generation 0: none).
type attachmentRoots struct {
	locator  [32]byte
	current  wrapRoot
	previous wrapRoot
}

func (r *attachmentRoots) wipe() {
	wipeBytes(r.locator[:])
	wipeBytes(r.current.key[:])
	wipeBytes(r.previous.key[:])
}

// wrapKeys are the two wrap subkeys of one wrap-root generation.
type wrapKeys struct {
	generation uint64
	blobWrap   [32]byte
	refWrap    [32]byte
}

type attachmentSubkeys struct {
	locator  [32]byte
	current  wrapKeys
	previous wrapKeys // generation 0: none
}

// wrapFor returns the wrap subkeys of generation: the current or the previous
// one. Any other generation is ErrUnavailable, not ErrCorrupt: a wrapper read
// before a rotation rewrapped it, or keys taken before a rotation minted its
// generation, are both stale, and a later read with fresh keys opens it. (A
// wrapper's generation is authenticated only once its keys are found, so a
// tampered generation also reads as unavailable.)
func (k attachmentSubkeys) wrapFor(generation uint64) (wrapKeys, error) {
	switch {
	case generation != 0 && generation == k.current.generation:
		return k.current, nil
	case generation != 0 && generation == k.previous.generation:
		return k.previous, nil
	}
	return wrapKeys{}, ErrUnavailable
}

func deriveAttachmentSubkeys(roots attachmentRoots) (attachmentSubkeys, error) {
	var result attachmentSubkeys
	if roots.current.generation == 0 || (roots.previous.generation != 0 && roots.previous.generation >= roots.current.generation) {
		return attachmentSubkeys{}, ErrCorrupt
	}
	fail := func() (attachmentSubkeys, error) {
		wipeAttachmentSubkeys(&result)
		return attachmentSubkeys{}, ErrUnavailable
	}
	if err := hkdfInto(&result.locator, roots.locator, []byte(attachmentBlobLocatorLabel)); err != nil {
		return fail()
	}
	var err error
	if result.current, err = deriveWrapKeys(roots.current); err != nil {
		return fail()
	}
	if roots.previous.generation != 0 {
		if result.previous, err = deriveWrapKeys(roots.previous); err != nil {
			return fail()
		}
	}
	return result, nil
}

func deriveWrapKeys(root wrapRoot) (wrapKeys, error) {
	result := wrapKeys{generation: root.generation}
	for _, output := range []struct {
		label string
		dst   *[32]byte
	}{
		{attachmentBlobWrapLabel, &result.blobWrap},
		{attachmentRefWrapLabel, &result.refWrap},
	} {
		info := appendU64([]byte(output.label), root.generation)
		if err := hkdfInto(output.dst, root.key, info); err != nil {
			wipeBytes(result.blobWrap[:])
			wipeBytes(result.refWrap[:])
			return wrapKeys{}, ErrUnavailable
		}
	}
	return result, nil
}

func hkdfInto(dst *[32]byte, secret [32]byte, info []byte) error {
	_, err := io.ReadFull(hkdf.New(sha256.New, secret[:], nil, info), dst[:])
	return err
}

func deriveBlobID(locator [32]byte, account identity.AccountID, digest [32]byte, size uint64) BlobKey {
	mac := hmac.New(sha256.New, locator[:])
	input := make([]byte, 0, 4+len("plainpost-attachment-blob-id-v1")+4+16+4+len(digest)+8)
	input = appendLP(input, []byte("plainpost-attachment-blob-id-v1"))
	accountUUID := uuid.UUID(account)
	input = appendLP(input, accountUUID[:])
	input = appendLP(input, digest[:])
	var encodedSize [8]byte
	binary.BigEndian.PutUint64(encodedSize[:], size)
	input = append(input, encodedSize[:]...)
	_, _ = mac.Write(input)
	var result BlobKey
	copy(result.bytes[:], mac.Sum(nil))
	wipeBytes(input)
	return result
}

func appendLP(dst, value []byte) []byte {
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(value)))
	dst = append(dst, length[:]...)
	return append(dst, value...)
}

// A wrapper's ciphertext is u64be(wrap generation) ‖ AES-256-GCM(data key);
// the generation names the wrap-root generation that sealed it and is bound
// in its additional data.
type canonicalWrapper struct {
	nonce      [12]byte
	ciphertext [wrappedKeySize]byte
}

func (w canonicalWrapper) generation() uint64 { return binary.BigEndian.Uint64(w.ciphertext[:8]) }

type referenceWrapper struct {
	nonce      [12]byte
	ciphertext [wrappedKeySize]byte
}

func (w referenceWrapper) generation() uint64 { return binary.BigEndian.Uint64(w.ciphertext[:8]) }

func wrapCanonicalDataKey(keys wrapKeys, account identity.AccountID, blob BlobKey, envelope blobEnvelope, candidate *blobCandidate, nonce [12]byte) (canonicalWrapper, error) {
	if candidate == nil || !envelope.matchesCandidate(candidate) || keys.generation == 0 {
		return canonicalWrapper{}, ErrInvalid
	}
	aead, err := newGCM(keys.blobWrap)
	if err != nil {
		return canonicalWrapper{}, ErrUnavailable
	}
	sealed := aead.Seal(nil, nonce[:], candidate.dataKey[:], canonicalWrapperAAD(account, keys.generation, blob, envelope))
	defer wipeBytes(sealed)
	if len(sealed) != wrappedKeySize-8 {
		return canonicalWrapper{}, ErrUnavailable
	}
	var result canonicalWrapper
	result.nonce = nonce
	binary.BigEndian.PutUint64(result.ciphertext[:8], keys.generation)
	copy(result.ciphertext[8:], sealed)
	return result, nil
}

// unwrapCanonicalDataKey opens wrapped under the wrap generation it names.
func unwrapCanonicalDataKey(keys attachmentSubkeys, account identity.AccountID, blob BlobKey, envelope blobEnvelope, wrapped canonicalWrapper) ([32]byte, error) {
	generation := wrapped.generation()
	wrap, err := keys.wrapFor(generation)
	if err != nil {
		return [32]byte{}, err
	}
	aead, err := newGCM(wrap.blobWrap)
	if err != nil {
		return [32]byte{}, ErrUnavailable
	}
	plain, err := aead.Open(nil, wrapped.nonce[:], wrapped.ciphertext[8:], canonicalWrapperAAD(account, generation, blob, envelope))
	if err != nil || len(plain) != 32 {
		wipeBytes(plain)
		return [32]byte{}, ErrCorrupt
	}
	var result [32]byte
	copy(result[:], plain)
	wipeBytes(plain)
	return result, nil
}

// generation is the binding's descriptor generation; the wrap generation is
// keys'.
func wrapReferenceDataKey(keys wrapKeys, ref AttachmentRef, generation uint64, blob BlobKey, envelope blobEnvelope, candidate *blobCandidate, nonce [12]byte) (referenceWrapper, error) {
	if ref.validate() != nil || generation == 0 || keys.generation == 0 || candidate == nil || !envelope.matchesCandidate(candidate) {
		return referenceWrapper{}, ErrInvalid
	}
	aead, err := newGCM(keys.refWrap)
	if err != nil {
		return referenceWrapper{}, ErrUnavailable
	}
	sealed := aead.Seal(nil, nonce[:], candidate.dataKey[:], referenceWrapperAAD(ref, generation, keys.generation, blob, envelope))
	defer wipeBytes(sealed)
	if len(sealed) != wrappedKeySize-8 {
		return referenceWrapper{}, ErrUnavailable
	}
	var result referenceWrapper
	result.nonce = nonce
	binary.BigEndian.PutUint64(result.ciphertext[:8], keys.generation)
	copy(result.ciphertext[8:], sealed)
	return result, nil
}

// unwrapReferenceDataKey opens wrapped under the wrap generation it names.
func unwrapReferenceDataKey(keys attachmentSubkeys, ref AttachmentRef, generation uint64, blob BlobKey, envelope blobEnvelope, wrapped referenceWrapper) ([32]byte, error) {
	if ref.validate() != nil || generation == 0 {
		return [32]byte{}, ErrInvalid
	}
	wrapGeneration := wrapped.generation()
	wrap, err := keys.wrapFor(wrapGeneration)
	if err != nil {
		return [32]byte{}, err
	}
	aead, err := newGCM(wrap.refWrap)
	if err != nil {
		return [32]byte{}, ErrUnavailable
	}
	plain, err := aead.Open(nil, wrapped.nonce[:], wrapped.ciphertext[8:], referenceWrapperAAD(ref, generation, wrapGeneration, blob, envelope))
	if err != nil || len(plain) != 32 {
		wipeBytes(plain)
		return [32]byte{}, ErrCorrupt
	}
	var result [32]byte
	copy(result[:], plain)
	wipeBytes(plain)
	return result, nil
}

func canonicalWrapperAAD(account identity.AccountID, wrapGeneration uint64, blob BlobKey, envelope blobEnvelope) []byte {
	accountUUID := uuid.UUID(account)
	data := make([]byte, 0, 256)
	data = appendLP(data, []byte("plainpost-attachment-canonical-wrap-v2"))
	data = appendLP(data, accountUUID[:])
	data = appendU64(data, wrapGeneration)
	data = appendLP(data, blob.bytes[:])
	data = appendLP(data, envelope.plaintextDigest[:])
	data = appendU64(data, envelope.plaintextSize)
	data = appendLP(data, envelope.objectID[:])
	data = appendU32(data, attachmentFormat)
	data = appendU32(data, attachmentChunkSize)
	data = appendLP(data, envelope.ciphertextDigest[:])
	return appendU64(data, envelope.ciphertextSize)
}

func referenceWrapperAAD(ref AttachmentRef, generation, wrapGeneration uint64, blob BlobKey, envelope blobEnvelope) []byte {
	accountUUID := uuid.UUID(ref.account)
	data := make([]byte, 0, 384)
	data = appendLP(data, []byte("plainpost-attachment-ref-wrap-v2"))
	data = appendLP(data, accountUUID[:])
	data = appendLP(data, ref.logicalMailbox[:])
	data = appendLP(data, []byte(ref.messageID))
	data = appendLP(data, []byte(ref.partPath))
	data = appendU64(data, generation)
	data = appendU64(data, wrapGeneration)
	data = appendLP(data, blob.bytes[:])
	data = appendLP(data, envelope.plaintextDigest[:])
	data = appendU64(data, envelope.plaintextSize)
	data = appendLP(data, envelope.objectID[:])
	data = appendU32(data, attachmentFormat)
	data = appendU32(data, attachmentChunkSize)
	data = appendLP(data, envelope.ciphertextDigest[:])
	return appendU64(data, envelope.ciphertextSize)
}

func appendU32(dst []byte, value uint32) []byte {
	var encoded [4]byte
	binary.BigEndian.PutUint32(encoded[:], value)
	return append(dst, encoded[:]...)
}

func appendU64(dst []byte, value uint64) []byte {
	var encoded [8]byte
	binary.BigEndian.PutUint64(encoded[:], value)
	return append(dst, encoded[:]...)
}

func newGCM(key [32]byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func constantTimeEqual(left, right []byte) bool {
	return len(left) == len(right) && subtle.ConstantTimeCompare(left, right) == 1
}

func wipeBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
