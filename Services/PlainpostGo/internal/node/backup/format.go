// Package backup implements the encrypted Sync Node backup container (v2).
package backup

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/internal/node/keyderivation"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

const (
	// MaxPlaintextChunk bounds memory consumed by a single streamed payload chunk.
	MaxPlaintextChunk = 4 * 1024 * 1024

	containerMagic = "PLAINPOST-NODE-BACKUP"
	// containerVersion is the only version read or written: v2 seals under
	// DerivePurposeKey(root, "backup-container"). v1 sealed under the mounted
	// root itself; reading it was removed (SEC-6) and it is refused with
	// ErrLegacyContainer.
	containerVersion       = byte(2)
	containerVersionLegacy = byte(1)
	headerSize             = len(containerMagic) + 1 + 8

	recordManifest = byte(1)
	recordChunk    = byte(2)
	recordFinal    = byte(3)

	// maxManifestEntries and maxManifestBytes bound one manifest. 131,072
	// entries cover an attachment store of that many objects (each file is one
	// entry; directories count toward the restore's tree bound too). Up to
	// 2026-11 the bounds were 4,096 entries and 8 MiB, which a few thousand small
	// attachments exceeded (SEC-1); an older binary refuses a larger manifest.
	// Protocol/node-backup-v1/backup-format.md states the same number.
	manifestEntryLimit = 1 << 17
	maxEntryNameBytes  = 1024
	maxManifestBytes   = 32 * 1024 * 1024
)

// maxManifestEntries is the entry bound every check reads. It is always
// manifestEntryLimit in production; it is a variable only so boundary tests can
// lower it (withManifestEntryLimit) instead of creating 131,072 files on disk.
var maxManifestEntries = manifestEntryLimit

var (
	// ErrCounterExhausted is returned before a nonce counter can be reused.
	ErrCounterExhausted     = errors.New("backup nonce counter exhausted")
	ErrPublicationUncertain = errors.New("backup publication is durable-uncertain")
	errInvalidContainer     = errors.New("invalid backup container")
	// ErrLegacyContainer refuses a v1 container. v1 was sealed under the
	// mounted root key itself; reading it was removed (SEC-6), so a v1 backup
	// cannot be restored by this Node.
	ErrLegacyContainer = errors.New("backup container v1 is no longer supported: it was sealed under the mounted root key itself, which is no longer read (SEC-6); restore from a v2 backup")
)

// Entry describes one canonical backup member. The encrypted payload stream is
// opaque to this format; Entry commits the name, size, and digest expected by a
// restore consumer.
type Entry struct {
	Name   string
	Size   uint64
	Mode   uint32
	SHA256 [32]byte
}

// Manifest binds a backup to exactly one account, node, and trust commitment.
type Manifest struct {
	AccountID         identity.AccountID
	NodeID            identity.DeviceID
	TrustEpoch        identity.TrustEpoch
	TrustCommitDigest [32]byte
	NodeSchemaVersion uint32
	PostgreSQLMajor   uint16
	CreatedAt         time.Time
	Entries           []Entry
}

// Writer streams encrypted payload bytes into an unpublished, destination-local
// staging file. Close authenticates the final count and digest, then publishes
// atomically without replacing an existing destination. Abort discards staging.
type Writer struct {
	destination   string
	staging       string
	file          backupFile
	directory     *os.File
	syncDirectory func() error
	aead          cipher.AEAD
	key           [32]byte
	header        [headerSize]byte
	manifest      [32]byte
	base          Manifest
	digest        hash.Hash
	whole         hash.Hash
	plain         []byte
	nextCounter   uint32
	chunkCount    uint32
	closed        bool
	finalized     bool
	failure       error
	wholeDigest   [32]byte
	published     bool
}

type backupFile interface {
	io.Writer
	Sync() error
	Close() error
}

// Reader streams a v2 container whose complete transcript has already been
// authenticated by Open. Read independently authenticates and decrypts each
// chunk against that bound ciphertext; EOF proves complete consumption.
type Reader struct {
	file        *os.File
	aead        cipher.AEAD
	key         [32]byte
	header      [headerSize]byte
	manifest    [32]byte
	digest      hash.Hash
	pending     []byte
	nextCounter uint32
	chunkCount  uint32
	finished    bool
	closed      bool
	dataEnd     int64
	wholeDigest [32]byte
}

