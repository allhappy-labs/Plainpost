package ffi

import (
	"github.com/allhappy-labs/plainpost/services/core/api"
	wire "github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"
)

// The calendar requests' schema bounds (P7-a1). A wire field's bound is node-calendar-v1's generated constant (the
// plan: core-api's calendarWire* copies equal node-calendar-v1's, core/api/calendar_shapes_test.go); the core's own
// members use core-api's. TestStoreRequestBounds walks every kind registered here.

func calendarAccountBounds(b *bounds, name, id string) {
	b.text(name, id, api.CalendarAccessAccountIDMinLength, api.CalendarAccessAccountIDMaxLength)
}

func calendarAccountsBounds(b *bounds, ids []string) {
	b.items("accountIDs", len(ids), api.CalendarConnectionsAccountIDsMinItems, api.CalendarConnectionsAccountIDsMaxItems)
	for _, id := range ids {
		calendarAccountBounds(b, "accountIDs[]", id)
	}
}

func calendarIdentifier(b *bounds, name, value string) {
	b.text(name, value, wire.IdentifierMinLength, wire.IdentifierMaxLength)
}

func calendarOptionalIdentifier(b *bounds, name string, value *string) {
	if value != nil {
		calendarIdentifier(b, name, *value)
	}
}

func calendarIdentifiers(b *bounds, name string, values []string, maxItems int) {
	b.items(name, len(values), 0, maxItems)
	for _, v := range values {
		calendarIdentifier(b, name+"[]", v)
	}
}

func calendarCounter(b *bounds, name string, value int64) {
	b.number(name, value, 0, wire.CounterMaximum)
}

func calendarWindowBounds(b *bounds, name string, w *api.CalendarWireWindow) {
	if w != nil {
		b.text(name+".timezone", w.Timezone, wire.TimezoneMinLength, wire.TimezoneMaxLength)
	}
}

func calendarCollectionBounds(b *bounds, name string, c *api.CalendarWireCollection) {
	if c == nil {
		return
	}
	calendarIdentifier(b, name+".id", c.ID)
	b.atMost(name+".name", c.Name, wire.NativeCollectionNameMaxLength)
	b.atMost(name+".color", c.Color, wire.NativeCollectionColorMaxLength)
	b.atMost(name+".timezone", c.Timezone, wire.TimezoneMaxLength)
}

func calendarCalDAVBounds(b *bounds, name string, c *api.CalendarWireCalDAVConfiguration) {
	if c == nil {
		return
	}
	b.atMost(name+".endpoint", c.Endpoint, wire.CaldavConfigurationEndpointMaxLength)
	b.atMost(name+".username", c.Username, wire.CaldavConfigurationUsernameMaxLength)
	b.atMost(name+".password", c.Password, wire.CaldavConfigurationPasswordMaxLength)
	b.items(name+".approvedRedirectOrigins", len(c.ApprovedRedirectOrigins), 0, wire.CaldavConfigurationApprovedRedirectOriginsMaxItems)
	for _, origin := range c.ApprovedRedirectOrigins {
		b.atMost(name+".approvedRedirectOrigins[]", origin, wire.CaldavConfigurationApprovedRedirectOriginsItemMaxLength)
	}
}

