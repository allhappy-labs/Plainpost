package nodetest

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// These tests script the fake from node-client-v1's transcripts, generically: they read each fixture's
// step vocabulary, never a case id. They pin the fake (the wire it records, the answers it gives), not a
// client: the TestVector… readers are the client packages' (P6-t, P6-m, P6-r1, P6-fb).

type laneWire struct {
	Request    string `json:"request"`
	Sequence   string `json:"sequence"`
	BodySHA256 string `json:"bodySHA256"`
}

type laneStep struct {
	Op          string            `json:"op"`
	Answers     []json.RawMessage `json:"answers"`
	Method      string            `json:"method"`
	Path        string            `json:"path"`
	Body        *string           `json:"body"`
	MutationKey *string           `json:"mutationKey"`
	DeltaAfter  *string           `json:"deltaAfter"`
	DeltaLimit  *uint16           `json:"deltaLimit"`
	DeltaWaitMs *uint32           `json:"deltaWaitMs"`
	ClientID    string            `json:"clientID"`
}

// stepBody is the Swift lane driver's body for a step: a mutation for mutationKey, a mail-delta read for
// deltaAfter, else body.
func (s laneStep) stepBody() []byte {
	switch {
	case s.MutationKey != nil:
		return VectorMutationBody(*s.MutationKey)
	case s.DeltaAfter != nil:
		limit, wait := uint16(1), uint32(0)
		if s.DeltaLimit != nil {
			limit = *s.DeltaLimit
		}
		if s.DeltaWaitMs != nil {
			wait = *s.DeltaWaitMs
		}
		return DeltaRequestBody(*s.DeltaAfter, limit, wait)
	case s.Body != nil:
		return []byte(*s.Body)
	}
	return []byte{}
}

// TestTranscriptLaneWire replays every lane-v1 wire arrival against the fake: each request the Swift
// wire saw is sent again, on its sequence, with the body the case implies; the fake must record the same
// request, sequence and body digest, and give the scripted answer.
func TestTranscriptLaneWire(t *testing.T) {
	vectors, err := contracttest.Load("node-client-v1", "lane-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	checked, answered := 0, 0
	for _, c := range vectors.Cases {
		var input struct {
			Kind  string `json:"kind"`
			Setup struct {
				NextSequence uint64 `json:"nextSequence"`
			} `json:"setup"`
			Steps []json.RawMessage `json:"steps"`
		}
		var expect struct {
			Trace []struct {
				Wire []laneWire `json:"wire"`
			} `json:"trace"`
		}
		if json.Unmarshal(c.Input, &input) != nil || len(input.Steps) == 0 {
			continue
		}
		if err := json.Unmarshal(c.Expect, &expect); err != nil || len(expect.Trace) != len(input.Steps) {
			t.Fatalf("%s: expect has %d trace entries for %d steps", c.ID, len(expect.Trace), len(input.Steps))
		}
		t.Run(c.ID, func(t *testing.T) {
			noLeaks(t)
			clock := NewClock(time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC))
			node := New(t, Config{Clock: clock})
			custody := NewCustody(NewKeychain(), KeyFromScalar([]byte{7}))
			enrollment := LaneEnrollment(max(input.Setup.NextSequence, 1))
			var queue []Answer // what the fake will answer next, as the test sees it
			sent := map[string][]byte{}
			for index, raw := range input.Steps {
				var step laneStep
				if err := json.Unmarshal(raw, &step); err != nil {
					t.Fatal(err)
				}
				switch step.Op {
				case "script":
					for _, rawAnswer := range step.Answers {
						answer, err := ParseAnswer(rawAnswer)
						if err != nil {
							t.Fatalf("step %d: %v", index, err)
						}
						node.Script(answer)
						queue = append(queue, answer)
					}
					continue
				case "bindClient":
					enrollment.ClientID = step.ClientID
				}
				for _, want := range expect.Trace[index].Wire {
					route := strings.TrimSuffix(strings.TrimSuffix(want.Request, " (unreachable)"), " (replay)")
					method, path, _ := strings.Cut(route, " ")
					body, known := sent[route+"|"+want.BodySHA256]
					if step.Method == method && step.Path == path {
						body, known = step.stepBody(), true
					}
					if !known || (want.BodySHA256 != "" && sha256B64(body) != want.BodySHA256) {
						// A request the transcript's step doesn't spell out (a signed scheduled job):
						// its answer is used up all the same.
						if len(queue) > 0 {
							queue = queue[1:]
							node.mu.Lock()
							node.script = node.script[1:]
							node.mu.Unlock()
						}
						continue
					}
					sent[route+"|"+want.BodySHA256] = body
					sequence, _ := strconv.ParseUint(want.Sequence, 10, 64)
					enrollment.NextSequence = sequence
					custody.Enroll(laneAccount, enrollment)
					before := len(node.Arrivals())
					response, responseBody, sendErr := rawSend(t, node, custody, laneAccount, method, path, body, clock.Now())
					arrivals := node.Arrivals()
					if len(arrivals) != before+1 {
						t.Fatalf("step %d %s: %d arrivals recorded, want 1", index, want.Request, len(arrivals)-before)
					}
					got := arrivals[before]
					if got.Method+" "+got.Path != route || got.Sequence != want.Sequence || (want.BodySHA256 != "" && got.BodySHA256 != want.BodySHA256) {
						t.Errorf("step %d: arrival %s seq %s body %s, want %s seq %s body %s", index, got.Request(), got.Sequence, got.BodySHA256,
							want.Request, want.Sequence, want.BodySHA256)
					}
					if strings.HasSuffix(want.Request, " (unreachable)") && got.Reached {
						t.Errorf("step %d: %s reached the Node", index, want.Request)
					}
					checked++
					if len(queue) == 0 {
						if sendErr != nil {
							t.Errorf("step %d: unscripted %s failed: %v", index, route, sendErr)
						}
						continue
					}
					answer := queue[0]
					queue = queue[1:]
					answered++
					checkAnswer(t, index, answer, body, response, responseBody, sendErr)
				}
			}
		})
	}
	if checked < 50 || answered < 30 {
		t.Fatalf("lane-v1 drove %d arrivals and %d scripted answers: the fixture's vocabulary went unread", checked, answered)
	}
	t.Logf("lane-v1: %d arrivals replayed, %d scripted answers checked", checked, answered)
}

