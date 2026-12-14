package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/devicesim"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// fakeAPI answers every op; Request records its arguments and answers
// response or err.
type fakeAPI struct {
	deviceAPI
	requests []string
	response devicesim.Response
	err      error
	imported devicesim.IMAPAccount
}

func (f *fakeAPI) Request(_ context.Context, method, path string, body []byte, host string) (devicesim.Response, error) {
	f.requests = append(f.requests, method+" "+path+" "+string(body)+" "+host)
	return f.response, f.err
}

func (f *fakeAPI) Membership() (devicesim.Membership, error) {
	accountID, _ := identity.ParseAccountID("80000000-0000-4000-8000-000000000001")
	deviceID, _ := identity.ParseDeviceID("80000000-0000-4000-8000-000000000003")
	nodeID, _ := identity.ParseDeviceID("80000000-0000-4000-8000-000000000002")
	return devicesim.Membership{AccountID: accountID, DeviceID: deviceID, NodeID: nodeID, Origin: "https://abc.eu.sync.plainpost.dev:443", Platform: devicesim.PlatformMacOS, PersonID: account.PersonID{1}, Role: account.RoleAdmin}, nil
}

func (f *fakeAPI) ImportIMAP(_ context.Context, a devicesim.IMAPAccount) (identity.LogicalMailboxID, error) {
	f.imported = a
	raw := make([]byte, 32)
	raw[0] = 1
	return identity.NewLogicalMailboxID(raw)
}

// lines runs the protocol over input and returns each answer decoded.
func lines(t *testing.T, api deviceAPI, input string) []map[string]any {
	t.Helper()
	var out bytes.Buffer
	if err := serve(context.Background(), strings.NewReader(input), &out, api); err != nil {
		t.Fatal(err)
	}
	var answers []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var value map[string]any
		if err := json.Unmarshal([]byte(line), &value); err != nil {
			t.Fatalf("answer %q: %v", line, err)
		}
		answers = append(answers, value)
	}
	return answers
}

func TestProtocolAnswersEachRequestByID(t *testing.T) {
	api := &fakeAPI{response: devicesim.Response{Status: 200, Body: []byte(`{"kind":"node-sync.status-result.v1"}`)}}
	answers := lines(t, api, `{"id":1,"op":"membership"}
{"id":2,"op":"request","args":{"method":"GET","path":"/v1/status"}}
{"id":3,"op":"request","args":{"method":"POST","path":"/v1/x","body":{"a":1},"host":"other.example"}}
{"id":4,"op":"import-imap","args":{"imap":{"host":"imap.test","port":993,"security":"implicit_tls"},"smtp":{"host":"smtp.test","port":587,"security":"starttls"},"user":"u","password":"p","address":"u@example.test"}}
`)
	if len(answers) != 4 {
		t.Fatalf("answers = %v", answers)
	}
	for index, answer := range answers {
		if answer["id"] != float64(index+1) || answer["ok"] != true {
			t.Fatalf("answer %d = %v", index, answer)
		}
	}
	if member := answers[0]["result"].(map[string]any); member["accountID"] != "80000000-0000-4000-8000-000000000001" || member["platform"] != "macos" || member["origin"] != "https://abc.eu.sync.plainpost.dev:443" {
		t.Fatalf("membership = %v", member)
	}
	if result := answers[1]["result"].(map[string]any); result["status"] != float64(200) || result["body"].(map[string]any)["kind"] != "node-sync.status-result.v1" {
		t.Fatalf("request = %v", result)
	}
	if len(api.requests) != 2 || api.requests[0] != "GET /v1/status  " || api.requests[1] != `POST /v1/x {"a":1} other.example` {
		t.Fatalf("requests = %q", api.requests)
	}
	if api.imported.SMTP != (devicesim.Endpoint{Host: "smtp.test", Port: 587, Security: "starttls"}) || api.imported.IMAP.Port != 993 || api.imported.Address != "u@example.test" {
		t.Fatalf("imported = %+v", api.imported)
	}
	if logical := answers[3]["result"].(map[string]any)["logicalMailboxID"]; logical == "" {
		t.Fatal("import-imap answered no logicalMailboxID")
	}
}

func TestProtocolUnknownOpIsAnError(t *testing.T) {
	var out bytes.Buffer
	if err := serve(context.Background(), strings.NewReader(`{"id":7,"op":"nope"}`+"\n"), &out, &fakeAPI{}); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(out.String()), `{"error":{"message":"unknown op \"nope\""},"id":7,"ok":false}`; got != want {
		t.Fatalf("answer = %s; want %s", got, want)
	}
}

