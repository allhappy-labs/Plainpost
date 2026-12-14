package attachment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"strconv"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

// TestBlobIDIsAccountKeyedContentAddress catches a raw digest, globally keyed,
// or size-free storage locator. The expected value is an independently frozen
// HMAC-SHA-256 vector, not calculated by the code under test.
func TestBlobIDIsAccountKeyedContentAddress(t *testing.T) {
	root := fixedRootKey()
	keys, err := deriveAttachmentSubkeys(testRoots(root))
	if err != nil {
		t.Fatal("deriveAttachmentSubkeys rejected a fixed valid root")
	}
	account := testAttachmentAccount()
	digest := sha256.Sum256([]byte("abc"))
	got := deriveBlobID(keys.locator, account, digest, 3)
	const wantHex = "abec805b74d86f06b3b7e7dc32bd9fbe8fb06acbaf4f3a51d9da813cf7dfaa37"
	want, err := hex.DecodeString(wantHex)
	if err != nil {
		t.Fatal("fixed vector must decode")
	}
	if !bytes.Equal(got.bytes[:], want) {
		t.Fatal("blob ID did not match the frozen account-keyed vector")
	}
	otherAccount := account
	otherAccount[15]++
	otherRoot := root
	otherRoot[0]++
	otherKeys, err := deriveAttachmentSubkeys(testRoots(otherRoot))
	if err != nil {
		t.Fatal("deriveAttachmentSubkeys rejected a fixed valid root")
	}
	for _, candidate := range []BlobKey{
		deriveBlobID(keys.locator, otherAccount, digest, 3),
		deriveBlobID(otherKeys.locator, account, digest, 3),
		deriveBlobID(keys.locator, account, sha256.Sum256([]byte("abd")), 3),
		deriveBlobID(keys.locator, account, digest, 4),
	} {
		if candidate == got {
			t.Fatal("blob ID ignored a required locator input")
		}
	}
}

// TestAttachmentSubkeysAreDomainSeparated catches an accidental shared HKDF
// label between locator and the two different envelope authorization uses,
// and a wrap generation left out of the wrap subkeys' info.
func TestAttachmentSubkeysAreDomainSeparated(t *testing.T) {
	roots := testRoots(fixedRootKey())
	roots.previous = roots.current
	roots.current.generation = 2
	keys, err := deriveAttachmentSubkeys(roots)
	if err != nil {
		t.Fatal("deriveAttachmentSubkeys rejected fixed valid roots")
	}
	for _, tc := range []struct {
		name string
		got  [32]byte
		want string
	}{
		{name: "locator", got: keys.locator, want: "6b6e83ee3c275163b4f6c672cdf263bb3e20679582476766000563ddb8679cf7"},
		{name: "canonical wrapper g1", got: keys.previous.blobWrap, want: "76beb01507f8f4c850111a18b313cdcdce4349ce8e5bcc48af38832a6e57acf7"},
		{name: "reference wrapper g1", got: keys.previous.refWrap, want: "c60e710505b7b27bd6b71066b63ae95ffb2be2ff1ac955dc5d40c971f74c4619"},
		{name: "canonical wrapper g2", got: keys.current.blobWrap, want: "46e9f5b0286de2e8b880f086422aa7410ba482c153ad482a4d7cac7dafabc08b"},
		{name: "reference wrapper g2", got: keys.current.refWrap, want: "907b4144356f255c9280ba1b02901f1364a0fc00e6b008b8738be23a50edcad2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := hex.DecodeString(tc.want)
			if err != nil {
				t.Fatal("fixed vector must decode")
			}
			if !bytes.Equal(tc.got[:], want) {
				t.Fatal("HKDF output did not match its frozen label vector")
			}
		})
	}
	if keys.current.generation != 2 || keys.previous.generation != 1 {
		t.Fatal("derived wrap keys lost their generations")
	}
}

// Malformed generations are refused before any key is derived.
func TestAttachmentSubkeysRefuseBadGenerations(t *testing.T) {
	for name, roots := range map[string]attachmentRoots{
		"no current":        {locator: fixedRootKey()},
		"previous is newer": {locator: fixedRootKey(), current: wrapRoot{generation: 1}, previous: wrapRoot{generation: 2}},
		"previous is same":  {locator: fixedRootKey(), current: wrapRoot{generation: 3}, previous: wrapRoot{generation: 3}},
	} {
		if _, err := deriveAttachmentSubkeys(roots); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("%s: err = %v, want ErrCorrupt", name, err)
		}
	}
}

