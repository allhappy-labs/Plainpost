package handshake

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

func TestVectorHandshake(t *testing.T) {
	rules := map[string]int{}
	contracttest.Run(t, "node-session-v1", "handshake-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Rule        string  `json:"rule"`
			Platform    string  `json:"platform"`
			Version     string  `json:"version"`
			Level       uint16  `json:"level"`
			Features    any     `json:"features"`
			NodeLevel   uint16  `json:"nodeLevel"`
			ClientLevel uint16  `json:"clientLevel"`
			Hosted      bool    `json:"hosted"`
			Client      *string `json:"client"`
			Node        *string `json:"node"`
		}
		c.DecodeInput(t, &in)
		var want struct {
			Client          string `json:"client"`
			Features        string `json:"features"`
			Refused         bool   `json:"refused"`
			Answer          string `json:"answer"`
			MinimumProtocol uint16 `json:"minimumProtocol"`
			Level           uint16 `json:"level"`
			NodeLevel       uint16 `json:"nodeLevel"`
			Standing        string `json:"standing"`
			Failure         string `json:"failure"`
		}
		c.DecodeExpect(t, &want)
		rules[in.Rule]++
		switch in.Rule {
		case "clientHeaders":
			list, _ := in.Features.([]any)
			client := Client{Platform: in.Platform, Version: in.Version, Level: in.Level}
			for _, feature := range list {
				client.Features = append(client.Features, feature.(string))
			}
			value, ok := client.ClientValue()
			features, featuresOK := client.FeaturesValue()
			if refused := !ok || !featuresOK; refused != want.Refused {
				t.Fatalf("refused = %t, want %t (%q, %q)", refused, want.Refused, value, features)
			}
			if !want.Refused && (value != want.Client || features != want.Features) {
				t.Fatalf("headers = %q and %q, want %q and %q", value, features, want.Client, want.Features)
			}
			if !want.Refused {
				// What a client writes, a Node reads back as the same client.
				back, reading := ParseClient(value, true, features)
				if reading != Declared || back.Platform != in.Platform || back.Version != in.Version || back.Level != in.Level || len(back.Features) != len(client.Features) {
					t.Fatalf("ParseClient(%q, %q) = %+v, %d", value, features, back, reading)
				}
			}
		case "admit":
			client, features := "", ""
			if in.Client != nil {
				client = *in.Client
			}
			if text, ok := in.Features.(string); ok {
				features = text
			}
			declared, admission, minimum := Admit(in.NodeLevel, in.Hosted, client, in.Client != nil, features)
			answer := map[Admission]string{Served: "served", InvalidRequest: "invalid_request", ClientUpdateRequired: "client_update_required"}[admission]
			if answer != want.Answer || minimum != want.MinimumProtocol || declared.Level != want.Level {
				t.Fatalf("Admit() = %s, minimum %d, level %d; want %s, %d, %d", answer, minimum, declared.Level, want.Answer, want.MinimumProtocol, want.Level)
			}
		case "node":
			value := ""
			if in.Node != nil {
				value = *in.Node
			}
			level := ParseNode(value)
			standing := map[NodeStanding]string{NodeCurrent: "current", NodeOneBelow: "one_below", NodeUpdateRequired: "update_node"}[JudgeNode(in.ClientLevel, level)]
			if level != want.NodeLevel || standing != want.Standing {
				t.Fatalf("node %q for a level %d client = level %d, %s; want %d, %s", value, in.ClientLevel, level, standing, want.NodeLevel, want.Standing)
			}
			if in.Node != nil && level != 0 && NodeValue(level) != value {
				t.Fatalf("NodeValue(%d) = %q, want %q", level, NodeValue(level), value)
			}
		case "decodeFailure":
			failure := map[Failure]string{InvalidResponse: "invalid_response", UpdateClient: "update_client"}[JudgeDecodeFailure(in.ClientLevel, in.NodeLevel)]
			if failure != want.Failure {
				t.Fatalf("JudgeDecodeFailure(%d, %d) = %s, want %s", in.ClientLevel, in.NodeLevel, failure, want.Failure)
			}
		default:
			t.Fatalf("unknown rule %q", in.Rule)
		}
	})
	if rules["clientHeaders"] == 0 || rules["admit"] == 0 || rules["node"] == 0 || rules["decodeFailure"] == 0 {
		t.Fatalf("rules read: %v", rules)
	}
}
