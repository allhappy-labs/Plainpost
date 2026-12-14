package main

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

func newTestControl(t *testing.T, options providertest.Options) (*providertest.Server, *httptest.Server) {
	t.Helper()
	server, err := providertest.Serve(options, providertest.ServeConfig{IMAPAddress: "127.0.0.1:0", SMTPAddress: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	control := httptest.NewServer(newControlHandler(server, nil))
	t.Cleanup(control.Close)
	return server, control
}

func do(t *testing.T, method, url, body string) (*http.Response, string) {
	t.Helper()
	request, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var out strings.Builder
	_, _ = bufio.NewReader(response.Body).WriteTo(&out)
	return response, out.String()
}

func TestControlListsMessagesWithoutBodies(t *testing.T) {
	server, control := newTestControl(t, providertest.Options{})
	server.Deliver("INBOX", []byte("Subject: Hi\r\nMessage-ID: <a@x>\r\n\r\nsecret-body"))
	response, body := do(t, "GET", control.URL+"/v1/mailboxes/INBOX/messages", "")
	if response.StatusCode != 200 || response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v", response.StatusCode, response.Header)
	}
	if strings.Contains(body, "secret-body") {
		t.Fatalf("body leaked: %s", body)
	}
	var decoded struct {
		Messages []struct {
			UID       uint32   `json:"uid"`
			Flags     []string `json:"flags"`
			MessageID string   `json:"messageID"`
			Subject   string   `json:"subject"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &decoded); err != nil || len(decoded.Messages) != 1 {
		t.Fatalf("%s %v", body, err)
	}
	if message := decoded.Messages[0]; message.UID != 1 || message.MessageID != "<a@x>" || message.Subject != "Hi" {
		t.Fatalf("%+v", message)
	}
}

func TestControlMailboxesAndEscapedNames(t *testing.T) {
	_, control := newTestControl(t, providertest.Options{Gmail: true})
	_, body := do(t, "GET", control.URL+"/v1/mailboxes", "")
	if !strings.Contains(body, `"INBOX"`) || !strings.Contains(body, "[Gmail]/All Mail") {
		t.Fatal(body)
	}
	response, _ := do(t, "POST", control.URL+"/v1/mailboxes/"+url.PathEscape("[Gmail]/All Mail")+"/messages", "Subject: x\r\n\r\nb")
	if response.StatusCode != 201 {
		t.Fatal(response.StatusCode)
	}
}

func TestControlDeliverAssignsUID(t *testing.T) {
	server, control := newTestControl(t, providertest.Options{})
	for want := 1; want <= 2; want++ {
		response, body := do(t, "POST", control.URL+"/v1/mailboxes/INBOX/messages", "Subject: x\r\n\r\nb")
		var decoded struct{ UID int }
		if response.StatusCode != 201 || json.Unmarshal([]byte(body), &decoded) != nil || decoded.UID != want {
			t.Fatalf("%d %s", response.StatusCode, body)
		}
	}
	if len(server.Messages("INBOX")) != 2 {
		t.Fatal("not delivered")
	}
}

func TestControlSubmissionsCarryHeadersOnly(t *testing.T) {
	server, control := newTestControl(t, providertest.Options{})
	_, smtpEndpoint := server.Endpoints()
	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(smtpEndpoint.Port))))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	reader := bufio.NewReader(conn)
	send := func(line string) {
		if line != "" {
			_, _ = conn.Write([]byte(line + "\r\n"))
		}
		for {
			reply, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if len(reply) < 4 || reply[3] == ' ' {
				return
			}
		}
	}
	send("")
	send("EHLO test")
	send("STARTTLS")
	secured := tls.Client(conn, &tls.Config{InsecureSkipVerify: true})
	reader = bufio.NewReader(secured)
	conn2 := secured
	write := func(line string) {
		_, _ = conn2.Write([]byte(line + "\r\n"))
		for {
			reply, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if len(reply) < 4 || reply[3] == ' ' {
				return
			}
		}
	}
	write("EHLO test")
	write("AUTH PLAIN AGFkYQBwdw==")
	write("MAIL FROM:<a@x.test>")
	write("RCPT TO:<b@y.test>")
	write("DATA")
	write("Subject: Sub\r\nMessage-ID: <m@x>\r\n\r\nsecret-body\r\n.")
	_, body := do(t, "GET", control.URL+"/v1/submissions", "")
	if strings.Contains(body, "secret-body") {
		t.Fatalf("body leaked: %s", body)
	}
	for _, want := range []string{`"from":"a@x.test"`, `"to":["b@y.test"]`, `"messageID":"<m@x>"`, `"subject":"Sub"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s in %s", want, body)
		}
	}
}

func TestControlDownRefusesConnections(t *testing.T) {
	server, control := newTestControl(t, providertest.Options{})
	imap, _ := server.Endpoints()
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(imap.Port)))
	greets := func() bool {
		conn, err := tls.Dial("tcp", address, &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			return false
		}
		defer conn.Close()
		line, err := bufio.NewReader(conn).ReadString('\n')
		return err == nil && strings.HasPrefix(line, "* OK")
	}
	if !greets() {
		t.Fatal("not greeting")
	}
	if response, _ := do(t, "PUT", control.URL+"/v1/down", `{"down":true}`); response.StatusCode != 204 {
		t.Fatal(response.StatusCode)
	}
	if greets() {
		t.Fatal("greets while down")
	}
	do(t, "PUT", control.URL+"/v1/down", `{"down":false}`)
	if !greets() {
		t.Fatal("not greeting after up")
	}
	_, body := do(t, "GET", control.URL+"/v1/logins", "")
	if !strings.Contains(body, `"logins":`) {
		t.Fatal(body)
	}
}