// A wrapper names its wrap generation and binds it: it opens under that
// generation's keys while they are current or previous, a different
// generation written into it does not open, and once its generation is
// dropped it is refused as stale (ErrUnavailable). The blob ID, which only
// the locator key derives, is the same under every generation.
func TestWrappersCarryAndBindTheirWrapGeneration(t *testing.T) {
	candidate, envelope, _ := encryptedFormatFixture(t, []byte("wrapped under generation 1"))
	account := testAttachmentAccount()
	ref := testAttachmentRef(t, "2")
	g1Roots := testRoots(fixedRootKey())
	g1, err := deriveAttachmentSubkeys(g1Roots)
	if err != nil {
		t.Fatal(err)
	}
	g2Key := fixedRootKey()
	g2Key[0] ^= 0xff
	rotating, err := deriveAttachmentSubkeys(attachmentRoots{locator: g1Roots.locator, current: wrapRoot{generation: 2, key: g2Key}, previous: g1Roots.current})
	if err != nil {
		t.Fatal(err)
	}
	dropped, err := deriveAttachmentSubkeys(attachmentRoots{locator: g1Roots.locator, current: wrapRoot{generation: 2, key: g2Key}})
	if err != nil {
		t.Fatal(err)
	}
	blob := deriveBlobID(g1.locator, account, envelope.plaintextDigest, envelope.plaintextSize)
	if blob != deriveBlobID(dropped.locator, account, envelope.plaintextDigest, envelope.plaintextSize) {
		t.Fatal("a wrap-root rotation renamed the blob")
	}
	canonical, err := wrapCanonicalDataKey(g1.current, account, blob, envelope, &candidate, fixedNonce(21))
	if err != nil {
		t.Fatal(err)
	}
	reference, err := wrapReferenceDataKey(g1.current, ref, 7, blob, envelope, &candidate, fixedNonce(22))
	if err != nil {
		t.Fatal(err)
	}
	if canonical.generation() != 1 || reference.generation() != 1 {
		t.Fatalf("wrapper generations = %d, %d; want 1", canonical.generation(), reference.generation())
	}
	for name, keys := range map[string]attachmentSubkeys{"generation 1 current": g1, "generation 1 previous": rotating} {
		if got, err := unwrapCanonicalDataKey(keys, account, blob, envelope, canonical); err != nil || got != candidate.dataKey {
			t.Fatalf("%s: canonical unwrap = %v", name, err)
		}
		if got, err := unwrapReferenceDataKey(keys, ref, 7, blob, envelope, reference); err != nil || got != candidate.dataKey {
			t.Fatalf("%s: reference unwrap = %v", name, err)
		}
	}
	if _, err := unwrapCanonicalDataKey(dropped, account, blob, envelope, canonical); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("canonical unwrap after the drop = %v, want ErrUnavailable", err)
	}
	if _, err := unwrapReferenceDataKey(dropped, ref, 7, blob, envelope, reference); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("reference unwrap after the drop = %v, want ErrUnavailable", err)
	}
	relabelled := canonical
	binary.BigEndian.PutUint64(relabelled.ciphertext[:8], 2)
	if _, err := unwrapCanonicalDataKey(rotating, account, blob, envelope, relabelled); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("canonical wrapper relabelled to generation 2 = %v, want ErrCorrupt", err)
	}
	relabelledReference := reference
	binary.BigEndian.PutUint64(relabelledReference.ciphertext[:8], 2)
	if _, err := unwrapReferenceDataKey(rotating, ref, 7, blob, envelope, relabelledReference); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("reference wrapper relabelled to generation 2 = %v, want ErrCorrupt", err)
	}
	rewrapped, err := wrapCanonicalDataKey(rotating.current, account, blob, envelope, &candidate, fixedNonce(23))
	if err != nil || rewrapped.generation() != 2 {
		t.Fatalf("rewrap under generation 2 = %d, %v", rewrapped.generation(), err)
	}
	if got, err := unwrapCanonicalDataKey(dropped, account, blob, envelope, rewrapped); err != nil || got != candidate.dataKey {
		t.Fatalf("rewrapped wrapper after the drop = %v", err)
	}
}

// TestAttachmentFormatBoundaryRoundTrips catches changes to PPABLOB1 record
// framing at the exact chunk boundaries. The reader sees only authenticated
// chunks and the writer retains no whole-object plaintext buffer.
func TestAttachmentFormatBoundaryRoundTrips(t *testing.T) {
	for _, size := range []int{0, 1, attachmentChunkSize - 1, attachmentChunkSize, attachmentChunkSize + 1, int(maxAttachmentBytes)} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			plain := bytes.Repeat([]byte{0xA5}, size)
			candidate := fixedCandidate()
			var ciphertext bytes.Buffer
			envelope, err := encryptPPABLOB1(context.Background(), &ciphertext, bytes.NewReader(plain), testAttachmentAccount(), &candidate)
			if err != nil {
				t.Fatal("encryptPPABLOB1 rejected a valid boundary input")
			}
			reader, err := newPPABLOB1Reader(context.Background(), io.NopCloser(bytes.NewReader(ciphertext.Bytes())), testAttachmentAccount(), &candidate, envelope)
			if err != nil {
				t.Fatal("newPPABLOB1Reader rejected its own valid ciphertext")
			}
			got, err := io.ReadAll(reader)
			if closeErr := reader.Close(); err != nil || closeErr != nil {
				t.Fatal("authenticated reader did not complete a valid ciphertext")
			}
			if !bytes.Equal(got, plain) {
				t.Fatal("round trip did not preserve plaintext")
			}
		})
	}
}

