// Package providertest is a fake IMAP and SMTP provider on loopback for tests
// in any package: one Server speaks enough of both protocols for a real
// provider session to sign in, discover mailboxes, synchronize, fetch parts,
// mutate, append, wait with IDLE and submit mail. With Options.Gmail it
// behaves like Gmail (X-GM-EXT-1, [Gmail]/… mailboxes with special-use flags,
// X-GM-MSGID, X-GM-THRID and X-GM-LABELS, X-GM-RAW search, and a submitted
// message copied to Sent), so a Gmail session negotiates its Gmail behaviour.
//
// Start adds the fake's certificate authority (one per process, shared by
// every Server) to the provider's TLS trust anchors. A fixed-profile provider (gmail, icloud) is pointed
// at the fake with provider.WithFixedEndpointsForTest(kind, s.Endpoints());
// a generic profile uses the endpoints directly.
//
// Credentials never reach Commands(): LOGIN, AUTHENTICATE and AUTH are recorded
// without their arguments.
package providertest

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"net"
	"net/textproto"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// Options configure a Server. The zero value is a generic provider that
// accepts any password with the default generic mailboxes.
type Options struct {
	// Gmail advertises X-GM-EXT-1 after login, answers X-GM-MSGID,
	// X-GM-THRID, X-GM-LABELS and X-GM-RAW, and lists the [Gmail]/…
	// mailboxes (with \All) by default.
	Gmail bool
	// GmailAllMail (with Gmail) makes every message in a label mailbox
	// (INBOX, Sent Mail, Drafts, custom labels) also sit in [Gmail]/All Mail,
	// like real Gmail: delivery files it in both, archive (a move from INBOX to
	// All Mail, or removing \Inbox from another mailbox) only drops the INBOX
	// copy (removing \Inbox while INBOX is selected is a no-op, as on Gmail), a move to Trash or
	// Spam leaves All Mail, expunging in All Mail trashes the message, and
	// flag changes reach every copy. Trash and Spam copies are not in All Mail.
	GmailAllMail bool
	// Password is the one password LOGIN, AUTHENTICATE PLAIN and SMTP AUTH
	// accept (for any user name). Empty accepts every password.
	Password string
	// User is the one user name LOGIN, AUTHENTICATE PLAIN and SMTP AUTH
	// accept, compared exactly. Empty accepts every user name.
	User string
	// XOAuth2 advertises and accepts XOAUTH2 on IMAP and SMTP, as Exchange
	// Online does: the bearer token is compared as Password and the SASL user
	// as User. Gmail servers already advertise it on IMAP.
	XOAuth2 bool
	// SMTPRefusesAuth makes SMTP AUTH refuse every login while IMAP works, like a
	// Microsoft 365 tenant with SMTP AUTH turned off.
	SMTPRefusesAuth bool
	// SMTPClientAuthDisabled answers every SMTP AUTH with Exchange Online's
	// "535 5.7.139 ... SmtpClientAuthentication is disabled" while IMAP works.
	SMTPClientAuthDisabled bool
	// Mailboxes replaces the default mailboxes (DefaultMailboxes(Gmail)).
	Mailboxes []Mailbox
	// Down starts the server refusing every connection (see SetDown).
	Down bool
	// SearchBadCharset makes UID SEARCH CHARSET … answer a tagged
	// "NO [BADCHARSET (US-ASCII)]" instead of the continuation request, like a
	// server that cannot search UTF-8 text.
	SearchBadCharset bool
	// NoMove leaves MOVE out of the capabilities, like a server without RFC 6851, so a
	// client moves with UID COPY, \Deleted and UID EXPUNGE.
	NoMove bool
	// MoveIgnored answers every MOVE OK and moves nothing, like a server that drops a change it acknowledged, so a
	// client's check of what the server really did can be tested.
	MoveIgnored bool
	// UIDExpunge advertises UIDEXPUNGE beside UIDPLUS.
	UIDExpunge bool
	// NoCopyUID leaves UIDPLUS out of the capabilities and names no copy (no COPYUID) on a
	// COPY or MOVE, like a server without RFC 4315: a client does not learn where its move
	// put the message.
	NoCopyUID bool
	// NoAppendUID answers APPEND with a plain OK and no [APPENDUID …], like a server without RFC 4315's APPENDUID:
	// the client doesn't learn the UID its message got.
	NoAppendUID bool
	// Condstore advertises CONDSTORE (RFC 7162): SELECT reports
	// HIGHESTMODSEQ, FETCH takes (CHANGEDSINCE n) and answers MODSEQ, and
	// STORE takes (UNCHANGEDSINCE n), answering [MODIFIED …] for what moved.
	Condstore bool
	// QResync advertises QRESYNC beside CONDSTORE (RFC 7162): after ENABLE QRESYNC, a UID FETCH with
	// (CHANGEDSINCE n VANISHED) also answers VANISHED (EARLIER) with the UIDs of its range expunged after n.
	QResync bool
	// VanishedForgotten makes that answer name every UID of the range that is not in the mailbox, as a server
	// that no longer remembers when each one went may.
	VanishedForgotten bool
	// PerUser gives every user name its own mail: the first sign-in (or
	// DeliverTo) of a user creates its mailboxes from UserMailboxes, and
	// each user's mail has its own lock and IDLE wake-ups, so many users
	// can sync side by side. Without it every login shares one mail store.
	PerUser bool
	// UserMailboxes (with PerUser) builds a new user's mailboxes; nil uses
	// Mailboxes (or the defaults) with no messages.
	UserMailboxes func(user string) []Mailbox
	// UIDValidityBase is the first mailbox's UIDVALIDITY (each next mailbox adds one); zero is 1000. A
	// replayed fixture (the device engine's parity corpus) pins it.
	UIDValidityBase uint32
	// DiscardLogs keeps no command, search-literal or submission history
	// (Commands, SearchLiterals and Submissions answer nothing), so a long
	// load run does not grow without bound.
	DiscardLogs bool
	// IMAPSecurity is how the IMAP listener talks: implicit TLS (empty, or provider.TransportImplicitTLS),
	// provider.TransportSTARTTLS (a plaintext greeting, STARTTLS advertised, and nothing but CAPABILITY, STARTTLS
	// and LOGOUT before the upgrade), or provider.TransportOnThisMac (plaintext throughout, as Proton Mail Bridge
	// on 127.0.0.1).
	IMAPSecurity provider.TransportSecurity
	// SMTPSecurity is how the SMTP listener talks: STARTTLS (empty, or provider.TransportSTARTTLS) or implicit TLS
	// (provider.TransportImplicitTLS, as on 465: the handshake first, AUTH at once).
	SMTPSecurity provider.TransportSecurity
	// Delimiter is the hierarchy delimiter LIST names; empty is "/", as before. A Courier or Dovecot style
	// server uses "." (mailbox names then spell their hierarchy with it).
	Delimiter string
}

// Mailbox is one IMAP mailbox. SpecialUse is its RFC 6154 flag (`\Sent`,
// `\Drafts`, `\Trash`, `\Junk`, `\Archive`, `\All`, `\Flagged`) or empty.
type Mailbox struct {
	Name       string
	SpecialUse string
	NoSelect   bool
	Messages   []Message
}

// Message is one message in a mailbox. A zero UID is assigned on Start;
// a zero InternalDate is the time the server received it.
type Message struct {
	UID    uint32
	Flags  []string
	Labels []string // Gmail labels besides the mailbox's own (\Inbox, \Sent, …)
	Raw    []byte
	// Source, when Raw is nil, makes the message's bytes on every read, so
	// a load fake can hold many seeded messages without their bodies in
	// memory. It must answer the same bytes each time.
	Source       func() []byte
	InternalDate time.Time
	// GmailID is X-GM-MSGID (and, unless GmailThreadID is set, X-GM-THRID).
	GmailID       uint64
	GmailThreadID uint64
	// modSeq is the CONDSTORE mod-sequence of the last change.
	modSeq uint64
	// sourceSize caches len(Source()).
	sourceSize int
}

// size is len(m.bytes()) without making a Source message's bytes again.
func (m Message) size() int {
	if m.Raw == nil && m.Source != nil {
		return m.sourceSize
	}
	return len(m.Raw)
}

// bytes is the message's RFC 5322 bytes.
func (m Message) bytes() []byte {
	if m.Raw == nil && m.Source != nil {
		return m.Source()
	}
	return m.Raw
}

// Submission is one message accepted over SMTP.
type Submission struct {
	From    string
	To      []string
	Message []byte
}

// DefaultMailboxes are the mailboxes a Server lists without Options.Mailboxes.
func DefaultMailboxes(gmail bool) []Mailbox {
	if gmail {
		return []Mailbox{
			{Name: "INBOX"},
			{Name: "[Gmail]", NoSelect: true},
			{Name: "[Gmail]/All Mail", SpecialUse: `\All`},
			{Name: "[Gmail]/Drafts", SpecialUse: `\Drafts`},
			{Name: "[Gmail]/Sent Mail", SpecialUse: `\Sent`},
			{Name: "[Gmail]/Spam", SpecialUse: `\Junk`},
			{Name: "[Gmail]/Starred", SpecialUse: `\Flagged`},
			{Name: "[Gmail]/Trash", SpecialUse: `\Trash`},
		}
	}
	return []Mailbox{
		{Name: "INBOX"},
		{Name: "Archive", SpecialUse: `\Archive`},
		{Name: "Drafts", SpecialUse: `\Drafts`},
		{Name: "Junk", SpecialUse: `\Junk`},
		{Name: "Sent", SpecialUse: `\Sent`},
		{Name: "Trash", SpecialUse: `\Trash`},
	}
}

// Server is a running fake provider. Every method is safe for concurrent use.
type Server struct {
	options     Options
	certificate tls.Certificate
	imap, smtp  net.Listener
	// imap6 and smtp6 hold [::1] at imap's and smtp's ports when Serve picked them (loopbackPair): Endpoints
	// names "localhost", which macOS (and a container's /etc/hosts) also resolve to ::1, and Go dials ::1 first.
	// Without them another process's [::1] listener on the same port number takes the dial (issue #119). Nil
	// when the machine has no IPv6 loopback, or the addresses were given.
	imap6, smtp6 net.Listener
	searchBlind  atomic.Bool
	// store is the one mail store without PerUser; users holds each
	// user's with it.
	store   *mailStore
	usersMu sync.Mutex
	users   map[string]*mailStore
	started uint32 // Unix seconds, the per-user UIDVALIDITY base

	mu          sync.Mutex
	down        bool
	commands    []string
	literals    []string
	submissions []Submission
	logins      int
	// dropAfterData: SMTP accepts (records) a message's DATA and then closes the connection without its reply, an
	// ambiguous outcome for the client (SetSMTPDropAfterData).
	dropAfterData bool
	conns         map[net.Conn]struct{}
	wg            sync.WaitGroup
	closeOnce     sync.Once
}

// mailStore is one set of mailboxes (the server's, or one user's with
// PerUser) behind its own lock.
type mailStore struct {
	options     *Options
	searchBlind *atomic.Bool
	// headerBlind makes UID SEARCH HEADER find nothing (SetHeaderSearchBlind).
	headerBlind  atomic.Bool
	validityBase uint32

	mu          sync.Mutex
	mailboxes   []*mailbox
	nextGmailID uint64
	modSeq      uint64
	changed     chan struct{}
}

type mailbox struct {
	Mailbox
	validity      uint32
	nextUID       uint32
	highestModSeq uint64
	// vanished is the mod-sequence at which each expunged UID left.
	vanished map[uint32]uint64
}

