package notification

import (
	"context"
	"log/slog"

	"github.com/allhappy-labs/plainpost/services/core/policy/notifyfilter"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

// recipientFilters reads each recipient's own filter at most once per
// publication. Anything that goes wrong reading one alerts: a missed alert is
// worse than an extra one, and without the Node's filter the phone still sorts
// what arrives.
type recipientFilters struct {
	source  DeviceFilterSource
	account identity.AccountID
	records map[identity.DeviceID]*notifyfilter.Record
}

func (producer *Producer) recipientFilters(account identity.AccountID) *recipientFilters {
	return &recipientFilters{source: producer.filters, account: account, records: map[identity.DeviceID]*notifyfilter.Record{}}
}

// filterFacts are the facts the recipient's notification extension would sort
// this content by: exactly what the sealed push carries, after the mailbox
// policy and hint fitting. Nil for anything but new mail, which is never
// filtered.
func filterFacts(content Content) *notifyfilter.Facts {
	if content.Kind != protocolnotification.KindNewMail {
		return nil
	}
	return &notifyfilter.Facts{
		AccountAddress:  content.Hints.AccountAddress,
		FromAddress:     content.Hints.FromAddress,
		Subject:         content.Subject,
		Preview:         content.Preview,
		ListUnsubscribe: content.Hints.ListUnsubscribe,
	}
}

func (filters *recipientFilters) shouldAlert(ctx context.Context, device identity.DeviceID, facts *notifyfilter.Facts) bool {
	if filters == nil || filters.source == nil || facts == nil {
		return true
	}
	record, read := filters.records[device]
	if !read {
		record = filters.read(ctx, device)
		filters.records[device] = record
	}
	return notifyfilter.ShouldAlert(*facts, record)
}

func (filters *recipientFilters) read(ctx context.Context, device identity.DeviceID) *notifyfilter.Record {
	payload, found, err := filters.source.NotificationFilterRecord(ctx, filters.account, device)
	if err != nil {
		slog.Warn("notification filter unreadable; alerting", "recipient", device.String(), "error", err)
		return nil
	}
	if !found {
		return nil
	}
	record, err := notifyfilter.Decode(payload)
	if err != nil {
		slog.Warn("notification filter invalid; alerting", "recipient", device.String(), "error", err)
		return nil
	}
	return &record
}
