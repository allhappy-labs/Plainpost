package calendar

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/internal/caldavtest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The device engine's test world: a stateful CalDAV server (basic RFC 4791: no scheduling, no sync-collection, so
// RSVPs and invitations go by mail), the real core-calendar.sqlite, a registered account, an in-memory vault, a
// fake outbox whose lane runs on demand (it asks the engine's fence and reports through its hook, as the device
// outbox does), and an injected clock.

const (
	testAccountID = "acc_me"
	testEmail     = "me@example.test"
)

// --- the outbox ---

type fakeOutbox struct {
	mu   sync.Mutex
	rows map[string]*device.PreparedMIMEOutcome
	mime map[string]device.PreparedMIME
	sent []device.PreparedMIME
	// order of enqueues (with repeats)
	enqueues []string
}

func newFakeOutbox() *fakeOutbox {
	return &fakeOutbox{rows: map[string]*device.PreparedMIMEOutcome{}, mime: map[string]device.PreparedMIME{}}
}

func (o *fakeOutbox) SubmitPreparedMIME(_ context.Context, m device.PreparedMIME) (device.PreparedMIMEOutcome, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.enqueues = append(o.enqueues, m.SubmissionID)
	if row, ok := o.rows[m.SubmissionID]; ok {
		return *row, nil
	}
	row := &device.PreparedMIMEOutcome{SubmissionID: m.SubmissionID, AccountID: m.AccountID, State: device.PreparedQueued}
	o.rows[m.SubmissionID] = row
	o.mime[m.SubmissionID] = m
	return *row, nil
}

func (o *fakeOutbox) PreparedMIMEState(_ context.Context, id string) (device.PreparedMIMEOutcome, bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	row, ok := o.rows[id]
	if !ok {
		return device.PreparedMIMEOutcome{}, false, nil
	}
	return *row, true, nil
}

// run is the outbox lane: every queued message is fenced, then "sent" (or cancelled), and the hook told.
func (o *fakeOutbox) run(t *testing.T, e *Engine) {
	t.Helper()
	o.mu.Lock()
	var queued []string
	for id, row := range o.rows {
		if row.State == device.PreparedQueued {
			queued = append(queued, id)
		}
	}
	sort.Strings(queued)
	o.mu.Unlock()
	for _, id := range queued {
		o.mu.Lock()
		m := o.mime[id]
		o.mu.Unlock()
		state := device.PreparedSent
		if err := e.Fence(context.Background(), id, m.AccountID); errors.Is(err, device.ErrCalendarSuperseded) {
			state = device.PreparedCancelled
		} else if err != nil {
			// As the real outbox: the calendar couldn't answer now; nothing is sent and the row stays queued.
			t.Logf("fence %s: %v (the row stays queued)", id, err)
			continue
		}
		o.mu.Lock()
		row := o.rows[id]
		row.State = state
		if state == device.PreparedSent {
			row.SentCopy = "appended"
			o.sent = append(o.sent, m)
		}
		out := *row
		o.mu.Unlock()
		e.SettleMail(out)
	}
}

// settle ends a queued row without telling the engine (a lost hook).
func (o *fakeOutbox) settle(id, state string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if row := o.rows[id]; row != nil {
		row.State = state
		if state == device.PreparedSent {
			o.sent = append(o.sent, o.mime[id])
		}
	}
}

func (o *fakeOutbox) sentWith(method string) []device.PreparedMIME {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []device.PreparedMIME
	for _, m := range o.sent {
		if strings.Contains(string(m.MIME), "method="+method) || strings.Contains(string(m.MIME), "METHOD:"+method) {
			out = append(out, m)
		}
	}
	return out
}

// --- secrets, mail, clock ---

type memoryVault struct {
	mu     sync.Mutex
	values map[host.SecretRef][]byte
}

func (v *memoryVault) Put(_ context.Context, ref host.SecretRef, value []byte) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.values[ref] = append([]byte(nil), value...)
	return nil
}

func (v *memoryVault) Get(_ context.Context, ref host.SecretRef) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	value, ok := v.values[ref]
	if !ok {
		return nil, host.ErrSecretNotFound
	}
	return append([]byte(nil), value...), nil
}

func (v *memoryVault) Delete(_ context.Context, ref host.SecretRef) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.values[ref]; !ok {
		return host.ErrSecretNotFound
	}
	delete(v.values, ref)
	return nil
}

func (v *memoryVault) calendarSecrets() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	n := 0
	for ref := range v.values {
		if ref.Kind() == host.SecretKindCalendarPassword {
			n++
		}
	}
	return n
}

// testMail is the calendar's mail port: the messages the test says are present.
type testMail struct {
	mu       sync.Mutex
	messages map[string]calendarsqlite.MailMessage
	// aliases are the account's verified addresses (default testEmail).
	aliases []string
}

func (m *testMail) Messages(_ context.Context, _ identity.AccountID, ids []string) (map[string]calendarsqlite.MailMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]calendarsqlite.MailMessage{}
	for _, id := range ids {
		if message, ok := m.messages[id]; ok {
			out[id] = message
		}
	}
	return out, nil
}

