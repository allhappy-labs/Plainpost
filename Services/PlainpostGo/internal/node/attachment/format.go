package attachment

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"
	"io"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

var ppabMagic = [8]byte{'P', 'P', 'A', 'B', 'L', 'O', 'B', '1'}

type blobCandidate struct {
	dataKey     [32]byte
	objectID    [32]byte
	noncePrefix [4]byte
}

func newBlobCandidate(entropy io.Reader) (blobCandidate, error) {
	if entropy == nil {
		entropy = rand.Reader
	}
	var result blobCandidate
	if _, err := io.ReadFull(entropy, result.dataKey[:]); err != nil {
		return blobCandidate{}, ErrUnavailable
	}
	if _, err := io.ReadFull(entropy, result.objectID[:]); err != nil {
		wipeBytes(result.dataKey[:])
		return blobCandidate{}, ErrUnavailable
	}
	if _, err := io.ReadFull(entropy, result.noncePrefix[:]); err != nil {
		wipeBytes(result.dataKey[:])
		wipeBytes(result.objectID[:])
		return blobCandidate{}, ErrUnavailable
	}
	return result, nil
}

func (c *blobCandidate) wipe() {
	if c == nil {
		return
	}
	wipeBytes(c.dataKey[:])
	wipeBytes(c.objectID[:])
	wipeBytes(c.noncePrefix[:])
}

type blobEnvelope struct {
	plaintextDigest  [32]byte
	plaintextSize    uint64
	ciphertextDigest [32]byte
	ciphertextSize   uint64
	objectID         [32]byte
	noncePrefix      [4]byte
}

func (e blobEnvelope) matchesCandidate(candidate *blobCandidate) bool {
	return candidate != nil && e.objectID == candidate.objectID && e.noncePrefix == candidate.noncePrefix
}

func (e blobEnvelope) valid() bool {
	if e.plaintextSize > maxAttachmentBytes || e.ciphertextSize != ciphertextSizeForPlaintext(e.plaintextSize) || e.ciphertextSize > maxCiphertextBytes {
		return false
	}
	return true
}

func ciphertextSizeForPlaintext(plaintext uint64) uint64 {
	records := plaintext / attachmentChunkSize
	if plaintext%attachmentChunkSize != 0 || plaintext == 0 {
		records++
	}
	return attachmentHeaderSize + plaintext + records*(4+16)
}

func encryptPPABLOB1(ctx context.Context, destination io.Writer, source io.Reader, account identity.AccountID, candidate *blobCandidate) (blobEnvelope, error) {
	if err := ctx.Err(); err != nil {
		return blobEnvelope{}, err
	}
	if destination == nil || source == nil || account.IsZero() || candidate == nil {
		return blobEnvelope{}, ErrInvalid
	}
	aead, err := newGCM(candidate.dataKey)
	if err != nil {
		return blobEnvelope{}, ErrUnavailable
	}
	writer := ciphertextWriter{destination: destination, digest: sha256.New(), maximum: maxCiphertextBytes}
	header := makePPABHeader(candidate)
	if err := writer.write(ctx, header[:]); err != nil {
		return blobEnvelope{}, err
	}
	plainDigest := sha256.New()
	plain := make([]byte, attachmentChunkSize)
	defer wipeBytes(plain)
	// One sealed-record buffer for the whole blob: Seal appends into it in place
	// of a fresh 1 MiB allocation per record (SEC-7).
	sealed := make([]byte, 0, attachmentChunkSize+aead.Overhead())
	defer func() { wipeBytes(sealed[:cap(sealed)]) }()
	var total uint64
	var index uint64
	for {
		// Once the remaining policy space is smaller than a record, request
		// precisely one additional byte. That proves an oversize stream without
		// consuming another full chunk from the provider.
		readBuffer := plain
		remaining := maxAttachmentBytes - total
		if remaining < uint64(len(readBuffer)) {
			readBuffer = readBuffer[:int(remaining+1)]
		}
		count, eof, readErr := readPlainChunk(ctx, source, readBuffer)
		if readErr != nil {
			return blobEnvelope{}, readErr
		}
		if count == 0 && eof {
			if index != 0 {
				break
			}
			if err := writeEncryptedRecord(ctx, &writer, aead, account, candidate, index, nil, sealed); err != nil {
				return blobEnvelope{}, err
			}
			break
		}
		if uint64(count) > maxAttachmentBytes-total {
			return blobEnvelope{}, ErrInvalid
		}
		total += uint64(count)
		_, _ = plainDigest.Write(plain[:count])
		if err := writeEncryptedRecord(ctx, &writer, aead, account, candidate, index, plain[:count], sealed); err != nil {
			return blobEnvelope{}, err
		}
		if index == ^uint64(0) {
			return blobEnvelope{}, ErrInvalid
		}
		index++
		if eof {
			break
		}
	}
	if writer.count != ciphertextSizeForPlaintext(total) || writer.count > maxCiphertextBytes {
		return blobEnvelope{}, ErrCorrupt
	}
	var envelope blobEnvelope
	envelope.plaintextSize = total
	envelope.ciphertextSize = writer.count
	envelope.objectID = candidate.objectID
	envelope.noncePrefix = candidate.noncePrefix
	copy(envelope.plaintextDigest[:], plainDigest.Sum(nil))
	copy(envelope.ciphertextDigest[:], writer.digest.Sum(nil))
	return envelope, nil
}