// TestAttachmentFormatRejectsOversizeAndIntegerOverflow catches a format
// parser accepting an impossible size before it could derive a record count or
// allocate a record. The source assertion is deliberately streaming so the
// oversized proof never retains a 50 MiB plaintext fixture.
func TestAttachmentFormatRejectsOversizeAndIntegerOverflow(t *testing.T) {
	candidate := fixedCandidate()
	if _, err := encryptPPABLOB1(context.Background(), io.Discard, &countingPlaintextReader{remaining: maxAttachmentBytes + 1}, testAttachmentAccount(), &candidate); !errors.Is(err, ErrInvalid) {
		t.Fatal("50 MiB plus one plaintext byte was accepted")
	}
	for _, envelope := range []blobEnvelope{
		{plaintextSize: maxAttachmentBytes + 1},
		{plaintextSize: math.MaxUint64},
		{plaintextSize: 0, ciphertextSize: maxCiphertextBytes + 1, objectID: candidate.objectID, noncePrefix: candidate.noncePrefix},
	} {
		if _, err := newPPABLOB1Reader(context.Background(), io.NopCloser(bytes.NewReader(nil)), testAttachmentAccount(), &candidate, envelope); !errors.Is(err, ErrInvalid) {
			t.Fatal("invalid envelope reached ciphertext allocation")
		}
	}
}

// TestAttachmentFormatRejectsHeaderMutation catches a reader accepting an
// object whose self-described PPABLOB1 format no longer agrees with the
// authenticated envelope. Header validation occurs before any plaintext can be
// produced.
func TestAttachmentFormatRejectsHeaderMutation(t *testing.T) {
	candidate, envelope, ciphertext := encryptedFormatFixture(t, []byte("header mutation"))
	for _, tc := range []struct {
		name   string
		mutate func([]byte)
	}{
		{"magic", func(value []byte) { value[0] ^= 1 }},
		{"format", func(value []byte) { value[8]++ }},
		{"algorithm", func(value []byte) { value[9]++ }},
		{"chunk-size", func(value []byte) { value[13]++ }},
		{"object-id", func(value []byte) { value[14] ^= 1 }},
		{"nonce-prefix", func(value []byte) { value[46] ^= 1 }},
		{"reserved", func(value []byte) { value[attachmentHeaderSize-1] = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutated := append([]byte(nil), ciphertext...)
			tc.mutate(mutated)
			if _, err := newPPABLOB1Reader(context.Background(), io.NopCloser(bytes.NewReader(mutated)), testAttachmentAccount(), &candidate, envelope); !errors.Is(err, ErrCorrupt) {
				t.Fatal("header mutation was accepted")
			}
		})
	}
}

// TestAttachmentFormatRejectsChunkTamper catches ciphertext mutations that
// must be rejected before the affected record is exposed as plaintext.
func TestAttachmentFormatRejectsChunkTamper(t *testing.T) {
	candidate, envelope, ciphertext := encryptedFormatFixture(t, bytes.Repeat([]byte{0xA5}, attachmentChunkSize+1))
	header, records := splitPPABLOB1Records(t, ciphertext)
	for _, tc := range []struct {
		name             string
		mutate           func() []byte
		firstChunkBroken bool
	}{
		{"bit-flip", func() []byte {
			value := append([]byte(nil), ciphertext...)
			value[attachmentHeaderSize+4] ^= 1
			return value
		}, true},
		{"tag", func() []byte {
			value := append([]byte(nil), ciphertext...)
			value[attachmentHeaderSize+4+attachmentChunkSize] ^= 1
			return value
		}, true},
		{"wrong-length", func() []byte {
			value := append([]byte(nil), ciphertext...)
			value[attachmentHeaderSize+3] ^= 1
			return value
		}, true},
		{"reorder", func() []byte { return append(append(append([]byte(nil), header...), records[1]...), records[0]...) }, false},
		{"duplicate", func() []byte { return append(append(append([]byte(nil), header...), records[0]...), records[0]...) }, false},
		{"omission", func() []byte { return append(append([]byte(nil), header...), records[1]...) }, false},
		{"truncation", func() []byte { return append([]byte(nil), ciphertext[:len(ciphertext)-1]...) }, false},
		{"extension", func() []byte { return append(append([]byte(nil), ciphertext...), 1) }, false},
		{"trailing", func() []byte { return append(append([]byte(nil), ciphertext...), 2, 3) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, err := newPPABLOB1Reader(context.Background(), io.NopCloser(bytes.NewReader(tc.mutate())), testAttachmentAccount(), &candidate, envelope)
			if err != nil {
				t.Fatal("mutation became an invalid constructor fixture")
			}
			got, readErr := io.ReadAll(reader)
			_ = reader.Close()
			if !errors.Is(readErr, ErrCorrupt) {
				t.Fatal("chunk mutation completed without corruption")
			}
			if tc.firstChunkBroken && len(got) != 0 {
				t.Fatal("corrupted first chunk exposed plaintext")
			}
		})
	}
}

