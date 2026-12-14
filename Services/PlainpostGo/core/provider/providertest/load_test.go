package providertest_test

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

func dialAs(t *testing.T, server *providertest.Server, user string) *rawIMAP {
	t.Helper()
	imap, _ := server.Endpoints()
	conn, err := tls.Dial("tcp", fmt.Sprintf("localhost:%d", imap.Port), &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // test fake
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	c := &rawIMAP{t: t, conn: conn, reader: bufio.NewReader(conn)}
	if _, err := c.reader.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	c.do("LOGIN " + user + " " + testPassword)
	return c
}

// rawTagged sends command and answers its whole response without
// requiring OK.
func (c *rawIMAP) rawTagged(command string) string {
	c.t.Helper()
	c.tag++
	tag := fmt.Sprintf("a%d", c.tag)
	if _, err := fmt.Fprintf(c.conn, "%s %s\r\n", tag, command); err != nil {
		c.t.Fatal(err)
	}
	var out strings.Builder
	for {
		line, err := c.reader.ReadString('\n')
		if err != nil {
			c.t.Fatalf("%s: %v", command, err)
		}
		out.WriteString(line)
		if strings.HasPrefix(line, tag+" ") {
			return out.String()
		}
	}
}

func TestPerUserMailIsSeparateAndSeeded(t *testing.T) {
	server := providertest.Start(t, providertest.Options{Password: testPassword, PerUser: true, DiscardLogs: true,
		UserMailboxes: func(user string) []providertest.Mailbox { return providertest.LoadMailboxes(user, 40) }})
	ada, bob := dialAs(t, server, "ada@load.test"), dialAs(t, server, "bob@load.test")
	inbox, unread := providertest.LoadInbox(40)
	if got := ada.do("SELECT INBOX"); !strings.Contains(got, fmt.Sprintf("* %d EXISTS", inbox)) {
		t.Fatalf("ada SELECT = %s", got)
	}
	if got := ada.do("STATUS INBOX (UNSEEN)"); !strings.Contains(got, fmt.Sprintf("UNSEEN %d", unread)) {
		t.Fatalf("ada STATUS = %s", got)
	}
	if _, ok := server.DeliverTo("bob@load.test", "INBOX", []byte("Subject: only bob\r\n\r\nhi\r\n")); !ok {
		t.Fatal("DeliverTo refused INBOX")
	}
	if got := bob.do("SELECT INBOX"); !strings.Contains(got, fmt.Sprintf("* %d EXISTS", inbox+1)) {
		t.Fatalf("bob SELECT = %s", got)
	}
	if got := ada.do("SELECT INBOX"); !strings.Contains(got, fmt.Sprintf("* %d EXISTS", inbox)) {
		t.Fatalf("ada saw bob's mail: %s", got)
	}
	if len(server.Users()) != 2 || len(server.Commands()) != 0 {
		t.Fatalf("users %v, commands %d", server.Users(), len(server.Commands()))
	}
	// The same user's mail is the same bytes on every read and in every
	// process: it is generated from the user and the index.
	first := server.UserMessages("ada@load.test", "INBOX")[0].Raw
	if !bytes.Equal(first, providertest.LoadMessage("ada@load.test", 3, "")) {
		t.Fatal("the first INBOX message is not the generated message 3")
	}
	if got := ada.do("UID FETCH 1 (RFC822.SIZE BODY.PEEK[])"); !strings.Contains(got, fmt.Sprintf("RFC822.SIZE %d ", len(first))) {
		t.Fatalf("FETCH = %.200s", got)
	}
}

func TestCondstoreReportsAndHonorsModSequences(t *testing.T) {
	server := providertest.Start(t, providertest.Options{Password: testPassword, Condstore: true})
	for i := range 3 {
		server.Deliver("INBOX", fmt.Appendf(nil, "Subject: %d\r\n\r\nbody\r\n", i))
	}
	c := dialAs(t, server, "ada@load.test")
	if got := c.do("CAPABILITY"); !strings.Contains(got, " CONDSTORE") {
		t.Fatalf("CAPABILITY = %s", got)
	}
	highest := func() string {
		match := regexp.MustCompile(`\[HIGHESTMODSEQ (\d+)\]`).FindStringSubmatch(c.do("SELECT INBOX (CONDSTORE)"))
		if match == nil {
			t.Fatal("SELECT reports no HIGHESTMODSEQ")
		}
		return match[1]
	}
	before := highest()
	if got := c.do("UID FETCH 1:* (UID FLAGS) (CHANGEDSINCE " + before + ")"); strings.Contains(got, " FETCH (") {
		t.Fatalf("nothing changed, yet FETCH answered %s", got)
	}
	c.do(`UID STORE 2 +FLAGS.SILENT (\Seen)`)
	got := c.do("UID FETCH 1:* (UID FLAGS) (CHANGEDSINCE " + before + ")")
	if strings.Count(got, " FETCH (") != 1 || !strings.Contains(got, "UID 2 MODSEQ (") || !strings.Contains(got, `\Seen`) {
		t.Fatalf("CHANGEDSINCE = %s", got)
	}
	if after := highest(); after == before {
		t.Fatalf("HIGHESTMODSEQ stayed %s after a STORE", after)
	}
	// A conditional STORE against the old mod-sequence leaves message 2
	// alone and names it; message 1 has not changed since and is stored.
	got = c.rawTagged(`UID STORE 1:2 (UNCHANGEDSINCE ` + before + `) +FLAGS.SILENT (\Flagged)`)
	if !strings.Contains(got, "OK [MODIFIED 2]") {
		t.Fatalf("conditional STORE = %s", got)
	}
	messages := server.Messages("INBOX")
	if !slicesContain(messages[0].Flags, `\Flagged`) || slicesContain(messages[1].Flags, `\Flagged`) {
		t.Fatalf("flags after the conditional STORE: %v, %v", messages[0].Flags, messages[1].Flags)
	}
}

func TestWithoutCondstoreModifiersAreRefused(t *testing.T) {
	server := providertest.Start(t, providertest.Options{Password: testPassword})
	server.Deliver("INBOX", []byte("Subject: x\r\n\r\nbody\r\n"))
	c := dialAs(t, server, "ada@load.test")
	if got := c.do("SELECT INBOX"); strings.Contains(got, "HIGHESTMODSEQ") {
		t.Fatalf("SELECT without Condstore = %s", got)
	}
	if got := c.rawTagged("UID FETCH 1:* (FLAGS) (CHANGEDSINCE 1)"); !strings.Contains(got, " BAD ") {
		t.Fatalf("CHANGEDSINCE without Condstore = %s", got)
	}
}

func slicesContain(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
