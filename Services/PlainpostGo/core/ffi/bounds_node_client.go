package ffi

import (
	"fmt"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// The Node clients' lifecycle requests' schema bounds (P6-h0, #76; submit_node_client.go).

func init() {
	registerBounds("nodeClientStart", func(r api.Request, b *bounds) {
		if s := r.NodeClientStart; s != nil {
			b.items("configs", len(s.Configs), 0, api.NodeClientStartConfigsMaxItems)
			accounts, nodes := map[string]bool{}, map[string]bool{}
			for _, config := range s.Configs {
				b.text("configs.nodeAccountID", config.NodeAccountID, api.NodeClientConfigNodeAccountIDMinLength,
					api.NodeClientConfigNodeAccountIDMaxLength)
				b.text("configs.nodeID", config.NodeID, api.NodeClientConfigNodeIDMinLength, api.NodeClientConfigNodeIDMaxLength)
				b.optionalText("configs.membership", config.Membership, 0, api.NodeClientConfigMembershipMaxLength)
				node := strings.ToLower(config.NodeID)
				if accounts[config.NodeAccountID] || nodes[node] {
					b.problems = append(b.problems, fmt.Errorf("configs name the Node account %q or the Node %q twice",
						config.NodeAccountID, node))
				}
				accounts[config.NodeAccountID], nodes[node] = true, true
			}
		}
	})
	registerBounds("nodeMirrorPassBefore", func(r api.Request, b *bounds) {
		if p := r.NodeMirrorPassBefore; p != nil {
			if p.Deadline < api.NodeMirrorPassBeforeDeadlineMinimum {
				b.problems = append(b.problems, fmt.Errorf("deadline %v is below %d", p.Deadline, api.NodeMirrorPassBeforeDeadlineMinimum))
			}
			b.optionalText("nodeAccountID", p.NodeAccountID, api.NodeMirrorPassBeforeNodeAccountIDMinLength,
				api.NodeMirrorPassBeforeNodeAccountIDMaxLength)
		}
	})
	registerBounds("nodeMirrorPasses", func(r api.Request, b *bounds) {
		if p := r.NodeMirrorPasses; p != nil {
			b.optionalText("nodeAccountID", p.NodeAccountID, api.NodeMirrorPassesNodeAccountIDMinLength,
				api.NodeMirrorPassesNodeAccountIDMaxLength)
		}
	})
}
