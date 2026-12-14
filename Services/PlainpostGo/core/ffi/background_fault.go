package ffi

import (
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
)

// backgroundFault is the core's safego.Fault (FFI-1, ENG-5): a panic contained below the exports, on a goroutine the
// core started (an IDLE watch, the mail journal, a wake loop, the Node client's loops, a CalDAV refresh), reaches the
// host as a CoreFault carrying the panicking goroutine's stack, as an export's panic does. Open puts it on the core's
// context (safego.WithFault), so the work started from it reports here; the engines without that context get it in
// their wiring.
func (c *core) backgroundFault(panicErr *safego.PanicError) {
	c.emit(api.CoreEvent{CoreFault: &api.CoreFault{Site: panicErr.Site, Message: fmt.Sprint(panicErr.Value), Stack: string(panicErr.Stack)}})
}
