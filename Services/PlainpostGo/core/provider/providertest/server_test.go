package providertest_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const testPassword = "generic-secret-password"

// A real generic provider session runs its whole surface against the fake:
// discovery, a sync page, a move, a draft APPEND, a submission with its Sent
// copy, an IDLE woken by new mail, and a provider outage.
func TestGenericSessionRunsAgainstTheFake(t *testing.T) {
	server := providertest.Start(t, providertest.Options{User: "ada@example.test", Password: testPassword})
	server.Deliver("INBOX", []byte("Message-ID: <one@example.test>\r\nFrom: Ada <ada@example.test>\r\nSubject: one\r\nDate: Mon, 10 Aug 2026 12:34:56 +0000\r\nContent-Type: multipart/alternative; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nplain one\r\n--b\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>one</p>\r\n--b--\r\n"))
	imap, smtp := server.Endpoints()
	account, _ := identity.ParseAccountID("4b4b4b4b-4b4b-4b4b-8b4b-4b4b4b4b4b4b")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x4b}, 32))
	config := provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGeneric, IMAPUsername: "ada@example.test", SMTPUsername: "ada@example.test", Generic: &provider.GenericProfile{
		IMAP: imap, SMTP: smtp, Authentication: provider.AuthenticationPassword, SentPolicy: provider.SentAppendRequired,
		Overrides: provider.MailboxOverrides{SentID: "Sent", TrashID: "Trash"}, ProviderIdentity: "ada@example.test",
	}}
	session, err := provider.Open(context.Background(), config, newStore(account, logical, testPassword))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	catalog, err := session.DiscoverMailboxes(context.Background())
	if err != nil || len(catalog.Mailboxes) != 6 {
		t.Fatalf("DiscoverMailboxes = %+v, %v", catalog, err)
	}
	ref := func(name string) provider.MailboxRef {
		return provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: name, Epoch: 1}, ExpectedUIDValidity: server.UIDValidity(name)}
	}
	page, err := session.Synchronize(context.Background(), provider.SyncRequest{Mailbox: ref("INBOX"), Mode: provider.SyncBaseline, PageSize: 10})
	if err != nil || len(page.Changes) != 1 || page.Changes[0].Message == nil {
		t.Fatalf("Synchronize = %+v, %v", page, err)
	}
	if message := page.Changes[0].Message; message.RFCMessageID != "<one@example.test>" || !strings.Contains(message.TextBody.Value, "plain one") {
		t.Fatalf("synchronized message = %+v", message)
	}

	move := provider.Operation{ID: "move", Kind: provider.OperationMove, Move: &provider.MoveOperation{Ref: provider.ProviderMessageRef{Mailbox: ref("INBOX"), RawID: "1"}, Destination: ref("Archive")}}
	if _, err := session.Apply(context.Background(), move); err != nil {
		t.Fatalf("Apply(move) = %v", err)
	}
	if len(server.Messages("INBOX")) != 0 || len(server.Messages("Archive")) != 1 {
		t.Fatalf("after move: INBOX %d, Archive %d", len(server.Messages("INBOX")), len(server.Messages("Archive")))
	}

	draft := []byte("Message-ID: <draft@example.test>\r\nFrom: ada@example.test\r\nSubject: draft\r\n\r\nlater\r\n")
	if _, err := session.Apply(context.Background(), provider.Operation{ID: "draft", Kind: provider.OperationAppend, Append: &provider.AppendOperation{Destination: ref("Drafts"), Purpose: provider.AppendDraft, Message: draft, MessageID: "<draft@example.test>", Flags: []provider.MessageFlag{provider.FlagDraft}}}); err != nil {
		t.Fatalf("Apply(append) = %v", err)
	}
	if drafts := server.Messages("Drafts"); len(drafts) != 1 || !bytes.Equal(drafts[0].Raw, draft) {
		t.Fatalf("Drafts = %+v", drafts)
	}

	sent := []byte("Message-ID: <sent@example.test>\r\nFrom: ada@example.test\r\nTo: bob@example.test\r\nSubject: hi\r\n\r\nbody\r\n")
	outcome, err := session.Apply(context.Background(), provider.Operation{ID: "submit", Kind: provider.OperationSubmit, Submit: &provider.SubmitOperation{EnvelopeFrom: "ada@example.test", Recipients: []string{"bob@example.test"}, MessageID: "<sent@example.test>", Message: sent}})
	if err != nil || outcome.State != provider.OutcomeApplied {
		t.Fatalf("Apply(submit) = %+v, %v", outcome, err)
	}
	if submissions := server.Submissions(); len(submissions) != 1 || submissions[0].From != "ada@example.test" || len(submissions[0].To) != 1 {
		t.Fatalf("submissions = %+v", submissions)
	}
	if copies := server.Messages("Sent"); len(copies) != 1 || !bytes.Contains(copies[0].Raw, []byte("Subject: hi")) {
		t.Fatalf("Sent copies = %d (outcome %+v)", len(copies), outcome)
	}

	// IDLE wakes on new mail.
	page, err = session.Synchronize(context.Background(), provider.SyncRequest{Mailbox: ref("INBOX"), Mode: provider.SyncBaseline, PageSize: 10})
	if err != nil {
		t.Fatalf("Synchronize(empty INBOX) = %v", err)
	}
	var wait sync.WaitGroup
	wait.Add(1)
	go func() {
		defer wait.Done()
		time.Sleep(200 * time.Millisecond)
		server.Deliver("INBOX", []byte("Message-ID: <two@example.test>\r\nSubject: two\r\n\r\ntwo\r\n"))
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	signal, err := session.WaitForChange(ctx, provider.ChangeRequest{Mailbox: ref("INBOX"), Cursor: page.NextCursor, MaximumWait: 10 * time.Second})
	wait.Wait()
	if err != nil || signal.Kind == "" {
		t.Fatalf("WaitForChange = %+v, %v", signal, err)
	}

	for _, command := range server.Commands() {
		if strings.Contains(command, testPassword) {
			t.Fatalf("a command recorded the password: %q", command)
		}
	}
	server.SetDown(true)
	if _, err := session.DiscoverMailboxes(context.Background()); err == nil {
		t.Fatal("a session reached a provider that is down")
	}
}