// newMailStore makes a store's mailboxes; their UIDVALIDITY values are
// validityBase plus their index.
func newMailStore(options *Options, searchBlind *atomic.Bool, definitions []Mailbox, validityBase uint32) *mailStore {
	if definitions == nil {
		definitions = options.Mailboxes
	}
	if definitions == nil {
		definitions = DefaultMailboxes(options.Gmail)
	}
	store := &mailStore{options: options, searchBlind: searchBlind, validityBase: validityBase, nextGmailID: 1_700_000_000_000_000_001, modSeq: 1, changed: make(chan struct{})}
	now := time.Now().UTC().Truncate(time.Second)
	for index, definition := range definitions {
		box := &mailbox{Mailbox: Mailbox{Name: definition.Name, SpecialUse: definition.SpecialUse, NoSelect: definition.NoSelect}, validity: validityBase + uint32(index), nextUID: 1, highestModSeq: 1}
		for _, message := range definition.Messages {
			store.storeLocked(box, message, now)
		}
		store.mailboxes = append(store.mailboxes, box)
	}
	return store
}

// storeFor is the mail store a sign-in as user works on.
func (s *Server) storeFor(user string) *mailStore {
	if !s.options.PerUser {
		return s.store
	}
	s.usersMu.Lock()
	store, ok := s.users[user]
	s.usersMu.Unlock()
	if ok {
		return store
	}
	// Made outside the lock (seeding sizes every message), so one user's
	// first sign-in does not hold up another's.
	var definitions []Mailbox
	if s.options.UserMailboxes != nil {
		definitions = s.options.UserMailboxes(user)
	}
	// A user's UIDVALIDITY values come from the process start: a restarted
	// fake regenerates the same seeded mail but not what happened to it
	// since, so a client must read every mailbox again, as after a real
	// provider's reset.
	made := newMailStore(&s.options, &s.searchBlind, definitions, s.started)
	s.usersMu.Lock()
	defer s.usersMu.Unlock()
	if store, ok := s.users[user]; ok {
		return store // another sign-in made it first
	}
	s.users[user] = made
	return made
}

// CertificateDER is the server certificate (the test certificate authority unless ServeConfig named one), for a
// client in another process to trust (provider.TrustCertificateForTest).
func (s *Server) CertificateDER() []byte { return s.certificate.Certificate[0] }

// delimiter is the hierarchy delimiter LIST names.
func (s *Server) delimiter() string {
	if s.options.Delimiter != "" {
		return s.options.Delimiter
	}
	return "/"
}

// ServeConfig places a Server outside a test.
type ServeConfig struct {
	// IMAPAddress and SMTPAddress are host:port; "127.0.0.1:0" picks a port.
	IMAPAddress, SMTPAddress string
	// Certificate is the server certificate for implicit TLS and STARTTLS.
	// Nil uses the shared test certificate authority, which Serve then adds to
	// the provider's trust anchors as Start does.
	Certificate *tls.Certificate
}

// Start runs a Server until the test ends.
func Start(t testing.TB, options Options) *Server {
	t.Helper()
	server, err := Serve(options, ServeConfig{IMAPAddress: "127.0.0.1:0", SMTPAddress: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return server
}

// Serve runs a Server on the configured addresses until Close.
func Serve(options Options, config ServeConfig) (*Server, error) {
	var certificate tls.Certificate
	if config.Certificate != nil {
		certificate = *config.Certificate
	} else {
		var err error
		if certificate, err = sharedCertificateAuthority(); err != nil {
			return nil, err
		}
	}
	server := &Server{options: options, certificate: certificate, down: options.Down, conns: map[net.Conn]struct{}{}, users: map[string]*mailStore{}}
	server.started = uint32(time.Now().Unix())
	base := uint32(1000)
	if options.UIDValidityBase != 0 {
		base = options.UIDValidityBase
	}
	server.store = newMailStore(&server.options, &server.searchBlind, nil, base)
	var err error
	if server.imap, server.imap6, err = listen(config.IMAPAddress); err != nil {
		return nil, err
	}
	if server.smtp, server.smtp6, err = listen(config.SMTPAddress); err != nil {
		closeListeners(server.imap, server.imap6)
		return nil, err
	}
	for _, listener := range []struct {
		listener net.Listener
		serve    func(net.Conn)
	}{{server.imap, server.serveIMAP}, {server.imap6, server.serveIMAP}, {server.smtp, server.serveSMTP}, {server.smtp6, server.serveSMTP}} {
		if listener.listener != nil {
			server.wg.Add(1)
			go server.accept(listener.listener, listener.serve)
		}
	}
	return server, nil
}

// loopbackAny is the address Start uses and ServeConfig documents for "pick a port".
const loopbackAny = "127.0.0.1:0"

// loopbackPairAttempts bounds how many ports listen tries for one free on both 127.0.0.1 and ::1.
const loopbackPairAttempts = 4096

// listen opens address. For loopbackAny it also holds [::1] at the same port, so a dial of
// "localhost:<port>" reaches this server whichever address the resolver puts first. A port whose ::1 side
// another process holds stays open until a free one is found (the kernel would hand it out again), then is
// given back. Without an IPv6 loopback it is IPv4 only (a dial of ::1 is then refused and the dialer falls
// back to 127.0.0.1).
func listen(address string) (net.Listener, net.Listener, error) {
	if address != loopbackAny {
		listener, err := net.Listen("tcp", address)
		return listener, nil, err
	}
	var taken []net.Listener
	defer func() { closeListeners(taken...) }()
	for range loopbackPairAttempts {
		listener, err := net.Listen("tcp", loopbackAny)
		if err != nil {
			return nil, nil, err
		}
		port := listener.Addr().(*net.TCPAddr).Port
		listener6, err := net.Listen("tcp", net.JoinHostPort("::1", strconv.Itoa(port)))
		if err == nil {
			return listener, listener6, nil
		}
		probe, probeErr := net.Listen("tcp", "[::1]:0")
		if probeErr != nil {
			return listener, nil, nil // no IPv6 loopback here
		}
		_ = probe.Close()
		taken = append(taken, listener)
	}
	return nil, nil, fmt.Errorf("providertest: no port free on both 127.0.0.1 and ::1 after %d attempts", loopbackPairAttempts)
}

func closeListeners(listeners ...net.Listener) {
	for _, listener := range listeners {
		if listener != nil {
			_ = listener.Close()
		}
	}
}

// Close closes both listeners and every connection and waits for the
// handlers. It is idempotent.
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		closeListeners(s.imap, s.imap6, s.smtp, s.smtp6)
		s.closeConnections()
		s.wg.Wait()
	})
	return nil
}

// Endpoints are the IMAP (implicit TLS, or Options.IMAPSecurity) and SMTP
// (STARTTLS, or Options.SMTPSecurity) endpoints, the shapes Gmail uses on 993 and 587.
func (s *Server) Endpoints() (imap, smtp provider.Endpoint) {
	security := provider.TransportImplicitTLS
	if s.options.IMAPSecurity != "" {
		security = s.options.IMAPSecurity
	}
	smtpSecurity := provider.TransportSTARTTLS
	if s.options.SMTPSecurity == provider.TransportImplicitTLS {
		smtpSecurity = provider.TransportImplicitTLS
	}
	return provider.Endpoint{Host: "localhost", Port: uint16(s.imap.Addr().(*net.TCPAddr).Port), Security: security},
		provider.Endpoint{Host: "localhost", Port: uint16(s.smtp.Addr().(*net.TCPAddr).Port), Security: smtpSecurity}
}

// Messages returns a copy of one mailbox's messages in UID order (nil for an
// unknown mailbox).
func (s *Server) Messages(name string) []Message { return s.store.messages(name) }

// Mailboxes lists every mailbox name in listing order.
func (s *Server) Mailboxes() []string { return s.store.mailboxNames() }

// Deliver adds a message to a mailbox, as new mail arriving, and returns its
// UID. It wakes any IDLE.
func (s *Server) Deliver(name string, raw []byte) uint32 {
	uid, found := s.store.deliver(name, raw)
	if !found {
		panic("providertest: no mailbox " + name)
	}
	return uid
}

// DeliverMessage is Deliver of a message with its own Gmail IDs, flags or labels (a zero GmailID is the next one; a
// zero GmailThreadID is its GmailID).
func (s *Server) DeliverMessage(name string, message Message) uint32 {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	box := s.store.mailboxLocked(name)
	if box == nil {
		panic("providertest: no mailbox " + name)
	}
	uid := s.store.deliverLocked(box, message, time.Now().UTC().Truncate(time.Second))
	s.store.notifyLocked()
	return uid
}

// Remove takes a message out of a mailbox, as another client deleting it there would (false when there is no such
// mailbox or UID). It wakes any IDLE.
func (s *Server) Remove(name string, uid uint32) bool {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	box := s.store.mailboxLocked(name)
	if box == nil {
		return false
	}
	_, _, expunged := s.store.moveLocked(box, nil, []uint32{uid}, false)
	s.store.notifyLocked()
	return len(expunged) == 1
}

// UIDValidity is a mailbox's UIDVALIDITY (zero for an unknown mailbox).
func (s *Server) UIDValidity(name string) uint32 {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if box := s.store.mailboxLocked(name); box != nil {
		return box.validity
	}
	return 0
}

// RenewUIDValidity gives a mailbox a new UIDVALIDITY, as a server does when it recreates the mailbox or loses its
// UID map: the same messages, under a generation whose UIDs clients must read again.
func (s *Server) RenewUIDValidity(name string) {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if box := s.store.mailboxLocked(name); box != nil {
		box.validity += 1000
	}
}

// UserMessages is Messages for one user's mail (the shared mail without
// PerUser).
func (s *Server) UserMessages(user, name string) []Message { return s.storeFor(user).messages(name) }

// UserMailboxes is Mailboxes for one user's mail.
func (s *Server) UserMailboxes(user string) []string { return s.storeFor(user).mailboxNames() }

// DeliverTo is Deliver to one user's mailbox; false for an unknown mailbox.
func (s *Server) DeliverTo(user, name string, raw []byte) (uint32, bool) {
	return s.storeFor(user).deliver(name, raw)
}

// Users names the users with mail of their own (PerUser), in no order.
func (s *Server) Users() []string {
	s.usersMu.Lock()
	defer s.usersMu.Unlock()
	names := make([]string, 0, len(s.users))
	for name := range s.users {
		names = append(names, name)
	}
	return names
}

func (s *mailStore) messages(name string) []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	box := s.mailboxLocked(name)
	if box == nil {
		return nil
	}
	result := make([]Message, 0, len(box.Messages))
	for _, message := range box.Messages {
		message = copyMessage(message)
		message.Raw, message.Source = message.bytes(), nil
		result = append(result, message)
	}
	return result
}

func (s *mailStore) mailboxNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.mailboxes))
	for _, box := range s.mailboxes {
		names = append(names, box.Name)
	}
	return names
}

func (s *mailStore) deliver(name string, raw []byte) (uint32, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	box := s.mailboxLocked(name)
	if box == nil {
		return 0, false
	}
	uid := s.deliverLocked(box, Message{Raw: raw}, time.Now().UTC().Truncate(time.Second))
	s.notifyLocked()
	return uid, true
}

// Commands returns every IMAP and SMTP command received, in order, without
// tags and without credentials.
func (s *Server) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

// SearchLiterals returns the bytes of every synchronizing literal a UID SEARCH
// carried, in order (the command itself is recorded in Commands() with its
// "{n}" length and without the literal).
func (s *Server) SearchLiterals() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.literals...)
}

// Submissions returns every message accepted over SMTP.
func (s *Server) Submissions() []Submission {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]Submission, 0, len(s.submissions))
	for _, submission := range s.submissions {
		result = append(result, Submission{From: submission.From, To: append([]string(nil), submission.To...), Message: append([]byte(nil), submission.Message...)})
	}
	return result
}

// Logins counts successful IMAP and SMTP sign-ins.
func (s *Server) Logins() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logins
}

