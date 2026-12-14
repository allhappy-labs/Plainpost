package clientapi

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// MailDeltasCalendarCapability is the /v1/capabilities feature a Node lists
// when POST /v1/mail/deltas honors calendarFlags: each upsert whose message
// has a calendar part carries hasCalendarPart. A client that doesn't ask never
// sees the member, so an older app's strict reader is never sent it.
const MailDeltasCalendarCapability = "mail_deltas_calendar.v1"

// calendarMailReader names which of an account's messages have a calendar
// part: a text/calendar leaf, inline or attached, outside an inline forward
// (core/provider's classifier, the one the device's sync and the Node's
// invitation reads use), as the Node recorded it at ingest or discovery.
// *postgres.Repository implements it.
type calendarMailReader interface {
	MessagesWithCalendarParts(context.Context, identity.AccountID, []mail.MessageID) (map[mail.MessageID]bool, error)
}

// markCalendarParts sets HasCalendarPart on each upsert whose message has a
// calendar part, in one read for the page.
func (service *Service) markCalendarParts(ctx context.Context, account identity.AccountID, changes []Change) error {
	ids := make([]mail.MessageID, 0, len(changes))
	for _, change := range changes {
		if change.Kind == "upsert" && change.MessageID != nil {
			ids = append(ids, mail.MessageID(*change.MessageID))
		}
	}
	if len(ids) == 0 {
		return nil
	}
	calendar, err := service.calendarMail.MessagesWithCalendarParts(ctx, account, ids)
	if err != nil {
		return err
	}
	for index, change := range changes {
		if change.Kind == "upsert" && change.MessageID != nil && calendar[mail.MessageID(*change.MessageID)] {
			changes[index].HasCalendarPart = true
		}
	}
	return nil
}