// Two fakes run side by side, a Gmail one and a generic one, each trusted
// through the one shared certificate authority, with sessions on both at once.
func TestGmailAndGenericFakesSideBySide(t *testing.T) {
	gmail := providertest.Start(t, providertest.Options{Gmail: true, User: "me@gmail.com", Password: testPassword})
	generic := providertest.Start(t, providertest.Options{User: "ada@example.test", Password: testPassword})
	gmailIMAP, gmailSMTP := gmail.Endpoints()
	t.Cleanup(provider.WithFixedEndpointsForTest(provider.ProviderGmail, gmailIMAP, gmailSMTP))
	imap, smtp := generic.Endpoints()
	account, _ := identity.ParseAccountID("4d4d4d4d-4d4d-4d4d-8d4d-4d4d4d4d4d4d")
	gmailLogical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x4d}, 32))
	genericLogical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x4e}, 32))
	configs := []provider.SessionConfig{
		{Account: account, Logical: gmailLogical, Provider: provider.ProviderGmail, IMAPUsername: "me@gmail.com", SMTPUsername: "me@gmail.com", GmailAuthentication: provider.GmailAppPassword},
		{Account: account, Logical: genericLogical, Provider: provider.ProviderGeneric, IMAPUsername: "ada@example.test", SMTPUsername: "ada@example.test", Generic: &provider.GenericProfile{
			IMAP: imap, SMTP: smtp, Authentication: provider.AuthenticationPassword, SentPolicy: provider.SentAppendRequired, ProviderIdentity: "ada@example.test",
		}},
	}
	gmail.Deliver("INBOX", []byte("Message-ID: <g@example.test>\r\nSubject: g\r\n\r\ngmail\r\n"))
	generic.Deliver("INBOX", []byte("Message-ID: <i@example.test>\r\nSubject: i\r\n\r\ngeneric\r\n"))
	servers := []*providertest.Server{gmail, generic}
	var wait sync.WaitGroup
	errs := make(chan error, 2*len(configs)*5)
	for index, config := range configs {
		session, err := provider.Open(context.Background(), config, newStore(account, config.Logical, testPassword))
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		for range 5 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				if _, err := session.DiscoverMailboxes(context.Background()); err != nil {
					errs <- err
					return
				}
				inbox := provider.MailboxRef{Logical: config.Logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: servers[index].UIDValidity("INBOX")}
				page, err := session.Synchronize(context.Background(), provider.SyncRequest{Mailbox: inbox, Mode: provider.SyncBaseline, PageSize: 10})
				if err != nil || len(page.Changes) != 1 {
					errs <- fmt.Errorf("sync %s: %d changes, %v", config.Provider, len(page.Changes), err)
				}
			}()
		}
	}
	wait.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if gmail.Logins() == 0 || generic.Logins() == 0 {
		t.Fatalf("logins: gmail %d, generic %d", gmail.Logins(), generic.Logins())
	}
}