func TestProtocolProblemCarriesStatusAndBody(t *testing.T) {
	problem := `{"kind":"node-sync.problem.v1","category":"unauthorized"}`
	api := &fakeAPI{err: &devicesim.ProblemError{Response: devicesim.Response{Status: http.StatusForbidden, Body: []byte(problem)}}}
	answers := lines(t, api, `{"id":"a","op":"request","args":{"method":"GET","path":"/v1/status"}}`+"\n")
	failure := answers[0]["error"].(map[string]any)
	if answers[0]["ok"] != false || answers[0]["id"] != "a" || failure["status"] != float64(403) || failure["body"] != problem || !strings.HasPrefix(failure["message"].(string), "403 ") {
		t.Fatalf("answer = %v", answers[0])
	}
	// A failure that is not an answer has no status.
	api.err = errors.New("dial: refused")
	answers = lines(t, api, `{"id":8,"op":"request","args":{"method":"GET","path":"/v1/status"}}`+"\n")
	if failure := answers[0]["error"].(map[string]any); failure["message"] != "dial: refused" || failure["status"] != nil {
		t.Fatalf("answer = %v", answers[0])
	}
}

func TestProtocolBodiesThatAreNotJSONAreBase64URL(t *testing.T) {
	api := &fakeAPI{response: devicesim.Response{Status: 200, Body: []byte("plain\xff")}}
	answers := lines(t, api, `{"id":1,"op":"request","args":{"method":"POST","path":"/v1/raw","body":"aGk"}}`+"\n")
	if body := answers[0]["result"].(map[string]any)["body"]; body != "cGxhaW7_" {
		t.Fatalf("body = %v", body)
	}
	if api.requests[0] != "POST /v1/raw hi " {
		t.Fatalf("request = %q", api.requests[0])
	}
}

func TestCommandRefusesALooseStateDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "loose")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	if code := run([]string{"--state", dir}, strings.NewReader(""), &bytes.Buffer{}, &errOut); code != 2 || !strings.Contains(errOut.String(), "state directory must be mode 0700") {
		t.Fatalf("run = %d %q", code, errOut.String())
	}
}

// genesisAPI prepares a fixed body and records what genesis-send passes
// (the library's Send then maps a re-encoded body back to the prepared one).
type genesisAPI struct {
	fakeAPI
	sent []byte
}

func (g *genesisAPI) PrepareGenesis(context.Context, []byte, string) ([]byte, error) {
	return []byte(`{"kind":"node.genesis-request.v2","label":"Ada & Bo's <Mac>"}`), nil
}

func (g *genesisAPI) SendGenesis(_ context.Context, body []byte) (devicesim.Response, error) {
	g.sent = body
	return devicesim.Response{Status: http.StatusOK, Body: []byte(`{"kind":"node.genesis-result.v1"}`)}, nil
}

func TestProtocolGenesisBodyRoundTripsByteForByte(t *testing.T) {
	api := &genesisAPI{}
	answers := lines(t, api, `{"id":1,"op":"genesis-prepare","args":{"bootstrap":{"kind":"sync-node.bootstrap-profile.v3"},"label":"Mac"}}`+"\n")
	prepared := answers[0]["result"].(map[string]any)["body"]
	echoed, _ := json.MarshalIndent(map[string]any{"id": 2, "op": "genesis-send", "args": map[string]any{"body": prepared}}, "", "")
	var out bytes.Buffer
	if err := serve(context.Background(), strings.NewReader(strings.ReplaceAll(string(echoed), "\n", "")+"\n"), &out, api); err != nil {
		t.Fatal(err)
	}
	// A JSON client's re-encoding (here HTML escapes) reaches the library
	// as the same JSON value; the answer itself carried the body unescaped.
	if want := `{"kind":"node.genesis-request.v2","label":"Ada \u0026 Bo's \u003cMac\u003e"}`; string(api.sent) != want {
		t.Fatalf("genesis-send passed %s; want %s", api.sent, want)
	}
	if !strings.Contains(prepared.(map[string]any)["label"].(string), "&") || !strings.Contains(out.String(), `"status":200`) {
		t.Fatalf("genesis-send answer = %s", out.String())
	}
}