func makePPABHeader(candidate *blobCandidate) [attachmentHeaderSize]byte {
	var header [attachmentHeaderSize]byte
	copy(header[:8], ppabMagic[:])
	header[8] = byte(attachmentFormat)
	header[9] = attachmentAlgorithm
	binary.BigEndian.PutUint32(header[10:14], attachmentChunkSize)
	copy(header[14:46], candidate.objectID[:])
	copy(header[46:50], candidate.noncePrefix[:])
	return header
}

// writeEncryptedRecord seals one record into scratch's storage (its length is
// ignored; nil allocates) and writes it.
func writeEncryptedRecord(ctx context.Context, writer *ciphertextWriter, aead cipher.AEAD, account identity.AccountID, candidate *blobCandidate, index uint64, plaintext []byte, scratch []byte) error {
	if len(plaintext) > attachmentChunkSize {
		return ErrInvalid
	}
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(plaintext)))
	if err := writer.write(ctx, length[:]); err != nil {
		return err
	}
	nonce := chunkNonce(candidate.noncePrefix, index)
	sealed := aead.Seal(scratch[:0], nonce[:], plaintext, chunkAAD(account, candidate.objectID, index, uint32(len(plaintext))))
	defer wipeBytes(sealed)
	if len(sealed) != len(plaintext)+aead.Overhead() {
		return ErrUnavailable
	}
	return writer.write(ctx, sealed)
}

func chunkNonce(prefix [4]byte, index uint64) [12]byte {
	var nonce [12]byte
	copy(nonce[:4], prefix[:])
	binary.BigEndian.PutUint64(nonce[4:], index)
	return nonce
}

func chunkAAD(account identity.AccountID, objectID [32]byte, index uint64, plaintextLength uint32) []byte {
	accountUUID := uuid.UUID(account)
	data := make([]byte, 0, 128)
	data = appendLP(data, []byte("plainpost-attachment-chunk-v1"))
	data = appendLP(data, accountUUID[:])
	data = appendLP(data, objectID[:])
	data = appendU32(data, attachmentFormat)
	data = appendU32(data, attachmentChunkSize)
	data = appendU64(data, index)
	return appendU32(data, plaintextLength)
}

type ciphertextWriter struct {
	destination io.Writer
	digest      hash.Hash
	count       uint64
	maximum     uint64
}

