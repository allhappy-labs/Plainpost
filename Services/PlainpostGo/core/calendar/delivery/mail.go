// Package delivery is calendar mail: the RFC 6047 iTIP entities a response,
// an organizer update or a new event's invitation sends, the checks that a
// provider copy still answers an invitation or proves a frozen write, and the
// submission adapter that hands frozen MIME to a mailbox's provider session.
// The host supplies the session lane and its authority fence.
package delivery

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/admission"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/core/limit"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Mail submits frozen calendar MIME through the currently
// mapped mailbox provider session. It never opens credentials or SMTP itself.
type Mail struct {
	// Fence rechecks mapped mailbox authority inside the provider lane.
	Fence func(context.Context, identity.AccountID, identity.LogicalMailboxID, string) error
	// WithSession resolves the current mailbox owner and holds its mutation lane.
	WithSession func(context.Context, identity.AccountID, identity.LogicalMailboxID, func(provider.ProviderSession) error) error
	// RecipientLimit is the tenant's cap on one message's recipients, read at
	// each submit; nil or zero is off.
	RecipientLimit limit.Cap
}

func (d Mail) Submit(ctx context.Context, a identity.AccountID, box identity.LogicalMailboxID, submission calendar.MailSubmission) (provider.OperationOutcome, error) {
	if d.WithSession == nil || a.IsZero() || box == (identity.LogicalMailboxID{}) {
		return provider.OperationOutcome{}, &calendar.NotDispatchedError{Err: calendar.ErrSchedulingUnavailable}
	}
	if recipients := d.RecipientLimit.At(ctx); recipients > 0 && len(submission.To) > recipients {
		return provider.OperationOutcome{}, &calendar.NotDispatchedError{Err: calendar.ErrRecipientLimit}
	}
	var result provider.OperationOutcome
	applied := false
	err := d.WithSession(ctx, a, box, func(session provider.ProviderSession) error {
		// Lane acquisition may block; authority is rechecked immediately before Apply.
		if e := calendar.CheckDispatchFence(ctx); e != nil {
			return e
		}
		if d.Fence != nil {
			if e := d.Fence(ctx, a, box, submission.From); e != nil {
				return &calendar.NotDispatchedError{Err: e}
			}
		}
		operation := provider.Operation{
			ID: submission.ID, Kind: provider.OperationSubmit,
			Submit: &provider.SubmitOperation{
				EnvelopeFrom: submission.From, Recipients: submission.To,
				Message: submission.MIME, MessageID: submission.MessageID,
			},
		}
		applied = true
		var e error
		result, e = session.Apply(ctx, operation)
		return e
	})
	if err != nil && !applied {
		var typed *calendar.NotDispatchedError
		if !errors.As(err, &typed) {
			err = &calendar.NotDispatchedError{Err: err}
		}
	}
	return result, err
}

// calendarMIME builds one RFC 6047 text/calendar entity. The Message-ID header
// is prepended once by the durable admission, before the bytes are frozen.
func calendarMIME(method, from string, to []string, subject string, body []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "Date: %s\r\nFrom: <%s>\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/calendar; charset=utf-8; method=%s\r\n", time.Now().UTC().Format(time.RFC1123Z), from, foldedAddressList(to), subject, method)
	ascii := true
	for _, c := range body {
		ascii = ascii && c < 0x80
	}
	if ascii {
		b.WriteString("Content-Transfer-Encoding: 7bit\r\n\r\n")
		b.Write(body)
		return b.Bytes()
	}
	b.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
	encoded := base64.StdEncoding.EncodeToString(body)
	for len(encoded) > 76 {
		b.WriteString(encoded[:76] + "\r\n")
		encoded = encoded[76:]
	}
	b.WriteString(encoded + "\r\n")
	return b.Bytes()
}

// foldedAddressList keeps every line of a To: header within RFC 5322's 78 octets.
func foldedAddressList(addresses []string) string {
	var b strings.Builder
	width := len("To: ")
	for i, address := range addresses {
		item := "<" + address + ">"
		if i < len(addresses)-1 {
			item += ","
		}
		if i > 0 {
			if width+1+len(item) > 78 {
				b.WriteString("\r\n")
				width = 0
			}
			b.WriteByte(' ')
			width++
		}
		b.WriteString(item)
		width += len(item)
	}
	return b.String()
}