func TestControlUnknownMailboxIs404(t *testing.T) {
	_, control := newTestControl(t, providertest.Options{})
	if response, _ := do(t, "GET", control.URL+"/v1/mailboxes/Nope/messages", ""); response.StatusCode != 404 {
		t.Fatal(response.StatusCode)
	}
	if response, _ := do(t, "POST", control.URL+"/v1/mailboxes/Nope/messages", "x"); response.StatusCode != 404 {
		t.Fatal(response.StatusCode)
	}
}

func TestControlDeliversToOneUserAndInjects(t *testing.T) {
	server, err := providertest.Serve(providertest.Options{PerUser: true, DiscardLogs: true,
		UserMailboxes: func(user string) []providertest.Mailbox { return providertest.LoadMailboxes(user, 10) }},
		providertest.ServeConfig{IMAPAddress: "127.0.0.1:0", SMTPAddress: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	in := newInjector(server)
	t.Cleanup(in.stop)
	control := httptest.NewServer(newControlHandler(server, in))
	t.Cleanup(control.Close)

	inbox, _ := providertest.LoadInbox(10)
	response, _ := do(t, "POST", control.URL+"/v1/users/ada@load.test/mailboxes/INBOX/messages", "Subject: for ada\r\n\r\nhi\r\n")
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("deliver: %d", response.StatusCode)
	}
	if got := len(server.UserMessages("ada@load.test", "INBOX")); got != inbox+1 {
		t.Fatalf("ada's INBOX holds %d, want %d", got, inbox+1)
	}
	if response, body := do(t, "GET", control.URL+"/v1/users", ""); response.StatusCode != 200 || !strings.Contains(body, `"users":1`) {
		t.Fatalf("users: %d %s", response.StatusCode, body)
	}
	if response, _ := do(t, "PUT", control.URL+"/v1/inject", `{"perSecond":200,"users":["ada@load.test"]}`); response.StatusCode != http.StatusNoContent {
		t.Fatalf("inject: %d", response.StatusCode)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(server.UserMessages("ada@load.test", "INBOX")) < inbox+3 {
		if time.Now().After(deadline) {
			t.Fatal("nothing was injected")
		}
		time.Sleep(10 * time.Millisecond)
	}
	do(t, "PUT", control.URL+"/v1/inject", `{"perSecond":0}`)
	last := server.UserMessages("ada@load.test", "INBOX")
	if _, subject := headers(last[len(last)-1].Raw); !strings.HasPrefix(subject, InjectSubjectPrefix) {
		t.Fatalf("injected subject %q", subject)
	}
}
