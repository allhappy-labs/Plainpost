//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"context"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// R5: the cores of one process on one data directory (sync.go, dirCores). On Apple's SQLite a connection whose file
// was renamed fails with SQLITE_IOERR_VNODE (6922), and so does any connection of the process that opens the renamed
// file, so a writer makes the reader cores let go before it moves the file.

// R4 go-core 10, R5: a reader core in the writer's process doesn't have its store closed under a running read, and
// the writer doesn't move the file under it either (on Apple's SQLite the read would fail with SQLITE_IOERR_VNODE,
// dirCores): ResetStore waits for the read, then the reader reads the new file.
func TestReaderReopenWaitsForReadsOnTheOldFile(t *testing.T) {
	loadSecurityFramework(t)
	writer, dir := openCore(t, nil, Host{})
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	before := readOK(t, reader, `{"kind":"ChangesSince","seq":0,"limit":1}`).ChangesSinceResult.Epoch
	c := lookup(reader)
	// A running read, held as dispatchReads holds one.
	_, hold, err := c.holdStoreForRead(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	db, release, err := c.readStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	reset := make(chan api.ResponseEnvelope, 1)
	go func() { reset <- decodeResponse(t, callSubmitted(writer, []byte(`{"request":{"kind":"ResetStore"}}`))) }()
	select {
	case response := <-reset:
		t.Fatalf("ResetStore moved the file under a running read: %+v", response)
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := db.MailSources(context.Background()); err != nil {
		t.Fatalf("the old store failed under its read: %v", err)
	}
	release()
	hold()
	if response := <-reset; !response.Ok {
		t.Fatalf("ResetStore = %+v", response.Error)
	}
	if _, err := db.MailSources(context.Background()); err == nil {
		t.Fatal("the retired store stayed open after its last read")
	}
	if after := readOK(t, reader, `{"kind":"ChangesSince","seq":0,"limit":1}`).ChangesSinceResult.Epoch; after == before {
		t.Fatalf("the reader still reads the old file (epoch %q)", after)
	}
}

// R5: a reader core idle on the file in the writer's process (the finding: carried 0, carryOverPending, the held
// file left behind on Apple's SQLite): ResetStore makes it let go, CarryOverHeld brings the user content over and
// deletes the held file, and the reader serves the new store.
func TestResetStoreWithAnIdleReaderCoreCarriesOver(t *testing.T) {
	loadSecurityFramework(t)
	w := newAccountWorld(t, nil)
	dir := lookup(w.handle).config.DataDir
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	draft := `{"id":"drf_keep","accountID":"acc_me","from":"me@example.com","to":["you@example.com"],"subject":"Keep","bodyPlain":"me","createdBy":"user","aiGenerated":false}`
	w.ok(w.call(`{"kind":"SaveDraft","draft":` + draft + `}`))
	before := readOK(t, reader, `{"kind":"ChangesSince","seq":0,"limit":1}`).ChangesSinceResult.Epoch

	reset := w.ok(w.submit(`{"kind":"ResetStore"}`)).ResetStoreResult
	if reset == nil || !reset.CarryOverPending {
		t.Fatalf("ResetStore = %+v", reset)
	}
	carried := w.ok(w.submit(`{"kind":"CarryOverHeld"}`)).CarryOverHeldResult
	if carried == nil || carried.Carried != 1 || carried.CarryOverPending {
		t.Fatalf("CarryOverHeld = %+v", carried)
	}
	assertNoAsideFiles(t, dir)
	if after := readOK(t, reader, `{"kind":"ChangesSince","seq":0,"limit":1}`).ChangesSinceResult.Epoch; after != reset.Epoch || after == before {
		t.Fatalf("reader epoch %q, ResetStore's %q, before %q", after, reset.Epoch, before)
	}
	readOK(t, reader, `{"kind":"MailSources"}`)
	if response := w.call(`{"kind":"DeleteDraft","draftID":"drf_keep"}`); !response.Ok {
		t.Fatalf("the held draft didn't come over: %+v", response.Error)
	}
}

// R5: a writer that opens a file of another version while a reader core of its process is on it moves the file
// aside (core-mail.sqlite.reset-*) and carries its user content over at once: the reader lets go first.
func TestWriterStartingOverWithAReaderCoreCarriesOver(t *testing.T) {
	loadSecurityFramework(t)
	writer, dir := openCore(t, nil, Host{})
	seedFixture(t, writer)
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	if n := len(readOK(t, reader, `{"kind":"MailSources"}`).MailSourcesResult.Sources); n != 2 {
		t.Fatalf("sources before: %d", n)
	}
	Close(writer)
	db, err := sqlite.Open(context.Background(), dir, store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ExecScript(context.Background(), `PRAGMA user_version = 9999`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	events := newRecorder()
	openCore(t, map[string]any{"dataDir": dir}, events.host())
	events.waitFor(t, "StoreReset", func(e api.EventEnvelope) bool { return e.Event.StoreReset != nil })
	assertNoAsideFiles(t, dir)
	if n := len(readOK(t, reader, `{"kind":"MailSources"}`).MailSourcesResult.Sources); n != 2 {
		t.Fatalf("sources after the carry-over: %d", n)
	}
}

// R5: a reader whose writer is in another process (here a bare writer outside the core registry) isn't asked to let
// go: a read that fails on the replaced file reopens the new one and reads again, inside the stat interval.
func TestReaderRereadsWhenAnotherProcessReplacedTheFile(t *testing.T) {
	loadSecurityFramework(t)
	writer, dir := openCore(t, nil, Host{})
	seedFixture(t, writer)
	Close(writer)
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	readOK(t, reader, `{"kind":"MailSources"}`) // the file is checked now: the next read doesn't stat it
	db, err := sqlite.OpenWriterReset(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Apple's SQLite fails the read on the renamed file, and the reader reads the new one at once; Homebrew's still
	// serves the renamed file until the next stat. Either way the read answers.
	readOK(t, reader, `{"kind":"MailSources"}`)
	time.Sleep(fileCheckInterval)
	if n := len(readOK(t, reader, `{"kind":"MailSources"}`).MailSourcesResult.Sources); n != 0 {
		t.Fatalf("the reader still reads the held file: %d sources", n)
	}
}

func assertNoAsideFiles(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, store.FileName)
	asides, _ := sqlite.AsideFiles(path)
	held, _ := sqlite.HeldFiles(path)
	if len(asides)+len(held) != 0 {
		t.Fatalf("files left aside: %v %v", asides, held)
	}
}

// loadSecurityFramework has the process use macOS's Security framework, as every app process has (and any test
// that verified a TLS certificate against the system roots, such as TestServeAsGmailSyncsAnOAuthAccount): from then
// on Apple's SQLite fails I/O on a renamed file with SQLITE_IOERR_VNODE, which a test process that never did
// doesn't see. Elsewhere it does nothing that matters.
func loadSecurityFramework(t *testing.T) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	_, _ = server.Certificate().Verify(x509.VerifyOptions{}) // the system roots: an error, after the framework ran
}
