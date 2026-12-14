package rules

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/features"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go readers of Protocol/mail-rules-v1's routing-v1.json (Route) and new-mail-v1.json (the sync pass's step:
// Route, Evaluate, NewMailEffects). Swift has no routing of its own: its reader (PlainpostOperationsTests
// MailRuleRoutingVectorTests) asks the core through a seeded device store.

type routeAccount struct {
	Source           string    `json:"source"`
	Mode             string    `json:"mode"`
	NodeCapabilities *[]string `json:"nodeCapabilities"`
}

func (a routeAccount) inputs() features.Inputs {
	in := features.Inputs{Source: features.SourceKind(a.Source), Mode: features.Mode(a.Mode)}
	if a.NodeCapabilities != nil {
		in.NodeCapabilities = append([]string{}, *a.NodeCapabilities...)
	}
	return in
}

func TestVectorRuleRouting(t *testing.T) {
	result := contracttest.Run(t, "mail-rules-v1", "routing-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Pass    string       `json:"pass"`
			Account routeAccount `json:"account"`
		}
		c.DecodeInput(t, &in)
		var want struct {
			Route  string `json:"route"`
			Reason string `json:"reason"`
		}
		c.DecodeExpect(t, &want)
		got := Route(in.Account.inputs(), Pass(in.Pass))
		if string(got.Route) != want.Route || string(got.Reason) != want.Reason {
			t.Fatalf("[%s] Route = %+v, want %s %q", c.ID, got, want.Route, want.Reason)
		}
	})
	if result.Ran != 16 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 16 run and none pending on Go", result)
	}
}

func TestVectorNewMailPass(t *testing.T) {
	result := contracttest.Run(t, "mail-rules-v1", "new-mail-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Account   routeAccount      `json:"account"`
			AccountID string            `json:"accountID"`
			Rules     []json.RawMessage `json:"rules"`
			Message   struct {
				From    string   `json:"from"`
				To      []string `json:"to"`
				CC      []string `json:"cc"`
				Subject string   `json:"subject"`
			} `json:"message"`
		}
		c.DecodeInput(t, &in)
		var want struct {
			Route      string   `json:"route"`
			Applies    bool     `json:"applies"`
			Recorded   []string `json:"recorded"`
			Suppressed bool     `json:"suppressed"`
		}
		c.DecodeExpect(t, &want)
		list := make([]Rule, 0, len(in.Rules))
		for _, raw := range in.Rules {
			rule, err := DecodeRecord(raw)
			if err != nil {
				t.Fatalf("[%s] rule: %v", c.ID, err)
			}
			list = append(list, rule)
		}
		routing := Route(in.Account.inputs(), PassNewMail)
		effects := NewMailEffects(routing, Evaluate(Message{From: in.Message.From, To: in.Message.To, CC: in.Message.CC,
			Subject: in.Message.Subject}, in.AccountID, list))
		recorded := make([]string, 0, len(effects.Record))
		for _, action := range effects.Record {
			recorded = append(recorded, string(action))
		}
		if string(routing.Route) != want.Route || effects.Apply != want.Applies || !slices.Equal(recorded, want.Recorded) ||
			effects.Suppress != want.Suppressed {
			t.Fatalf("[%s] got route %s applies %v recorded %v suppressed %v, want %s %v %v %v", c.ID, routing.Route,
				effects.Apply, recorded, effects.Suppress, want.Route, want.Applies, want.Recorded, want.Suppressed)
		}
	})
	if result.Ran != 12 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 12 run and none pending on Go", result)
	}
}

func TestVectorRuleLocation(t *testing.T) {
	result := contracttest.Run(t, "mail-rules-v1", "location-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Pass     string         `json:"pass"`
			Accounts []routeAccount `json:"accounts"`
		}
		c.DecodeInput(t, &in)
		var want struct {
			Route  string `json:"route"`
			Reason string `json:"reason"`
		}
		c.DecodeExpect(t, &want)
		routings := make([]Routing, 0, len(in.Accounts))
		for _, account := range in.Accounts {
			routings = append(routings, Route(account.inputs(), Pass(in.Pass)))
		}
		got := Locate(routings)
		if string(got.Route) != want.Route || string(got.Reason) != want.Reason {
			t.Fatalf("[%s] Locate = %+v, want %s %q", c.ID, got, want.Route, want.Reason)
		}
	})
	if result.Ran != 12 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 12 run and none pending on Go", result)
	}
}
