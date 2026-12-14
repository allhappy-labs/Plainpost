package rules

import (
	"slices"

	"github.com/allhappy-labs/plainpost/services/core/policy/features"
)

// Where an account's rules run (core-account-registry design §3, CR-9): the one routing table for the core's sync
// pass and for Apply to Existing, so no shell branches on the account's mode. Protocol/mail-rules-v1's routing-v1
// pins it.

// Pass is what the rules run over.
type Pass string

const (
	// PassNewMail is the core's sync pass over new Inbox mail.
	PassNewMail Pass = "newMail"
	// PassExistingMail is Apply to Existing and Block's Also Move Existing Mail.
	PassExistingMail Pass = "existingMail"
)

// RouteKind is where the rules run.
type RouteKind string

const (
	// RouteDevice: this device records the rule actions and labels.
	RouteDevice RouteKind = "device"
	// RouteNode: the account's Sync Node runs them (spec D8, in node and fallback mode alike); this device records
	// nothing for its mail (a notification is still silenced: the suppression read follows the rules, not the
	// route). Existing mail goes to the Node as one mail_rule_apply.v1 request.
	RouteNode RouteKind = "node"
	// RouteNone: nobody runs them here; Reason says why.
	RouteNone RouteKind = "none"
)

// Routing is one account's answer.
type Routing struct {
	Route RouteKind
	// Reason is set exactly for RouteNone: connecting, nodeLacksFeature or checkFailed.
	Reason features.Reason
}

// Route is where an account's rules run for pass, from FeatureAvailability's inputs (features.Inputs: the source,
// the mode and the Node's last read capabilities; device jobs and membership don't matter).
//
//   - A Direct account: the device.
//   - A Node-backed account whose Node lists rules.v1: the Node, in fallback too (it reads the provider itself and
//     runs them; running them here as well would apply them twice).
//   - A Node-backed account whose Node was read and lacks rules.v1 (an older Node runs none): new mail the device
//     syncs itself (fallback) gets them here, as before Nodes ran rules; existing mail can't be moved here for an
//     account that isn't Direct, so none (nodeLacksFeature).
//   - A Node-backed account whose Node wasn't read yet: none (connecting); the Node may run them, so the device
//     doesn't.
//   - A source that couldn't be read: none (checkFailed), never taken for Direct.
func Route(in features.Inputs, pass Pass) Routing {
	switch in.Source {
	case features.SourceDirect:
		return Routing{Route: RouteDevice}
	case features.SourceNodeBacked:
		if in.NodeCapabilities == nil {
			return Routing{Route: RouteNone, Reason: features.ReasonConnecting}
		}
		for _, capability := range in.NodeCapabilities {
			if capability == features.Rules.Capability() {
				return Routing{Route: RouteNode}
			}
		}
		if pass == PassNewMail && in.Mode == features.ModeFallback {
			return Routing{Route: RouteDevice}
		}
		return Routing{Route: RouteNone, Reason: features.ReasonNodeLacksFeature}
	}
	return Routing{Route: RouteNone, Reason: features.ReasonCheckFailed}
}

// Effects is what the sync pass does with one new Inbox message's Result under its account's Routing.
type Effects struct {
	// Apply: this device runs the matching rules on the message: it records Record and applies the matching rules'
	// labels (a label-only rule records no action). False when nothing matched or the rules aren't the device's.
	Apply bool
	// Record are the actions this device records: the Result's actions when Apply, else none.
	Record []Action
	// Suppress silences the message's new-mail alert. It follows the matching rules whatever the route, so moving
	// where rules run never changes which alerts are silenced (a Node account's alert is this device's).
	Suppress bool
}

// NewMailEffects is the sync pass's step for one new Inbox message: the Node's account records nothing here, and
// the alert is silenced the same on every route.
func NewMailEffects(r Routing, result Result) Effects {
	if len(result.MatchedRuleIDs) == 0 {
		return Effects{}
	}
	effects := Effects{Suppress: slices.Contains(result.Actions, ActionSuppressNotification)}
	if r.Route == RouteDevice {
		effects.Apply, effects.Record = true, slices.Clone(result.Actions)
	}
	return effects
}

// LocationKind is where a scope's rules run, as one answer (issue #82).
type LocationKind string

const (
	// LocationDevice: every account's rules run on this device.
	LocationDevice LocationKind = "device"
	// LocationNode: every account's Node runs them.
	LocationNode LocationKind = "node"
	// LocationNodeAndDevice: some accounts' run here, the others' on their Node.
	LocationNodeAndDevice LocationKind = "nodeAndDevice"
	// LocationNone: some account's rules run nowhere now; Reason says why.
	LocationNone LocationKind = "none"
)

// Location is a scope's answer: Reason is set exactly for LocationNone.
type Location struct {
	Route  LocationKind
	Reason features.Reason
}

// Locate is where the rules of a scope run (its accounts' Routings, one pass): device, node or both when every
// account's run somewhere, else none with the most definite reason one of them has: nodeLacksFeature (a Node was
// read and runs none: the server needs an update) before checkFailed before connecting (a Node not read yet), so a
// Node that hasn't been read is never told to update (Protocol/mail-rules-v1 location-v1). No routings: device.
func Locate(routings []Routing) Location {
	var device, node bool
	reason := features.Reason("")
	rank := func(r features.Reason) int {
		switch r {
		case features.ReasonNodeLacksFeature:
			return 3
		case features.ReasonCheckFailed:
			return 2
		case features.ReasonConnecting:
			return 1
		}
		return 0
	}
	for _, r := range routings {
		switch r.Route {
		case RouteDevice:
			device = true
		case RouteNode:
			node = true
		default:
			if rank(r.Reason) > rank(reason) || reason == "" {
				reason = r.Reason
			}
		}
	}
	switch {
	case reason != "":
		return Location{Route: LocationNone, Reason: reason}
	case node && device:
		return Location{Route: LocationNodeAndDevice}
	case node:
		return Location{Route: LocationNode}
	}
	return Location{Route: LocationDevice}
}