// TestEncryptStopsOversizeSourceAfterOneExtraByte prevents an oversized
// provider stream from being read in another full encryption chunk after the
// 50 MiB policy boundary. The synthetic reader avoids retaining plaintext in
// the test while still recording the exact source consumption.
func TestEncryptStopsOversizeSourceAfterOneExtraByte(t *testing.T) {
	source := &countingPlaintextReader{remaining: maxAttachmentBytes + 2}
	candidate := fixedCandidate()
	if _, err := encryptPPABLOB1(context.Background(), io.Discard, source, testAttachmentAccount(), &candidate); !errors.Is(err, ErrInvalid) {
		t.Fatal("oversize plaintext stream was not rejected")
	}
	if source.read != maxAttachmentBytes+1 {
		t.Fatal("oversize plaintext stream read beyond the required one-byte overflow proof")
	}
}

type countingPlaintextReader struct {
	remaining uint64
	read      uint64
}

func (reader *countingPlaintextReader) Read(destination []byte) (int, error) {
	if reader.remaining == 0 {
		return 0, io.EOF
	}
	count := uint64(len(destination))
	if count > reader.remaining {
		count = reader.remaining
	}
	for index := range destination[:int(count)] {
		destination[index] = 0xA5
	}
	reader.remaining -= count
	reader.read += count
	return int(count), nil
}

// TestAttachmentReaderDigestOnlyAfterCleanEOF catches a caller treating a
// prefix as a complete attachment after early close, cancellation, or a later
// trailing-record failure.
func TestAttachmentReaderDigestOnlyAfterCleanEOF(t *testing.T) {
	plain := []byte("completion must require clean EOF")
	candidate := fixedCandidate()
	var ciphertext bytes.Buffer
	envelope, err := encryptPPABLOB1(context.Background(), &ciphertext, bytes.NewReader(plain), testAttachmentAccount(), &candidate)
	if err != nil {
		t.Fatal("encryptPPABLOB1 rejected a valid plaintext")
	}
	reader, err := newPPABLOB1Reader(context.Background(), io.NopCloser(bytes.NewReader(ciphertext.Bytes())), testAttachmentAccount(), &candidate, envelope)
	if err != nil {
		t.Fatal("newPPABLOB1Reader rejected a valid ciphertext")
	}
	buffer := make([]byte, 1)
	if _, err := reader.Read(buffer); err != nil {
		t.Fatal("first authenticated byte was not readable")
	}
	if _, complete := reader.SHA256(); complete {
		t.Fatal("digest reported complete before clean EOF")
	}
	if _, err := io.Copy(io.Discard, reader); err != nil {
		t.Fatal("valid ciphertext did not reach clean EOF")
	}
	if _, complete := reader.SHA256(); !complete {
		t.Fatal("digest was absent after clean EOF")
	}
	if err := reader.Close(); err != nil {
		t.Fatal("reader close failed")
	}
}

// TestAttachmentReaderRejectsTruncationAndTrailingCiphertext catches a stream
// that validates each returned prefix but fails to prove the object ended at
// the stored ciphertext boundary. Neither case may report a verified digest.
func TestAttachmentReaderRejectsTruncationAndTrailingCiphertext(t *testing.T) {
	plain := bytes.Repeat([]byte("record framing"), 150_000)
	candidate := fixedCandidate()
	var ciphertext bytes.Buffer
	envelope, err := encryptPPABLOB1(context.Background(), &ciphertext, bytes.NewReader(plain), testAttachmentAccount(), &candidate)
	if err != nil {
		t.Fatal("encryptPPABLOB1 rejected a valid test stream")
	}
	for _, tc := range []struct {
		name  string
		bytes []byte
	}{
		{name: "truncated", bytes: append([]byte(nil), ciphertext.Bytes()[:ciphertext.Len()-1]...)},
		{name: "trailing", bytes: append(append([]byte(nil), ciphertext.Bytes()...), []byte{0x01}...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, err := newPPABLOB1Reader(context.Background(), io.NopCloser(bytes.NewReader(tc.bytes)), testAttachmentAccount(), &candidate, envelope)
			if err != nil {
				t.Fatal("reader rejected structurally valid header before the tested terminal condition")
			}
			_, err = io.ReadAll(reader)
			_ = reader.Close()
			if !errors.Is(err, ErrCorrupt) {
				t.Fatal("reader accepted a truncated or trailing object")
			}
			if _, complete := reader.SHA256(); complete {
				t.Fatal("reader reported a digest after a terminal object error")
			}
		})
	}
}

// TestAttachmentReaderCloseBeforeEOFHasNoDigest catches callers or adapters
// treating a locally closed prefix as a fully authenticated attachment.
func TestAttachmentReaderCloseBeforeEOFHasNoDigest(t *testing.T) {
	candidate := fixedCandidate()
	var ciphertext bytes.Buffer
	envelope, err := encryptPPABLOB1(context.Background(), &ciphertext, bytes.NewReader(bytes.Repeat([]byte{'x'}, attachmentChunkSize+1)), testAttachmentAccount(), &candidate)
	if err != nil {
		t.Fatal("encryptPPABLOB1 rejected a valid test stream")
	}
	reader, err := newPPABLOB1Reader(context.Background(), io.NopCloser(bytes.NewReader(ciphertext.Bytes())), testAttachmentAccount(), &candidate, envelope)
	if err != nil {
		t.Fatal("reader rejected valid ciphertext")
	}
	buffer := make([]byte, 1)
	if _, err := reader.Read(buffer); err != nil {
		t.Fatal("reader did not expose a valid first byte")
	}
	if err := reader.Close(); err != nil {
		t.Fatal("early close failed")
	}
	if _, complete := reader.SHA256(); complete {
		t.Fatal("early close reported an authenticated completion digest")
	}
}