// SetSearchBlind makes every text search (TEXT or X-GM-RAW) answer no
// messages while still recording its literals, so a client's hit can only
// come from its own index. SetSearchBlind(false) searches again.
func (s *Server) SetSearchBlind(blind bool) { s.searchBlind.Store(blind) }

// SetHeaderSearchBlind makes UID SEARCH HEADER find nothing in the shared mail, as a server whose search index
// hasn't caught up with new messages yet.
func (s *Server) SetHeaderSearchBlind(blind bool) { s.store.headerBlind.Store(blind) }

// SetDown makes the server refuse (close) every new connection and drops the
// open ones; SetDown(false) serves again.
func (s *Server) SetDown(down bool) {
	s.mu.Lock()
	s.down = down
	s.mu.Unlock()
	if down {
		s.closeConnections()
	}
}

// SetSMTPDropAfterData makes SMTP take every message's DATA (it counts in Submissions) and then close the connection
// before its reply, so the client can't tell whether the message went; false replies again.
func (s *Server) SetSMTPDropAfterData(drop bool) {
	s.mu.Lock()
	s.dropAfterData = drop
	s.mu.Unlock()
}

func (s *Server) accept(listener net.Listener, serve func(net.Conn)) {
	defer s.wg.Done()
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.down {
			s.mu.Unlock()
			_ = conn.Close()
			continue
		}
		s.conns[conn] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.conns, conn)
				s.mu.Unlock()
				_ = conn.Close()
			}()
			serve(conn)
		}()
	}
}

func (s *Server) closeConnections() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for conn := range s.conns {
		_ = conn.Close()
	}
}

func (s *Server) record(command string) {
	if s.options.DiscardLogs {
		return
	}
	s.mu.Lock()
	s.commands = append(s.commands, command)
	s.mu.Unlock()
}

func (s *Server) credentialsAccepted(user, password string) bool {
	ok := (s.options.User == "" || user == s.options.User) && (s.options.Password == "" || password == s.options.Password)
	if ok {
		s.mu.Lock()
		s.logins++
		s.mu.Unlock()
	}
	return ok
}

// decodeXOAuth2 reads the SASL XOAUTH2 initial response:
// base64(user=<user>^Aauth=Bearer <token>^A^A).
func decodeXOAuth2(initial string) (user, token string, valid bool) {
	decoded, err := base64.StdEncoding.DecodeString(initial)
	if err != nil {
		return "", "", false
	}
	parts := strings.Split(string(decoded), "\x01")
	if len(parts) != 4 || parts[2] != "" || parts[3] != "" {
		return "", "", false
	}
	user, hasUser := strings.CutPrefix(parts[0], "user=")
	token, hasToken := strings.CutPrefix(parts[1], "auth=Bearer ")
	return user, token, hasUser && hasToken
}

func (s *mailStore) mailboxLocked(name string) *mailbox {
	for _, box := range s.mailboxes {
		if box.Name == name || strings.EqualFold(name, "INBOX") && strings.EqualFold(box.Name, "INBOX") {
			return box
		}
	}
	return nil
}

func (s *mailStore) mailboxByUseLocked(use string) *mailbox {
	for _, box := range s.mailboxes {
		if strings.EqualFold(box.SpecialUse, use) {
			return box
		}
	}
	return nil
}

func (s *mailStore) storeLocked(box *mailbox, message Message, now time.Time) uint32 {
	message = copyMessage(message)
	if message.UID == 0 || message.UID < box.nextUID {
		message.UID = box.nextUID
	}
	box.nextUID = message.UID + 1
	if message.InternalDate.IsZero() {
		message.InternalDate = now
	}
	if message.GmailID == 0 {
		message.GmailID = s.nextGmailID
		s.nextGmailID++
	}
	if message.GmailThreadID == 0 {
		message.GmailThreadID = message.GmailID
	}
	if message.Raw == nil && message.Source != nil && message.sourceSize == 0 {
		message.sourceSize = len(message.Source())
	}
	message.modSeq = s.bumpLocked(box)
	box.Messages = append(box.Messages, message)
	return message.UID
}

// bumpLocked is the next mod-sequence, now box's highest.
func (s *mailStore) bumpLocked(box *mailbox) uint64 {
	s.modSeq++
	box.highestModSeq = s.modSeq
	return s.modSeq
}

// vanishLocked records that uids left box, at a new mod-sequence.
func (s *mailStore) vanishLocked(box *mailbox, uids []uint32) {
	if len(uids) == 0 {
		return
	}
	modSeq := s.bumpLocked(box)
	if box.vanished == nil {
		box.vanished = map[uint32]uint64{}
	}
	for _, uid := range uids {
		box.vanished[uid] = modSeq
	}
}

// allMailLocked is the \All mailbox when the All Mail mirror is on.
func (s *mailStore) allMailLocked() *mailbox {
	if !s.options.Gmail || !s.options.GmailAllMail {
		return nil
	}
	return s.mailboxByUseLocked(`\All`)
}

// inAllMail reports whether messages in box also live in All Mail.
func inAllMail(box *mailbox) bool {
	if box.NoSelect {
		return false
	}
	switch box.SpecialUse {
	case `\All`, `\Trash`, `\Junk`, `\Flagged`:
		return false
	}
	return true
}

// deliverLocked stores a message and, in Gmail's All Mail mode, files the
// same message (same X-GM-MSGID) in All Mail too.
func (s *mailStore) deliverLocked(box *mailbox, message Message, now time.Time) uint32 {
	all := s.allMailLocked()
	if all == nil || !inAllMail(box) {
		return s.storeLocked(box, message, now)
	}
	if message.GmailID == 0 {
		message.GmailID = s.nextGmailID
		s.nextGmailID++
	}
	uid := s.storeLocked(box, message, now)
	if findByGmailID(all, message.GmailID) < 0 {
		mirror := copyMessage(message)
		mirror.UID = 0
		s.storeLocked(all, mirror, now)
	}
	return uid
}

// allMailCopy is the All Mail copy of a message when destination is All Mail
// (in mirror mode) and the message is already there.
func (s *mailStore) allMailCopy(destination *mailbox, id uint64) *Message {
	if all := s.allMailLocked(); all == nil || destination != all {
		return nil
	}
	if index := findByGmailID(destination, id); index >= 0 {
		return &destination.Messages[index]
	}
	return nil
}

func findByGmailID(box *mailbox, id uint64) int {
	for index, message := range box.Messages {
		if message.GmailID == id {
			return index
		}
	}
	return -1
}

// syncFlagsLocked copies the flags of the given messages of source to the
// same messages (by X-GM-MSGID) in every other mailbox. \Deleted stays per
// mailbox, as it is in Gmail's per-label expunge.
func (s *mailStore) syncFlagsLocked(source *mailbox, ids map[uint64]bool) {
	if s.allMailLocked() == nil || len(ids) == 0 {
		return
	}
	for _, box := range s.mailboxes {
		if box == source {
			continue
		}
		for index := range box.Messages {
			target := &box.Messages[index]
			if !ids[target.GmailID] {
				continue
			}
			origin := source.Messages[findByGmailID(source, target.GmailID)]
			flags := without(origin.Flags, []string{`\Deleted`})
			if hasFlag(target.Flags, `\Deleted`) {
				flags = union(flags, []string{`\Deleted`})
			}
			target.Flags = flags
			target.modSeq = s.bumpLocked(box)
		}
	}
}

func (s *mailStore) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func copyMessage(message Message) Message {
	message.Flags = append([]string(nil), message.Flags...)
	message.Labels = append([]string(nil), message.Labels...)
	message.Raw = append([]byte(nil), message.Raw...)
	return message
}

// ---- IMAP ----

type imapConn struct {
	s             *Server
	store         *mailStore // the signed-in user's mail
	conn          net.Conn
	reader        *bufio.Reader
	authenticated bool
	selected      string
	// qresync: the client sent ENABLE QRESYNC.
	qresync bool
	// awaitingTLS: a STARTTLS listener's connection before its upgrade.
	awaitingTLS bool
}

func (s *Server) serveIMAP(raw net.Conn) {
	var c *imapConn
	switch s.options.IMAPSecurity {
	case provider.TransportSTARTTLS:
		c = &imapConn{s: s, conn: raw, reader: bufio.NewReader(raw), awaitingTLS: true}
	case provider.TransportOnThisMac:
		c = &imapConn{s: s, conn: raw, reader: bufio.NewReader(raw)}
	default:
		secured := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{s.certificate}, MinVersion: tls.VersionTLS12})
		if err := secured.Handshake(); err != nil {
			return
		}
		// accept tracks the raw connection; closing it (SetDown) ends this one.
		c = &imapConn{s: s, conn: secured, reader: bufio.NewReader(secured)}
	}
	if !c.write("* OK providertest IMAP ready\r\n") {
		return
	}
	for {
		line, err := c.reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		tag, rest, _ := strings.Cut(line, " ")
		if tag == "" || rest == "" {
			if !c.write("* BAD empty command\r\n") {
				return
			}
			continue
		}
		if !c.command(tag, rest) {
			return
		}
	}
}

func (c *imapConn) write(value string) bool {
	_, err := io.WriteString(c.conn, value)
	return err == nil
}

func (c *imapConn) capabilities() string {
	if c.awaitingTLS {
		return "IMAP4rev1 STARTTLS LOGINDISABLED"
	}
	if !c.authenticated {
		capabilities := "IMAP4rev1 SASL-IR AUTH=PLAIN"
		if c.s.options.Gmail {
			capabilities += " X-GM-EXT-1 AUTH=XOAUTH2"
		} else if c.s.options.XOAuth2 {
			capabilities += " AUTH=XOAUTH2"
		}
		return capabilities
	}
	capabilities := "IMAP4rev1 UNSELECT IDLE NAMESPACE CHILDREN UIDPLUS ENABLE MOVE LIST-EXTENDED SPECIAL-USE"
	if c.s.options.NoMove {
		capabilities = strings.Replace(capabilities, " MOVE", "", 1)
	}
	if c.s.options.NoCopyUID {
		capabilities = strings.Replace(capabilities, " UIDPLUS", "", 1)
	}
	if c.s.options.UIDExpunge {
		capabilities += " UIDEXPUNGE"
	}
	if c.s.options.Condstore {
		capabilities += " CONDSTORE"
		if c.s.options.QResync {
			capabilities += " QRESYNC"
		}
	}
	if c.s.options.Gmail {
		capabilities += " X-GM-EXT-1"
	}
	return capabilities
}

