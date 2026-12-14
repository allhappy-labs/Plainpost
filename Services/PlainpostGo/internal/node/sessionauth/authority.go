// Package sessionauth verifies the Node's signed session envelope. The
// envelope itself (the request model and transcript) is protocol/nodesession.
package sessionauth

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
)

// Candidate is a structurally valid request. It preserves the exact
// signature transcript so CurrentAuthority can verify it under the current
// client record before sequence consumption.
type Candidate struct {
	Signed     nodesession.SignedRequestV1
	Transcript []byte
	Body       []byte
}

// CurrentAuthority is deliberately a small seam owned by sessionauth. The
// Node's trust head (accounttrust.Authorizer) implements it.
type CurrentAuthority interface {
	Authorize(context.Context, Candidate) (Principal, error)
}