// TestAttachmentFormatUsesOneAuthenticatedEmptyRecord catches a zero-byte
// object being represented as a header-only special case or an unauthenticated
// empty payload.
func TestAttachmentFormatUsesOneAuthenticatedEmptyRecord(t *testing.T) {
	candidate := fixedCandidate()
	var ciphertext bytes.Buffer
	envelope, err := encryptPPABLOB1(context.Background(), &ciphertext, bytes.NewReader(nil), testAttachmentAccount(), &candidate)
	if err != nil {
		t.Fatal("encryptPPABLOB1 rejected empty plaintext")
	}
	if envelope.ciphertextSize != attachmentHeaderSize+4+16 {
		t.Fatal("empty plaintext did not produce exactly one authenticated record")
	}
	reader, err := newPPABLOB1Reader(context.Background(), io.NopCloser(bytes.NewReader(ciphertext.Bytes())), testAttachmentAccount(), &candidate, envelope)
	if err != nil {
		t.Fatal("reader rejected a valid empty authenticated record")
	}
	got, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil || len(got) != 0 {
		t.Fatal("empty authenticated record did not round trip")
	}
	if _, complete := reader.SHA256(); !complete {
		t.Fatal("empty authenticated record did not reach verified completion")
	}
}

// TestAttachmentCandidateWipesAfterReaderCompletion catches data-key/object
// identity material surviving the final authenticated read in module-owned
// candidate memory.
func TestAttachmentCandidateWipesAfterReaderCompletion(t *testing.T) {
	candidate := fixedCandidate()
	var ciphertext bytes.Buffer
	envelope, err := encryptPPABLOB1(context.Background(), &ciphertext, bytes.NewReader([]byte("wipe candidate")), testAttachmentAccount(), &candidate)
	if err != nil {
		t.Fatal("encryptPPABLOB1 rejected valid plaintext")
	}
	reader, err := newPPABLOB1Reader(context.Background(), io.NopCloser(bytes.NewReader(ciphertext.Bytes())), testAttachmentAccount(), &candidate, envelope)
	if err != nil {
		t.Fatal("reader rejected valid ciphertext")
	}
	if _, err := io.ReadAll(reader); err != nil {
		t.Fatal("reader did not complete valid ciphertext")
	}
	concrete, ok := reader.(*ppabReader)
	if !ok {
		t.Fatal("test reader did not retain its expected concrete implementation")
	}
	if concrete.candidate.dataKey != ([32]byte{}) || concrete.candidate.objectID != ([32]byte{}) || concrete.candidate.noncePrefix != ([4]byte{}) {
		t.Fatal("reader retained candidate key or object material after completion")
	}
	_ = reader.Close()
}

// TestCanonicalAndReferenceWrappersBindTheirExactIdentity catches wrapper
// swapping before object bytes are opened. It intentionally reports only a
// stable matrix label, never a root, nonce, digest, or identity value.
func TestCanonicalAndReferenceWrappersBindTheirExactIdentity(t *testing.T) {
	keys, err := deriveAttachmentSubkeys(testRoots(fixedRootKey()))
	if err != nil {
		t.Fatal("deriveAttachmentSubkeys rejected a fixed valid root")
	}
	account := testAttachmentAccount()
	mailbox, err := identity.NewLogicalMailboxID([]byte("0123456789abcdefghijklmnopqrstuv"))
	if err != nil {
		t.Fatal("test mailbox must be valid")
	}
	ref, err := NewAttachmentRef(account, mailbox, mail.MessageID("message-1"), "2.14")
	if err != nil {
		t.Fatal("test ref must be valid")
	}
	candidate := fixedCandidate()
	plain := []byte("wrapper ciphertext facts")
	var ciphertext bytes.Buffer
	envelope, err := encryptPPABLOB1(context.Background(), &ciphertext, bytes.NewReader(plain), account, &candidate)
	if err != nil {
		t.Fatal("encryptPPABLOB1 rejected valid wrapper facts")
	}
	key := deriveBlobID(keys.locator, account, envelope.plaintextDigest, envelope.plaintextSize)
	canonical, err := wrapCanonicalDataKey(keys.current, account, key, envelope, &candidate, fixedNonce(1))
	if err != nil {
		t.Fatal("canonical wrapper creation failed")
	}
	if _, err := unwrapCanonicalDataKey(keys, account, key, envelope, canonical); err != nil {
		t.Fatal("canonical wrapper did not unwrap for its exact facts")
	}
	refWrap, err := wrapReferenceDataKey(keys.current, ref, 7, key, envelope, &candidate, fixedNonce(2))
	if err != nil {
		t.Fatal("reference wrapper creation failed")
	}
	if _, err := unwrapReferenceDataKey(keys, ref, 7, key, envelope, refWrap); err != nil {
		t.Fatal("reference wrapper did not unwrap for its exact identity")
	}
	wrongRef, err := NewAttachmentRef(account, mailbox, mail.MessageID("message-2"), "2.14")
	if err != nil {
		t.Fatal("test ref must be valid")
	}
	if _, err := unwrapReferenceDataKey(keys, wrongRef, 7, key, envelope, refWrap); !errors.Is(err, ErrCorrupt) {
		t.Fatal("reference wrapper accepted a different message identity")
	}
	if _, err := unwrapReferenceDataKey(keys, ref, 8, key, envelope, refWrap); !errors.Is(err, ErrCorrupt) {
		t.Fatal("reference wrapper accepted a different descriptor generation")
	}
	wrongEnvelope := envelope
	wrongEnvelope.plaintextSize++
	if _, err := unwrapCanonicalDataKey(keys, account, key, wrongEnvelope, canonical); !errors.Is(err, ErrCorrupt) {
		t.Fatal("canonical wrapper accepted changed object facts")
	}
}

