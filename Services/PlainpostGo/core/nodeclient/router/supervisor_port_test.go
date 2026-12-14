package router_test

import (
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/reach"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
)

// The supervisor drives the router through reach.Router (P6-fb's port).
var _ reach.Router = (*router.Router)(nil)