// command answers one tagged command; false ends the connection.
func (c *imapConn) command(tag, rest string) bool {
	verb, arguments, _ := strings.Cut(rest, " ")
	verb = strings.ToUpper(verb)
	switch verb {
	case "LOGIN", "AUTHENTICATE":
		c.s.record(verb)
	default:
		c.s.record(rest)
	}
	if verb == "UID" {
		sub, subArguments, _ := strings.Cut(arguments, " ")
		verb, arguments = "UID "+strings.ToUpper(sub), subArguments
	}
	ok := func(text string) bool { return c.write(tag + " OK " + text + "\r\n") }
	no := func(text string) bool { return c.write(tag + " NO " + text + "\r\n") }
	bad := func(text string) bool { return c.write(tag + " BAD " + text + "\r\n") }
	if c.awaitingTLS && verb != "CAPABILITY" && verb != "STARTTLS" && verb != "LOGOUT" {
		return bad("STARTTLS first")
	}
	switch verb {
	case "CAPABILITY":
		return c.write("* CAPABILITY "+c.capabilities()+"\r\n") && ok("CAPABILITY completed")
	case "STARTTLS":
		if !c.awaitingTLS {
			return bad("STARTTLS unavailable")
		}
		if !ok("Begin TLS negotiation now") {
			return false
		}
		secured := tls.Server(c.conn, &tls.Config{Certificates: []tls.Certificate{c.s.certificate}, MinVersion: tls.VersionTLS12})
		if err := secured.Handshake(); err != nil {
			return false
		}
		c.conn, c.reader, c.awaitingTLS = secured, bufio.NewReader(secured), false
		return true
	// SUBSCRIBE and UNSUBSCRIBE are accepted without keeping any state.
	case "NOOP", "CHECK", "SUBSCRIBE", "UNSUBSCRIBE":
		return ok(verb + " completed")
	case "LOGOUT":
		c.write("* BYE providertest logging out\r\n")
		ok("LOGOUT completed")
		return false
	case "ID":
		return c.write("* ID NIL\r\n") && ok("ID completed")
	case "LOGIN":
		fields := imapArguments(arguments)
		if len(fields) != 2 {
			return bad("LOGIN needs a user and a password")
		}
		if !c.s.credentialsAccepted(fields[0], fields[1]) {
			return no("[AUTHENTICATIONFAILED] Invalid credentials (Failure)")
		}
		c.authenticated, c.store = true, c.s.storeFor(fields[0])
		return ok("[CAPABILITY " + c.capabilities() + "] " + fields[0] + " authenticated (Success)")
	case "AUTHENTICATE":
		mechanism, initial, _ := strings.Cut(arguments, " ")
		if c.s.options.XOAuth2 && strings.EqualFold(mechanism, "XOAUTH2") {
			user, token, valid := decodeXOAuth2(initial)
			if !valid || !c.s.credentialsAccepted(user, token) {
				return no("[AUTHENTICATIONFAILED] Invalid credentials (Failure)")
			}
			c.authenticated, c.store = true, c.s.storeFor(user)
			return ok("[CAPABILITY " + c.capabilities() + "] authenticated (Success)")
		}
		if !strings.EqualFold(mechanism, "PLAIN") {
			return no("[AUTHENTICATIONFAILED] Invalid credentials (Failure)")
		}
		if initial == "" {
			if !c.write("+ \r\n") {
				return false
			}
			line, err := c.reader.ReadString('\n')
			if err != nil {
				return false
			}
			initial = strings.TrimRight(line, "\r\n")
		}
		decoded, err := base64.StdEncoding.DecodeString(initial)
		parts := bytes.Split(decoded, []byte{0})
		if err != nil || len(parts) != 3 {
			return bad("invalid SASL PLAIN response")
		}
		if !c.s.credentialsAccepted(string(parts[1]), string(parts[2])) {
			return no("[AUTHENTICATIONFAILED] Invalid credentials (Failure)")
		}
		c.authenticated, c.store = true, c.s.storeFor(string(parts[1]))
		return ok("[CAPABILITY " + c.capabilities() + "] authenticated (Success)")
	}
	if !c.authenticated {
		return bad("command needs authentication")
	}
	switch verb {
	case "ENABLE":
		if c.s.options.Condstore && c.s.options.QResync && strings.Contains(strings.ToUpper(arguments), "QRESYNC") {
			if c.selected != "" {
				return bad("ENABLE needs the authenticated state")
			}
			c.qresync = true
			return c.write("* ENABLED QRESYNC\r\n") && ok("ENABLE completed")
		}
		return c.write("* ENABLED\r\n") && ok("ENABLE completed")
	case "NAMESPACE":
		return c.write("* NAMESPACE ((\"\" \"/\")) NIL NIL\r\n") && ok("NAMESPACE completed")
	case "LIST", "XLIST":
		// Reference and pattern only (what the Node sends): LIST-EXTENDED
		// selection options such as LIST (SUBSCRIBED) "" "*" are not parsed,
		// though the capability is advertised, and there is no LSUB.
		fields := imapArguments(arguments)
		if len(fields) >= 2 && fields[1] == "" {
			// RFC 3501 §6.3.8: an empty pattern asks for the hierarchy delimiter.
			return c.write("* LIST (\\Noselect) "+quote(c.s.delimiter())+" \"\"\r\n") && ok("LIST completed")
		}
		pattern := "*"
		if len(fields) >= 2 {
			pattern = fields[0] + fields[1]
		}
		return c.write(c.store.list(pattern)) && ok("LIST completed")
	case "SELECT", "EXAMINE":
		fields := imapArguments(arguments)
		if len(fields) < 1 {
			return bad("SELECT needs a mailbox")
		}
		response, found := c.store.selectMailbox(fields[0])
		if !found {
			c.selected = ""
			return no("[NONEXISTENT] Unknown Mailbox: " + fields[0])
		}
		c.selected = fields[0]
		mode := "[READ-WRITE]"
		if verb == "EXAMINE" {
			mode = "[READ-ONLY]"
		}
		return c.write(response) && ok(mode+" "+verb+" completed")
	case "UNSELECT", "CLOSE":
		c.selected = ""
		return ok(verb + " completed")
	case "STATUS":
		fields := imapArguments(arguments)
		if len(fields) < 1 {
			return bad("STATUS needs a mailbox")
		}
		response, found := c.store.status(fields[0], strings.ToUpper(arguments))
		if !found {
			return no("[NONEXISTENT] Unknown Mailbox")
		}
		return c.write(response) && ok("STATUS completed")
	case "CREATE":
		fields := imapArguments(arguments)
		if len(fields) != 1 || fields[0] == "" {
			return bad("CREATE needs a mailbox")
		}
		if !c.store.create(fields[0]) {
			return no("[ALREADYEXISTS] Mailbox exists")
		}
		return ok("CREATE completed")
	case "APPEND":
		return c.append(tag, arguments)
	case "IDLE":
		return c.idle(tag)
	}
	if c.selected == "" {
		return bad("no mailbox selected")
	}
	switch verb {
	case "UID SEARCH", "SEARCH":
		criteria, status := c.searchLiteral(tag, arguments)
		if status != "" {
			return status == "continue"
		}
		uids, err := c.store.search(c.selected, criteria)
		if err != nil {
			return bad(err.Error())
		}
		return c.write("* SEARCH"+uids+"\r\n") && ok("SEARCH completed (Success)")
	case "UID FETCH":
		response, err := c.store.fetch(c.selected, arguments, c.qresync)
		if err != nil {
			return bad(err.Error())
		}
		return c.write(response) && ok("FETCH completed (Success)")
	case "UID STORE":
		response, code, err := c.store.store(c.selected, arguments)
		if err != nil {
			return bad(err.Error())
		}
		return c.write(response) && ok(code+"STORE completed (Success)")
	case "UID MOVE", "UID COPY":
		response, err := c.store.transfer(c.selected, arguments, verb == "UID MOVE")
		if err != nil {
			if strings.HasPrefix(err.Error(), "[") {
				return no(err.Error())
			}
			return bad(err.Error())
		}
		return c.write(response.untagged) && ok(response.code+" "+strings.TrimPrefix(verb, "UID ")+" completed (Success)")
	case "UID EXPUNGE", "EXPUNGE":
		set := ""
		if verb == "UID EXPUNGE" {
			set = arguments
		}
		return c.write(c.store.expunge(c.selected, set)) && ok("EXPUNGE completed (Success)")
	}
	return bad("unknown command " + verb)
}

// searchLiteral turns one or more synchronizing literals "{n}" into quoted
// arguments: for each literal it answers the continuation request, reads
// exactly n bytes, then reads the remainder of the command line until no
// trailing "{m}" remains.
// A non-empty status means the command is already answered: "continue" keeps
// the connection, "close" ends it.
func (c *imapConn) searchLiteral(tag, arguments string) (criteria, status string) {
	if c.s.options.SearchBadCharset && strings.Contains(strings.ToUpper(arguments), "CHARSET") {
		if !c.write(tag + " NO [BADCHARSET (US-ASCII)] charset not supported\r\n") {
			return "", "close"
		}
		return "", "continue"
	}
	var assembled strings.Builder
	current := arguments
	for {
		open := strings.LastIndex(current, " {")
		if open < 0 || !strings.HasSuffix(current, "}") {
			assembled.WriteString(current)
			return assembled.String(), ""
		}
		size, err := strconv.Atoi(current[open+2 : len(current)-1])
		if err != nil || size < 0 || size > 1<<20 {
			if !c.write(tag + " BAD invalid literal\r\n") {
				return "", "close"
			}
			return "", "continue"
		}
		if !c.write("+ go ahead\r\n") {
			return "", "close"
		}
		literal := make([]byte, size)
		if _, err := io.ReadFull(c.reader, literal); err != nil {
			return "", "close"
		}
		rest, err := c.reader.ReadString('\n')
		if err != nil {
			return "", "close"
		}
		rest = strings.TrimRight(rest, "\r\n")
		if !c.s.options.DiscardLogs {
			c.s.mu.Lock()
			c.s.literals = append(c.s.literals, string(literal))
			c.s.mu.Unlock()
		}
		quoted := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(string(literal))
		assembled.WriteString(current[:open])
		assembled.WriteString(` "`)
		assembled.WriteString(quoted)
		assembled.WriteByte('"')
		if rest == "" {
			return assembled.String(), ""
		}
		current = rest
	}
}

func (c *imapConn) append(tag, arguments string) bool {
	open := strings.LastIndex(arguments, "{")
	if open < 0 || !strings.HasSuffix(arguments, "}") {
		return c.write(tag + " BAD APPEND needs a literal\r\n")
	}
	size, err := strconv.Atoi(strings.TrimSuffix(arguments[open+1:len(arguments)-1], "+"))
	if err != nil || size < 0 || size > 64<<20 {
		return c.write(tag + " BAD invalid literal\r\n")
	}
	fields := imapArguments(strings.TrimSpace(arguments[:open]))
	if len(fields) < 1 {
		return c.write(tag + " BAD APPEND needs a mailbox\r\n")
	}
	var flags []string
	for _, field := range fields[1:] {
		if strings.HasPrefix(field, "(") {
			flags = strings.Fields(strings.Trim(field, "()"))
		}
	}
	if !strings.HasSuffix(arguments[open:], "+}") && !c.write("+ go ahead\r\n") {
		return false
	}
	literal := make([]byte, size)
	if _, err := io.ReadFull(c.reader, literal); err != nil {
		return false
	}
	if _, err := c.reader.ReadString('\n'); err != nil {
		return false
	}
	validity, uid, found := c.store.appendMessage(fields[0], flags, literal)
	if !found {
		return c.write(tag + " NO [TRYCREATE] Folder doesn't exist\r\n")
	}
	if c.s.options.NoAppendUID {
		return c.write(tag + " OK APPEND completed\r\n")
	}
	return c.write(fmt.Sprintf("%s OK [APPENDUID %d %d] APPEND completed (Success)\r\n", tag, validity, uid))
}

func (c *imapConn) idle(tag string) bool {
	c.store.mu.Lock()
	changed := c.store.changed
	c.store.mu.Unlock()
	if !c.write("+ idling\r\n") {
		return false
	}
	lines := make(chan string, 1)
	go func() {
		line, err := c.reader.ReadString('\n')
		if err != nil {
			close(lines)
			return
		}
		lines <- line
	}()
	for {
		select {
		case <-changed:
			c.store.mu.Lock()
			changed = c.store.changed
			count := 0
			if box := c.store.mailboxLocked(c.selected); box != nil {
				count = len(box.Messages)
			}
			c.store.mu.Unlock()
			if c.selected != "" && !c.write(fmt.Sprintf("* %d EXISTS\r\n", count)) {
				return false
			}
		case line, ok := <-lines:
			if !ok || !strings.EqualFold(strings.TrimSpace(line), "DONE") {
				return false
			}
			c.s.record("DONE")
			return c.write(tag + " OK IDLE terminated (Success)\r\n")
		}
	}
}