// PrepareReply freezes the provider attendee-copy write and, for basic
// CalDAV, the iTIP REPLY containing only the responding attendee.
func PrepareReply(r calendar.Resource, v calendar.Invitation, response calendar.Participation) (calendar.Resource, calendar.MailSubmission, error) {
	if r.Kind == "google" {
		// Google's attendeesOmitted semantics update this participant only.
		r.Data, _ = json.Marshal(map[string]any{"attendeesOmitted": true, "attendees": []map[string]string{{"email": v.AttendeeAddress, "responseStatus": string(response)}}})
		return r, calendar.MailSubmission{}, nil
	}
	doc, e := ical.Decode(r.Data)
	if e != nil {
		return r, calendar.MailSubmission{}, e
	}
	// The REPLY names the invitation's own UID, RECURRENCE-ID and SEQUENCE when
	// it is newer than the copy; the copy keeps organizer-owned content.
	reply, e := ical.ReplyForInvitation(doc, v.RecurrenceID, v, response)
	if e != nil {
		return r, calendar.MailSubmission{}, e
	}
	if r.Data, e = ical.AttendeeOccurrenceCopy(doc, v.RecurrenceID, v.AttendeeAddress, response); e != nil {
		return r, calendar.MailSubmission{}, e
	}
	m := calendar.MailSubmission{From: v.AttendeeAddress, To: []string{v.Organizer}}
	m.MIME = calendarMIME("REPLY", m.From, m.To, "Invitation reply: "+string(response), reply)
	return r, m, nil
}

// PrepareUpdate freezes METHOD:REQUEST for a significant organizer
// update to the existing verified guests of the re-read provider resource.
// Components match by UID and original RECURRENCE-ID. An occurrence edit may
// add a first override, which must inherit its master's guests exactly.
func PrepareUpdate(old, next calendar.Resource) (calendar.MailSubmission, error) {
	before, e := ical.ParseInvitations(old.Data)
	if e != nil {
		return calendar.MailSubmission{}, e
	}
	after, e := ical.ParseInvitations(next.Data)
	if e != nil {
		return calendar.MailSubmission{}, calendar.ErrConflict
	}
	key := func(v calendar.Invitation) string { return v.UID + "\x00" + v.RecurrenceID }
	previous := map[string]calendar.Invitation{}
	for _, b := range before {
		if _, duplicate := previous[key(b)]; duplicate {
			return calendar.MailSubmission{}, calendar.ErrConflict
		}
		previous[key(b)] = b
	}
	sameGuests := func(a, b calendar.Invitation) bool {
		left, _ := json.Marshal(a.Attendees)
		right, _ := json.Marshal(b.Attendees)
		return bytes.Equal(left, right)
	}
	seen := map[string]bool{}
	organizer := ""
	changed := false
	for _, v := range after {
		if seen[key(v)] || v.Organizer == "" || organizer != "" && organizer != v.Organizer {
			return calendar.MailSubmission{}, calendar.ErrConflict
		}
		seen[key(v)] = true
		organizer = v.Organizer
		b, existed := previous[key(v)]
		if !existed {
			// A first occurrence override is cloned from its master.
			master, ok := previous[v.UID+"\x00"]
			if v.RecurrenceID == "" || !ok {
				return calendar.MailSubmission{}, calendar.ErrConflict
			}
			b = master
		}
		if b.Organizer != v.Organizer || !sameGuests(b, v) || v.Sequence < b.Sequence || !existed && v.Sequence == b.Sequence {
			return calendar.MailSubmission{}, calendar.ErrConflict
		}
		changed = changed || v.Sequence > b.Sequence
	}
	for k := range previous {
		if !seen[k] {
			return calendar.MailSubmission{}, calendar.ErrConflict
		}
	}
	recipients := map[string]bool{}
	for _, v := range after {
		for _, a := range v.Attendees {
			if !strings.EqualFold(a, organizer) {
				recipients[strings.ToLower(a)] = true
			}
		}
	}
	if !changed || len(recipients) == 0 {
		return calendar.MailSubmission{}, calendar.ErrConflict
	}
	doc, e := ical.Decode(next.Data)
	if e != nil {
		return calendar.MailSubmission{}, e
	}
	body, e := calendarRequestBody(doc)
	if e != nil {
		return calendar.MailSubmission{}, e
	}
	m := calendar.MailSubmission{From: organizer}
	// Preserve verified guest order from the authoritative original resource.
	for _, v := range before {
		for _, a := range v.Attendees {
			if key := strings.ToLower(a); recipients[key] {
				m.To = append(m.To, a)
				delete(recipients, key)
			}
		}
	}
	m.MIME = calendarMIME("REQUEST", m.From, m.To, "Updated invitation", body)
	return m, nil
}