func (w *ciphertextWriter) write(ctx context.Context, value []byte) error {
	if uint64(len(value)) > w.maximum-w.count {
		return ErrInvalid
	}
	for len(value) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		written, err := w.destination.Write(value)
		if written < 0 || written > len(value) {
			return ErrUnavailable
		}
		if written > 0 {
			_, _ = w.digest.Write(value[:written])
			w.count += uint64(written)
			value = value[written:]
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return ErrUnavailable
		}
		if written == 0 {
			return ErrUnavailable
		}
	}
	return nil
}

func readPlainChunk(ctx context.Context, source io.Reader, buffer []byte) (int, bool, error) {
	used := 0
	for used < len(buffer) {
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		count, err := source.Read(buffer[used:])
		if count < 0 || count > len(buffer)-used {
			return 0, false, ErrUnavailable
		}
		used += count
		if err == io.EOF {
			return used, true, nil
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return 0, false, err
			}
			return 0, false, ErrUnavailable
		}
		if count == 0 {
			return 0, false, ErrUnavailable
		}
	}
	return used, false, nil
}

type ppabReader struct {
	ctx       context.Context
	source    io.ReadCloser
	account   identity.AccountID
	candidate blobCandidate
	expected  blobEnvelope
	aead      cipher.AEAD

	cipherDigest hash.Hash
	plainDigest  hash.Hash
	cipherRead   uint64
	plainRead    uint64
	recordIndex  uint64
	buffer       []byte
	// record is the reader's one ciphertext buffer, sized for a full record on
	// first use; each record is read into it and opened in place, and buffer
	// is the plaintext part of it (SEC-7).
	record   []byte
	terminal error
	closed   bool
	complete bool
}

func newPPABLOB1Reader(ctx context.Context, source io.ReadCloser, account identity.AccountID, candidate *blobCandidate, expected blobEnvelope) (AttachmentReader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if source == nil || account.IsZero() || candidate == nil || !expected.matchesCandidate(candidate) || !expected.valid() {
		return nil, ErrInvalid
	}
	aead, err := newGCM(candidate.dataKey)
	if err != nil {
		return nil, ErrUnavailable
	}
	reader := &ppabReader{ctx: ctx, source: source, account: account, candidate: *candidate, expected: expected, aead: aead, cipherDigest: sha256.New(), plainDigest: sha256.New()}
	if err := reader.readHeader(); err != nil {
		_ = source.Close()
		reader.candidate.wipe()
		return nil, err
	}
	return reader, nil
}

func (r *ppabReader) Size() uint64 { return r.expected.plaintextSize }

func (r *ppabReader) SHA256() ([32]byte, bool) {
	var result [32]byte
	if !r.complete {
		return result, false
	}
	copy(result[:], r.plainDigest.Sum(nil))
	return result, true
}

func (r *ppabReader) Read(destination []byte) (int, error) {
	if r.closed {
		return 0, ErrClosed
	}
	if r.terminal != nil {
		return 0, r.terminal
	}
	if err := r.ctx.Err(); err != nil {
		r.fail(err)
		return 0, err
	}
	if len(destination) == 0 {
		return 0, nil
	}
	for len(r.buffer) == 0 {
		if err := r.loadRecord(); err != nil {
			return 0, err
		}
		if r.terminal != nil {
			return 0, r.terminal
		}
	}
	count := copy(destination, r.buffer)
	wipeBytes(r.buffer[:count])
	r.buffer = r.buffer[count:]
	return count, nil
}

func (r *ppabReader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	wipeBytes(r.buffer)
	r.buffer = nil
	wipeBytes(r.record)
	r.record = nil
	r.candidate.wipe()
	if err := r.source.Close(); err != nil {
		return ErrUnavailable
	}
	return nil
}

func (r *ppabReader) readHeader() error {
	var header [attachmentHeaderSize]byte
	if err := r.readCipher(header[:]); err != nil {
		return err
	}
	if !constantTimeEqual(header[:8], ppabMagic[:]) || header[8] != byte(attachmentFormat) || header[9] != attachmentAlgorithm || binary.BigEndian.Uint32(header[10:14]) != attachmentChunkSize || !constantTimeEqual(header[14:46], r.expected.objectID[:]) || !constantTimeEqual(header[46:50], r.expected.noncePrefix[:]) {
		return ErrCorrupt
	}
	for _, value := range header[50:] {
		if value != 0 {
			return ErrCorrupt
		}
	}
	return nil
}

