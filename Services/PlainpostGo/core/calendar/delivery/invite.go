package delivery

import (
	"encoding/base64"
	"mime"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
)

// PrepareInvite freezes METHOD:REQUEST to a new event's guests, in the
// order they were added. The stored object itself carries no METHOD.
func PrepareInvite(prepared calendar.Resource) (calendar.MailSubmission, error) {
	rows, err := ical.ParseInvitations(prepared.Data)
	if err != nil {
		return calendar.MailSubmission{}, err
	}
	if len(rows) != 1 || rows[0].Organizer == "" {
		return calendar.MailSubmission{}, calendar.ErrConflict
	}
	v := rows[0]
	m := calendar.MailSubmission{From: v.Organizer}
	for _, attendee := range v.Attendees {
		if !strings.EqualFold(attendee, v.Organizer) {
			m.To = append(m.To, attendee)
		}
	}
	if len(m.To) == 0 {
		return calendar.MailSubmission{}, calendar.ErrConflict
	}
	doc, err := ical.Decode(prepared.Data)
	if err != nil {
		return calendar.MailSubmission{}, err
	}
	subject, err := calendarInviteSubject(prepared.Data)
	if err != nil {
		return calendar.MailSubmission{}, err
	}
	body, err := calendarRequestBody(doc)
	if err != nil {
		return calendar.MailSubmission{}, err
	}
	m.MIME = calendarMIME("REQUEST", m.From, m.To, subject, body)
	return m, nil
}

// calendarInviteSubject is "Invitation: <title> @ <local start>", one encoded
// header line whatever the title holds.
func calendarInviteSubject(data []byte) (string, error) {
	details, err := ical.ReadCreatedEventDetails(data)
	if err != nil {
		return "", err
	}
	title := strings.Join(strings.Fields(details.Title), " ")
	return foldedSubject("Invitation: " + title + " @ " + details.Start), nil
}

// foldedSubject is a Subject value whose lines fit RFC 5322 whatever its length:
// plain when it is short ASCII, otherwise RFC 2047 words on their own lines.
func foldedSubject(subject string) string {
	const prefix = "Subject: "
	if len(prefix)+len(subject) <= 78 && mime.QEncoding.Encode("utf-8", subject) == subject {
		return subject
	}
	var words []string
	var chunk []byte
	for _, r := range subject {
		encoded := string(r)
		if len(chunk)+len(encoded) > 42 {
			words = append(words, "=?utf-8?b?"+base64.StdEncoding.EncodeToString(chunk)+"?=")
			chunk = chunk[:0]
		}
		chunk = append(chunk, encoded...)
	}
	if len(chunk) > 0 {
		words = append(words, "=?utf-8?b?"+base64.StdEncoding.EncodeToString(chunk)+"?=")
	}
	return strings.Join(words, "\r\n ")
}