func (m *testMail) VerifiedAliases(context.Context, identity.AccountID) ([]string, error) {
	if m.aliases != nil {
		return m.aliases, nil
	}
	return []string{testEmail}, nil
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// --- the world ---

type world struct {
	t       *testing.T
	dir     string
	dav     *caldavtest.Server
	outbox  *fakeOutbox
	vault   *memoryVault
	mail    *testMail
	clock   *testClock
	direct  bool
	engine  *Engine
	store   *calendarsqlite.DB
	account *accounts.Engine
	changes []string
	// announced is every operation a receipts change named.
	announced []string
	mu        sync.Mutex
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, dir: t.TempDir(), dav: caldavtest.New(t), outbox: newFakeOutbox(), vault: &memoryVault{values: map[host.SecretRef][]byte{}},
		mail: &testMail{messages: map[string]calendarsqlite.MailMessage{}}, clock: &testClock{now: time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)}, direct: true}
	w.account = accounts.New(accounts.Deps{Secrets: w.vault})
	imapRef, _ := host.NewDeviceSecretRef(testAccountID, host.SecretKindIMAPPassword)
	smtpRef, _ := host.NewDeviceSecretRef(testAccountID, host.SecretKindSMTPPassword)
	if err := w.account.Register(accounts.Account{ID: testAccountID, Email: testEmail, Username: testEmail, Auth: accounts.AuthPassword,
		IMAPPassword: imapRef, SMTPPassword: smtpRef,
		IMAP: accounts.Endpoint{Host: "imap.example.test", Port: 993, Security: accounts.IMAPSecuritySSL},
		SMTP: accounts.Endpoint{Host: "smtp.example.test", Port: 587, Security: accounts.IMAPSecuritySTARTTLS}}); err != nil {
		t.Fatal(err)
	}
	w.engine = w.newEngine()
	w.open("epoch-1", false)
	t.Cleanup(func() {
		w.engine.Close()
		if w.store != nil {
			_ = w.store.Close()
		}
	})
	return w
}

func (w *world) newEngine() *Engine {
	return New(Config{Accounts: w.account, Secrets: w.vault, Outbox: func() Outbox { return w.outbox },
		Direct:  func(context.Context, string) (bool, error) { return w.direct, nil },
		Network: DeviceNetworkWithRoots(w.dav.Roots(), nil), Now: w.clock.Now,
		Changed: func(account, scope string, operations []string) {
			w.mu.Lock()
			w.changes = append(w.changes, account+"/"+scope)
			if scope == ScopeReceipts {
				w.announced = append(w.announced, operations...)
			}
			w.mu.Unlock()
		}})
}

// open opens (reset: recreates with the durable tables carried over) the calendar file and attaches it.
func (w *world) open(epoch string, reset bool) {
	w.t.Helper()
	options := calendarsqlite.Options{Epoch: epoch, Mail: w.mail, Now: w.clock.Now, SecretsRetired: w.engine.SecretsRetired}
	var db *calendarsqlite.DB
	var err error
	if reset {
		db, err = calendarsqlite.OpenWriterReset(context.Background(), w.dir, options)
	} else {
		db, err = calendarsqlite.Open(context.Background(), w.dir, store.Writer, options)
	}
	if err != nil {
		w.t.Fatal(err)
	}
	w.store = db
	w.engine.Attach(db)
}

// restart is a crash and a new process: a new engine over the same file.
func (w *world) restart() {
	w.t.Helper()
	w.engine.Detach(context.Background())
	_ = w.store.Close()
	w.engine = w.newEngine()
	w.open("epoch-1", false)
}

// pass runs the engine's loop pass.
func (w *world) pass() {
	w.t.Helper()
	w.engine.Pass(context.Background())
}

// passUntil runs passes, advancing the clock past claim leases, until done or the attempts run out.
func (w *world) passUntil(done func() bool) {
	w.t.Helper()
	for i := 0; i < 12 && !done(); i++ {
		w.pass()
		w.clock.Advance(3 * time.Hour)
	}
	if !done() {
		w.t.Fatal("the engine never got there")
	}
}

func (w *world) configureCalDAV(operationID string) string {
	w.t.Helper()
	result, err := w.engine.Configure(context.Background(), ConfigureRequest{AccountID: testAccountID, OperationID: operationID,
		CalDAV: calDAVConfiguration(w.dav.Endpoint())})
	if err != nil {
		w.t.Fatalf("configure: %v", err)
	}
	if result.State != "confirmed" || len(result.Connection.Calendars) != 1 {
		w.t.Fatalf("configure: %+v", result)
	}
	return result.Connection.ID
}

func (w *world) receipt(operationID string) string {
	w.t.Helper()
	receipts, unknown, abandoned, err := w.engine.Receipts(context.Background(), testAccountID, []string{operationID})
	if err != nil || len(unknown) != 0 || len(abandoned) != 0 || len(receipts) != 1 {
		w.t.Fatalf("receipt %s: %v %v %v", operationID, receipts, unknown, err)
	}
	r := receipts[0]
	return string(r.Calendar) + "/" + string(r.Delivery)
}

// journal is an operation's stored receipt (the device's own states, queued included).
func (w *world) journal(operationID string) string {
	w.t.Helper()
	op, err := w.store.Operation(context.Background(), w.engine.accountID(testAccountID), operationID)
	if err != nil {
		w.t.Fatalf("operation %s: %v", operationID, err)
	}
	return string(op.Receipt.Calendar) + "/" + string(op.Receipt.Delivery)
}