func (r *ppabReader) loadRecord() error {
	if r.recordIndex >= recordCountForPlaintext(r.expected.plaintextSize) {
		return r.finish()
	}
	var encodedLength [4]byte
	if err := r.readCipher(encodedLength[:]); err != nil {
		return r.fail(err)
	}
	wantLength := expectedRecordLength(r.expected.plaintextSize, r.recordIndex)
	if binary.BigEndian.Uint32(encodedLength[:]) != wantLength {
		return r.fail(ErrCorrupt)
	}
	if r.record == nil {
		r.record = make([]byte, attachmentChunkSize+r.aead.Overhead())
	}
	need := uint64(wantLength) + uint64(r.aead.Overhead())
	if need > uint64(len(r.record)) {
		return r.fail(ErrCorrupt)
	}
	ciphertext := r.record[:need]
	if err := r.readCipher(ciphertext); err != nil {
		wipeBytes(ciphertext)
		return r.fail(err)
	}
	nonce := chunkNonce(r.expected.noncePrefix, r.recordIndex)
	plaintext, err := r.aead.Open(ciphertext[:0], nonce[:], ciphertext, chunkAAD(r.account, r.expected.objectID, r.recordIndex, wantLength))
	if err != nil || len(plaintext) != int(wantLength) {
		wipeBytes(ciphertext)
		return r.fail(ErrCorrupt)
	}
	if uint64(len(plaintext)) > maxAttachmentBytes-r.plainRead {
		wipeBytes(ciphertext)
		return r.fail(ErrCorrupt)
	}
	r.plainRead += uint64(len(plaintext))
	_, _ = r.plainDigest.Write(plaintext)
	r.recordIndex++
	r.buffer = plaintext
	return nil
}

func (r *ppabReader) finish() error {
	if r.plainRead != r.expected.plaintextSize || r.cipherRead != r.expected.ciphertextSize || !constantTimeEqual(r.plainDigest.Sum(nil), r.expected.plaintextDigest[:]) || !constantTimeEqual(r.cipherDigest.Sum(nil), r.expected.ciphertextDigest[:]) {
		return r.fail(ErrCorrupt)
	}
	var trailing [1]byte
	count, err := r.source.Read(trailing[:])
	if count != 0 || (err != nil && !errors.Is(err, io.EOF)) || (count == 0 && err == nil) {
		return r.fail(ErrCorrupt)
	}
	r.complete = true
	r.candidate.wipe()
	r.terminal = io.EOF
	return io.EOF
}

func (r *ppabReader) readCipher(destination []byte) error {
	if uint64(len(destination)) > r.expected.ciphertextSize-r.cipherRead {
		return ErrCorrupt
	}
	count, err := io.ReadFull(r.source, destination)
	if count > 0 {
		_, _ = r.cipherDigest.Write(destination[:count])
		r.cipherRead += uint64(count)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return ErrCorrupt
	}
	return nil
}

func (r *ppabReader) fail(err error) error {
	if r.terminal == nil {
		r.terminal = err
		wipeBytes(r.buffer)
		r.buffer = nil
		wipeBytes(r.record)
		r.candidate.wipe()
		_ = r.source.Close()
	}
	return r.terminal
}

func recordCountForPlaintext(plaintext uint64) uint64 {
	if plaintext == 0 {
		return 1
	}
	return (plaintext + attachmentChunkSize - 1) / attachmentChunkSize
}

func expectedRecordLength(plaintext, index uint64) uint32 {
	if plaintext == 0 {
		return 0
	}
	count := recordCountForPlaintext(plaintext)
	if index+1 < count {
		return attachmentChunkSize
	}
	return uint32(plaintext - index*attachmentChunkSize)
}