func checkAnswer(t *testing.T, index int, answer Answer, body []byte, response *http.Response, raw []byte, err error) {
	t.Helper()
	var opErr *net.OpError
	switch {
	case answer.Fail == FailUnreachable:
		if err == nil || !errors.Is(err, ErrUnreachable) || !errors.As(err, &opErr) || opErr.Op != "dial" {
			t.Errorf("step %d: unreachable answered %v, want a dial error", index, err)
		}
		return
	case answer.Fail == FailAfterDispatch:
		if err == nil || errors.Is(err, ErrUnreachable) {
			t.Errorf("step %d: after-dispatch answered %v, want a transport error after the request was sent", index, err)
		}
		return
	}
	if err != nil {
		t.Errorf("step %d: %v", index, err)
		return
	}
	if response.ProtoMajor != 2 {
		t.Errorf("step %d: HTTP/%d, want HTTP/2", index, response.ProtoMajor)
	}
	switch {
	case answer.SessionProblem != "":
		if response.StatusCode != answer.Status || !bytes.Contains(raw, []byte(answer.SessionProblem)) && answer.SessionProblem != "about-blank" {
			t.Errorf("step %d: %d %s, want %d %s", index, response.StatusCode, raw, answer.Status, answer.SessionProblem)
		}
		if answer.LastSequence > 0 && response.Header.Get(LastSequenceHeader) != strconv.FormatUint(answer.LastSequence, 10) {
			t.Errorf("step %d: last sequence %q, want %d", index, response.Header.Get(LastSequenceHeader), answer.LastSequence)
		}
	case answer.MutationState != "":
		operation, _, decodeErr := DecodeMutationBody(body)
		if decodeErr != nil {
			t.Fatalf("step %d: %v", index, decodeErr)
		}
		if want := encodeMutationResult(operation.IdempotencyKey, answer.MutationState); response.StatusCode != 200 || !bytes.Equal(raw, want) {
			t.Errorf("step %d: %d %s, want %s", index, response.StatusCode, raw, want)
		}
	case answer.MalformedMutation:
		if response.StatusCode != 200 || json.Valid(raw) {
			t.Errorf("step %d: %d %s, want a 200 that isn't JSON", index, response.StatusCode, raw)
		}
	default:
		if response.StatusCode != answer.Status || !bytes.Equal(raw, answer.Body) {
			t.Errorf("step %d: %d %q, want %d %q", index, response.StatusCode, raw, answer.Status, answer.Body)
		}
		for key, value := range answer.Header {
			if response.Header.Get(key) != value {
				t.Errorf("step %d: header %s %q, want %q", index, key, response.Header.Get(key), value)
			}
		}
	}
}