// TestCanonicalWrapperAADMutationMatrix catches a canonical data-key wrapper
// being reusable after any persisted object fact changes. Format and chunk
// width are constants in the PPABLOB1 wrapper AAD; their independent header
// mutation rejection is owned by TestAttachmentFormatRejectsHeaderMutation.
func TestCanonicalWrapperAADMutationMatrix(t *testing.T) {
	keys, err := deriveAttachmentSubkeys(testRoots(fixedRootKey()))
	if err != nil {
		t.Fatal("derive attachment subkeys")
	}
	account := testAttachmentAccount()
	candidate, envelope, _ := encryptedFormatFixture(t, []byte("canonical wrapper matrix"))
	blob := deriveBlobID(keys.locator, account, envelope.plaintextDigest, envelope.plaintextSize)
	wrapped, err := wrapCanonicalDataKey(keys.current, account, blob, envelope, &candidate, fixedNonce(7))
	if err != nil {
		t.Fatal("wrap canonical matrix fixture")
	}
	otherAccount := account
	otherAccount[0]++
	otherBlob := blob
	otherBlob.bytes[0]++
	for _, tc := range []struct {
		name     string
		account  identity.AccountID
		blob     BlobKey
		envelope blobEnvelope
	}{
		{"account", otherAccount, blob, envelope},
		{"blob", account, otherBlob, envelope},
		{"plaintext-digest", account, blob, mutateEnvelope(envelope, func(value *blobEnvelope) { value.plaintextDigest[0]++ })},
		{"plaintext-size", account, blob, mutateEnvelope(envelope, func(value *blobEnvelope) { value.plaintextSize++ })},
		{"object-id", account, blob, mutateEnvelope(envelope, func(value *blobEnvelope) { value.objectID[0]++ })},
		{"ciphertext-digest", account, blob, mutateEnvelope(envelope, func(value *blobEnvelope) { value.ciphertextDigest[0]++ })},
		{"ciphertext-size", account, blob, mutateEnvelope(envelope, func(value *blobEnvelope) { value.ciphertextSize++ })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := unwrapCanonicalDataKey(keys, tc.account, tc.blob, tc.envelope, wrapped); !errors.Is(err, ErrCorrupt) {
				t.Fatal("canonical wrapper accepted mutated associated data")
			}
		})
	}
}

