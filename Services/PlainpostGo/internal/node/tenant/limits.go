package tenant

// Limits is a hosted tenant's own limits (node-admin.tenant-limits.v1): what
// Central derived from the plan of the tenant's billing subject, which Sync
// Control passes on. The Node never learns the plan's name. A zero field is
// absent, and the cell's configured value applies to it; a tenant with no
// document at all has every field absent. The cell's value stays the ceiling:
// a tenant's own value can only lower it (Cap).
type Limits struct {
	// Mailboxes is the most provider accounts the tenant may configure
	// (PLAINPOST_NODE_MAILBOXES_PER_TENANT).
	Mailboxes int
	// ScheduledSendsPerDay is the most scheduled sends the tenant's accounts
	// create in a rolling day, and its mailed calendar invitations
	// (PLAINPOST_NODE_SCHEDULED_SENDS_PER_DAY).
	ScheduledSendsPerDay int
	// RecipientsPerMessage caps To, CC and BCC of one message
	// (PLAINPOST_NODE_RECIPIENTS_PER_MESSAGE).
	RecipientsPerMessage int
	// DailyDownloadMB caps, over all of the tenant's mail accounts and a
	// rolling 24 hours, the IMAP megabytes after which a first sync pauses
	// (PLAINPOST_NODE_TENANT_DAILY_DOWNLOAD_BUDGET_MB).
	DailyDownloadMB int
}

// The bounds of each field, the cell configuration's own.
const (
	MaxLimitMailboxes            = 200
	MaxLimitScheduledSendsPerDay = 100000
	MaxLimitRecipientsPerMessage = 256
	MinLimitDailyDownloadMB      = 100
	MaxLimitDailyDownloadMB      = 1_000_000
)

// Valid reports every field absent or within its bounds.
func (l Limits) Valid() bool {
	return within(l.Mailboxes, 1, MaxLimitMailboxes) && within(l.ScheduledSendsPerDay, 1, MaxLimitScheduledSendsPerDay) &&
		within(l.RecipientsPerMessage, 1, MaxLimitRecipientsPerMessage) && within(l.DailyDownloadMB, MinLimitDailyDownloadMB, MaxLimitDailyDownloadMB)
}

func within(value, low, high int) bool { return value == 0 || (value >= low && value <= high) }

// Above reports a field l sets above the same field of ceiling, where
// ceiling sets one: a tenant may not be given more than its cell allows.
func (l Limits) Above(ceiling Limits) bool {
	return above(l.Mailboxes, ceiling.Mailboxes) || above(l.ScheduledSendsPerDay, ceiling.ScheduledSendsPerDay) ||
		above(l.RecipientsPerMessage, ceiling.RecipientsPerMessage) || above(l.DailyDownloadMB, ceiling.DailyDownloadMB)
}

func above(own, ceiling int) bool { return own > 0 && ceiling > 0 && own > ceiling }

// Over is l in force under the cell's limits: each field is Cap of l's and
// the cell's.
func (l Limits) Over(cell Limits) Limits {
	return Limits{
		Mailboxes:            Cap(l.Mailboxes, cell.Mailboxes),
		ScheduledSendsPerDay: Cap(l.ScheduledSendsPerDay, cell.ScheduledSendsPerDay),
		RecipientsPerMessage: Cap(l.RecipientsPerMessage, cell.RecipientsPerMessage),
		DailyDownloadMB:      Cap(l.DailyDownloadMB, cell.DailyDownloadMB),
	}
}

// Cap is the cap in force for one limit: the cell's when the tenant sets
// none, the tenant's when the cell sets none (zero, off), and otherwise the
// lower. A tenant's value never lifts a cell's cap, so a cell lowered after
// a document was stored still holds.
func Cap(own, cell int) int {
	switch {
	case own <= 0:
		return max(cell, 0)
	case cell <= 0:
		return own
	}
	return min(own, cell)
}