// TestTranscriptScriptedNodeOps applies every Node op in the scenario fixtures through the Scripter: each
// must read (an unknown argument is an error), and the mirror and router ops must all be handled.
func TestTranscriptScriptedNodeOps(t *testing.T) {
	nodeOps := map[string]bool{}
	for _, file := range []string{"mirror-pass-v1.json", "router-v1.json", "reachability-v1.json", "backoff-v1.json"} {
		vectors, err := contracttest.Load("node-client-v1", file)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range vectors.Cases {
			var input struct {
				Steps []json.RawMessage `json:"steps"`
			}
			if json.Unmarshal(c.Input, &input) != nil || len(input.Steps) == 0 {
				continue
			}
			t.Run(file+"/"+c.ID, func(t *testing.T) {
				noLeaks(t)
				scripter := NewScripter(New(t, Config{}))
				for index, raw := range input.Steps {
					handled, err := scripter.Apply(raw)
					if err != nil {
						t.Fatalf("step %d: %v", index, err)
					}
					if handled {
						var op struct{ Op string }
						_ = json.Unmarshal(raw, &op)
						nodeOps[op.Op] = true
					}
				}
				for _, gate := range scripter.gates {
					gate.Release()
				}
			})
		}
	}
	for _, op := range []string{"addMessage", "setMemberships", "removeMembership", "tombstone", "touch", "epochReset", "baselineComplete",
		"staleDelta", "staleSnapshot", "hideCoordinates", "unfittable", "failRoute", "nodeHealthy", "listedAccounts",
		"nodeMutationStates", "nodeFailAfterDispatch", "nodeSettlePending", "nodeStaleEpoch", "nodeRefuseSends",
		"failStatus", "holdStatus", "releaseStatus", "nodeServesMailMode"} {
		if !nodeOps[op] {
			t.Errorf("no transcript step applied %s", op)
		}
	}
}

type mirrorExpectMessage struct {
	Node         string   `json:"node"`
	RFCMessageID *string  `json:"rfcMessageID"`
	Memberships  []string `json:"memberships"`
	Subject      string   `json:"subject"`
}

