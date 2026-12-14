package clientapi

import (
	"github.com/allhappy-labs/plainpost/services/core/calendar/assembly"
	"github.com/allhappy-labs/plainpost/services/core/calendar/delivery"
	"github.com/allhappy-labs/plainpost/services/core/calendar/setup"
)

// The Node's calendar tests name the engine pieces P7-x2 moved into the core by
// their clientapi names, so their bodies and assertions stay as they were.
var (
	newCalendarProjector      = assembly.NewProjector
	prepareCalendarReply      = delivery.PrepareReply
	prepareCalendarUpdate     = delivery.PrepareUpdate
	inspectCalendarResponse   = delivery.InspectResponse
	reconcileCalendarResponse = delivery.ReconcileResponse
)

type calendarStoredCredential = setup.StoredCredential