// NewWriter starts an encrypted backup at destination. destination must not
// exist; its parent directory must already exist and be on the intended volume.
func NewWriter(destination string, key [32]byte, manifest Manifest) (*Writer, error) {
	return newWriter(destination, key, manifest, rand.Reader)
}

func newWriter(destination string, root [32]byte, manifest Manifest, entropy io.Reader) (*Writer, error) {
	if err := validateManifestBase(manifest); err != nil {
		return nil, err
	}
	key, err := containerKey(root)
	wipeBytes(root[:])
	if err != nil {
		return nil, err
	}
	// The writer owns key once built (Abort and Close wipe it); before that,
	// every return wipes it here.
	handed := false
	defer func() {
		if !handed {
			wipeBytes(key[:])
		}
	}()
	if _, err := os.Lstat(destination); err == nil {
		return nil, fmt.Errorf("backup destination exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect backup destination: %w", err)
	}

	directoryPath := filepath.Dir(destination)
	directory, err := os.Open(directoryPath)
	if err != nil {
		return nil, fmt.Errorf("open backup destination directory: %w", err)
	}
	staging, file, err := createStagingFile(directoryPath, filepath.Base(destination))
	if err != nil {
		_ = directory.Close()
		return nil, err
	}

	writer := &Writer{destination: destination, staging: staging, file: file, directory: directory, syncDirectory: directory.Sync, key: key, base: manifest, digest: sha256.New(), whole: sha256.New(), plain: make([]byte, 0, MaxPlaintextChunk), nextCounter: 1}
	handed = true
	if _, err := io.ReadFull(entropy, writer.header[len(containerMagic)+1:]); err != nil {
		writer.Abort()
		return nil, fmt.Errorf("generate backup nonce namespace: %w", err)
	}
	copy(writer.header[:], containerMagic)
	writer.header[len(containerMagic)] = containerVersion
	block, err := aes.NewCipher(writer.key[:])
	if err != nil {
		writer.Abort()
		return nil, fmt.Errorf("create AES-256: %w", err)
	}
	writer.aead, err = cipher.NewGCM(block)
	if err != nil {
		writer.Abort()
		return nil, fmt.Errorf("create AES-GCM: %w", err)
	}
	if err := writer.writeHashed(writer.header[:]); err != nil {
		writer.Abort()
		return nil, err
	}
	return writer, nil
}

// Finalize seals the canonical manifest after the live plaintext stream has
// produced its entry sizes and digests. It must be called exactly once.
func (writer *Writer) Finalize(entries []Entry) error {
	if writer.failure != nil {
		err := writer.failure
		writer.Abort()
		return err
	}
	if writer.closed || writer.finalized {
		return os.ErrClosed
	}
	manifest := writer.base
	manifest.Entries = append([]Entry(nil), entries...)
	if err := validateManifest(manifest); err != nil {
		return errors.New("backup final manifest is invalid")
	}
	if err := writer.flushChunk(); err != nil {
		writer.failure = err
		return err
	}
	if writer.nextCounter >= ^uint32(0) {
		return ErrCounterExhausted
	}
	wire, err := encodeManifest(manifest)
	if err != nil {
		return err
	}
	defer wipeBytes(wire)
	writer.manifest = sha256.Sum256(wire)
	sealed := writer.aead.Seal(nil, nonce(writer.header, writer.nextCounter), wire, manifestAAD(writer.header))
	defer wipeBytes(sealed)
	if err := writer.writeRecord(recordManifest, writer.nextCounter, sealed, true); err != nil {
		writer.failure = err
		return err
	}
	writer.nextCounter++
	writer.finalized = true
	return nil
}

