package ffi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
)

// DebugCalendarWireCheck (debugHooks only; call or submit, either role; P7-b1, plan decision 3): decodes wire as the
// node-calendar-v1 fixture family through core/calendar/wire, the codec the Node and the core share, and answers
// whether it is accepted and the canonical encoding's SHA-256. The Swift reader of node-calendar-v1
// (CoreNodeCalendarWireVectorTests) runs every shared vector through it, so the contract's parity owner compares the
// Go reader's report with the bridge's, both from wire.CheckFamily. A family without a codec is invalid_request, not
// a refusal: a refusal is a vector's answer, an unknown family is the reader's mistake.
func answerDebugCalendarWireCheck(_ *core, _ context.Context, request api.Request, _ bool) api.ResponseEnvelope {
	check := request.DebugCalendarWireCheck
	canonical, err := wire.CheckFamily(check.Family, []byte(check.Wire))
	if errors.Is(err, wire.ErrUnknownFamily) {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "DebugCalendarWireCheck: family "+check.Family+" has no codec")
	}
	result := &api.DebugCalendarWireCheckResult{Accepted: err == nil}
	if err == nil {
		sum := sha256.Sum256(canonical)
		digest := hex.EncodeToString(sum[:])
		result.CanonicalDigest = &digest
	}
	return okResponse(api.Result{DebugCalendarWireCheckResult: result})
}

func init() {
	registerCalendarUnrouted(api.DebugCalendarWireCheckKind, answerDebugCalendarWireCheck)
}