// TestTranscriptMirrorBootstrap scripts each mirror-pass-v1 case up to its first bootstrapping pass and,
// where nothing before it bends the pass (one Node account, the whole history, no failure, budget,
// hiding or restart), reads the Node as a first pass does (accounts, snapshot pages, coordinates): the
// messages and coordinates served are the mirror the case expects.
func TestTranscriptMirrorBootstrap(t *testing.T) {
	vectors, err := contracttest.Load("node-client-v1", "mirror-pass-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	bending := map[string]bool{"staleDelta": true, "staleSnapshot": true, "hideCoordinates": true, "unfittable": true, "snapshotByteBudget": true,
		"failRoute": true, "nodeHealthy": true, "listedAccounts": true, "flip": true, "hydrate": true}
	compared := 0
	for _, c := range vectors.Cases {
		var input struct {
			Setup struct {
				Accounts []*string       `json:"accounts"`
				PageSize int             `json:"pageSize"`
				Window   json.RawMessage `json:"window"`
			} `json:"setup"`
			Steps []json.RawMessage `json:"steps"`
		}
		var expect struct {
			Trace []struct {
				Result *struct {
					Bootstrapped       bool `json:"bootstrapped"`
					IdentityMismatches int  `json:"identityMismatches"`
					Skipped            int  `json:"skipped"`
				} `json:"result"`
				Mirror struct {
					Messages []mirrorExpectMessage `json:"messages"`
				} `json:"mirror"`
			} `json:"trace"`
		}
		if json.Unmarshal(c.Input, &input) != nil || json.Unmarshal(c.Expect, &expect) != nil {
			t.Fatalf("%s: unreadable", c.ID)
		}
		if len(input.Setup.Accounts) > 1 || (len(input.Setup.Accounts) == 1 && (input.Setup.Accounts[0] == nil || *input.Setup.Accounts[0] != "node")) ||
			len(input.Setup.Window) > 0 {
			continue
		}
		pageSize := uint16(50)
		if input.Setup.PageSize > 0 {
			pageSize = uint16(input.Setup.PageSize)
		}
		t.Run(c.ID, func(t *testing.T) {
			noLeaks(t)
			node := New(t, Config{})
			scripter := NewScripter(node)
			for index, raw := range input.Steps {
				var op struct{ Op string }
				_ = json.Unmarshal(raw, &op)
				if bending[op.Op] {
					t.Skipf("step %d (%s) bends the first pass", index, op.Op)
				}
				if op.Op != "pass" {
					if _, err := scripter.Apply(raw); err != nil {
						t.Fatal(err)
					}
					continue
				}
				result := expect.Trace[index].Result
				if result == nil || !result.Bootstrapped {
					t.Skip("the first pass doesn't bootstrap")
				}
				if result.IdentityMismatches > 0 || result.Skipped > 0 {
					t.Skip("the first pass drops what the Node serves")
				}
				got := firstPassRead(t, node, pageSize)
				want := map[string]string{}
				for _, message := range expect.Trace[index].Mirror.Messages {
					memberships := append([]string(nil), message.Memberships...)
					sort.Strings(memberships)
					rfc := ""
					if message.RFCMessageID != nil {
						rfc = *message.RFCMessageID
					}
					want[message.Node] = rfc + " " + message.Subject + " " + strings.Join(memberships, ",")
				}
				if len(got) != len(want) {
					t.Fatalf("served %v, want %v", got, want)
				}
				for id, line := range want {
					if got[id] != line {
						t.Errorf("%s: served %q, want %q", id, got[id], line)
					}
				}
				compared++
				return
			}
			t.Skip("no pass")
		})
	}
	if compared < 5 {
		t.Fatalf("compared %d first passes: the fixture's vocabulary went unread", compared)
	}
}

// firstPassRead reads account A as a first pass does: accounts, snapshot pages, then coordinates.
func firstPassRead(t *testing.T, node *Node, pageSize uint16) map[string]string {
	t.Helper()
	client := node.Client()
	post := func(path string, body []byte, v any) {
		t.Helper()
		response, err := client.Post(node.URL()+path, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != 200 {
			t.Fatalf("%s: %d", path, response.StatusCode)
		}
		if err := json.NewDecoder(response.Body).Decode(v); err != nil {
			t.Fatal(err)
		}
	}
	response, err := client.Get(node.URL() + "/v1/mail/accounts")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	subjects := map[string]string{}
	var ids []string
	after := ""
	for {
		var page snapshotPageWire
		post("/v1/mail/snapshot", SnapshotRequestBody(AccountA, after, pageSize), &page)
		for _, message := range page.Messages {
			subjects[message.ID] = message.Subject
			ids = append(ids, message.ID)
		}
		if page.NextCursor == "" {
			break
		}
		after = page.NextCursor
	}
	var coordinates mirrorCoordinatesResultWire
	post("/v1/mail/mirror/coordinates", CoordinatesRequestBody(ids...), &coordinates)
	got := map[string]string{}
	for _, record := range coordinates.Records {
		var memberships []string
		for _, membership := range record.Memberships {
			if membership.LogicalMailboxID == identity.EncodeLogicalMailboxID(AccountA) {
				memberships = append(memberships, membership.MailboxPath+"|"+membership.UIDValidity+"|"+membership.UID)
			}
		}
		sort.Strings(memberships)
		rfc := ""
		if record.RFCMessageID != nil {
			rfc = *record.RFCMessageID
		}
		got[record.MessageID] = rfc + " " + subjects[record.MessageID] + " " + strings.Join(memberships, ",")
	}
	return got
}
