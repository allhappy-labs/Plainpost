package provider

import (
	"io"
	"sync"
)

// releaseOnceReader owns one caller-visible reader lifetime. It invokes its
// release callback exactly once after EOF, a read error, or an explicit Close.
// Both the session hand-off and the transport literal use this one audited
// boundary so their ownership semantics cannot drift apart.
type releaseOnceReader struct {
	reader  io.ReadCloser
	release func()
	once    sync.Once
}

func newReleaseOnceReader(reader io.ReadCloser, release func()) *releaseOnceReader {
	return &releaseOnceReader{reader: reader, release: release}
}

func (r *releaseOnceReader) finish() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		if r.release != nil {
			r.release()
		}
	})
}

func (r *releaseOnceReader) Read(buffer []byte) (int, error) {
	if r == nil || r.reader == nil {
		return 0, io.ErrClosedPipe
	}
	n, err := r.reader.Read(buffer)
	if err != nil {
		r.finish()
	}
	return n, err
}

func (r *releaseOnceReader) Close() error {
	if r == nil || r.reader == nil {
		return nil
	}
	err := r.reader.Close()
	r.finish()
	return err
}
