package tenantexport

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// The archive frame (node-admin.tenant-archive.v2) seals the tar stream in
// chunks, as the backup container does (internal/node/backup/format.go), under
// a random archive key that only the tenant's own Transit key unwraps:
//
//	header = frameMagic ‖ frameVersion ‖ tenant UUID (16) ‖ noncePrefix (8)
//	         ‖ u16be len(wrapped) ‖ wrapped
//	record = u8 type ‖ u32be len(sealed) ‖ sealed
//
// wrapped is the archive key under the tenant's Transit key, with
// ArchiveKeyAAD(tenant, noncePrefix) as its associated data
// (tenantkeys.ArchiveKeys). Every record is AES-256-GCM under the archive key
// with nonce noncePrefix ‖ u32be(counter), the counter starting at 1 and
// growing by one per record, and associated data SHA-256(header) ‖ type ‖
// u32be(counter). A chunk record (recordChunk) holds 1..frameChunkSize bytes
// of the tar stream; the final record (recordFinal) holds none and must be
// last. So a changed, reordered, cut or extended archive does not open, one
// header's records do not open under another, and destroying the tenant's
// Transit key (the erase) makes every copy of its archives unreadable.
const (
	frameMagic     = "PLAINPOST-TENANT-ARCHIVE"
	frameVersion   = byte(2)
	frameChunkSize = 1 << 20
	// frameMaxWrapped bounds the wrapped key a reader accepts (a Transit
	// ciphertext of a 32-byte key is under 100 bytes).
	frameMaxWrapped = 1024

	recordChunk = byte(2)
	recordFinal = byte(3)

	noncePrefixSize = 8
	frameFixedSize  = len(frameMagic) + 1 + 16 + noncePrefixSize + 2
)

// errFrameKeys refuses an export or import with no archive key provider.
var errFrameKeys = errors.New("tenant archive: the archive key provider is unavailable")

// archiveSealer is the io.WriteCloser an export writes its tar stream into.
// Its header, with the wrapped archive key, is written on the first Write,
// so an export refused before its first byte (an unknown tenant) never
// contacts Transit. Close seals the last chunk and the final record; an
// export that fails part-way never calls it, so its archive does not open.
type archiveSealer struct {
	ctx     context.Context
	chunk   int
	keys    tenantkeys.ArchiveKeys
	id      tenant.ID
	w       io.Writer
	aead    cipher.AEAD
	prefix  [noncePrefixSize]byte
	digest  [sha256.Size]byte
	counter uint32
	plain   []byte
	failure error
	closed  bool
}

// newArchiveSealer seals into w in records of chunk plaintext bytes (zero
// or out of range is frameChunkSize; only tests set another).
func newArchiveSealer(ctx context.Context, keys tenantkeys.ArchiveKeys, id tenant.ID, w io.Writer, chunk int) *archiveSealer {
	if chunk <= 0 || chunk > frameChunkSize {
		chunk = frameChunkSize
	}
	return &archiveSealer{ctx: ctx, keys: keys, id: id, w: w, chunk: chunk}
}

// start wraps a fresh archive key and writes the header.
func (s *archiveSealer) start() error {
	if s.keys == nil {
		return errFrameKeys
	}
	if _, err := rand.Read(s.prefix[:]); err != nil {
		return fmt.Errorf("tenant archive: nonce prefix: %w", err)
	}
	var key [32]byte
	defer clear(key[:])
	if _, err := rand.Read(key[:]); err != nil {
		return fmt.Errorf("tenant archive: archive key: %w", err)
	}
	wrapped, err := s.keys.WrapArchiveKey(s.ctx, s.id, &key, s.prefix[:])
	if err != nil {
		return fmt.Errorf("tenant archive: wrap the archive key: %w", err)
	}
	if len(wrapped) == 0 || len(wrapped) > frameMaxWrapped {
		return errors.New("tenant archive: the wrapped archive key is malformed")
	}
	if s.aead, err = newFrameAEAD(&key); err != nil {
		return err
	}
	header := make([]byte, 0, frameFixedSize+len(wrapped))
	header = append(header, frameMagic...)
	header = append(header, frameVersion)
	header = append(header, s.id[:]...)
	header = append(header, s.prefix[:]...)
	header = binary.BigEndian.AppendUint16(header, uint16(len(wrapped)))
	header = append(header, wrapped...)
	s.digest = sha256.Sum256(header)
	s.plain = make([]byte, 0, s.chunk)
	_, err = s.w.Write(header)
	return err
}