// list answers LIST for the mailboxes matching pattern, where * matches
// anything and % anything but the "/" delimiter (INBOX in any case).
func (s *mailStore) list(pattern string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	delimiter := "/"
	if s.options != nil && s.options.Delimiter != "" {
		delimiter = s.options.Delimiter
	}
	var out strings.Builder
	for _, box := range s.mailboxes {
		if !listMatches(pattern, box.Name) {
			continue
		}
		children := `\HasNoChildren`
		for _, other := range s.mailboxes {
			if strings.HasPrefix(other.Name, box.Name+"/") {
				children = `\HasChildren`
				break
			}
		}
		attributes := []string{children}
		if box.NoSelect {
			attributes = append(attributes, `\Noselect`)
		}
		if box.SpecialUse != "" {
			attributes = append(attributes, box.SpecialUse)
		}
		fmt.Fprintf(&out, "* LIST (%s) %s %s\r\n", strings.Join(attributes, " "), quote(delimiter), quote(box.Name))
	}
	return out.String()
}

func listMatches(pattern, name string) bool {
	if strings.EqualFold(name, "INBOX") && strings.EqualFold(pattern, "INBOX") {
		return true
	}
	if pattern == "" {
		return name == ""
	}
	switch pattern[0] {
	case '*':
		for index := 0; index <= len(name); index++ {
			if listMatches(pattern[1:], name[index:]) {
				return true
			}
		}
		return false
	case '%':
		for index := 0; index <= len(name); index++ {
			if listMatches(pattern[1:], name[index:]) {
				return true
			}
			if index < len(name) && name[index] == '/' {
				return false
			}
		}
		return false
	}
	return name != "" && name[0] == pattern[0] && listMatches(pattern[1:], name[1:])
}

func (s *mailStore) selectMailbox(name string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	box := s.mailboxLocked(name)
	if box == nil || box.NoSelect {
		return "", false
	}
	response := fmt.Sprintf("* FLAGS (\\Answered \\Flagged \\Draft \\Deleted \\Seen)\r\n* OK [PERMANENTFLAGS (\\Answered \\Flagged \\Draft \\Deleted \\Seen \\*)] Flags permitted.\r\n* OK [UIDVALIDITY %d] UIDs valid.\r\n* %d EXISTS\r\n* 0 RECENT\r\n* OK [UIDNEXT %d] Predicted next UID.\r\n", box.validity, len(box.Messages), box.nextUID)
	if s.options.Condstore {
		response += fmt.Sprintf("* OK [HIGHESTMODSEQ %d] Highest\r\n", box.highestModSeq)
	}
	return response, true
}

// status answers a fixed set of items, and HIGHESTMODSEQ when asked for it
// (with Condstore); requested is the upper-cased argument line.
func (s *mailStore) status(name, requested string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	box := s.mailboxLocked(name)
	if box == nil || box.NoSelect {
		return "", false
	}
	unseen := 0
	for _, message := range box.Messages {
		if !hasFlag(message.Flags, `\Seen`) {
			unseen++
		}
	}
	modSeq := ""
	if s.options.Condstore && strings.Contains(requested, "HIGHESTMODSEQ") {
		modSeq = fmt.Sprintf(" HIGHESTMODSEQ %d", box.highestModSeq)
	}
	return fmt.Sprintf("* STATUS %s (MESSAGES %d UIDNEXT %d UIDVALIDITY %d UNSEEN %d RECENT 0%s)\r\n", quote(box.Name), len(box.Messages), box.nextUID, box.validity, unseen, modSeq), true
}

func (s *mailStore) create(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mailboxLocked(name) != nil {
		return false
	}
	s.mailboxes = append(s.mailboxes, &mailbox{Mailbox: Mailbox{Name: name}, validity: s.validityBase + uint32(len(s.mailboxes)), nextUID: 1, highestModSeq: 1})
	return true
}

func (s *mailStore) appendMessage(name string, flags []string, raw []byte) (uint32, uint32, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	box := s.mailboxLocked(name)
	if box == nil || box.NoSelect {
		return 0, 0, false
	}
	uid := s.deliverLocked(box, Message{Flags: flags, Raw: raw}, time.Now().UTC().Truncate(time.Second))
	s.notifyLocked()
	return box.validity, uid, true
}

// uidMatcher reads an IMAP UID set; "*" is the mailbox's highest UID.
func uidMatcher(set string, highest uint32) (func(uint32) bool, error) {
	type span struct{ low, high uint32 }
	var spans []span
	bound := func(text string) (uint32, error) {
		if text == "*" {
			return highest, nil
		}
		value, err := strconv.ParseUint(text, 10, 32)
		return uint32(value), err
	}
	for _, part := range strings.Split(set, ",") {
		low, high, isRange := strings.Cut(part, ":")
		first, err := bound(low)
		if err != nil {
			return nil, fmt.Errorf("invalid UID set")
		}
		last := first
		if isRange {
			if last, err = bound(high); err != nil {
				return nil, fmt.Errorf("invalid UID set")
			}
		}
		if first > last {
			first, last = last, first
		}
		spans = append(spans, span{first, last})
	}
	return func(uid uint32) bool {
		for _, s := range spans {
			if uid >= s.low && uid <= s.high {
				return true
			}
		}
		return false
	}, nil
}

func highestUID(box *mailbox) uint32 {
	if len(box.Messages) == 0 {
		return 0
	}
	return box.Messages[len(box.Messages)-1].UID
}

// search answers ALL, UID <set>, HEADER <field> <value> (a case-insensitive substring of the field's values), TEXT
// <string> (a case-insensitive substring of the whole message), X-GM-RAW <query> (Gmail; every term must occur in the
// message), FLAGGED, UNSEEN, DELETED, OR <key> <key>, and conjunctions of them.
func (s *mailStore) search(name, criteria string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	box := s.mailboxLocked(name)
	if box == nil {
		return "", fmt.Errorf("no mailbox")
	}
	tokens := imapArguments(criteria)
	var tests []func(Message) bool
	for index := 0; index < len(tokens); {
		test, next, err := s.searchKey(box, tokens, index)
		if err != nil {
			return "", err
		}
		if test != nil {
			tests = append(tests, test)
		}
		index = next
	}
	var out strings.Builder
	for _, message := range box.Messages {
		matches := true
		for _, test := range tests {
			if !test(message) {
				matches = false
				break
			}
		}
		if matches {
			fmt.Fprintf(&out, " %d", message.UID)
		}
	}
	return out.String(), nil
}

// searchKey reads the search key at tokens[index]: its test (nil for one that matches everything) and the index after
// it.
func (s *mailStore) searchKey(box *mailbox, tokens []string, index int) (func(Message) bool, int, error) {
	switch strings.ToUpper(tokens[index]) {
	case "ALL", "UTF-8", "US-ASCII":
		return nil, index + 1, nil
	case "CHARSET":
		return nil, index + 2, nil
	case "UID":
		if index+1 >= len(tokens) {
			return nil, 0, fmt.Errorf("UID needs a set")
		}
		match, err := uidMatcher(tokens[index+1], highestUID(box))
		if err != nil {
			return nil, 0, err
		}
		return func(message Message) bool { return match(message.UID) }, index + 2, nil
	case "HEADER":
		if index+2 >= len(tokens) {
			return nil, 0, fmt.Errorf("HEADER needs a field and a value")
		}
		field, value := tokens[index+1], tokens[index+2]
		headerBlind := s.headerBlind.Load()
		return func(message Message) bool {
			if headerBlind {
				return false
			}
			header, _ := splitMessage(message.bytes())
			for _, got := range header.Values(field) {
				if strings.Contains(strings.ToLower(got), strings.ToLower(value)) {
					return true
				}
			}
			return false
		}, index + 3, nil
	case "TEXT":
		if index+1 >= len(tokens) {
			return nil, 0, fmt.Errorf("TEXT needs a string")
		}
		needle := strings.ToLower(tokens[index+1])
		blind := s.searchBlind.Load()
		return func(message Message) bool {
			return !blind && strings.Contains(strings.ToLower(string(message.bytes())), needle)
		}, index + 2, nil
	case "X-GM-RAW":
		if !s.options.Gmail || index+1 >= len(tokens) {
			return nil, 0, fmt.Errorf("X-GM-RAW is Gmail only")
		}
		rawTerms := strings.Fields(strings.ToLower(tokens[index+1]))
		var terms []string
		for _, term := range rawTerms {
			cleaned := strings.Trim(term, `"()`)
			if cleaned == "" || cleaned == "or" || strings.HasPrefix(cleaned, "after:") || strings.HasPrefix(cleaned, "before:") || strings.HasPrefix(cleaned, "is:") || strings.HasPrefix(cleaned, "has:") || strings.HasPrefix(cleaned, "in:") {
				continue
			}
			if idx := strings.IndexByte(cleaned, ':'); idx >= 0 {
				cleaned = strings.Trim(cleaned[idx+1:], `"`)
			}
			if cleaned != "" {
				terms = append(terms, cleaned)
			}
		}
		blind := s.searchBlind.Load()
		return func(message Message) bool {
			if blind {
				return false
			}
			text := strings.ToLower(string(message.bytes()))
			for _, term := range terms {
				if !strings.Contains(text, term) {
					return false
				}
			}
			return true
		}, index + 2, nil
	case "UNSEEN":
		return func(message Message) bool { return !hasFlag(message.Flags, `\Seen`) }, index + 1, nil
	case "SEEN":
		return func(message Message) bool { return hasFlag(message.Flags, `\Seen`) }, index + 1, nil
	case "FLAGGED":
		return func(message Message) bool { return hasFlag(message.Flags, `\Flagged`) }, index + 1, nil
	case "DELETED":
		return func(message Message) bool { return hasFlag(message.Flags, `\Deleted`) }, index + 1, nil
	case "FROM", "TO", "CC", "BCC", "SUBJECT":
		if index+1 >= len(tokens) {
			return nil, 0, fmt.Errorf("%s needs a string", tokens[index])
		}
		field, needle := tokens[index], strings.ToLower(tokens[index+1])
		return func(message Message) bool {
			header, _ := splitMessage(message.bytes())
			for _, got := range header.Values(field) {
				if strings.Contains(strings.ToLower(got), needle) {
					return true
				}
			}
			return false
		}, index + 2, nil
	case "SINCE", "BEFORE":
		if index+1 >= len(tokens) {
			return nil, 0, fmt.Errorf("%s needs a date", tokens[index])
		}
		cutoff, err := time.Parse("02-Jan-2006", tokens[index+1])
		if err != nil {
			return nil, 0, fmt.Errorf("invalid date %q: %w", tokens[index+1], err)
		}
		isBefore := strings.ToUpper(tokens[index]) == "BEFORE"
		return func(message Message) bool {
			day := message.InternalDate.UTC().Truncate(24 * time.Hour)
			if isBefore {
				return day.Before(cutoff)
			}
			return !day.Before(cutoff)
		}, index + 2, nil
	case "NOT":
		if index+1 >= len(tokens) {
			return nil, 0, fmt.Errorf("NOT needs a key")
		}
		child, next, err := s.searchKey(box, tokens, index+1)
		if err != nil {
			return nil, 0, err
		}
		return func(message Message) bool {
			return child != nil && !child(message)
		}, next, nil
	case "OR":
		if index+1 >= len(tokens) {
			return nil, 0, fmt.Errorf("OR needs two keys")
		}
		left, next, err := s.searchKey(box, tokens, index+1)
		if err != nil || next >= len(tokens) {
			return nil, 0, fmt.Errorf("OR needs two keys")
		}
		right, after, err := s.searchKey(box, tokens, next)
		if err != nil {
			return nil, 0, err
		}
		return func(message Message) bool {
			return left == nil || right == nil || left(message) || right(message)
		}, after, nil
	}
	if tok := tokens[index]; strings.HasPrefix(tok, "(") && strings.HasSuffix(tok, ")") {
		body := tok[1 : len(tok)-1]
		if strings.HasPrefix(body, " ") || strings.HasSuffix(body, " ") {
			return nil, 0, fmt.Errorf("RFC 3501 forbids spaces inside search parentheses: %q", tok)
		}
		inner := imapArguments(body)
		var sub []func(Message) bool
		for pos := 0; pos < len(inner); {
			test, next, err := s.searchKey(box, inner, pos)
			if err != nil {
				return nil, 0, err
			}
			if test != nil {
				sub = append(sub, test)
			}
			pos = next
		}
		return func(message Message) bool {
			for _, test := range sub {
				if !test(message) {
					return false
				}
			}
			return true
		}, index + 1, nil
	}
	return nil, 0, fmt.Errorf("unsupported search key %s", tokens[index])
}