// Write buffers plaintext until a 4 MiB chunk is available. It never writes
// plaintext to the staging file.
func (writer *Writer) Write(value []byte) (int, error) {
	if writer.failure != nil {
		return 0, writer.failure
	}
	if writer.closed || writer.file == nil || writer.finalized {
		return 0, os.ErrClosed
	}
	if writer.nextCounter >= ^uint32(0)-1 {
		return 0, ErrCounterExhausted
	}
	written := 0
	for len(value) > 0 {
		space := MaxPlaintextChunk - len(writer.plain)
		if space == 0 {
			if err := writer.flushChunk(); err != nil {
				return written, err
			}
			space = MaxPlaintextChunk
		}
		count := min(space, len(value))
		writer.plain = append(writer.plain, value[:count]...)
		value = value[count:]
		written += count
		if len(writer.plain) == MaxPlaintextChunk {
			if err := writer.flushChunk(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

// Close writes the authenticated trailer and makes the backup visible. It
// publishes through an atomic native no-replace rename in the destination
// directory.
func (writer *Writer) Close() error {
	if writer.closed {
		return os.ErrClosed
	}
	if writer.failure != nil {
		err := writer.failure
		writer.Abort()
		return err
	}
	if !writer.finalized {
		return errors.New("backup manifest not finalized")
	}
	if err := writer.flushChunk(); err != nil {
		writer.Abort()
		return err
	}
	if writer.nextCounter == 0 {
		writer.Abort()
		return ErrCounterExhausted
	}
	prefixDigest := writer.digest.Sum(nil)
	final := make([]byte, 4+sha256.Size)
	binary.BigEndian.PutUint32(final[:4], writer.chunkCount)
	copy(final[4:], prefixDigest)
	sealed := writer.aead.Seal(nil, nonce(writer.header, writer.nextCounter), final, finalAAD(writer.header, writer.manifest, writer.nextCounter, writer.chunkCount, prefixDigest))
	wipeBytes(final)
	wipeBytes(prefixDigest)
	defer wipeBytes(sealed)
	if err := writer.writeRecord(recordFinal, writer.nextCounter, sealed, false); err != nil {
		writer.Abort()
		return err
	}
	sum := writer.whole.Sum(nil)
	copy(writer.wholeDigest[:], sum)
	wipeBytes(sum)
	if err := writer.file.Sync(); err != nil {
		writer.Abort()
		return fmt.Errorf("sync backup staging file: %w", err)
	}
	if err := writer.file.Close(); err != nil {
		writer.Abort()
		return fmt.Errorf("close backup staging file: %w", err)
	}
	writer.file = nil
	if err := writer.syncDirectory(); err != nil {
		writer.Abort()
		return fmt.Errorf("sync backup staging directory: %w", err)
	}
	if err := publishNoReplace(writer.staging, writer.destination); err != nil {
		writer.Abort()
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("backup destination exists")
		}
		return fmt.Errorf("publish backup without overwrite: %w", err)
	}
	writer.published = true
	if err := writer.syncDirectory(); err != nil {
		writer.finishPublished()
		return fmt.Errorf("%w: sync published backup directory: %v", ErrPublicationUncertain, err)
	}
	if err := os.Remove(writer.staging); err != nil && !errors.Is(err, os.ErrNotExist) {
		writer.finishPublished()
		return fmt.Errorf("%w: remove backup staging name: %v", ErrPublicationUncertain, err)
	}
	writer.staging = ""
	if err := writer.syncDirectory(); err != nil {
		writer.finishPublished()
		return fmt.Errorf("%w: sync cleaned backup directory: %v", ErrPublicationUncertain, err)
	}
	writer.closed = true
	writer.release()
	if err := writer.directory.Close(); err != nil {
		return fmt.Errorf("close backup destination directory: %w", err)
	}
	writer.directory = nil
	return nil
}

// Abort closes and removes an unpublished staging file. It is safe to call more
// than once and does not remove a successfully published destination.
func (writer *Writer) Abort() {
	if writer.file != nil {
		_ = writer.file.Close()
		writer.file = nil
	}
	if !writer.published && writer.staging != "" {
		_ = os.Remove(writer.staging)
		writer.staging = ""
	}
	if writer.directory != nil {
		_ = writer.directory.Close()
		writer.directory = nil
	}
	writer.closed = true
	writer.release()
}

func (writer *Writer) finishPublished() {
	writer.closed = true
	writer.staging = ""
	writer.release()
	if writer.directory != nil {
		_ = writer.directory.Close()
		writer.directory = nil
	}
}

func (writer *Writer) flushChunk() error {
	if len(writer.plain) == 0 {
		return nil
	}
	if writer.nextCounter >= ^uint32(0)-1 {
		return ErrCounterExhausted
	}
	sealed := writer.aead.Seal(nil, nonce(writer.header, writer.nextCounter), writer.plain, chunkAAD(writer.header, writer.nextCounter))
	wipeBytes(writer.plain)
	writer.plain = writer.plain[:0]
	defer wipeBytes(sealed)
	if err := writer.writeRecord(recordChunk, writer.nextCounter, sealed, true); err != nil {
		return err
	}
	writer.chunkCount++
	writer.nextCounter++
	return nil
}

func (writer *Writer) writeHashed(value []byte) error {
	if writer.failure != nil {
		return writer.failure
	}
	if err := writeAll(writer.file, value); err != nil {
		writer.failure = fmt.Errorf("write backup staging file: %w", err)
		return writer.failure
	}
	if _, err := writer.digest.Write(value); err != nil {
		return fmt.Errorf("hash backup container: %w", err)
	}
	if _, err := writer.whole.Write(value); err != nil {
		return err
	}
	return nil
}

// Digest returns the SHA-256 of every persisted byte after successful Close.
func (writer *Writer) Digest() [32]byte { return writer.wholeDigest }

// CanonicalManifestDigest returns the immutable SHA-256 identity of the exact
// canonical manifest bytes accepted by Writer.Finalize and Reader.Open.
func CanonicalManifestDigest(manifest Manifest) ([32]byte, error) {
	wire, err := encodeManifest(manifest)
	if err != nil {
		return [32]byte{}, err
	}
	defer wipeBytes(wire)
	return sha256.Sum256(wire), nil
}

func (writer *Writer) writeRecord(kind byte, counter uint32, sealed []byte, hashed bool) error {
	if len(sealed) > int(^uint32(0)) {
		return errInvalidContainer
	}
	record := make([]byte, 9+len(sealed))
	record[0] = kind
	binary.BigEndian.PutUint32(record[1:5], counter)
	binary.BigEndian.PutUint32(record[5:9], uint32(len(sealed)))
	copy(record[9:], sealed)
	defer wipeBytes(record)
	if hashed {
		return writer.writeHashed(record)
	}
	if err := writeAll(writer.file, record); err != nil {
		writer.failure = fmt.Errorf("write backup staging file: %w", err)
		return writer.failure
	}
	_, _ = writer.whole.Write(record)
	return nil
}

func (writer *Writer) release() {
	wipeBytes(writer.key[:])
	wipeBytes(writer.plain)
	writer.plain = nil
	writer.aead = nil
}

// Open pre-scans and authenticates the complete encrypted transcript, including
// its final manifest, count, and digest, before returning a streaming Reader.
func Open(path string, key [32]byte) (*Reader, Manifest, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, Manifest{}, fmt.Errorf("open backup container: %w", err)
	}
	reader, manifest, openErr := OpenFile(file, key)
	if openErr != nil {
		_ = file.Close()
	}
	return reader, manifest, openErr
}

// OpenFile authenticates bytes from an already-open immutable source. The
// caller owns the file descriptor; this prevents a path replacement between
// operator digest confirmation and restore preparation.
func OpenFile(file *os.File, key [32]byte) (*Reader, Manifest, error) {
	if file == nil {
		return nil, Manifest{}, errInvalidContainer
	}
	var stat os.FileInfo
	var err error
	if stat, err = file.Stat(); err != nil || !stat.Mode().IsRegular() || stat.Mode().Perm() != 0o600 || stat.Mode()&os.ModeSymlink != 0 {
		return nil, Manifest{}, errInvalidContainer
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, Manifest{}, errInvalidContainer
	}
	reader := &Reader{file: file, digest: sha256.New(), nextCounter: 1}
	if _, err := io.ReadFull(file, reader.header[:]); err != nil {
		reader.Close()
		return nil, Manifest{}, errInvalidContainer
	}
	if legacyHeader(reader.header) {
		reader.Close()
		return nil, Manifest{}, ErrLegacyContainer
	}
	if !validHeader(reader.header) {
		reader.Close()
		return nil, Manifest{}, errInvalidContainer
	}
	if reader.key, err = containerKey(key); err != nil {
		reader.Close()
		return nil, Manifest{}, errInvalidContainer
	}
	if _, err := reader.digest.Write(reader.header[:]); err != nil {
		reader.Close()
		return nil, Manifest{}, err
	}
	block, err := aes.NewCipher(reader.key[:])
	if err != nil {
		reader.Close()
		return nil, Manifest{}, fmt.Errorf("create AES-256: %w", err)
	}
	reader.aead, err = cipher.NewGCM(block)
	if err != nil {
		reader.Close()
		return nil, Manifest{}, fmt.Errorf("create AES-GCM: %w", err)
	}
	manifest, end, whole, err := reader.scan()
	if err != nil {
		reader.Close()
		return nil, Manifest{}, err
	}
	reader.dataEnd, reader.wholeDigest = end, whole
	if _, err := reader.file.Seek(int64(headerSize), io.SeekStart); err != nil {
		reader.Close()
		return nil, Manifest{}, err
	}
	reader.nextCounter, reader.chunkCount = 1, 0
	return reader, manifest, nil
}

// Read returns independently authenticated plaintext chunks from the
// transcript Open already validated. Reaching EOF proves complete consumption.
func (reader *Reader) Read(value []byte) (int, error) {
	if reader.closed {
		return 0, os.ErrClosed
	}
	for len(reader.pending) == 0 && !reader.finished {
		if err := reader.loadNext(); err != nil {
			return 0, err
		}
	}
	if len(reader.pending) == 0 {
		return 0, io.EOF
	}
	count := copy(value, reader.pending)
	wipeBytes(reader.pending[:count])
	reader.pending = reader.pending[count:]
	return count, nil
}

// Close discards buffered plaintext and key material. Go cannot guarantee that
// compiler or runtime copies of key/plaintext bytes are scrubbed from memory.
func (reader *Reader) Close() error {
	if reader.closed {
		return nil
	}
	reader.closed = true
	wipeBytes(reader.key[:])
	wipeBytes(reader.pending)
	reader.pending = nil
	reader.aead = nil
	incomplete := !reader.finished
	if reader.file != nil {
		err := reader.file.Close()
		reader.file = nil
		if err != nil {
			return err
		}
	}
	if incomplete {
		return errors.New("backup reader closed before EOF")
	}
	return nil
}

func (reader *Reader) loadNext() error {
	position, err := reader.file.Seek(0, io.SeekCurrent)
	if err != nil || position >= reader.dataEnd {
		reader.finished = true
		return nil
	}
	kind, counter, sealed, raw, err := readRecord(reader.file, MaxPlaintextChunk+reader.aead.Overhead())
	if err != nil {
		return errInvalidContainer
	}
	defer wipeBytes(sealed)
	defer wipeBytes(raw)
	if counter != reader.nextCounter {
		return errInvalidContainer
	}
	if kind != recordChunk {
		return errInvalidContainer
	}
	switch kind {
	case recordChunk:
		if reader.nextCounter >= ^uint32(0) {
			return errInvalidContainer
		}
		plain, err := reader.aead.Open(nil, nonce(reader.header, counter), sealed, chunkAAD(reader.header, counter))
		if err != nil || len(plain) == 0 || len(plain) > MaxPlaintextChunk {
			wipeBytes(plain)
			return errInvalidContainer
		}
		if _, err := reader.digest.Write(raw); err != nil {
			wipeBytes(plain)
			return err
		}
		reader.pending = plain
		reader.chunkCount++
		reader.nextCounter++
		return nil
	default:
		return errInvalidContainer
	}
}

func (reader *Reader) scan() (Manifest, int64, [32]byte, error) {
	var manifest Manifest
	var manifestSeen bool
	next, count := uint32(1), uint32(0)
	var end int64
	for {
		start, _ := reader.file.Seek(0, io.SeekCurrent)
		kind, counter, sealed, raw, err := readRecord(reader.file, maxManifestBytes+reader.aead.Overhead())
		if err != nil {
			return Manifest{}, 0, [32]byte{}, fmt.Errorf("scan record: %w", errInvalidContainer)
		}
		if counter != next {
			wipeBytes(sealed)
			wipeBytes(raw)
			return Manifest{}, 0, [32]byte{}, fmt.Errorf("counter: %w", errInvalidContainer)
		}
		switch kind {
		case recordChunk:
			if manifestSeen || next >= ^uint32(0)-1 || len(sealed) > MaxPlaintextChunk+reader.aead.Overhead() {
				wipeBytes(sealed)
				wipeBytes(raw)
				return Manifest{}, 0, [32]byte{}, fmt.Errorf("chunk shape seen=%t next=%d sealed=%d: %w", manifestSeen, next, len(sealed), errInvalidContainer)
			}
			_, _ = reader.digest.Write(raw)
			count++
			next++
		case recordManifest:
			if manifestSeen {
				wipeBytes(sealed)
				wipeBytes(raw)
				return Manifest{}, 0, [32]byte{}, fmt.Errorf("duplicate manifest: %w", errInvalidContainer)
			}
			plain, e := reader.aead.Open(nil, nonce(reader.header, counter), sealed, manifestAAD(reader.header))
			if e != nil {
				wipeBytes(sealed)
				wipeBytes(raw)
				return Manifest{}, 0, [32]byte{}, fmt.Errorf("manifest decrypt: %w", errInvalidContainer)
			}
			reader.manifest = sha256.Sum256(plain)
			manifest, e = decodeManifest(plain)
			wipeBytes(plain)
			if e != nil {
				wipeBytes(sealed)
				wipeBytes(raw)
				return Manifest{}, 0, [32]byte{}, fmt.Errorf("manifest decode: %w", errInvalidContainer)
			}
			manifestSeen = true
			_, _ = reader.digest.Write(raw)
			next++
			end = start
		case recordFinal:
			if !manifestSeen || len(sealed) != 4+sha256.Size+reader.aead.Overhead() {
				wipeBytes(sealed)
				wipeBytes(raw)
				return Manifest{}, 0, [32]byte{}, fmt.Errorf("final shape: %w", errInvalidContainer)
			}
			prefix := reader.digest.Sum(nil)
			plain, e := reader.aead.Open(nil, nonce(reader.header, counter), sealed, finalAAD(reader.header, reader.manifest, counter, count, prefix))
			if e != nil || len(plain) != 36 || binary.BigEndian.Uint32(plain[:4]) != count || !equalBytes(plain[4:], prefix) {
				wipeBytes(plain)
				wipeBytes(prefix)
				wipeBytes(sealed)
				wipeBytes(raw)
				return Manifest{}, 0, [32]byte{}, fmt.Errorf("final verify: %w", errInvalidContainer)
			}
			wipeBytes(plain)
			wipeBytes(prefix)
			_, _ = reader.digest.Write(raw)
			var extra [1]byte
			n, e := reader.file.Read(extra[:])
			if n != 0 || e != io.EOF {
				wipeBytes(sealed)
				wipeBytes(raw)
				return Manifest{}, 0, [32]byte{}, fmt.Errorf("trailing: %w", errInvalidContainer)
			}
			sum := reader.digest.Sum(nil)
			var whole [32]byte
			copy(whole[:], sum)
			wipeBytes(sum)
			wipeBytes(sealed)
			wipeBytes(raw)
			return manifest, end, whole, nil
		default:
			wipeBytes(sealed)
			wipeBytes(raw)
			return Manifest{}, 0, [32]byte{}, fmt.Errorf("record kind %d: %w", kind, errInvalidContainer)
		}
		wipeBytes(sealed)
		wipeBytes(raw)
	}
}

func (reader *Reader) Digest() [32]byte { return reader.wholeDigest }

func createStagingFile(directory, base string) (string, *os.File, error) {
	var random [16]byte
	for attempt := 0; attempt < 16; attempt++ {
		if _, err := rand.Read(random[:]); err != nil {
			return "", nil, fmt.Errorf("generate staging suffix: %w", err)
		}
		path := filepath.Join(directory, "."+base+".plainpost-backup-"+fmt.Sprintf("%x", random[:]))
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return path, file, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", nil, fmt.Errorf("create backup staging file: %w", err)
		}
	}
	return "", nil, errors.New("could not allocate exclusive backup staging file")
}

func readRecord(source io.Reader, maximum int) (byte, uint32, []byte, []byte, error) {
	var prefix [9]byte
	if _, err := io.ReadFull(source, prefix[:]); err != nil {
		return 0, 0, nil, nil, err
	}
	length := binary.BigEndian.Uint32(prefix[5:9])
	if length < 16 || uint64(length) > uint64(maximum) {
		return 0, 0, nil, nil, errInvalidContainer
	}
	sealed := make([]byte, length)
	if _, err := io.ReadFull(source, sealed); err != nil {
		wipeBytes(sealed)
		return 0, 0, nil, nil, err
	}
	raw := make([]byte, len(prefix)+len(sealed))
	copy(raw, prefix[:])
	copy(raw[len(prefix):], sealed)
	return prefix[0], binary.BigEndian.Uint32(prefix[1:5]), sealed, raw, nil
}

func nonce(header [headerSize]byte, counter uint32) []byte {
	result := make([]byte, 12)
	copy(result[:8], header[len(containerMagic)+1:])
	binary.BigEndian.PutUint32(result[8:], counter)
	return result
}

func manifestAAD(header [headerSize]byte) []byte {
	return appendLP(appendLP(nil, []byte("Plainpost.NodeBackup.AAD.v2")), header[:])
}

// containerKey is the AES-256-GCM key of a v2 container: the purpose-derived
// child of the mounted root key (keyderivation's contract), never the root.
func containerKey(root [32]byte) ([32]byte, error) {
	if root == ([32]byte{}) {
		return [32]byte{}, errInvalidContainer
	}
	return keyderivation.DerivePurposeKey(root, keyderivation.PurposeBackupContainer)
}

func chunkAAD(header [headerSize]byte, counter uint32) []byte {
	result := manifestAAD(header)
	result = append(result, recordChunk)
	return appendU32(result, counter)
}

func finalAAD(header [headerSize]byte, manifest [32]byte, counter, count uint32, digest []byte) []byte {
	result := manifestAAD(header)
	result = append(result, recordFinal)
	result = appendU32(result, counter)
	result = append(result, manifest[:]...)
	result = appendU32(result, count)
	return appendLP(result, digest)
}

func encodeManifest(manifest Manifest) ([]byte, error) {
	if err := validateManifest(manifest); err != nil {
		return nil, errors.New("backup manifest is invalid")
	}
	created := manifest.CreatedAt.UTC()
	if created.Nanosecond() != 0 {
		return nil, errors.New("backup manifest creation time must be whole-second UTC")
	}
	entries := append([]Entry(nil), manifest.Entries...)
	if !sort.SliceIsSorted(entries, func(left, right int) bool { return entries[left].Name < entries[right].Name }) {
		return nil, errors.New("backup manifest entries are not sorted")
	}
	result := make([]byte, 0, 128+len(entries)*64)
	account := uuid.UUID(manifest.AccountID)
	node := uuid.UUID(manifest.NodeID)
	result = append(result, account[:]...)
	result = append(result, node[:]...)
	result = appendU64(result, uint64(manifest.TrustEpoch))
	result = append(result, manifest.TrustCommitDigest[:]...)
	result = appendU32(result, manifest.NodeSchemaVersion)
	result = appendU16(result, manifest.PostgreSQLMajor)
	result = appendI64(result, created.Unix())
	result = appendU32(result, uint32(len(entries)))
	for index, entry := range entries {
		if !validEntry(entry) || (index > 0 && entries[index-1].Name == entry.Name) {
			wipeBytes(result)
			return nil, errors.New("backup manifest entry is invalid")
		}
		result = appendLP(result, []byte(entry.Name))
		result = appendU64(result, entry.Size)
		result = appendU32(result, entry.Mode)
		result = append(result, entry.SHA256[:]...)
	}
	if len(result) > maxManifestBytes {
		// A reader refuses it: never write a container no reader opens.
		wipeBytes(result)
		return nil, errors.New("backup manifest exceeds its size limit")
	}
	return result, nil
}

func decodeManifest(value []byte) (Manifest, error) {
	const fixed = 16 + 16 + 8 + 32 + 4 + 2 + 8 + 4
	if len(value) < fixed || len(value) > maxManifestBytes {
		return Manifest{}, errInvalidContainer
	}
	var result Manifest
	copy(result.AccountID[:], value[:16])
	copy(result.NodeID[:], value[16:32])
	result.TrustEpoch = identity.TrustEpoch(binary.BigEndian.Uint64(value[32:40]))
	copy(result.TrustCommitDigest[:], value[40:72])
	result.NodeSchemaVersion = binary.BigEndian.Uint32(value[72:76])
	result.PostgreSQLMajor = binary.BigEndian.Uint16(value[76:78])
	result.CreatedAt = time.Unix(int64(binary.BigEndian.Uint64(value[78:86])), 0).UTC()
	count := binary.BigEndian.Uint32(value[86:90])
	if uint64(count) > uint64(maxManifestEntries) {
		return Manifest{}, errInvalidContainer
	}
	offset := fixed
	result.Entries = make([]Entry, 0, count)
	for index := uint32(0); index < count; index++ {
		name, next, ok := readLP(value, offset, maxEntryNameBytes)
		if !ok || next+8+4+sha256.Size > len(value) {
			return Manifest{}, errInvalidContainer
		}
		entry := Entry{Name: string(name), Size: binary.BigEndian.Uint64(value[next : next+8]), Mode: binary.BigEndian.Uint32(value[next+8 : next+12])}
		copy(entry.SHA256[:], value[next+12:next+12+sha256.Size])
		if !validEntry(entry) || (index > 0 && result.Entries[len(result.Entries)-1].Name >= entry.Name) {
			return Manifest{}, errInvalidContainer
		}
		result.Entries = append(result.Entries, entry)
		offset = next + 8 + 4 + sha256.Size
	}
	if offset != len(value) || validateManifest(result) != nil {
		return Manifest{}, errInvalidContainer
	}
	return result, nil
}

func validEntry(entry Entry) bool {
	return entry.Name != "" && len(entry.Name) <= maxEntryNameBytes && !containsNUL(entry.Name) && utf8.ValidString(entry.Name) && entry.Mode == 0o600 && entry.SHA256 != [32]byte{}
}

func validateManifestBase(manifest Manifest) error {
	if manifest.AccountID.IsZero() || manifest.NodeID.IsZero() || manifest.TrustEpoch == 0 || manifest.TrustCommitDigest == [32]byte{} || manifest.NodeSchemaVersion == 0 || manifest.PostgreSQLMajor == 0 || manifest.CreatedAt.IsZero() || manifest.CreatedAt.UTC().Nanosecond() != 0 || len(manifest.Entries) != 0 {
		return errInvalidContainer
	}
	return nil
}
func validateManifest(manifest Manifest) error {
	base := manifest
	base.Entries = nil
	if validateManifestBase(base) != nil || len(manifest.Entries) > maxManifestEntries {
		return errInvalidContainer
	}
	for i, entry := range manifest.Entries {
		if !validEntry(entry) || (i > 0 && manifest.Entries[i-1].Name >= entry.Name) {
			return errInvalidContainer
		}
	}
	return nil
}
func validHeader(header [headerSize]byte) bool {
	return string(header[:len(containerMagic)]) == containerMagic && header[len(containerMagic)] == containerVersion
}

// legacyHeader reports a v1 header, which is refused with ErrLegacyContainer
// rather than as an unknown container.
func legacyHeader(header [headerSize]byte) bool {
	return string(header[:len(containerMagic)]) == containerMagic && header[len(containerMagic)] == containerVersionLegacy
}

func readLP(value []byte, offset, maximum int) ([]byte, int, bool) {
	if offset+4 > len(value) {
		return nil, 0, false
	}
	length := int(binary.BigEndian.Uint32(value[offset : offset+4]))
	next := offset + 4 + length
	if length > maximum || next < offset || next > len(value) {
		return nil, 0, false
	}
	return value[offset+4 : next], next, true
}

func appendLP(dst, value []byte) []byte {
	return append(appendU32(dst, uint32(len(value))), value...)
}

func appendU16(dst []byte, value uint16) []byte {
	var encoded [2]byte
	binary.BigEndian.PutUint16(encoded[:], value)
	return append(dst, encoded[:]...)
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

func appendI64(dst []byte, value int64) []byte { return appendU64(dst, uint64(value)) }

func readU32(value []byte) uint32 { return binary.BigEndian.Uint32(value) }

func writeAll(destination io.Writer, value []byte) error {
	for len(value) > 0 {
		count, err := destination.Write(value)
		if count < 0 || count > len(value) {
			return errors.New("invalid partial destination write")
		}
		value = value[count:]
		if err != nil {
			return err
		}
		if count == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func containsNUL(value string) bool {
	for _, character := range value {
		if character == 0 {
			return true
		}
	}
	return false
}

func equalBytes(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	var difference byte
	for index := range left {
		difference |= left[index] ^ right[index]
	}
	return difference == 0
}

func wipeBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func min(left, right int) int {
	if left < right {
		return left
	}
	return right
}