// TestReferenceWrapperAADMutationMatrix catches a reference data-key wrapper
// becoming authorization for another attachment binding or persisted object.
func TestReferenceWrapperAADMutationMatrix(t *testing.T) {
	keys, err := deriveAttachmentSubkeys(testRoots(fixedRootKey()))
	if err != nil {
		t.Fatal("derive attachment subkeys")
	}
	account := testAttachmentAccount()
	mailbox, err := identity.NewLogicalMailboxID([]byte("0123456789abcdefghijklmnopqrstuv"))
	if err != nil {
		t.Fatal("create reference matrix mailbox")
	}
	ref, err := NewAttachmentRef(account, mailbox, mail.MessageID("matrix-message"), "2.14")
	if err != nil {
		t.Fatal("create reference matrix ref")
	}
	candidate, envelope, _ := encryptedFormatFixture(t, []byte("reference wrapper matrix"))
	blob := deriveBlobID(keys.locator, account, envelope.plaintextDigest, envelope.plaintextSize)
	wrapped, err := wrapReferenceDataKey(keys.current, ref, 7, blob, envelope, &candidate, fixedNonce(8))
	if err != nil {
		t.Fatal("wrap reference matrix fixture")
	}
	otherAccount := account
	otherAccount[0]++
	otherMailbox, err := identity.NewLogicalMailboxID([]byte("abcdefghijklmnopqrstuvwxyz012345"))
	if err != nil {
		t.Fatal("create alternate mailbox")
	}
	otherBlob := blob
	otherBlob.bytes[0]++
	mutatedRef := func(account identity.AccountID, mailbox identity.LogicalMailboxID, message mail.MessageID, part string) AttachmentRef {
		value, refErr := NewAttachmentRef(account, mailbox, message, part)
		if refErr != nil {
			t.Fatal("create mutated reference")
		}
		return value
	}
	for _, tc := range []struct {
		name       string
		ref        AttachmentRef
		generation uint64
		blob       BlobKey
		envelope   blobEnvelope
	}{
		{"account", mutatedRef(otherAccount, mailbox, ref.messageID, ref.partPath), 7, blob, envelope},
		{"mailbox", mutatedRef(account, otherMailbox, ref.messageID, ref.partPath), 7, blob, envelope},
		{"message", mutatedRef(account, mailbox, mail.MessageID("other-message"), ref.partPath), 7, blob, envelope},
		{"part", mutatedRef(account, mailbox, ref.messageID, "2.15"), 7, blob, envelope},
		{"generation", ref, 8, blob, envelope},
		{"blob", ref, 7, otherBlob, envelope},
		{"plaintext-digest", ref, 7, blob, mutateEnvelope(envelope, func(value *blobEnvelope) { value.plaintextDigest[0]++ })},
		{"plaintext-size", ref, 7, blob, mutateEnvelope(envelope, func(value *blobEnvelope) { value.plaintextSize++ })},
		{"object-id", ref, 7, blob, mutateEnvelope(envelope, func(value *blobEnvelope) { value.objectID[0]++ })},
		{"ciphertext-digest", ref, 7, blob, mutateEnvelope(envelope, func(value *blobEnvelope) { value.ciphertextDigest[0]++ })},
		{"ciphertext-size", ref, 7, blob, mutateEnvelope(envelope, func(value *blobEnvelope) { value.ciphertextSize++ })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := unwrapReferenceDataKey(keys, tc.ref, tc.generation, tc.blob, tc.envelope, wrapped); !errors.Is(err, ErrCorrupt) {
				t.Fatal("reference wrapper accepted mutated associated data")
			}
		})
	}
}

func TestReferenceWrapperCannotSubstituteCanonicalAuthorization(t *testing.T) {
	keys, err := deriveAttachmentSubkeys(testRoots(fixedRootKey()))
	if err != nil {
		t.Fatal("derive attachment subkeys")
	}
	account := testAttachmentAccount()
	mailbox, err := identity.NewLogicalMailboxID([]byte("0123456789abcdefghijklmnopqrstuv"))
	if err != nil {
		t.Fatal("create mailbox")
	}
	ref, err := NewAttachmentRef(account, mailbox, mail.MessageID("canonical-substitution"), "3.1")
	if err != nil {
		t.Fatal("create reference")
	}
	candidate, envelope, _ := encryptedFormatFixture(t, []byte("canonical substitution"))
	blob := deriveBlobID(keys.locator, account, envelope.plaintextDigest, envelope.plaintextSize)
	canonical, err := wrapCanonicalDataKey(keys.current, account, blob, envelope, &candidate, fixedNonce(9))
	if err != nil {
		t.Fatal("wrap canonical fixture")
	}
	if _, err := unwrapReferenceDataKey(keys, ref, 1, blob, envelope, referenceWrapper{nonce: canonical.nonce, ciphertext: canonical.ciphertext}); !errors.Is(err, ErrCorrupt) {
		t.Fatal("canonical wrapper satisfied reference authorization")
	}
	foreign, err := NewAttachmentRef(account, mailbox, mail.MessageID("other-attachment"), "3.1")
	if err != nil {
		t.Fatal("create foreign reference")
	}
	wrapped, err := wrapReferenceDataKey(keys.current, foreign, 1, blob, envelope, &candidate, fixedNonce(10))
	if err != nil {
		t.Fatal("wrap foreign reference")
	}
	if _, err := unwrapReferenceDataKey(keys, ref, 1, blob, envelope, wrapped); !errors.Is(err, ErrCorrupt) {
		t.Fatal("foreign reference wrapper authorized another attachment")
	}
}

// TestTask3MasterRotationDoesNotRewriteAttachmentBlob models Task 3's
// envelope rewrap boundary: the attachment root returned before and after
// master rotation is unchanged, so all Task 6 derivations and bytes remain
// stable without any blob rewrite callback.
func TestTask3MasterRotationDoesNotRewriteAttachmentBlob(t *testing.T) {
	root := fixedRootKey()
	before, err := deriveAttachmentSubkeys(testRoots(root))
	if err != nil {
		t.Fatal("derive pre-rotation keys")
	}
	candidate, envelope, ciphertext := encryptedFormatFixture(t, []byte("stable blob across master rotation"))
	account := testAttachmentAccount()
	blob := deriveBlobID(before.locator, account, envelope.plaintextDigest, envelope.plaintextSize)
	canonical, err := wrapCanonicalDataKey(before.current, account, blob, envelope, &candidate, fixedNonce(11))
	if err != nil {
		t.Fatal("wrap pre-rotation canonical key")
	}
	after, err := deriveAttachmentSubkeys(testRoots(root))
	if err != nil {
		t.Fatal("derive post-rotation keys")
	}
	if before != after || blob != deriveBlobID(after.locator, account, envelope.plaintextDigest, envelope.plaintextSize) {
		t.Fatal("master rotation changed attachment locator material")
	}
	if _, err := unwrapCanonicalDataKey(after, account, blob, envelope, canonical); err != nil {
		t.Fatal("master rotation required canonical wrapper rewrite")
	}
	reader, err := newPPABLOB1Reader(context.Background(), io.NopCloser(bytes.NewReader(ciphertext)), account, &candidate, envelope)
	if err != nil {
		t.Fatal("master rotation required blob rewrite")
	}
	if _, err := io.ReadAll(reader); err != nil {
		t.Fatal("pre-rotation blob did not remain readable")
	}
	_ = reader.Close()
}