func (s *mailStore) fetch(name, arguments string, qresync bool) (string, error) {
	set, items, found := strings.Cut(arguments, " ")
	if !found {
		return "", fmt.Errorf("FETCH needs items")
	}
	items = strings.TrimSpace(items)
	modifiers := ""
	if strings.HasPrefix(items, "(") {
		closing := matchingParen(items)
		if closing < 0 {
			return "", fmt.Errorf("unbalanced FETCH items")
		}
		items, modifiers = items[1:closing], strings.TrimSpace(items[closing+1:])
	}
	requested := fetchItems(items)
	// (CHANGEDSINCE n) answers only what changed after n, with its MODSEQ.
	changedSince, hasChangedSince, vanished := uint64(0), false, false
	if modifiers != "" {
		// (CHANGEDSINCE n VANISHED) is taken only once the client enabled QRESYNC.
		if inner := strings.TrimSuffix(strings.TrimSpace(modifiers), ")"); strings.HasSuffix(strings.ToUpper(inner), " VANISHED") {
			if !qresync {
				return "", fmt.Errorf("VANISHED needs ENABLE QRESYNC")
			}
			vanished, modifiers = true, inner[:len(inner)-len(" VANISHED")]+")"
		}
		value, ok := modifierValue(modifiers, "CHANGEDSINCE")
		if !ok || !s.options.Condstore {
			return "", fmt.Errorf("unsupported FETCH modifier %s", modifiers)
		}
		changedSince, hasChangedSince = value, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	box := s.mailboxLocked(name)
	if box == nil {
		return "", fmt.Errorf("no mailbox")
	}
	match, err := uidMatcher(set, highestUID(box))
	if err != nil {
		return "", err
	}
	var out strings.Builder
	if vanished {
		var gone []uint32
		if s.options.VanishedForgotten {
			present := map[uint32]bool{}
			for _, message := range box.Messages {
				present[message.UID] = true
			}
			for uid := uint32(1); uid < box.nextUID; uid++ {
				if !present[uid] && match(uid) {
					gone = append(gone, uid)
				}
			}
		} else {
			for uid, modSeq := range box.vanished {
				if modSeq > changedSince && match(uid) {
					gone = append(gone, uid)
				}
			}
			slices.Sort(gone)
		}
		if len(gone) > 0 {
			fmt.Fprintf(&out, "* VANISHED (EARLIER) %s\r\n", joinUIDs(gone))
		}
	}
	for sequence, message := range box.Messages {
		if !match(message.UID) || hasChangedSince && message.modSeq <= changedSince {
			continue
		}
		var made []byte
		raw := func() []byte {
			if made == nil {
				made = message.bytes()
			}
			return made
		}
		var plain, literal []string
		plain = append(plain, fmt.Sprintf("UID %d", message.UID))
		if hasChangedSince {
			plain = append(plain, fmt.Sprintf("MODSEQ (%d)", message.modSeq))
		}
		for _, item := range requested {
			upper := strings.ToUpper(item)
			switch {
			case upper == "UID":
			case upper == "MODSEQ" && s.options.Condstore:
				if !hasChangedSince {
					plain = append(plain, fmt.Sprintf("MODSEQ (%d)", message.modSeq))
				}
			case upper == "FLAGS":
				plain = append(plain, "FLAGS ("+strings.Join(message.Flags, " ")+")")
			case upper == "INTERNALDATE":
				plain = append(plain, `INTERNALDATE "`+message.InternalDate.Format("02-Jan-2006 15:04:05 -0700")+`"`)
			case upper == "RFC822.SIZE":
				plain = append(plain, fmt.Sprintf("RFC822.SIZE %d", message.size()))
			case upper == "BODYSTRUCTURE" || upper == "BODY":
				plain = append(plain, upper+" "+bodyStructure(raw()))
			case upper == "ENVELOPE":
				plain = append(plain, "ENVELOPE (NIL NIL NIL NIL NIL NIL NIL NIL NIL NIL)")
			case upper == "X-GM-MSGID" && s.options.Gmail:
				plain = append(plain, fmt.Sprintf("X-GM-MSGID %d", message.GmailID))
			case upper == "X-GM-THRID" && s.options.Gmail:
				plain = append(plain, fmt.Sprintf("X-GM-THRID %d", message.GmailThreadID))
			case upper == "X-GM-LABELS" && s.options.Gmail:
				plain = append(plain, "X-GM-LABELS ("+strings.Join(quoteLabels(s.labelsLocked(box, message)), " ")+")")
			case strings.HasPrefix(upper, "BODY[") || strings.HasPrefix(upper, "BODY.PEEK[") || upper == "RFC822" || upper == "RFC822.HEADER":
				section, partial := bodySection(item)
				content, ok := sectionContent(raw(), section)
				if !ok {
					content = nil
				}
				if partial != nil {
					start, length := partial[0], partial[1]
					if start > len(content) {
						content = nil
					} else {
						content = content[start:min(len(content), start+length)]
					}
					literal = append(literal, fmt.Sprintf("BODY[%s]<%d> {%d}\r\n%s", section, partial[0], len(content), content))
					continue
				}
				name := "BODY[" + section + "]"
				if upper == "RFC822" || upper == "RFC822.HEADER" {
					name = upper
				}
				literal = append(literal, fmt.Sprintf("%s {%d}\r\n%s", name, len(content), content))
				if !strings.Contains(upper, ".PEEK") && strings.HasPrefix(upper, "BODY[") && !hasFlag(message.Flags, `\Seen`) {
					box.Messages[sequence].Flags = append(box.Messages[sequence].Flags, `\Seen`)
					box.Messages[sequence].modSeq = s.bumpLocked(box)
				}
			default:
				return "", fmt.Errorf("unsupported FETCH item %s", item)
			}
		}
		fmt.Fprintf(&out, "* %d FETCH (%s)\r\n", sequence+1, strings.Join(append(plain, literal...), " "))
	}
	return out.String(), nil
}

// modifierValue reads "(NAME n)", a CONDSTORE command modifier.
func modifierValue(modifiers, name string) (uint64, bool) {
	fields := strings.Fields(strings.Trim(strings.TrimSpace(modifiers), "()"))
	if len(fields) != 2 || !strings.EqualFold(fields[0], name) {
		return 0, false
	}
	value, err := strconv.ParseUint(fields[1], 10, 64)
	return value, err == nil
}

// labelsLocked is a message's X-GM-LABELS: its own labels plus the system
// label of the mailbox it sits in.
func (s *mailStore) labelsLocked(box *mailbox, message Message) []string {
	labels := append([]string(nil), message.Labels...)
	system := ""
	switch {
	case strings.EqualFold(box.Name, "INBOX"):
		system = `\Inbox`
	case box.SpecialUse == `\Sent`:
		system = `\Sent`
	case box.SpecialUse == `\Drafts`:
		system = `\Draft`
	case box.SpecialUse == `\Trash`:
		system = `\Trash`
	case box.SpecialUse == `\Junk`:
		system = `\Spam`
	case box.SpecialUse == "" && !box.NoSelect:
		system = box.Name
	}
	if system != "" && !hasFlag(labels, system) {
		labels = append([]string{system}, labels...)
	}
	return labels
}

// store answers UID STORE; with Condstore an (UNCHANGEDSINCE n) modifier
// leaves the messages changed after n alone and names them in a
// "[MODIFIED …] " code for the tagged answer.
func (s *mailStore) store(name, arguments string) (string, string, error) {
	unchangedSince, conditional := uint64(0), false
	if set, rest, found := strings.Cut(arguments, " "); found && strings.HasPrefix(strings.ToUpper(rest), "(UNCHANGEDSINCE") {
		closing := strings.Index(rest, ")")
		value, ok := modifierValue(rest[:closing+1], "UNCHANGEDSINCE")
		if closing < 0 || !ok || !s.options.Condstore {
			return "", "", fmt.Errorf("unsupported STORE modifier")
		}
		unchangedSince, conditional = value, true
		arguments = set + " " + strings.TrimSpace(rest[closing+1:])
	}
	fields := strings.SplitN(arguments, " ", 3)
	if len(fields) < 3 {
		return "", "", fmt.Errorf("STORE needs a set, an item and values")
	}
	set, item, values := fields[0], strings.ToUpper(fields[1]), imapArguments(strings.Trim(strings.TrimSpace(fields[2]), "()"))
	silent := strings.HasSuffix(item, ".SILENT")
	item = strings.TrimSuffix(item, ".SILENT")
	s.mu.Lock()
	defer s.mu.Unlock()
	box := s.mailboxLocked(name)
	if box == nil {
		return "", "", fmt.Errorf("no mailbox")
	}
	match, err := uidMatcher(set, highestUID(box))
	if err != nil {
		return "", "", err
	}
	var out strings.Builder
	var moveToTrash, modified []uint32
	var unInbox []uint64
	touched := map[uint64]bool{}
	for index := range box.Messages {
		message := &box.Messages[index]
		if !match(message.UID) {
			continue
		}
		if conditional && message.modSeq > unchangedSince {
			modified = append(modified, message.UID)
			continue
		}
		touched[message.GmailID] = true
		message.modSeq = s.bumpLocked(box)
		switch item {
		case "FLAGS":
			message.Flags = append([]string(nil), values...)
		case "+FLAGS":
			message.Flags = union(message.Flags, values)
		case "-FLAGS":
			message.Flags = without(message.Flags, values)
		case "X-GM-LABELS", "+X-GM-LABELS", "-X-GM-LABELS":
			if !s.options.Gmail {
				return "", "", fmt.Errorf("X-GM-LABELS is Gmail only")
			}
			for _, value := range values {
				switch {
				case item != "-X-GM-LABELS" && strings.EqualFold(value, `\Trash`):
					moveToTrash = append(moveToTrash, message.UID)
				case item == "-X-GM-LABELS" && strings.EqualFold(value, `\Inbox`) && strings.EqualFold(box.Name, "INBOX"):
					// Real Gmail answers OK and changes nothing: a message can't drop the label of the
					// mailbox it is selected in. Archiving from INBOX is a move to All Mail.
				case item == "-X-GM-LABELS" && strings.EqualFold(value, `\Inbox`):
					// From any other mailbox (a label, All Mail) it archives: the INBOX copy goes.
					unInbox = append(unInbox, message.GmailID)
				case item == "-X-GM-LABELS":
					message.Labels = without(message.Labels, []string{value})
				default:
					message.Labels = union(message.Labels, []string{value})
				}
			}
		default:
			return "", "", fmt.Errorf("unsupported STORE item %s", item)
		}
		if !silent {
			fmt.Fprintf(&out, "* %d FETCH (UID %d FLAGS (%s))\r\n", index+1, message.UID, strings.Join(message.Flags, " "))
		}
	}
	if strings.HasSuffix(item, "FLAGS") {
		s.syncFlagsLocked(box, touched)
	}
	// Gmail: a \Trash label moves the message to Trash; removing \Inbox outside
	// INBOX archives it (its INBOX copy goes; it stays in All Mail and its labels).
	if trash := s.mailboxByUseLocked(`\Trash`); trash != nil && len(moveToTrash) > 0 {
		s.moveLocked(box, trash, moveToTrash, false)
	}
	if inbox := s.mailboxLocked("INBOX"); inbox != nil && len(unInbox) > 0 {
		kept := inbox.Messages[:0:0]
		for _, message := range inbox.Messages {
			if !slices.Contains(unInbox, message.GmailID) {
				kept = append(kept, message)
			}
		}
		if len(kept) < len(inbox.Messages) {
			var left []uint32
			for _, message := range inbox.Messages {
				if slices.Contains(unInbox, message.GmailID) {
					left = append(left, message.UID)
				}
			}
			s.vanishLocked(inbox, left)
		}
		inbox.Messages = kept
	}
	s.notifyLocked()
	code := ""
	if len(modified) > 0 {
		code = "[MODIFIED " + joinUIDs(modified) + "] "
	}
	return out.String(), code, nil
}

type transferResponse struct{ untagged, code string }

func (s *mailStore) transfer(name, arguments string, move bool) (transferResponse, error) {
	set, destinationArgument, found := strings.Cut(arguments, " ")
	if !found {
		return transferResponse{}, fmt.Errorf("needs a set and a mailbox")
	}
	destinationNames := imapArguments(destinationArgument)
	if len(destinationNames) != 1 {
		return transferResponse{}, fmt.Errorf("needs one mailbox")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	source, destination := s.mailboxLocked(name), s.mailboxLocked(destinationNames[0])
	if source == nil {
		return transferResponse{}, fmt.Errorf("no mailbox")
	}
	if destination == nil || destination.NoSelect {
		return transferResponse{}, fmt.Errorf("[TRYCREATE] No folder %s (Failure)", destinationNames[0])
	}
	match, err := uidMatcher(set, highestUID(source))
	if err != nil {
		return transferResponse{}, err
	}
	if move && s.options.MoveIgnored {
		return transferResponse{}, nil
	}
	var uids []uint32
	for _, message := range source.Messages {
		if match(message.UID) {
			uids = append(uids, message.UID)
		}
	}
	if len(uids) == 0 {
		return transferResponse{code: ""}, nil
	}
	sourceUIDs, destinationUIDs, expunged := s.moveLocked(source, destination, uids, !move)
	code := fmt.Sprintf("[COPYUID %d %s %s]", destination.validity, joinUIDs(sourceUIDs), joinUIDs(destinationUIDs))
	if s.options.NoCopyUID {
		code = ""
	}
	var untagged strings.Builder
	if move {
		if code != "" {
			untagged.WriteString("* OK " + code + "\r\n")
		}
		for _, sequence := range expunged {
			fmt.Fprintf(&untagged, "* %d EXPUNGE\r\n", sequence)
		}
		code = ""
	}
	s.notifyLocked()
	return transferResponse{untagged: untagged.String(), code: code}, nil
}

// moveLocked copies uids from source to destination (nil: nowhere) and,
// unless keep, removes them from source. It returns the source and
// destination UIDs and the expunged sequence numbers, highest first.
func (s *mailStore) moveLocked(source, destination *mailbox, uids []uint32, keep bool) ([]uint32, []uint32, []int) {
	wanted := map[uint32]bool{}
	for _, uid := range uids {
		wanted[uid] = true
	}
	var sourceUIDs, destinationUIDs []uint32
	var expunged []int
	all := s.allMailLocked()
	leavesAllMail := all != nil && destination != nil && (destination.SpecialUse == `\Trash` || destination.SpecialUse == `\Junk`)
	var gone []uint64
	if all != nil && source == all && destination != nil && inAllMail(destination) {
		keep = true // a label added to an All Mail message: it stays in All Mail
	}
	remaining := source.Messages[:0:0]
	for index, message := range source.Messages {
		if !wanted[message.UID] {
			remaining = append(remaining, message)
			continue
		}
		sourceUIDs = append(sourceUIDs, message.UID)
		if destination != nil && destination != source {
			copied := copyMessage(message)
			copied.UID = 0
			if existing := s.allMailCopy(destination, message.GmailID); existing != nil {
				// Already in All Mail: archiving just drops the source copy.
				destinationUIDs = append(destinationUIDs, existing.UID)
			} else {
				destinationUIDs = append(destinationUIDs, s.deliverLocked(destination, copied, message.InternalDate))
			}
			if leavesAllMail {
				gone = append(gone, message.GmailID)
			}
		}
		if keep {
			remaining = append(remaining, message)
		} else {
			expunged = append(expunged, index+1)
		}
	}
	var left []uint32
	for _, index := range expunged {
		left = append(left, source.Messages[index-1].UID)
	}
	source.Messages = remaining
	s.vanishLocked(source, left)
	// Trashed or spammed mail leaves every other mailbox, All Mail included.
	for _, box := range s.mailboxes {
		if box == source || box == destination || len(gone) == 0 {
			continue
		}
		kept := box.Messages[:0:0]
		var left []uint32
		for _, message := range box.Messages {
			if !slices.Contains(gone, message.GmailID) {
				kept = append(kept, message)
			} else {
				left = append(left, message.UID)
			}
		}
		s.vanishLocked(box, left)
		box.Messages = kept
	}
	sort.Sort(sort.Reverse(sort.IntSlice(expunged)))
	return sourceUIDs, destinationUIDs, expunged
}

func (s *mailStore) expunge(name, set string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	box := s.mailboxLocked(name)
	if box == nil {
		return ""
	}
	match := func(uint32) bool { return true }
	if set != "" {
		if parsed, err := uidMatcher(set, highestUID(box)); err == nil {
			match = parsed
		}
	}
	var uids []uint32
	for _, message := range box.Messages {
		if match(message.UID) && hasFlag(message.Flags, `\Deleted`) {
			uids = append(uids, message.UID)
		}
	}
	var trash *mailbox
	if s.allMailLocked() == box {
		trash = s.mailboxByUseLocked(`\Trash`)
	}
	_, _, expunged := s.moveLocked(box, trash, uids, false)
	var out strings.Builder
	for _, sequence := range expunged {
		fmt.Fprintf(&out, "* %d EXPUNGE\r\n", sequence)
	}
	s.notifyLocked()
	return out.String()
}

// ---- SMTP ----

func (s *Server) serveSMTP(raw net.Conn) {
	conn := raw
	secured := false
	if s.options.SMTPSecurity == provider.TransportImplicitTLS {
		tlsConn := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{s.certificate}, MinVersion: tls.VersionTLS12})
		if err := tlsConn.Handshake(); err != nil {
			return
		}
		conn, secured = tlsConn, true
	}
	reader := bufio.NewReader(conn)
	write := func(value string) bool {
		_, err := io.WriteString(conn, value)
		return err == nil
	}
	if !write("220 providertest ESMTP ready\r\n") {
		return
	}
	authenticated := false
	var signedIn string
	var from string
	var recipients []string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb, arguments, _ := strings.Cut(line, " ")
		verb = strings.ToUpper(verb)
		if verb == "AUTH" {
			mechanism, _, _ := strings.Cut(arguments, " ")
			s.record("AUTH " + strings.ToUpper(mechanism))
		} else {
			s.record(line)
		}
		switch verb {
		case "EHLO", "HELO":
			extensions := []string{"providertest at your service", "SIZE 35882577", "8BITMIME", "ENHANCEDSTATUSCODES", "PIPELINING", "SMTPUTF8"}
			if secured {
				if s.options.XOAuth2 {
					extensions = append(extensions, "AUTH LOGIN PLAIN XOAUTH2")
				} else {
					extensions = append(extensions, "AUTH LOGIN PLAIN")
				}
			} else {
				extensions = append(extensions, "STARTTLS")
			}
			var out strings.Builder
			for index, extension := range extensions {
				separator := "-"
				if index == len(extensions)-1 {
					separator = " "
				}
				out.WriteString("250" + separator + extension + "\r\n")
			}
			if !write(out.String()) {
				return
			}
		case "STARTTLS":
			if secured {
				write("503 5.5.1 TLS already active\r\n")
				continue
			}
			if !write("220 2.0.0 Ready to start TLS\r\n") {
				return
			}
			tlsConn := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{s.certificate}, MinVersion: tls.VersionTLS12})
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn, reader, secured = tlsConn, bufio.NewReader(tlsConn), true
		case "AUTH":
			if !secured {
				write("530 5.7.0 Must issue a STARTTLS command first\r\n")
				continue
			}
			mechanism, initial, _ := strings.Cut(arguments, " ")
			var user, password string
			switch strings.ToUpper(mechanism) {
			case "XOAUTH2":
				decodedUser, token, valid := decodeXOAuth2(initial)
				if !s.options.XOAuth2 || !valid {
					write("504 5.7.4 Unrecognized authentication type\r\n")
					continue
				}
				user, password = decodedUser, token
			case "PLAIN":
				if initial == "" {
					if !write("334 \r\n") {
						return
					}
					response, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					initial = strings.TrimRight(response, "\r\n")
				}
				decoded, err := base64.StdEncoding.DecodeString(initial)
				parts := bytes.Split(decoded, []byte{0})
				if err != nil || len(parts) != 3 {
					write("501 5.5.2 Cannot decode response\r\n")
					continue
				}
				user, password = string(parts[1]), string(parts[2])
			case "LOGIN":
				if !write("334 VXNlcm5hbWU6\r\n") {
					return
				}
				userLine, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				decodedUser, err := base64.StdEncoding.DecodeString(strings.TrimRight(userLine, "\r\n"))
				if err != nil {
					write("501 5.5.2 Cannot decode response\r\n")
					continue
				}
				user = string(decodedUser)
				if !write("334 UGFzc3dvcmQ6\r\n") {
					return
				}
				response, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				decoded, err := base64.StdEncoding.DecodeString(strings.TrimRight(response, "\r\n"))
				if err != nil {
					write("501 5.5.2 Cannot decode response\r\n")
					continue
				}
				password = string(decoded)
			default:
				write("504 5.7.4 Unrecognized authentication type\r\n")
				continue
			}
			if s.options.SMTPClientAuthDisabled {
				write("535 5.7.139 Authentication unsuccessful, SmtpClientAuthentication is disabled for the Mailbox. Visit https://aka.ms/smtp_auth_disabled for more information.\r\n")
				continue
			}
			if s.options.SMTPRefusesAuth || !s.credentialsAccepted(user, password) {
				write("535 5.7.8 Username and Password not accepted.\r\n")
				continue
			}
			authenticated, signedIn = true, user
			write("235 2.7.0 Accepted\r\n")
		case "MAIL":
			if !authenticated {
				write("530 5.7.0 Authentication Required\r\n")
				continue
			}
			from, recipients = smtpPath(arguments), nil
			write("250 2.1.0 OK\r\n")
		case "RCPT":
			if from == "" && !authenticated {
				write("503 5.5.1 MAIL first\r\n")
				continue
			}
			recipients = append(recipients, smtpPath(arguments))
			write("250 2.1.5 OK\r\n")
		case "DATA":
			if len(recipients) == 0 {
				write("503 5.5.1 RCPT first\r\n")
				continue
			}
			if !write("354 Go ahead\r\n") {
				return
			}
			var message bytes.Buffer
			for {
				dataLine, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				if dataLine == ".\r\n" || dataLine == ".\n" {
					break
				}
				message.WriteString(strings.TrimPrefix(dataLine, "."))
			}
			s.submit(signedIn, Submission{From: from, To: recipients, Message: message.Bytes()})
			from, recipients = "", nil
			s.mu.Lock()
			drop := s.dropAfterData
			s.mu.Unlock()
			if drop {
				return
			}
			write("250 2.0.0 OK providertest\r\n")
		case "RSET":
			from, recipients = "", nil
			write("250 2.0.0 OK\r\n")
		case "NOOP":
			write("250 2.0.0 OK\r\n")
		case "QUIT":
			write("221 2.0.0 closing connection\r\n")
			return
		default:
			write("502 5.5.1 Unrecognized command\r\n")
		}
	}
}

