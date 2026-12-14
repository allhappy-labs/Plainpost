// Command plainpost-provider-fake serves a fake IMAP and SMTP mail provider
// with a plain-HTTP control API, for staging stacks and tests.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "plainpost-provider-fake:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("plainpost-provider-fake", flag.ContinueOnError)
	imapAddr := flags.String("imap-addr", ":993", "IMAP (implicit TLS) listen address")
	smtpAddr := flags.String("smtp-addr", ":587", "SMTP submission (STARTTLS) listen address")
	controlAddr := flags.String("control-addr", ":8025", "control API (plain HTTP) listen address")
	certFile := flags.String("tls-cert", "", "TLS certificate file (required)")
	keyFile := flags.String("tls-key", "", "TLS key file (required)")
	gmail := flags.Bool("gmail", false, "behave like Gmail")
	user := flags.String("user", "", "the one accepted user name (empty: any)")
	passwordFile := flags.String("password-file", "", "file holding the one accepted password on a single line (empty file: any password)")
	perUser := flags.Bool("per-user", false, "give every user name its own mailboxes (load mode)")
	seedMessages := flags.Int("seed-messages", 0, "with -per-user: generated messages each new user starts with")
	condstore := flags.Bool("condstore", false, "advertise and serve CONDSTORE")
	qresync := flags.Bool("qresync", false, "with -condstore: advertise and serve QRESYNC (VANISHED)")
	discardLogs := flags.Bool("discard-logs", false, "keep no command, literal or submission history (load mode)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *certFile == "" || *keyFile == "" {
		return errors.New("-tls-cert and -tls-key are required")
	}
	certificate, err := tls.LoadX509KeyPair(*certFile, *keyFile)
	if err != nil {
		return err
	}
	password := ""
	if *passwordFile != "" {
		raw, err := os.ReadFile(*passwordFile)
		if err != nil {
			return err
		}
		password = strings.TrimRight(string(raw), "\r\n")
	}
	if *seedMessages < 0 || *seedMessages > 0 && !*perUser {
		return errors.New("-seed-messages needs -per-user and a count of at least 0")
	}
	options := providertest.Options{Gmail: *gmail, GmailAllMail: *gmail, User: *user, Password: password,
		PerUser: *perUser, Condstore: *condstore, QResync: *qresync, DiscardLogs: *discardLogs}
	if *seedMessages > 0 {
		count := *seedMessages
		options.UserMailboxes = func(user string) []providertest.Mailbox { return providertest.LoadMailboxes(user, count) }
	}
	server, err := providertest.Serve(options,
		providertest.ServeConfig{IMAPAddress: *imapAddr, SMTPAddress: *smtpAddr, Certificate: &certificate})
	if err != nil {
		return err
	}
	injector := newInjector(server)
	defer injector.stop()
	control := &http.Server{Addr: *controlAddr, Handler: newControlHandler(server, injector), ReadHeaderTimeout: 10 * time.Second}
	failed := make(chan error, 1)
	go func() { failed <- control.ListenAndServe() }()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	var result error
	select {
	case <-stop:
	case err := <-failed:
		result = err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = control.Shutdown(ctx)
	_ = server.Close()
	return result
}
