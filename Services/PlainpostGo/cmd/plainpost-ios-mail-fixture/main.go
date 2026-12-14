// Command plainpost-ios-mail-fixture is the iPhone standalone mail end-to-end run's mail provider
// (Scripts/test-ios-standalone-mail-e2e.sh): a providertest IMAP and SMTP server on loopback, both implicit TLS with
// providertest's certificate authority, which the app's core trusts through DebugTrustCertificate. It serves the
// mail the Go core really syncs (BODYSTRUCTURE, UIDNEXT, CONDSTORE, MOVE, APPENDUID, special-use LIST with Archive,
// Drafts, Junk, Sent and Trash).
//
//	plainpost-ios-mail-fixture <readiness.json>
//
// Once listening it writes readiness.json: controlPort, imapPort, smtpPort, anchor and smtpAnchor (the base64 DER
// certificate both servers present), tlsMode. The control API is plain HTTP GET on 127.0.0.1:controlPort:
//
//	/state      the counts the UI test asserts, and every mailbox's messages (subject and flags only)
//	/inject     delivers one "Incremental fixture" message to INBOX, once
//	/deliver    delivers another new message to INBOX (?subject=…), for a background pass
//	/ambiguous  SMTP takes each later DATA and closes the connection before its reply
//	/offline    IMAP and SMTP refuse every connection from now on
//	/shutdown   stops the process
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

const (
	// user is the one user name IMAP and SMTP accept. The e2e's account setup gives IMAP and SMTP different
	// passwords; providertest has one password for both, so the fixture accepts any.
	user  = "reader@example.test"
	inbox = "INBOX"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: plainpost-ios-mail-fixture <readiness.json>")
		os.Exit(2)
	}
	if err := run(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, "plainpost-ios-mail-fixture:", err)
		os.Exit(1)
	}
}

// seed is the one message the inbox starts with: the Swift fixture's PlainpostFixtures.aliceMessage.
func seed() []byte {
	return []byte("From: alice@example.com\r\nTo: " + user + "\r\nDate: Wed, 8 Jul 2026 00:00:00 +0000\r\n" +
		"Subject: Availability\r\nMessage-ID: <availability@example.com>\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\nCan you meet next Tuesday?\r\n")
}

func newMessage(subject, messageID string) []byte {
	date := time.Now().UTC().Format(time.RFC1123Z)
	return []byte("From: Sender <post@example.test>\r\nTo: " + user + "\r\nDate: " + date + "\r\n" +
		"Subject: " + subject + "\r\nMessage-ID: <" + messageID + ">\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" + subject + " body\r\n")
}

type fixture struct {
	server *providertest.Server
	stop   chan struct{}

	mu        sync.Mutex
	injected  bool
	offline   bool
	delivered int // messages delivered to INBOX: the seed, /inject and /deliver
	stopOnce  sync.Once
}