func (s *Server) submit(user string, submission Submission) {
	if !s.options.DiscardLogs {
		s.mu.Lock()
		s.submissions = append(s.submissions, submission)
		s.mu.Unlock()
	}
	// Gmail files every message sent over SMTP in Sent Mail.
	if s.options.Gmail {
		store := s.storeFor(user)
		store.mu.Lock()
		defer store.mu.Unlock()
		if sent := store.mailboxByUseLocked(`\Sent`); sent != nil {
			store.deliverLocked(sent, Message{Flags: []string{`\Seen`}, Raw: submission.Message}, time.Now().UTC().Truncate(time.Second))
			store.notifyLocked()
		}
	}
}

func smtpPath(arguments string) string {
	open, closing := strings.Index(arguments, "<"), strings.Index(arguments, ">")
	if open < 0 || closing < open {
		return ""
	}
	return arguments[open+1 : closing]
}

// ---- IMAP syntax helpers ----

// imapArguments splits atoms, quoted strings (unescaped) and parenthesized
// lists (kept whole, with their parentheses).
func imapArguments(value string) []string {
	var result []string
	for index := 0; index < len(value); {
		switch value[index] {
		case ' ':
			index++
		case '"':
			var token strings.Builder
			index++
			for index < len(value) && value[index] != '"' {
				if value[index] == '\\' && index+1 < len(value) {
					index++
				}
				token.WriteByte(value[index])
				index++
			}
			index++
			result = append(result, token.String())
		case '(':
			closing := matchingParen(value[index:])
			if closing < 0 {
				result = append(result, value[index:])
				return result
			}
			result = append(result, value[index:index+closing+1])
			index += closing + 1
		default:
			end := index
			depth := 0
			for end < len(value) && (value[end] != ' ' || depth > 0) {
				switch value[end] {
				case '[':
					depth++
				case ']':
					depth--
				}
				end++
			}
			result = append(result, value[index:end])
			index = end
		}
	}
	return result
}

