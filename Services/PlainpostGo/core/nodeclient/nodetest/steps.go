package nodetest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Scripter applies node-client-v1 scenario steps that act on the Node (each fixture's description lists
// them) so every Go reader scripts the fake from the transcripts the same way. Steps that belong to the
// client under test (pass, flip, send, advance, …) are left to the reader: Apply reports them unhandled.
// Two router-v1 ops are the Swift transport's, not the Node's: nodeFailReconcile and nodeDrainRetained
// act on a retained answer the Go lane keeps, so P6-r1 maps them onto its lane, not here.
type Scripter struct {
	Node  *Node
	gates map[string]*Gate
}

// NewScripter scripts node.
func NewScripter(node *Node) *Scripter { return &Scripter{Node: node, gates: map[string]*Gate{}} }

// AccountLogical is scenario account i's logical mailbox: 0 → A, 1 → B, then 0x33 + …
func AccountLogical(index int) identity.LogicalMailboxID {
	switch index {
	case 0:
		return AccountA
	case 1:
		return AccountB
	}
	return logical(byte(0x33 + index - 2))
}

// stepMembership is [path, uidValidity, uid, flags].
type stepMembership []json.RawMessage

func (m stepMembership) decode() (Membership, error) {
	if len(m) != 4 {
		return Membership{}, fmt.Errorf("membership %v: want [path, uidValidity, uid, flags]", m)
	}
	var membership Membership
	if err := json.Unmarshal(m[0], &membership.Path); err != nil {
		return Membership{}, err
	}
	if err := json.Unmarshal(m[1], &membership.UIDValidity); err != nil {
		return Membership{}, err
	}
	if err := json.Unmarshal(m[2], &membership.UID); err != nil {
		return Membership{}, err
	}
	if err := json.Unmarshal(m[3], &membership.Flags); err != nil {
		return Membership{}, err
	}
	return membership, nil
}

func decodeMemberships(raw []stepMembership) ([]Membership, error) {
	out := make([]Membership, 0, len(raw))
	for _, item := range raw {
		membership, err := item.decode()
		if err != nil {
			return nil, err
		}
		out = append(out, membership)
	}
	return out, nil
}

// step is every Node op's arguments (each op reads its own).
type step struct {
	Op                string           `json:"op"`
	Ref               string           `json:"ref"`
	Memberships       []stepMembership `json:"memberships"`
	Account           *int             `json:"account"`
	Accounts          []int            `json:"accounts"`
	RFCMessageID      *string          `json:"rfcMessageID"`
	NoRFCMessageID    bool             `json:"noRfcMessageID"`
	Subject           string           `json:"subject"`
	ReceivedAtSeconds *int64           `json:"receivedAtSeconds"`
	Publish           *bool            `json:"publish"`
	InReplyTo         string           `json:"inReplyTo"`
	References        []string         `json:"references"`
	ThreadID          string           `json:"threadID"`
	Path              string           `json:"path"`
	Hidden            *bool            `json:"hidden"`
	Bytes             json.RawMessage  `json:"bytes"`
	Prefix            string           `json:"prefix"`
	Problem           string           `json:"problem"`
	Times             *int             `json:"times"`
	Value             *bool            `json:"value"`
	States            []string         `json:"states"`
	State             string           `json:"state"`
	Reason            string           `json:"reason"`
	OmitBodies        bool             `json:"omitBodies"`
	ConversationKey   string           `json:"conversationKey"`
}

// nodeOps are the ops Apply handles; their steps are read strictly (a reader refuses vocabulary it
// doesn't know, so a fixture gaining an argument fails here rather than being silently ignored).
var nodeOps = map[string]bool{}

func init() {
	for _, op := range []string{"addMessage", "setMemberships", "removeMembership", "tombstone", "touch", "epochReset", "baselineComplete", "staleDelta", "resetAccount", "staleSnapshot", "hideCoordinates", "unfittable", "snapshotByteBudget", "failRoute", "failStatus", "holdStatus", "releaseStatus", "nodeHealthy", "nodeServesMailMode", "mailboxPages", "listedAccounts", "nodeMutationStates", "nodeFailAfterDispatch", "nodeSettlePending", "nodeStaleEpoch", "nodeRefuseSends"} {
		nodeOps[op] = true
	}
}

func (s step) account() identity.LogicalMailboxID {
	if s.Account == nil {
		return AccountA
	}
	return AccountLogical(*s.Account)
}

func (s step) times() int {
	if s.Times == nil {
		return 1
	}
	return *s.Times
}

// Apply runs one step if it is a Node op. handled is false for any other op; an error is a Node op with
// arguments the Scripter can't read.
func (s *Scripter) Apply(raw json.RawMessage) (handled bool, err error) {
	var st step
	if err := json.Unmarshal(raw, &st); err != nil {
		return false, fmt.Errorf("nodetest: step %s: %w", raw, err)
	}
	if nodeOps[st.Op] {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&step{}); err != nil {
			return true, fmt.Errorf("nodetest: step %s: %w", raw, err)
		}
	}
	n := s.Node
	switch st.Op {
	case "addMessage":
		memberships, err := decodeMemberships(st.Memberships)
		if err != nil {
			return true, err
		}
		logical := st.account()
		spec := MessageSpec{ID: st.Ref, Memberships: memberships, Logical: &logical, Subject: st.Subject, InReplyTo: st.InReplyTo,
			References: st.References, ThreadID: st.ThreadID, ConversationKey: st.ConversationKey}
		switch {
		case st.NoRFCMessageID:
		case st.RFCMessageID != nil:
			spec.RFCMessageID = ptr(*st.RFCMessageID)
		default:
			spec.RFCMessageID = ptr("<" + st.Ref + "@example.test>")
		}
		if st.ReceivedAtSeconds != nil {
			spec.ReceivedAt = Epoch.Add(time.Duration(*st.ReceivedAtSeconds) * time.Second)
		}
		spec.Unpublished = st.Publish != nil && !*st.Publish
		spec.OmitBodiesInPages = st.OmitBodies
		n.AddMessage(spec)
	case "setMemberships":
		memberships, err := decodeMemberships(st.Memberships)
		if err != nil {
			return true, err
		}
		n.SetMemberships(st.Ref, memberships, st.Publish == nil || *st.Publish)
	case "removeMembership":
		n.RemoveMembership(st.Ref, st.Path)
	case "tombstone":
		n.Tombstone(st.Ref)
	case "touch":
		n.Touch(st.Ref)
	case "epochReset":
		n.EpochReset(st.account())
	case "baselineComplete":
		n.BaselineComplete(st.account())
	case "staleDelta":
		n.FailNextDeltaWithStaleCursor()
	case "resetAccount":
		n.ResetAccount(st.account())
	case "staleSnapshot":
		n.FailNextSnapshotWithStaleCursor()
	case "hideCoordinates":
		n.HideCoordinates(st.Ref, st.Hidden == nil || *st.Hidden)
	case "unfittable":
		n.MakeUnfittable(st.Ref, true)
	case "snapshotByteBudget":
		var budget *int
		if len(st.Bytes) > 0 && string(st.Bytes) != "null" {
			budget = new(int)
			if err := json.Unmarshal(st.Bytes, budget); err != nil {
				return true, err
			}
		}
		n.SetSnapshotByteBudget(budget)
	case "failRoute":
		n.FailRoute(st.Prefix, ProblemAnswer(st.Problem, ""), st.times())
	case "failStatus":
		// The real Node refuses a session it no longer authorizes in its middleware (401
		// node-auth-rejected); the Swift fake answered 401 with an unauthorized problem.
		answer := ProblemAnswer(st.Problem, "")
		if st.Problem == ProblemUnauthorized {
			answer = Answer{Status: 401, SessionProblem: "node-auth-rejected"}
		}
		n.FailRoute("/v1/status", answer, st.times())
	case "holdStatus":
		s.gates[st.Ref] = n.Hold("/v1/status")
	case "releaseStatus":
		gate := s.gates[st.Ref]
		if gate == nil {
			return true, fmt.Errorf("nodetest: releaseStatus %q: no such hold", st.Ref)
		}
		gate.Release()
		delete(s.gates, st.Ref)
	case "nodeHealthy":
		if st.Value == nil {
			return true, fmt.Errorf("nodetest: nodeHealthy needs a value")
		}
		n.SetHealthy(*st.Value)
	case "nodeServesMailMode":
		if st.Value == nil {
			return true, fmt.Errorf("nodetest: nodeServesMailMode needs a value")
		}
		n.SetServesMailMode(*st.Value)
	case "mailboxPages":
		if st.Value == nil {
			return true, fmt.Errorf("nodetest: mailboxPages needs a value")
		}
		n.SetMailboxPages(*st.Value)
	case "listedAccounts":
		accounts := make([]identity.LogicalMailboxID, 0, len(st.Accounts))
		for _, index := range st.Accounts {
			accounts = append(accounts, AccountLogical(index))
		}
		n.SetListedAccounts(accounts...)
	case "nodeMutationStates":
		n.ScriptMutationStates(st.States...)
	case "nodeFailAfterDispatch":
		n.FailNextMutationAfterDispatch(st.times())
	case "nodeSettlePending":
		n.SettlePendingMutations(st.State)
	case "nodeStaleEpoch":
		n.AnswerNextMutationAsStaleEpoch()
	case "nodeRefuseSends":
		n.RefuseSends(st.Reason)
	default:
		return false, nil
	}
	return true, nil
}

// Gate is a hold the Scripter took for ref (holdStatus).
func (s *Scripter) Gate(ref string) *Gate { return s.gates[ref] }