func TestAttachmentKeyBuffersBestEffortWiped(t *testing.T) {
	candidate, envelope, ciphertext := encryptedFormatFixture(t, []byte("wipe errors and cancellation"))
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		bytes  []byte
		wanted error
	}{
		{"success", context.Background(), ciphertext, nil},
		{"corrupt", context.Background(), append(ciphertext[:len(ciphertext)-1], 1), ErrCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, err := newPPABLOB1Reader(tc.ctx, io.NopCloser(bytes.NewReader(tc.bytes)), testAttachmentAccount(), &candidate, envelope)
			if err != nil {
				t.Fatal("construct wipe fixture reader")
			}
			_, readErr := io.ReadAll(reader)
			_ = reader.Close()
			if tc.wanted != nil && !errors.Is(readErr, tc.wanted) {
				t.Fatal("error fixture completed unexpectedly")
			}
			concrete := reader.(*ppabReader)
			if concrete.candidate.dataKey != ([32]byte{}) || concrete.candidate.objectID != ([32]byte{}) || concrete.candidate.noncePrefix != ([4]byte{}) {
				t.Fatal("reader retained key buffer after terminal outcome")
			}
		})
	}
	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		reader, err := newPPABLOB1Reader(ctx, io.NopCloser(bytes.NewReader(ciphertext)), testAttachmentAccount(), &candidate, envelope)
		if err != nil {
			t.Fatal("construct cancellation wipe reader")
		}
		cancel()
		if _, err := reader.Read(make([]byte, 1)); !errors.Is(err, context.Canceled) {
			t.Fatal("reader cancellation did not preserve context error")
		}
		_ = reader.Close()
		concrete := reader.(*ppabReader)
		if concrete.candidate.dataKey != ([32]byte{}) || concrete.candidate.objectID != ([32]byte{}) || concrete.candidate.noncePrefix != ([4]byte{}) {
			t.Fatal("reader retained key buffer after cancellation")
		}
	})
}

func testAttachmentAccount() identity.AccountID {
	return identity.AccountID(uuid.MustParse("11111111-2222-4333-8444-555555555555"))
}

// testRoots uses root as both the locator key and wrap generation 1.
func testRoots(root [32]byte) attachmentRoots {
	return attachmentRoots{locator: root, current: wrapRoot{generation: 1, key: root}}
}

func fixedRootKey() (root [32]byte) {
	for index := range root {
		root[index] = byte(index)
	}
	return root
}

func fixedCandidate() (candidate blobCandidate) {
	for index := range candidate.dataKey {
		candidate.dataKey[index] = byte(index + 1)
		candidate.objectID[index] = byte(0x80 + index)
	}
	candidate.noncePrefix = [4]byte{0x10, 0x20, 0x30, 0x40}
	return candidate
}

func fixedNonce(first byte) (nonce [12]byte) {
	for index := range nonce {
		nonce[index] = first + byte(index)
	}
	return nonce
}

func encryptedFormatFixture(t *testing.T, plain []byte) (blobCandidate, blobEnvelope, []byte) {
	t.Helper()
	candidate := fixedCandidate()
	var ciphertext bytes.Buffer
	envelope, err := encryptPPABLOB1(context.Background(), &ciphertext, bytes.NewReader(plain), testAttachmentAccount(), &candidate)
	if err != nil {
		t.Fatal("encrypt valid format fixture")
	}
	return candidate, envelope, ciphertext.Bytes()
}

func splitPPABLOB1Records(t *testing.T, ciphertext []byte) ([]byte, [][]byte) {
	t.Helper()
	if len(ciphertext) < attachmentHeaderSize {
		t.Fatal("format fixture has no header")
	}
	header := append([]byte(nil), ciphertext[:attachmentHeaderSize]...)
	remaining := ciphertext[attachmentHeaderSize:]
	var records [][]byte
	for len(remaining) != 0 {
		if len(remaining) < 4 {
			t.Fatal("format fixture has incomplete record length")
		}
		length := int(binary.BigEndian.Uint32(remaining[:4]))
		recordSize := 4 + length + 16
		if recordSize > len(remaining) {
			t.Fatal("format fixture has incomplete record")
		}
		records = append(records, append([]byte(nil), remaining[:recordSize]...))
		remaining = remaining[recordSize:]
	}
	if len(records) < 2 {
		t.Fatal("format fixture needs two records")
	}
	return header, records
}

func mutateEnvelope(value blobEnvelope, mutate func(*blobEnvelope)) blobEnvelope {
	mutate(&value)
	return value
}