func matchingParen(value string) int {
	depth, quoted := 0, false
	for index := 0; index < len(value); index++ {
		switch character := value[index]; {
		case quoted && character == '\\':
			index++
		case character == '"':
			quoted = !quoted
		case quoted:
		case character == '(':
			depth++
		case character == ')':
			depth--
			if depth == 0 {
				return index
			}
		}
	}
	return -1
}

// fetchItems splits a FETCH item list, keeping BODY[HEADER.FIELDS (A B)]<0.10>
// as one item.
func fetchItems(value string) []string {
	var items []string
	start, depth := 0, 0
	for index := 0; index < len(value); index++ {
		switch value[index] {
		case '[', '(':
			depth++
		case ']', ')':
			depth--
		case ' ':
			if depth == 0 {
				if index > start {
					items = append(items, value[start:index])
				}
				start = index + 1
			}
		}
	}
	if start < len(value) {
		items = append(items, value[start:])
	}
	return items
}

// bodySection returns the section of BODY[...]<a.b> (upper-cased, without
// .PEEK) and its partial range.
func bodySection(item string) (string, []int) {
	upper := strings.ToUpper(item)
	switch upper {
	case "RFC822":
		return "", nil
	case "RFC822.HEADER":
		return "HEADER", nil
	}
	open, closing := strings.Index(upper, "["), strings.LastIndex(upper, "]")
	section := upper[open+1 : closing]
	rest := upper[closing+1:]
	if strings.HasPrefix(rest, "<") && strings.HasSuffix(rest, ">") {
		start, length, found := strings.Cut(rest[1:len(rest)-1], ".")
		first, err1 := strconv.Atoi(start)
		count, err2 := strconv.Atoi(length)
		if found && err1 == nil && err2 == nil {
			return section, []int{first, count}
		}
	}
	return section, nil
}

func quote(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}

func quoteLabels(labels []string) []string {
	result := make([]string, 0, len(labels))
	for _, label := range labels {
		result = append(result, quote(label))
	}
	return result
}

func joinUIDs(uids []uint32) string {
	parts := make([]string, 0, len(uids))
	for _, uid := range uids {
		parts = append(parts, strconv.FormatUint(uint64(uid), 10))
	}
	return strings.Join(parts, ",")
}

func hasFlag(flags []string, flag string) bool {
	for _, candidate := range flags {
		if strings.EqualFold(candidate, flag) {
			return true
		}
	}
	return false
}

func union(values, add []string) []string {
	result := append([]string(nil), values...)
	for _, value := range add {
		if !hasFlag(result, value) {
			result = append(result, value)
		}
	}
	return result
}

func without(values, remove []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if !hasFlag(remove, value) {
			result = append(result, value)
		}
	}
	return result
}

// ---- MIME ----

type mimeNode struct {
	header   textproto.MIMEHeader
	rawHead  []byte
	body     []byte
	children []*mimeNode
}

func splitMessage(raw []byte) (textproto.MIMEHeader, []byte) {
	head, body := raw, []byte(nil)
	if index := bytes.Index(raw, []byte("\r\n\r\n")); index >= 0 {
		head, body = raw[:index+4], raw[index+4:]
	} else if index := bytes.Index(raw, []byte("\n\n")); index >= 0 {
		head, body = raw[:index+2], raw[index+2:]
	}
	header, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(append(append([]byte(nil), head...), '\r', '\n')))).ReadMIMEHeader()
	if err != nil && header == nil {
		header = textproto.MIMEHeader{}
	}
	return header, body
}

func parseMIME(raw []byte, depth int) *mimeNode {
	header, body := splitMessage(raw)
	node := &mimeNode{header: header, rawHead: raw[:len(raw)-len(body)], body: body}
	mediaType, parameters, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil || depth > 8 || !strings.HasPrefix(mediaType, "multipart/") || parameters["boundary"] == "" {
		return node
	}
	reader := multipart.NewReader(bytes.NewReader(body), parameters["boundary"])
	for {
		part, err := reader.NextRawPart()
		if err != nil {
			break
		}
		content, err := io.ReadAll(part)
		if err != nil {
			break
		}
		var head bytes.Buffer
		keys := make([]string, 0, len(part.Header))
		for key := range part.Header {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			for _, value := range part.Header[key] {
				head.WriteString(key + ": " + value + "\r\n")
			}
		}
		head.WriteString("\r\n")
		node.children = append(node.children, parseMIME(append(head.Bytes(), content...), depth+1))
	}
	return node
}

func bodyStructure(raw []byte) string {
	return parseMIME(raw, 0).structure()
}

func (node *mimeNode) structure() string {
	mediaType, parameters, err := mime.ParseMediaType(node.header.Get("Content-Type"))
	if err != nil || mediaType == "" {
		mediaType, parameters = "text/plain", map[string]string{"charset": "us-ascii"}
	}
	major, minor, _ := strings.Cut(mediaType, "/")
	if len(node.children) > 0 {
		var out strings.Builder
		out.WriteString("(")
		for _, child := range node.children {
			out.WriteString(child.structure())
		}
		fmt.Fprintf(&out, " %s %s NIL NIL NIL)", quote(strings.ToUpper(minor)), structureParameters(parameters))
		return out.String()
	}
	encoding := strings.ToUpper(strings.TrimSpace(node.header.Get("Content-Transfer-Encoding")))
	if encoding == "" {
		encoding = "7BIT"
	}
	contentID := "NIL"
	if value := strings.TrimSpace(node.header.Get("Content-ID")); value != "" {
		contentID = quote(value)
	}
	disposition := "NIL"
	if value := node.header.Get("Content-Disposition"); value != "" {
		if kind, dispositionParameters, err := mime.ParseMediaType(value); err == nil {
			disposition = "(" + quote(strings.ToUpper(kind)) + " " + structureParameters(dispositionParameters) + ")"
		}
	}
	fields := fmt.Sprintf("(%s %s %s %s NIL %s %d", quote(strings.ToUpper(major)), quote(strings.ToUpper(minor)), structureParameters(parameters), contentID, quote(encoding), len(node.body))
	if strings.EqualFold(major, "text") {
		fields += fmt.Sprintf(" %d", bytes.Count(node.body, []byte("\n")))
	}
	return fields + " NIL " + disposition + " NIL NIL)"
}

func structureParameters(parameters map[string]string) string {
	if len(parameters) == 0 {
		return "NIL"
	}
	keys := make([]string, 0, len(parameters))
	for key := range parameters {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	values := make([]string, 0, 2*len(keys))
	for _, key := range keys {
		values = append(values, quote(strings.ToUpper(key)), quote(parameters[key]))
	}
	return "(" + strings.Join(values, " ") + ")"
}

// sectionContent answers BODY[section]: "", HEADER, TEXT,
// HEADER.FIELDS (…), and part numbers (1, 1.2, 2.MIME, 1.TEXT).
func sectionContent(raw []byte, section string) ([]byte, bool) {
	root := parseMIME(raw, 0)
	switch {
	case section == "":
		return raw, true
	case section == "HEADER":
		return root.rawHead, true
	case section == "TEXT":
		return root.body, true
	case strings.HasPrefix(section, "HEADER.FIELDS"):
		return headerFields(root, section), true
	}
	node := root
	parts := strings.Split(section, ".")
	for index, part := range parts {
		number, err := strconv.Atoi(part)
		if err != nil {
			switch part {
			case "MIME", "HEADER":
				return node.rawHead, index == len(parts)-1
			case "TEXT":
				return node.body, index == len(parts)-1
			}
			return nil, false
		}
		if len(node.children) == 0 {
			if number != 1 || node != root && index > 0 {
				return nil, false
			}
			continue
		}
		if number < 1 || number > len(node.children) {
			return nil, false
		}
		node = node.children[number-1]
	}
	return node.body, true
}

func headerFields(node *mimeNode, section string) []byte {
	open, closing := strings.Index(section, "("), strings.LastIndex(section, ")")
	if open < 0 || closing < open {
		return []byte("\r\n")
	}
	exclude := strings.HasPrefix(section, "HEADER.FIELDS.NOT")
	wanted := map[string]bool{}
	for _, field := range strings.Fields(section[open+1 : closing]) {
		wanted[strings.ToLower(strings.Trim(field, `"`))] = true
	}
	var out bytes.Buffer
	lines := strings.Split(strings.ReplaceAll(string(node.rawHead), "\r\n", "\n"), "\n")
	keep := false
	for _, line := range lines {
		if line == "" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if keep {
				out.WriteString(line + "\r\n")
			}
			continue
		}
		name, _, _ := strings.Cut(line, ":")
		keep = wanted[strings.ToLower(strings.TrimSpace(name))] != exclude
		if keep {
			out.WriteString(line + "\r\n")
		}
	}
	out.WriteString("\r\n")
	return out.Bytes()
}

// ---- TLS ----

// sharedCA is the one certificate authority every Server in a process uses.
// Its certificate is added once to the provider's trust anchors, so servers
// started side by side (or one after another) never replace each other's
// trust and nothing is swapped back at cleanup.
var sharedCA struct {
	once        sync.Once
	certificate tls.Certificate
	err         error
}

func sharedCertificateAuthority() (tls.Certificate, error) {
	sharedCA.once.Do(func() {
		var parsed *x509.Certificate
		sharedCA.certificate, parsed, sharedCA.err = certificateAuthority()
		if sharedCA.err == nil {
			provider.TrustCertificateForTest(parsed)
		}
	})
	return sharedCA.certificate, sharedCA.err
}

func certificateAuthority() (tls.Certificate, *x509.Certificate, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "providertest"},
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(7 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageCertSign | x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, parsed, nil
}