// calendarRequestBody is the event's iCalendar object as a METHOD:REQUEST,
// written by the same preserving encoder as every stored object: vendor
// components survive, parameters are RFC 6868 encoded and lines are folded.
// (go-ical's own encoder refuses vendor components inside a VEVENT and writes
// a decoded parameter's quote or line break as is.)
func calendarRequestBody(doc ical.Document) ([]byte, error) {
	doc.Calendar.Props.SetText("METHOD", "REQUEST")
	return ical.Encode(doc.Calendar)
}

// InspectResponse checks that a provider copy still answers the invitation:
// the same event, organizer and responding attendee, and no newer SEQUENCE.
func InspectResponse(r calendar.Resource, v calendar.Invitation) error {
	if r.Deleted {
		return calendar.ErrConflict
	}
	if r.Kind == "google" {
		var g struct {
			UID       string `json:"iCalUID"`
			Status    string `json:"status"`
			Organizer struct {
				Email string `json:"email"`
			} `json:"organizer"`
			Attendees []struct {
				Email string `json:"email"`
				Self  bool   `json:"self"`
			} `json:"attendees"`
		}
		if json.Unmarshal(r.Data, &g) != nil || g.UID != v.UID || !strings.EqualFold(g.Organizer.Email, v.Organizer) || g.Status == "cancelled" {
			return calendar.ErrConflict
		}
		for _, a := range g.Attendees {
			if a.Self && strings.EqualFold(a.Email, v.AttendeeAddress) {
				return nil
			}
		}
		return calendar.ErrConflict
	}
	rows, e := ical.ParseInvitations(r.Data)
	if e != nil {
		return e
	}
	// The response targets the copy component with the invitation's original
	// recurrence identity, or its recurring master for a generated occurrence.
	key := calendar.RecurrenceKey(v.RecurrenceID)
	var target *calendar.Invitation
	for i := range rows {
		row := &rows[i]
		if row.UID != v.UID || !strings.EqualFold(row.Organizer, v.Organizer) {
			continue
		}
		if calendar.RecurrenceKey(row.RecurrenceID) == key {
			target = row
			break
		}
		if key != "" && row.RecurrenceID == "" && target == nil {
			target = row
		}
	}
	if target == nil {
		return calendar.ErrConflict
	}
	// A copy with a newer SEQUENCE supersedes this invitation. An equal or newer
	// invitation may answer: only the attendee participation changes.
	if target.Sequence > v.Sequence {
		return calendar.ErrConflict
	}
	for _, a := range target.Attendees {
		if strings.EqualFold(a, v.AttendeeAddress) {
			return nil
		}
	}
	return calendar.ErrConflict
}

// ReconcileResponse proves from a provider read-back that the frozen
// write applied. Unprovable server rewrites remain uncertain.
func ReconcileResponse(r calendar.Resource, o calendar.OperationRecord) bool {
	if r.Deleted || o.Frozen == nil {
		return false
	}
	if o.Command.Create != nil {
		return admission.ReconcileCreate(r, o)
	}
	if r.Kind == "google" {
		var current struct {
			UID       string `json:"iCalUID"`
			Status    string `json:"status"`
			Organizer struct {
				Email string `json:"email"`
			} `json:"organizer"`
			Attendees []struct {
				Email  string `json:"email"`
				Status string `json:"responseStatus"`
				Self   bool   `json:"self"`
			} `json:"attendees"`
		}
		if json.Unmarshal(r.Data, &current) != nil || o.ResolvedEvent == nil || o.Command.Response == nil || current.UID != o.ResolvedEvent.Key.UID || !strings.EqualFold(current.Organizer.Email, o.ResolvedEvent.Key.Organizer) || current.Status == "cancelled" {
			return false
		}
		for _, a := range current.Attendees {
			if a.Self && strings.EqualFold(a.Email, o.Frozen.Attendee) && a.Status == string(*o.Command.Response) {
				return true
			}
		}
		return false
	}
	if bytes.Equal(r.Data, o.Frozen.Prepared.Data) {
		return true
	}
	// A server may rewrite the stored copy. Compare the written intent: the same
	// component (UID and original recurrence identity), the organizer's SEQUENCE
	// and, for a response, the responding attendee's participation, or for an
	// organizer update the edited fields. Anything unprovable stays uncertain.
	return ical.SameWrittenIntent(o.Frozen.Prepared.Data, r.Data, o.Frozen.Attendee, o.Command.Response != nil)
}