func (s *archiveSealer) Write(p []byte) (int, error) {
	if s.failure != nil {
		return 0, s.failure
	}
	if s.closed {
		return 0, errors.New("tenant archive: write after close")
	}
	if s.aead == nil {
		if err := s.start(); err != nil {
			s.failure = err
			return 0, err
		}
	}
	written := 0
	for len(p) > 0 {
		room := s.chunk - len(s.plain)
		take := min(room, len(p))
		s.plain = append(s.plain, p[:take]...)
		p, written = p[take:], written+take
		if len(s.plain) == s.chunk {
			if err := s.seal(recordChunk); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

// Close seals what is buffered and the final record.
func (s *archiveSealer) Close() error {
	if s.failure != nil {
		return s.failure
	}
	if s.closed {
		return nil
	}
	if s.aead == nil {
		if err := s.start(); err != nil {
			s.failure = err
			return err
		}
	}
	if len(s.plain) > 0 {
		if err := s.seal(recordChunk); err != nil {
			return err
		}
	}
	if err := s.seal(recordFinal); err != nil {
		return err
	}
	s.closed = true
	return nil
}

// seal writes the buffered plaintext as one record of kind.
func (s *archiveSealer) seal(kind byte) error {
	if s.counter == math.MaxUint32 {
		s.failure = errors.New("tenant archive: the record counter is exhausted")
		return s.failure
	}
	s.counter++
	nonce, aad := recordNonce(s.prefix, s.counter), recordAAD(s.digest, kind, s.counter)
	sealed := s.aead.Seal(nil, nonce[:], s.plain, aad)
	clear(s.plain)
	s.plain = s.plain[:0]
	record := make([]byte, 0, 5+len(sealed))
	record = append(record, kind)
	record = binary.BigEndian.AppendUint32(record, uint32(len(sealed)))
	record = append(record, sealed...)
	if _, err := s.w.Write(record); err != nil {
		s.failure = err
		return err
	}
	return nil
}

// archiveOpener reads a frame: openArchive checks its header and unwraps its
// key; Read authenticates each record before it returns any of its bytes,
// and reports io.EOF only after the final record with nothing after it.
type archiveOpener struct {
	r       *bufio.Reader
	aead    cipher.AEAD
	prefix  [noncePrefixSize]byte
	digest  [sha256.Size]byte
	counter uint32
	pending []byte
	done    bool
	failure error
}

// openArchive reads the frame header from r and unwraps its archive key. A
// header that is not a v2 frame, or a key that does not unwrap under the
// named tenant's Transit key, is ErrInvalidArchive; a tenant whose Transit
// key is gone is nodepostgres.ErrTenantErased; Transit being unreachable is
// tenantkeys.ErrUnavailable. Read errors of r (ErrArchiveTooLarge) pass
// through.
func openArchive(ctx context.Context, keys tenantkeys.ArchiveKeys, r io.Reader) (tenant.ID, *archiveOpener, error) {
	if keys == nil {
		return tenant.ID{}, nil, errFrameKeys
	}
	buffered := bufio.NewReaderSize(r, 64<<10)
	fixed := make([]byte, frameFixedSize)
	if _, err := io.ReadFull(buffered, fixed); err != nil {
		return tenant.ID{}, nil, frameReadError(err, "the archive header is cut short")
	}
	if string(fixed[:len(frameMagic)]) != frameMagic {
		return tenant.ID{}, nil, fmt.Errorf("%w: not a tenant archive", ErrInvalidArchive)
	}
	if fixed[len(frameMagic)] != frameVersion {
		return tenant.ID{}, nil, fmt.Errorf("%w: unsupported tenant archive version", ErrInvalidArchive)
	}
	var id tenant.ID
	offset := len(frameMagic) + 1
	copy(id[:], fixed[offset:offset+16])
	offset += 16
	opener := &archiveOpener{r: buffered}
	copy(opener.prefix[:], fixed[offset:offset+noncePrefixSize])
	offset += noncePrefixSize
	wrappedLen := int(binary.BigEndian.Uint16(fixed[offset:]))
	if id.IsZero() || wrappedLen == 0 || wrappedLen > frameMaxWrapped {
		return tenant.ID{}, nil, fmt.Errorf("%w: the archive header is malformed", ErrInvalidArchive)
	}
	wrapped := make([]byte, wrappedLen)
	if _, err := io.ReadFull(buffered, wrapped); err != nil {
		return tenant.ID{}, nil, frameReadError(err, "the archive header is cut short")
	}
	digest := sha256.New()
	digest.Write(fixed)
	digest.Write(wrapped)
	copy(opener.digest[:], digest.Sum(nil))
	var key [32]byte
	defer clear(key[:])
	if err := keys.UnwrapArchiveKey(ctx, id, string(wrapped), opener.prefix[:], &key); err != nil {
		switch {
		case errors.Is(err, tenantkeys.ErrDestroyed):
			return tenant.ID{}, nil, fmt.Errorf("%w: the tenant's key is destroyed", nodepostgres.ErrTenantErased)
		case errors.Is(err, tenantkeys.ErrCorrupt):
			return tenant.ID{}, nil, fmt.Errorf("%w: the archive key does not unwrap", ErrInvalidArchive)
		default:
			return tenant.ID{}, nil, fmt.Errorf("tenant archive: unwrap the archive key: %w", err)
		}
	}
	aead, err := newFrameAEAD(&key)
	if err != nil {
		return tenant.ID{}, nil, err
	}
	opener.aead = aead
	return id, opener, nil
}

func (o *archiveOpener) Read(p []byte) (int, error) {
	for len(o.pending) == 0 {
		if o.failure != nil {
			return 0, o.failure
		}
		if o.done {
			return 0, io.EOF
		}
		if err := o.next(); err != nil {
			o.failure = err
			return 0, err
		}
	}
	n := copy(p, o.pending)
	o.pending = o.pending[n:]
	return n, nil
}

// next reads, authenticates and opens one record.
func (o *archiveOpener) next() error {
	var head [5]byte
	if _, err := io.ReadFull(o.r, head[:]); err != nil {
		return frameReadError(err, "the archive is cut short")
	}
	kind, size := head[0], binary.BigEndian.Uint32(head[1:])
	overhead := uint32(o.aead.Overhead())
	switch {
	case kind == recordChunk && size > overhead && size <= frameChunkSize+overhead:
	case kind == recordFinal && size == overhead:
	default:
		return fmt.Errorf("%w: a record is malformed", ErrInvalidArchive)
	}
	if o.counter == math.MaxUint32 {
		return fmt.Errorf("%w: too many records", ErrInvalidArchive)
	}
	o.counter++
	sealed := make([]byte, size)
	if _, err := io.ReadFull(o.r, sealed); err != nil {
		return frameReadError(err, "the archive is cut short")
	}
	nonce, aad := recordNonce(o.prefix, o.counter), recordAAD(o.digest, kind, o.counter)
	plain, err := o.aead.Open(sealed[:0], nonce[:], sealed, aad)
	if err != nil {
		return fmt.Errorf("%w: a record does not authenticate", ErrInvalidArchive)
	}
	if kind == recordFinal {
		// Nothing may follow the final record.
		if _, err := o.r.ReadByte(); err != io.EOF {
			if err == nil {
				return fmt.Errorf("%w: bytes follow the final record", ErrInvalidArchive)
			}
			return frameReadError(err, "the archive is unreadable")
		}
		o.done = true
		return nil
	}
	o.pending = plain
	return nil
}

// frameReadError keeps the reader's own errors (ErrArchiveTooLarge, a
// cancelled context) and makes a short read ErrInvalidArchive.
func frameReadError(err error, what string) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %s", ErrInvalidArchive, what)
	}
	return err
}

func newFrameAEAD(key *[32]byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, fmt.Errorf("tenant archive: AES-256: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("tenant archive: AES-GCM: %w", err)
	}
	return aead, nil
}

func recordNonce(prefix [noncePrefixSize]byte, counter uint32) [12]byte {
	var nonce [12]byte
	copy(nonce[:], prefix[:])
	binary.BigEndian.PutUint32(nonce[noncePrefixSize:], counter)
	return nonce
}

func recordAAD(digest [sha256.Size]byte, kind byte, counter uint32) []byte {
	aad := make([]byte, 0, sha256.Size+5)
	aad = append(aad, digest[:]...)
	aad = append(aad, kind)
	return binary.BigEndian.AppendUint32(aad, counter)
}
