package clientapi

// SetSendingLimits applies the tenant's caps to new events and calendar mail. Call it
// before ConfigureCalendarDelivery.
func (r *CalendarRuntime) SetSendingLimits(limits SendingLimits) {
	r.sendingLimits = limits
	if r.creator != nil {
		r.creator.GuestLimit = limits.RecipientsPerMessage
	}
	if r.Responses != nil {
		r.Responses.DailyInvitationLimit = limits.ScheduledSendsPerDay
	}
}