// A user name other than Options.User is refused, even with the right password.
func TestUnexpectedUserIsRefused(t *testing.T) {
	server := providertest.Start(t, providertest.Options{User: "ada@example.test", Password: testPassword})
	imap, smtp := server.Endpoints()
	account, _ := identity.ParseAccountID("4f4f4f4f-4f4f-4f4f-8f4f-4f4f4f4f4f4f")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x4f}, 32))
	config := provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGeneric, IMAPUsername: "Ada@example.test", SMTPUsername: "Ada@example.test", Generic: &provider.GenericProfile{
		IMAP: imap, SMTP: smtp, Authentication: provider.AuthenticationPassword, SentPolicy: provider.SentProviderManaged, ProviderIdentity: "ada@example.test",
	}}
	session, err := provider.Open(context.Background(), config, newStore(account, logical, testPassword))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if _, err := session.DiscoverMailboxes(context.Background()); err == nil || !strings.Contains(err.Error(), "authentication") {
		t.Fatalf("unexpected user = %v, want authentication", err)
	}
	if server.Logins() != 0 {
		t.Fatalf("logins = %d", server.Logins())
	}
}

// A wrong password is refused over IMAP and SMTP alike.
func TestWrongPasswordIsRefused(t *testing.T) {
	server := providertest.Start(t, providertest.Options{Gmail: true, Password: testPassword})
	imap, smtp := server.Endpoints()
	account, _ := identity.ParseAccountID("4c4c4c4c-4c4c-4c4c-8c4c-4c4c4c4c4c4c")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x4c}, 32))
	config := provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGeneric, IMAPUsername: "ada", SMTPUsername: "ada", Generic: &provider.GenericProfile{
		IMAP: imap, SMTP: smtp, Authentication: provider.AuthenticationPassword, SentPolicy: provider.SentProviderManaged, ProviderIdentity: "ada@example.test",
	}}
	session, err := provider.Open(context.Background(), config, newStore(account, logical, "not-the-password"))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if _, err := session.DiscoverMailboxes(context.Background()); err == nil || !strings.Contains(err.Error(), "authentication") {
		t.Fatalf("wrong password = %v, want authentication", err)
	}
	if server.Logins() != 0 {
		t.Fatalf("logins = %d", server.Logins())
	}
}

type store struct {
	mu     sync.Mutex
	values map[host.SecretRef][]byte
}

func newStore(account identity.AccountID, logical identity.LogicalMailboxID, password string) *store {
	ref, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderPassword)
	if err != nil {
		panic(err)
	}
	return &store{values: map[host.SecretRef][]byte{ref: []byte(password)}}
}

func (s *store) Put(_ context.Context, ref host.SecretRef, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[ref] = append([]byte(nil), value...)
	return nil
}

func (s *store) Get(_ context.Context, ref host.SecretRef) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.values[ref]
	if !ok {
		return nil, host.ErrSecretNotFound
	}
	return append([]byte(nil), value...), nil
}

func (s *store) Delete(_ context.Context, ref host.SecretRef) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, ref)
	return nil
}

func testCertificate(t *testing.T, host string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

func freeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().String()
}

