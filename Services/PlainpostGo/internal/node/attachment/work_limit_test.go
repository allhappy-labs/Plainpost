package attachment

import (
	"bytes"
	"context"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

// SEC-7: reading and sealing a multi-record blob reuses one record buffer each,
// instead of allocating fresh 1 MiB buffers per record.
func TestAttachmentReaderAndWriterReuseTheirRecordBuffers(t *testing.T) {
	const records = 8
	plain := bytes.Repeat([]byte{0x5A}, records*attachmentChunkSize)
	candidate := fixedCandidate()
	var ciphertext bytes.Buffer
	ciphertext.Grow(len(plain) + records*64 + 4096)
	measure := func(run func()) uint64 {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		run()
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	var envelope blobEnvelope
	sealBytes := measure(func() {
		var err error
		envelope, err = encryptPPABLOB1(context.Background(), &ciphertext, bytes.NewReader(plain), testAttachmentAccount(), &candidate)
		if err != nil {
			t.Fatal(err)
		}
	})
	// The plaintext chunk and the sealed record: two record buffers, not one per record.
	if limit := uint64(3 * attachmentChunkSize); sealBytes > limit {
		t.Fatalf("sealing %d records allocated %d bytes, want at most %d (buffers reused)", records, sealBytes, limit)
	}
	sink := make([]byte, 64<<10)
	openBytes := measure(func() {
		reader, err := newPPABLOB1Reader(context.Background(), io.NopCloser(bytes.NewReader(ciphertext.Bytes())), testAttachmentAccount(), &candidate, envelope)
		if err != nil {
			t.Fatal(err)
		}
		var read int
		for {
			n, err := reader.Read(sink)
			read += n
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if read != len(plain) {
			t.Fatalf("read %d bytes, want %d", read, len(plain))
		}
		if err := reader.Close(); err != nil {
			t.Fatal(err)
		}
	})
	if limit := uint64(2 * attachmentChunkSize); openBytes > limit {
		t.Fatalf("reading %d records allocated %d bytes, want at most %d (one record buffer, opened in place)", records, openBytes, limit)
	}
}

// SEC-7: the process-wide limiter refuses work past its slots with ErrBusy (an
// ErrUnavailable, diagnostic class "busy") after a short wait, counts the refusal,
// and a released slot admits the next caller.
func TestAttachmentWorkLimiterRefusesPastItsSlotsWithErrBusy(t *testing.T) {
	limiter := newAttachmentWorkLimiter(2, 20*time.Millisecond)
	first, err := limiter.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	second, err := limiter.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if _, err := limiter.acquire(context.Background()); !errors.Is(err, ErrBusy) || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("third acquire = %v, want ErrBusy (an ErrUnavailable)", err)
	}
	if waited := time.Since(started); waited < 15*time.Millisecond {
		t.Fatalf("refused after %v, want the short wait first", waited)
	}
	if limiter.refused.Load() != 1 {
		t.Fatalf("refusals = %d", limiter.refused.Load())
	}
	first()
	first() // a second release is a no-op
	third, err := limiter.acquire(context.Background())
	if err != nil {
		t.Fatalf("acquire after a release = %v", err)
	}
	if len(limiter.slots) != 2 {
		t.Fatalf("slots in use = %d, want 2 (a double release must not free a slot)", len(limiter.slots))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := limiter.acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire on a cancelled context = %v", err)
	}
	second()
	third()
	if len(limiter.slots) != 0 {
		t.Fatal("slots leaked")
	}
}

// Open holds its slot until the reader closes, Hydrate for its run, and a
// refusal is the fixed busy class, reported on the metrics.
func TestRepositoryOpenAndHydrateAreRefusedAtTheProcessWorkLimit(t *testing.T) {
	saved := processAttachmentWork
	processAttachmentWork = newAttachmentWorkLimiter(1, 10*time.Millisecond)
	t.Cleanup(func() { processAttachmentWork = saved })
	hold, err := processAttachmentWork.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	repository := &Repository{}
	ref := validTestAttachmentRef(t)
	if _, err := repository.Open(context.Background(), ref); !errors.Is(err, ErrBusy) {
		t.Fatalf("Open at the limit = %v, want ErrBusy", err)
	}
	if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrBusy) {
		t.Fatalf("Hydrate at the limit = %v, want ErrBusy", err)
	}
	hold()
	metrics := string(AttachmentWorkMetrics())
	for _, want := range []string{"plainpost_node_attachment_work_refusals_total 2\n", "plainpost_node_attachment_work_limit 1\n", "plainpost_node_attachment_work_in_flight 0\n"} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("metrics missing %q:\n%s", want, metrics)
		}
	}
}

func validTestAttachmentRef(t *testing.T) AttachmentRef {
	t.Helper()
	account := identity.AccountID(uuid.MustParse("11111111-2222-4333-8444-555555555555"))
	mailbox, err := identity.NewLogicalMailboxID([]byte("0123456789abcdefghijklmnopqrstuv"))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := NewAttachmentRef(account, mailbox, mail.MessageID("message-1"), "2")
	if err != nil {
		t.Fatal(err)
	}
	return ref
}
