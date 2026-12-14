package providertest_test

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

type rawIMAP struct {
	t      *testing.T
	conn   net.Conn
	reader *bufio.Reader
	tag    int
}

func dialRaw(t *testing.T, server *providertest.Server) *rawIMAP {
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
	c.do(`LOGIN me@gmail.com ` + testPassword)
	return c
}

func (c *rawIMAP) do(command string) string {
	c.t.Helper()
	c.tag++
	tag := fmt.Sprintf("a%d", c.tag)
	_ = c.conn.SetDeadline(time.Now().Add(5 * time.Second))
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
			if !strings.HasPrefix(line, tag+" OK") {
				c.t.Fatalf("%s: %s", command, line)
			}
			return out.String()
		}
	}
}

func uids(server *providertest.Server, mailbox string) []uint32 {
	var result []uint32
	for _, message := range server.Messages(mailbox) {
		result = append(result, message.UID)
	}
	return result
}

func newGmail(t *testing.T) *providertest.Server {
	return providertest.Start(t, providertest.Options{Gmail: true, GmailAllMail: true, User: "me@gmail.com", Password: testPassword})
}

func TestGmailAllMailDeliveryFilesInBothAndSharesFlags(t *testing.T) {
	server := newGmail(t)
	uid := server.Deliver("INBOX", []byte("Subject: one\r\n\r\nbody"))
	all := server.Messages("[Gmail]/All Mail")
	if len(all) != 1 || all[0].GmailID != server.Messages("INBOX")[0].GmailID {
		t.Fatalf("All Mail = %+v, want the same message once", all)
	}
	c := dialRaw(t, server)
	c.do(`SELECT INBOX`)
	c.do(fmt.Sprintf(`UID STORE %d +FLAGS (\Seen)`, uid))
	if flags := server.Messages("[Gmail]/All Mail")[0].Flags; len(flags) != 1 || flags[0] != `\Seen` {
		t.Fatalf("All Mail flags = %v, want \\Seen", flags)
	}
	server.Deliver("[Gmail]/Trash", []byte("Subject: t\r\n\r\nb"))
	server.Deliver("[Gmail]/Spam", []byte("Subject: s\r\n\r\nb"))
	if got := len(server.Messages("[Gmail]/All Mail")); got != 1 {
		t.Fatalf("Trash and Spam deliveries reached All Mail: %d messages", got)
	}
}

func TestGmailAllMailArchiveKeepsTheMessageInAllMail(t *testing.T) {
	for name, archive := range map[string]func(c *rawIMAP, uid uint32){
		"move to All Mail": func(c *rawIMAP, uid uint32) { c.do(fmt.Sprintf(`UID MOVE %d "[Gmail]/All Mail"`, uid)) },
		"flag and expunge": func(c *rawIMAP, uid uint32) {
			c.do(fmt.Sprintf(`UID STORE %d +FLAGS (\Deleted)`, uid))
			c.do(`EXPUNGE`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := newGmail(t)
			uid := server.Deliver("INBOX", []byte("Subject: one\r\n\r\nbody"))
			c := dialRaw(t, server)
			c.do(`SELECT INBOX`)
			archive(c, uid)
			if got := uids(server, "INBOX"); len(got) != 0 {
				t.Fatalf("INBOX = %v, want empty", got)
			}
			if got := uids(server, "[Gmail]/All Mail"); len(got) != 1 || got[0] != 1 {
				t.Fatalf("All Mail = %v, want the original UID 1 only", got)
			}
			if got := uids(server, "[Gmail]/Trash"); len(got) != 0 {
				t.Fatalf("Trash = %v, want empty", got)
			}
		})
	}
}