func TestServeListensOnGivenAddressesWithGivenCertificate(t *testing.T) {
	certificate, pool := testCertificate(t, "imap.test")
	imapAddr, smtpAddr := freeAddress(t), freeAddress(t)
	server, err := providertest.Serve(providertest.Options{}, providertest.ServeConfig{IMAPAddress: imapAddr, SMTPAddress: smtpAddr, Certificate: &certificate})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	conn, err := tls.Dial("tcp", imapAddr, &tls.Config{RootCAs: pool, ServerName: "imap.test"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	greeting, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || !strings.HasPrefix(greeting, "* OK") {
		t.Fatalf("imap greeting %q, %v", greeting, err)
	}
	smtpConn, err := net.Dial("tcp", smtpAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer smtpConn.Close()
	greeting, err = bufio.NewReader(smtpConn).ReadString('\n')
	if err != nil || !strings.HasPrefix(greeting, "220") {
		t.Fatalf("smtp greeting %q, %v", greeting, err)
	}
}

func TestServeCloseIsIdempotentAndFreesPorts(t *testing.T) {
	imapAddr := freeAddress(t)
	server, err := providertest.Serve(providertest.Options{}, providertest.ServeConfig{IMAPAddress: imapAddr, SMTPAddress: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", imapAddr)
	if err != nil {
		t.Fatalf("port not freed: %v", err)
	}
	listener.Close()
}

func TestStartStillTrustsTheSharedCA(t *testing.T) {
	server := providertest.Start(t, providertest.Options{User: "ada@example.test", Password: testPassword})
	imap, smtp := server.Endpoints()
	account, _ := identity.ParseAccountID("4b4b4b4b-4b4b-4b4b-8b4b-4b4b4b4b4b4b")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x4b}, 32))
	config := provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGeneric, IMAPUsername: "ada@example.test", SMTPUsername: "ada@example.test", Generic: &provider.GenericProfile{
		IMAP: imap, SMTP: smtp, Authentication: provider.AuthenticationPassword, SentPolicy: provider.SentAppendRequired,
		Overrides: provider.MailboxOverrides{SentID: "Sent", TrashID: "Trash"}, ProviderIdentity: "ada@example.test",
	}}
	session, err := provider.Open(context.Background(), config, newStore(account, logical, testPassword))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if _, err := session.DiscoverMailboxes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if server.Logins() == 0 {
		t.Fatal("no sign-in recorded")
	}
}

// SMTPSecurity implicit TLS: a generic session submits over TLS from the first byte; SetSMTPDropAfterData records
// the next message and closes before the reply, an outcome the session can't call applied.
func TestImplicitTLSSMTPAndDropAfterData(t *testing.T) {
	server := providertest.Start(t, providertest.Options{User: "ada@example.test", Password: testPassword, SMTPSecurity: provider.TransportImplicitTLS})
	imap, smtp := server.Endpoints()
	if smtp.Security != provider.TransportImplicitTLS {
		t.Fatalf("SMTP endpoint security = %q", smtp.Security)
	}
	account, _ := identity.ParseAccountID("4c4c4c4c-4c4c-4c4c-8c4c-4c4c4c4c4c4c")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x4c}, 32))
	config := provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGeneric, IMAPUsername: "ada@example.test", SMTPUsername: "ada@example.test", Generic: &provider.GenericProfile{
		IMAP: imap, SMTP: smtp, Authentication: provider.AuthenticationPassword, SentPolicy: provider.SentProviderManaged, ProviderIdentity: "ada@example.test",
	}}
	session, err := provider.Open(context.Background(), config, newStore(account, logical, testPassword))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	submit := func(id string) (provider.OperationOutcome, error) {
		message := []byte("Message-ID: <" + id + "@example.test>\r\nFrom: ada@example.test\r\nTo: bob@example.test\r\nSubject: " + id + "\r\n\r\nbody\r\n")
		return session.Apply(context.Background(), provider.Operation{ID: id, Kind: provider.OperationSubmit, Submit: &provider.SubmitOperation{EnvelopeFrom: "ada@example.test", Recipients: []string{"bob@example.test"}, MessageID: "<" + id + "@example.test>", Message: message}})
	}
	if outcome, err := submit("first"); err != nil || outcome.State != provider.OutcomeApplied {
		t.Fatalf("submit over implicit TLS = %+v, %v", outcome, err)
	}
	server.SetSMTPDropAfterData(true)
	if outcome, err := submit("second"); err == nil && outcome.State == provider.OutcomeApplied {
		t.Fatalf("a dropped DATA reply was applied: %+v", outcome)
	}
	if submissions := server.Submissions(); len(submissions) != 2 {
		t.Fatalf("submissions = %d, want both recorded", len(submissions))
	}
}

// Endpoints name "localhost", which macOS and a container also resolve to ::1, and Go dials ::1 first: another
// process's [::1] listener on the fake's port number took the dial and the sign-in failed fast with "provider
// unavailable" (issue #119). The fake holds [::1] at its ports, so no other listener can have them.
func TestStartHoldsTheIPv6LoopbackAtItsPorts(t *testing.T) {
	probe, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback")
	}
	_ = probe.Close()
	// Other servers on ::1, as a busy machine has: on Linux the kernel hands 127.0.0.1 a port they hold.
	others := map[int]bool{}
	for range 300 {
		listener, err := net.Listen("tcp", "[::1]:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		others[listener.Addr().(*net.TCPAddr).Port] = true
	}
	for range 40 {
		server := providertest.Start(t, providertest.Options{})
		imap, smtp := server.Endpoints()
		for _, port := range []uint16{imap.Port, smtp.Port} {
			if others[int(port)] {
				t.Fatalf("port %d is another server's on ::1", port)
			}
			conn, err := net.Dial("tcp", net.JoinHostPort("::1", strconv.Itoa(int(port))))
			if err != nil {
				t.Fatalf("[::1]:%d: %v", port, err)
			}
			_ = conn.Close()
		}
		_ = server.Close()
	}
}