func calendarCommandBounds(b *bounds, name string, c api.CalendarWireCommand) {
	calendarIdentifier(b, name+".operationID", c.OperationID)
	calendarIdentifier(b, name+".connectionID", c.ConnectionID)
	calendarCounter(b, name+".generation", c.Generation)
	b.atMost(name+".eventID", c.EventID, wire.CommandEventIDMaxLength)
	b.atMost(name+".invitationID", c.InvitationID, wire.CommandInvitationIDMaxLength)
	b.atMost(name+".revision", c.Revision, wire.CommandRevisionMaxLength)
	calendarOptionalIdentifier(b, name+".targetCalendarID", c.TargetCalendarID)
	if e := c.Edit; e != nil {
		b.atMost(name+".edit.title", e.Title, wire.EditTitleMaxLength)
		b.atMost(name+".edit.location", e.Location, wire.EditLocationMaxLength)
		b.atMost(name+".edit.notes", e.Notes, wire.EditNotesMaxLength)
		for _, t := range []struct {
			name string
			time api.CalendarWireEditTime
		}{{".edit.start", e.Start}, {".edit.end", e.End}} {
			b.atMost(name+t.name+".value", t.time.Value, wire.CalendarTimeValueMaxLength)
			b.atMost(name+t.name+".timezone", t.time.Timezone, wire.TimezoneMaxLength)
		}
	}
	if cr := c.Create; cr != nil {
		calendarIdentifier(b, name+".create.calendarID", cr.CalendarID)
		b.text(name+".create.title", cr.Title, wire.CreateTitleMinLength, wire.CreateTitleMaxLength)
		b.atMost(name+".create.location", cr.Location, wire.CreateLocationMaxLength)
		b.atMost(name+".create.notes", cr.Notes, wire.CreateNotesMaxLength)
		for _, t := range []struct {
			name string
			time api.CalendarWireTime
		}{{".create.start", cr.Start}, {".create.end", cr.End}} {
			b.text(name+t.name+".value", t.time.Value, wire.CalendarTimeValueMinLength, wire.CalendarTimeValueMaxLength)
			b.text(name+t.name+".timezone", t.time.Timezone, wire.TimezoneMinLength, wire.TimezoneMaxLength)
		}
		b.items(name+".create.guests", len(cr.Guests), 0, wire.CreateGuestsMaxItems)
		for _, guest := range cr.Guests {
			b.text(name+".create.guests[]", guest, wire.CreateGuestsItemMinLength, wire.CreateGuestsItemMaxLength)
		}
	}
}

