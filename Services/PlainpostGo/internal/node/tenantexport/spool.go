package tenantexport

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"io"
	"os"
)

// tableSpool holds an export's table copies, read once inside the snapshot,
// until the archive writes them after the snapshot ended (SEC-3). It is one
// unlinked temporary file: its name is removed as soon as it is created, so
// the file is never reachable by path and goes when it is closed or the
// process exits. Each table's bytes are encrypted with AES-CTR under a key
// that lives only in memory, so the tenant's rows never rest on the disk in
// the clear.
//
// A spool that cannot take a table (the disk is full, or the test limit is
// reached) keeps counting that table's bytes and stops spooling: that table
// and every later one are then copied again from the still-open snapshot,
// straight into the archive, as exports did before the spool. A write error
// never reaches the COPY, which would close its connection.
type tableSpool struct {
	file  *os.File
	block cipher.Block
	// end is how many bytes the file holds.
	end int64
	// limit, when positive, is the most bytes the spool takes (tests).
	limit  int64
	failed error
	tables []spooledTable
}

// spooledTable is one table's copy: its byte count, and where its encrypted
// bytes are in the file when spooled is set.
type spooledTable struct {
	size    int64
	spooled bool
	offset  int64
	iv      []byte
}

// newTableSpool opens a spool in directory (empty: os.TempDir).
func newTableSpool(directory string, limit int64) (*tableSpool, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(directory, "plainpost-tenant-export-*.spool")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(file.Name()); err != nil {
		_ = file.Close()
		return nil, err
	}
	return &tableSpool{file: file, block: block, limit: limit}, nil
}

// spoolWriter is one table's copy in progress. Write counts every byte and
// spools it while the spool works; it never fails.
type spoolWriter struct {
	spool   *tableSpool
	table   spooledTable
	stream  cipher.Stream
	buffer  *bufio.Writer
	scratch []byte
}

// begin starts the next table's copy.
func (s *tableSpool) begin() (*spoolWriter, error) {
	writer := &spoolWriter{spool: s, table: spooledTable{offset: s.end}}
	if s.failed == nil {
		writer.table.iv = make([]byte, aes.BlockSize)
		if _, err := rand.Read(writer.table.iv); err != nil {
			return nil, err
		}
		writer.stream = cipher.NewCTR(s.block, writer.table.iv)
		writer.buffer = bufio.NewWriterSize(fileAppender{s}, 1<<20)
	}
	return writer, nil
}

func (w *spoolWriter) Write(p []byte) (int, error) {
	w.table.size += int64(len(p))
	spool := w.spool
	if w.buffer == nil || spool.failed != nil {
		return len(p), nil
	}
	if spool.limit > 0 && w.table.offset+w.table.size > spool.limit {
		spool.failed = errSpoolFull
		return len(p), nil
	}
	if cap(w.scratch) < len(p) {
		w.scratch = make([]byte, len(p))
	}
	sealed := w.scratch[:len(p)]
	w.stream.XORKeyStream(sealed, p)
	if _, err := w.buffer.Write(sealed); err != nil {
		spool.failed = err
	}
	return len(p), nil
}

// end finishes the table's copy, records it, and reports whether it is
// spooled.
func (w *spoolWriter) end() spooledTable {
	spool := w.spool
	if w.buffer != nil && spool.failed == nil {
		if err := w.buffer.Flush(); err != nil {
			spool.failed = err
		}
	}
	w.table.spooled = w.buffer != nil && spool.failed == nil
	spool.tables = append(spool.tables, w.table)
	return w.table
}

// complete reports whether every table so far is spooled.
func (s *tableSpool) complete() bool { return s.failed == nil }

// reader is table index's spooled bytes, decrypted.
func (s *tableSpool) reader(index int) io.Reader {
	table := s.tables[index]
	return cipher.StreamReader{S: cipher.NewCTR(s.block, table.iv), R: io.NewSectionReader(s.file, table.offset, table.size)}
}

func (s *tableSpool) Close() error { return s.file.Close() }

// errSpoolFull is the test limit's refusal.
var errSpoolFull = errors.New("the export spool is full")

// fileAppender appends to the spool's file.
type fileAppender struct{ spool *tableSpool }

func (a fileAppender) Write(p []byte) (int, error) {
	n, err := a.spool.file.WriteAt(p, a.spool.end)
	a.spool.end += int64(n)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}
