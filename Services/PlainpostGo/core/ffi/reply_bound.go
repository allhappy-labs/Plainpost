package ffi

import (
	"bytes"
	"fmt"
	"strconv"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// DefaultMaxReplyBytes is the reply bound without Config.maxReplyBytes, and its most: 256 MiB (core-api-v1,
// reply_too_large). A response over it is answered as reply_too_large instead, by pp_core_call and in a
// submit's CallResult: an iPhone's core once built a 501 MB MessagesQuery reply (every body of an account), and the
// cgo copy of it to the host failed its malloc, which aborts the process (runtime.throw, not a recoverable panic).
const DefaultMaxReplyBytes = api.ConfigMaxReplyBytesMaximum

// maxReplyBytes is this core's reply bound (validateConfig keeps Config.maxReplyBytes in range).
func (c *core) maxReplyBytes() int {
	if v := c.config.MaxReplyBytes; v != nil {
		return int(*v)
	}
	return DefaultMaxReplyBytes
}

// requestKindName names request for a message: its kind, or "the request" when no spec reads it.
func requestKindName(request api.Request) string {
	if kind := submitKind(request); kind != "" {
		return kind
	}
	if kind := readKind(request); kind != "" {
		return kind
	}
	return "the request"
}

// AllocationFailedReply is what pp_core_call answers when the host's malloc refused the copy of a size-byte reply:
// reply_too_large too, so the caller fails the call as it fails one over the bound.
func AllocationFailedReply(size int) []byte {
	return failure(api.CoreErrorCodeReplyTooLarge, fmt.Sprintf("the %d-byte reply couldn't be copied to the host (malloc failed)", size))
}

// AllocationFailedEvent is what the C archive delivers when the host's malloc refused the copy of event: for a
// CallResult (callResultEventBody's bytes), the same seq and callID answered with AllocationFailedReply, so the
// submitter isn't left waiting; nil for any other event, which the archive then drops.
func AllocationFailedEvent(event []byte) []byte {
	rest, ok := bytes.CutPrefix(event, []byte(`{"seq":`))
	if !ok {
		return nil
	}
	seq, rest, ok := leadingInt(rest)
	if !ok {
		return nil
	}
	if rest, ok = bytes.CutPrefix(rest, []byte(`,"event":{"kind":"CallResult","callID":`)); !ok {
		return nil
	}
	callID, rest, ok := leadingInt(rest)
	if !ok || !bytes.HasPrefix(rest, []byte(`,"response":`)) {
		return nil
	}
	return callResultEventBody(seq, uint64(callID), AllocationFailedReply(len(event)))
}

// leadingInt is the decimal digits b starts with, and the rest.
func leadingInt(b []byte) (int64, []byte, bool) {
	n := 0
	for n < len(b) && n < 19 && b[n] >= '0' && b[n] <= '9' {
		n++
	}
	value, err := strconv.ParseInt(string(b[:n]), 10, 64)
	return value, b[n:], err == nil
}

// boundedReply is the encoded response to request, or reply_too_large in its place when it's over the bound; the
// refusal is logged (it means a caller reads without a limit). The bound holds before the reply is built
// (issue #7): a read's rows stop at it (store.WithReplyBudget, answered here as reply_too_large too), and the
// encoding stops writing at it (encodeBoundedResponse). It must not run under emitMu (log emits).
func (c *core) boundedReply(request api.Request, response api.ResponseEnvelope, traceID string) []byte {
	limit := c.maxReplyBytes()
	body, ok := encodeBoundedResponse(response, limit)
	if ok && (response.Error == nil || response.Error.Code != api.CoreErrorCodeReplyTooLarge) {
		return body
	}
	message := fmt.Sprintf("%s's reply is over the %d-byte reply bound: ask for less (a limit, bodies false, a page)",
		requestKindName(request), limit)
	c.log(api.LogEventLevelError, "reply_too_large: "+message, traceID)
	return failure(api.CoreErrorCodeReplyTooLarge, message)
}