// Gmail ignores dropping \Inbox while INBOX is selected (it answers OK); from All Mail the same STORE archives.
func TestGmailInboxLabelDropsOnlyOutsideInbox(t *testing.T) {
	server := newGmail(t)
	uid := server.Deliver("INBOX", []byte("Subject: one\r\n\r\nbody"))
	c := dialRaw(t, server)
	c.do(`SELECT INBOX`)
	c.do(fmt.Sprintf(`UID STORE %d -X-GM-LABELS (\Inbox)`, uid))
	if got := uids(server, "INBOX"); len(got) != 1 {
		t.Fatalf("INBOX = %v, want the message still there", got)
	}
	c.do(`SELECT "[Gmail]/All Mail"`)
	c.do(`UID STORE 1 -X-GM-LABELS (\Inbox)`)
	if got := uids(server, "INBOX"); len(got) != 0 {
		t.Fatalf("INBOX = %v, want empty after dropping \\Inbox from All Mail", got)
	}
	if got := uids(server, "[Gmail]/All Mail"); len(got) != 1 {
		t.Fatalf("All Mail = %v, want the message", got)
	}
}

func TestGmailAllMailTrashLeavesAllMailAndExpungeInAllMailTrashes(t *testing.T) {
	for name, trash := range map[string]func(c *rawIMAP, uid uint32){
		"Trash label from INBOX": func(c *rawIMAP, uid uint32) {
			c.do(`SELECT INBOX`)
			c.do(fmt.Sprintf(`UID STORE %d +X-GM-LABELS (\Trash)`, uid))
		},
		"move to Trash from INBOX": func(c *rawIMAP, uid uint32) {
			c.do(`SELECT INBOX`)
			c.do(fmt.Sprintf(`UID MOVE %d "[Gmail]/Trash"`, uid))
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := newGmail(t)
			uid := server.Deliver("INBOX", []byte("Subject: one\r\n\r\nbody"))
			trash(dialRaw(t, server), uid)
			if len(server.Messages("INBOX")) != 0 || len(server.Messages("[Gmail]/All Mail")) != 0 || len(server.Messages("[Gmail]/Trash")) != 1 {
				t.Fatalf("INBOX %v, All Mail %v, Trash %v; want only Trash", uids(server, "INBOX"), uids(server, "[Gmail]/All Mail"), uids(server, "[Gmail]/Trash"))
			}
		})
	}
	server := newGmail(t)
	server.Deliver("INBOX", []byte("Subject: one\r\n\r\nbody"))
	c := dialRaw(t, server)
	c.do(`SELECT "[Gmail]/All Mail"`)
	c.do(`UID STORE 1 +FLAGS (\Deleted)`)
	c.do(`EXPUNGE`)
	if len(server.Messages("INBOX")) != 0 || len(server.Messages("[Gmail]/All Mail")) != 0 || len(server.Messages("[Gmail]/Trash")) != 1 {
		t.Fatalf("expunge in All Mail should trash: INBOX %v, All Mail %v, Trash %v", uids(server, "INBOX"), uids(server, "[Gmail]/All Mail"), uids(server, "[Gmail]/Trash"))
	}
	// Restoring from Trash files it in All Mail again; expunging Trash deletes it.
	c.do(`SELECT "[Gmail]/Trash"`)
	c.do(`UID COPY 1 INBOX`)
	if len(server.Messages("INBOX")) != 1 || len(server.Messages("[Gmail]/All Mail")) != 1 {
		t.Fatalf("restore: INBOX %v, All Mail %v", uids(server, "INBOX"), uids(server, "[Gmail]/All Mail"))
	}
	c.do(`UID STORE 1 +FLAGS (\Deleted)`)
	c.do(`EXPUNGE`)
	if len(server.Messages("[Gmail]/Trash")) != 0 || len(server.Messages("[Gmail]/All Mail")) != 1 {
		t.Fatalf("expunging Trash must not touch the restored copy: Trash %v, All Mail %v", uids(server, "[Gmail]/Trash"), uids(server, "[Gmail]/All Mail"))
	}
}

func TestGmailWithoutTheAllMailOptionKeepsMailboxesApart(t *testing.T) {
	server := providertest.Start(t, providertest.Options{Gmail: true, User: "me@gmail.com", Password: testPassword})
	server.Deliver("INBOX", []byte("Subject: one\r\n\r\nbody"))
	if got := len(server.Messages("[Gmail]/All Mail")); got != 0 {
		t.Fatalf("All Mail mirror is opt-in, got %d messages", got)
	}
}