func run(readinessPath string) error {
	server, err := providertest.Serve(providertest.Options{
		User: user, Condstore: true, SMTPSecurity: provider.TransportImplicitTLS,
		Mailboxes: []providertest.Mailbox{
			{Name: inbox, Messages: []providertest.Message{{Raw: seed()}}},
			{Name: "Archive", SpecialUse: `\Archive`},
			{Name: "Drafts", SpecialUse: `\Drafts`},
			{Name: "Junk", SpecialUse: `\Junk`},
			{Name: "Sent", SpecialUse: `\Sent`},
			{Name: "Trash", SpecialUse: `\Trash`},
		},
	}, providertest.ServeConfig{IMAPAddress: "127.0.0.1:0", SMTPAddress: "127.0.0.1:0"})
	if err != nil {
		return err
	}
	defer server.Close()
	f := &fixture{server: server, stop: make(chan struct{}), delivered: 1}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	control := &http.Server{Handler: f.handler(), ReadHeaderTimeout: 10 * time.Second}
	failed := make(chan error, 1)
	go func() { failed <- control.Serve(listener) }()

	imap, smtp := server.Endpoints()
	anchor := base64.StdEncoding.EncodeToString(server.CertificateDER())
	readiness, err := json.Marshal(map[string]any{
		"controlPort": listener.Addr().(*net.TCPAddr).Port, "imapPort": imap.Port, "smtpPort": smtp.Port,
		"anchor": anchor, "smtpAnchor": anchor, "tlsMode": "implicit TLS 1.2+ with explicit test CA",
	})
	if err != nil {
		return err
	}
	// Written whole under another name, then renamed: the script reads it as soon as it is non-empty.
	if err := os.WriteFile(readinessPath+".tmp", readiness, 0o600); err != nil {
		return err
	}
	if err := os.Rename(readinessPath+".tmp", readinessPath); err != nil {
		return err
	}
	var result error
	select {
	case <-f.stop:
	case err := <-failed:
		if !errors.Is(err, http.ErrServerClosed) {
			result = err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = control.Shutdown(ctx)
	return result
}

func (f *fixture) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /state", func(w http.ResponseWriter, _ *http.Request) { f.writeState(w) })
	mux.HandleFunc("GET /inject", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		if !f.injected && !f.offline {
			f.server.Deliver(inbox, newMessage("Incremental fixture", "incremental@example.test"))
			f.injected = true
			f.delivered++
		}
		f.mu.Unlock()
		f.writeState(w)
	})
	mux.HandleFunc("GET /deliver", func(w http.ResponseWriter, r *http.Request) {
		subject := r.URL.Query().Get("subject")
		if subject == "" {
			subject = "Background fixture"
		}
		f.mu.Lock()
		if !f.offline {
			f.delivered++
			f.server.Deliver(inbox, newMessage(subject, "delivered-"+strconv.Itoa(f.delivered)+"@example.test"))
		}
		f.mu.Unlock()
		f.writeState(w)
	})
	mux.HandleFunc("GET /ambiguous", func(w http.ResponseWriter, _ *http.Request) {
		f.server.SetSMTPDropAfterData(true)
		f.writeState(w)
	})
	mux.HandleFunc("GET /offline", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		f.offline = true
		f.mu.Unlock()
		f.server.SetDown(true)
		f.writeState(w)
	})
	mux.HandleFunc("GET /shutdown", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"status": "stopping"})
		f.stopOnce.Do(func() { close(f.stop) })
	})
	return mux
}

type messageState struct {
	Subject string   `json:"subject"`
	Flags   []string `json:"flags"`
}

// writeState answers the UI test's counts. archivedCount is Archive's messages; deletedCount the messages that left
// INBOX (archived, deleted, moved to Junk), the old Swift fixture's "originals marked \Deleted".
func (f *fixture) writeState(w http.ResponseWriter) {
	f.mu.Lock()
	injected, offline, delivered := f.injected, f.offline, f.delivered
	f.mu.Unlock()
	mailboxes := map[string][]messageState{}
	for _, name := range f.server.Mailboxes() {
		list := []messageState{}
		for _, message := range f.server.Messages(name) {
			flags := message.Flags
			if flags == nil {
				flags = []string{}
			}
			list = append(list, messageState{Subject: subject(message.Raw), Flags: flags})
		}
		mailboxes[name] = list
	}
	writeJSON(w, map[string]any{
		"smtpDataCount": len(f.server.Submissions()), "imapLoginCount": f.server.Logins(),
		"archivedCount": len(mailboxes["Archive"]), "deletedCount": delivered - len(mailboxes[inbox]),
		"junkCount": len(mailboxes["Junk"]), "trashCount": len(mailboxes["Trash"]), "sentCount": len(mailboxes["Sent"]),
		"draftsCount": len(mailboxes["Drafts"]), "injected": injected, "offline": offline, "mailboxes": mailboxes,
	})
}

func subject(raw []byte) string {
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return ""
	}
	value := message.Header.Get("Subject")
	if decoded, err := new(mime.WordDecoder).DecodeHeader(value); err == nil {
		return decoded
	}
	return value
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
}
