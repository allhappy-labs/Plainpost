package clientapi

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/assembly"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

// wireCalendarEdits wires the edit and create services (assembly.WireCommands)
// over the runtime's current worker and response service. Refreshes read the
// runtime's coordinator, and responses its response service, at call time.
func wireCalendarEdits(runtime *CalendarRuntime, factory calendar.ProviderFactory) {
	commands := assembly.WireCommands(runtime.Store, factory, runtime.Worker, runtime.Responses, assembly.Live{
		Coordinator: func() assembly.WindowReader { return runtime.Coordinator },
		Responses:   func() *calendar.ResponseService { return runtime.Responses },
	})
	runtime.meet.Providers = factory
	runtime.creator = commands.Creator
	runtime.Command = func(ctx context.Context, p sessionauth.Principal, q calendar.Command) (calendar.Receipt, error) {
		return commands.Submit(ctx, p.AccountID, p.TrustEpoch.Uint64(), q)
	}
}