func init() {
	registerBounds("calendarAccess", func(r api.Request, b *bounds) {
		if a := r.CalendarAccess; a != nil {
			calendarAccountBounds(b, "accountID", a.AccountID)
		}
	})
	registerBounds("calendarConnections", func(r api.Request, b *bounds) {
		if c := r.CalendarConnections; c != nil {
			calendarAccountsBounds(b, c.AccountIDs)
		}
	})
	registerBounds("calendarWindow", func(r api.Request, b *bounds) {
		w := r.CalendarWindow
		if w == nil {
			return
		}
		calendarAccountsBounds(b, w.AccountIDs)
		calendarWindowBounds(b, "window", &w.Window)
		b.items("hidden", len(w.Hidden), 0, api.CalendarWindowHiddenMaxItems)
		for _, ref := range w.Hidden {
			b.text("hidden[].accountID", ref.AccountID, api.CalendarRefAccountIDMinLength, api.CalendarRefAccountIDMaxLength)
			calendarIdentifier(b, "hidden[].calendarID", ref.CalendarID)
		}
	})
	registerBounds("calendarEvent", func(r api.Request, b *bounds) {
		if e := r.CalendarEvent; e != nil {
			calendarAccountBounds(b, "accountID", e.AccountID)
			calendarIdentifier(b, "eventID", e.EventID)
		}
	})
	registerBounds("calendarInvitations", func(r api.Request, b *bounds) {
		if i := r.CalendarInvitations; i != nil {
			calendarAccountBounds(b, "accountID", i.AccountID)
			calendarIdentifiers(b, "messageIDs", i.MessageIDs, wire.InvitationReadRequestMessageIDsMaxItems)
		}
	})
	registerBounds("calendarIngest", func(r api.Request, b *bounds) {
		if i := r.CalendarIngest; i != nil {
			calendarAccountBounds(b, "accountID", i.AccountID)
			b.items("messageIDs", len(i.MessageIDs), api.CalendarIngestMessageIDsMinItems, api.CalendarIngestMessageIDsMaxItems)
			for _, id := range i.MessageIDs {
				calendarIdentifier(b, "messageIDs[]", id)
			}
		}
	})
	registerBounds("calendarReceipts", func(r api.Request, b *bounds) {
		if rc := r.CalendarReceipts; rc != nil {
			calendarAccountBounds(b, "accountID", rc.AccountID)
			calendarIdentifiers(b, "operationIDs", rc.OperationIDs, wire.OperationReadRequestOperationIDsMaxItems)
		}
	})
	registerBounds("validateCalendarDraft", func(r api.Request, b *bounds) {
		v := r.ValidateCalendarDraft
		if v == nil {
			return
		}
		d := v.Draft
		b.atMost("draft.title", d.Title, api.CalendarDraftTitleMaxLength)
		b.items("draft.guests", len(d.Guests), 0, api.CalendarDraftGuestsMaxItems)
		for _, guest := range d.Guests {
			b.atMost("draft.guests[]", guest, api.CalendarDraftGuestsItemMaxLength)
		}
		b.atMost("draft.location", d.Location, api.CalendarDraftLocationMaxLength)
		b.atMost("draft.notes", d.Notes, api.CalendarDraftNotesMaxLength)
		b.number("draft.startInstant", d.StartInstant, api.CalendarDraftStartInstantMinimum, api.CalendarDraftStartInstantMaximum)
		b.number("draft.endInstant", d.EndInstant, api.CalendarDraftEndInstantMinimum, api.CalendarDraftEndInstantMaximum)
		b.atMost("draft.timeZone", d.TimeZone, api.CalendarDraftTimeZoneMaxLength)
		b.atMost("draft.calendarID", d.CalendarID, api.CalendarDraftCalendarIDMaxLength)
		calendarCollectionBounds(b, "draft.calendar", d.Calendar)
		b.optionalText("draft.zoomLink", d.ZoomLink, 0, api.CalendarDraftZoomLinkMaxLength)
		b.number("now", v.Now, api.ValidateCalendarDraftNowMinimum, api.ValidateCalendarDraftNowMaximum)
	})
	registerBounds("resolveCalendarTimes", func(r api.Request, b *bounds) {
		v := r.ResolveCalendarTimes
		if v == nil {
			return
		}
		b.text("viewTimeZone", v.ViewTimeZone, api.ResolveCalendarTimesViewTimeZoneMinLength, api.ResolveCalendarTimesViewTimeZoneMaxLength)
		b.items("spans", len(v.Spans), 0, api.ResolveCalendarTimesSpansMaxItems)
		for _, span := range v.Spans {
			for _, t := range []api.CalendarTimeValue{span.Start, span.End} {
				b.atMost("spans[].value", t.Value, api.CalendarTimeValueValueMaxLength)
				b.atMost("spans[].timezone", t.Timezone, api.CalendarTimeValueTimezoneMaxLength)
			}
		}
	})
	registerBounds("calendarCapabilities", func(r api.Request, b *bounds) {
		if c := r.CalendarCapabilities; c != nil {
			if c.AccountID != nil {
				calendarAccountBounds(b, "accountID", *c.AccountID)
			}
			b.optionalText("nodeAccountID", c.NodeAccountID, api.CalendarCapabilitiesNodeAccountIDMinLength, api.CalendarCapabilitiesNodeAccountIDMaxLength)
		}
	})
	registerBounds("calendarRefresh", func(r api.Request, b *bounds) {
		if rf := r.CalendarRefresh; rf != nil {
			calendarAccountsBounds(b, rf.AccountIDs)
			calendarWindowBounds(b, "window", rf.Window)
		}
	})
	registerBounds("calendarConfigure", func(r api.Request, b *bounds) {
		c := r.CalendarConfigure
		if c == nil {
			return
		}
		calendarAccountBounds(b, "accountID", c.AccountID)
		switch command := c.Command; {
		case command.CalendarConfigureNode != nil:
			n := command.CalendarConfigureNode.Command
			calendarIdentifier(b, "command.command.operationID", n.OperationID)
			calendarOptionalIdentifier(b, "command.command.connectionID", n.ConnectionID)
			calendarCounter(b, "command.command.expectedGeneration", n.ExpectedGeneration)
			if g := n.Configuration.Google; g != nil {
				b.atMost("command.command.configuration.google.authorizationCode", g.AuthorizationCode, wire.GoogleConfigurationAuthorizationCodeMaxLength)
				b.atMost("command.command.configuration.google.codeVerifier", g.CodeVerifier, wire.GoogleConfigurationCodeVerifierMaxLength)
				b.atMost("command.command.configuration.google.clientID", g.ClientID, wire.GoogleConfigurationClientIDMaxLength)
				b.atMost("command.command.configuration.google.redirectURI", g.RedirectURI, wire.GoogleConfigurationRedirectURIMaxLength)
			}
			calendarCalDAVBounds(b, "command.command.configuration.caldav", n.Configuration.Caldav)
			b.optionalText("command.command.sendingMailboxID", n.SendingMailboxID, 0, wire.ConnectionCommandSendingMailboxIDMaxLength)
			b.optionalText("command.command.attendeeAddress", n.AttendeeAddress, 0, wire.ConnectionCommandAttendeeAddressMaxLength)
		case command.CalendarConfigureCalDAV != nil:
			d := command.CalendarConfigureCalDAV
			calendarIdentifier(b, "command.operationID", d.OperationID)
			calendarOptionalIdentifier(b, "command.connectionID", d.ConnectionID)
			calendarCounter(b, "command.expectedGeneration", d.ExpectedGeneration)
			calendarCalDAVBounds(b, "command.caldav", &d.Caldav)
		case command.CalendarConfigureGoogle != nil:
			g := command.CalendarConfigureGoogle
			calendarIdentifier(b, "command.operationID", g.OperationID)
			calendarOptionalIdentifier(b, "command.connectionID", g.ConnectionID)
			calendarCounter(b, "command.expectedGeneration", g.ExpectedGeneration)
		case command.CalendarConfigureGoogleGrant != nil:
			g := command.CalendarConfigureGoogleGrant
			calendarIdentifier(b, "command.operationID", g.OperationID)
			calendarOptionalIdentifier(b, "command.connectionID", g.ConnectionID)
			calendarCounter(b, "command.expectedGeneration", g.ExpectedGeneration)
			a := g.Authorization
			b.text("command.authorization.authorizationCode", a.AuthorizationCode, api.CalendarGoogleAuthorizationAuthorizationCodeMinLength, api.CalendarGoogleAuthorizationAuthorizationCodeMaxLength)
			b.text("command.authorization.codeVerifier", a.CodeVerifier, api.CalendarGoogleAuthorizationCodeVerifierMinLength, api.CalendarGoogleAuthorizationCodeVerifierMaxLength)
			b.text("command.authorization.redirectURI", a.RedirectURI, api.CalendarGoogleAuthorizationRedirectURIMinLength, api.CalendarGoogleAuthorizationRedirectURIMaxLength)
		}
	})
	registerBounds("calendarDisconnect", func(r api.Request, b *bounds) {
		if d := r.CalendarDisconnect; d != nil {
			calendarAccountBounds(b, "accountID", d.AccountID)
			calendarIdentifier(b, "operationID", d.OperationID)
			calendarIdentifier(b, "connectionID", d.ConnectionID)
			calendarCounter(b, "expectedGeneration", d.ExpectedGeneration)
		}
	})
	registerBounds("calendarCommand", func(r api.Request, b *bounds) {
		if c := r.CalendarCommand; c != nil {
			calendarAccountBounds(b, "accountID", c.AccountID)
			calendarCommandBounds(b, "command", c.Command)
		}
	})
	registerBounds("calendarFollowOperation", func(r api.Request, b *bounds) {
		if f := r.CalendarFollowOperation; f != nil {
			calendarAccountBounds(b, "accountID", f.AccountID)
			calendarIdentifier(b, "operationID", f.OperationID)
			calendarCommandBounds(b, "command", f.Command)
		}
	})
	registerBounds("debugSeedCalendar", func(r api.Request, b *bounds) {
		s := r.DebugSeedCalendar
		if s == nil {
			return
		}
		b.items("accounts", len(s.Accounts), api.DebugSeedCalendarAccountsMinItems, api.DebugSeedCalendarAccountsMaxItems)
		for _, account := range s.Accounts {
			b.text("accounts[].accountID", account.AccountID, api.DebugSeedCalendarAccountAccountIDMinLength, api.DebugSeedCalendarAccountAccountIDMaxLength)
		}
		b.number("now", s.Now, api.DebugSeedCalendarNowMinimum, api.DebugSeedCalendarNowMaximum)
		b.optionalText("timeZone", s.TimeZone, api.DebugSeedCalendarTimeZoneMinLength, api.DebugSeedCalendarTimeZoneMaxLength)
		b.optionalNumber("fetchRetryMs", s.FetchRetryMs, api.DebugSeedCalendarFetchRetryMsMinimum, api.DebugSeedCalendarFetchRetryMsMaximum)
	})
	registerBounds("debugCalendarWireCheck", func(r api.Request, b *bounds) {
		if w := r.DebugCalendarWireCheck; w != nil {
			b.text("family", w.Family, api.DebugCalendarWireCheckFamilyMinLength, api.DebugCalendarWireCheckFamilyMaxLength)
			b.atMost("wire", w.Wire, api.DebugCalendarWireCheckWireMaxLength)
		}
	})
}
