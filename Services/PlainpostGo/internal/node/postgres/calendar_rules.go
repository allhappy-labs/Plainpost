package postgres

import "github.com/allhappy-labs/plainpost/services/core/calendar/storerules"

// The calendar store rules this repository shares with the device's core-calendar.sqlite (core/calendar/storerules;
// phase 7 plan, decision 7). core/calendar/storetest runs both adapters against the same cases.
var (
	calendarConnectionValid      = storerules.ConnectionValid
	calendarOwnerValid           = storerules.OwnerValid
	calendarStepValid            = storerules.StepValid
	calendarSentCopyValid        = storerules.SentCopyValid
	calendarReceiptTransition    = storerules.ReceiptTransition
	calendarFrozenValid          = storerules.FrozenValid
	calendarIntentDigest         = storerules.IntentDigest
	calendarOperationSourceValid = storerules.OperationSourceValid
	invitationBytes              = storerules.EncodeInvitation
	invitationValue              = storerules.DecodeInvitation
	calendarResourceIdentities   = storerules.ResourceIdentities
	rawResourceUIDs              = storerules.RawUIDs
	calendarOccurrenceNativeID   = storerules.OccurrenceNativeID
)

const maxRawUIDs = storerules.MaxRawUIDs
