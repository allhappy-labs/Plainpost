package calendar

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// CreateSeed derives a new event's provider identity from the account and the
// client's operation ID, so a retry, a lost reply or a restart reads the same
// event back and can't make a second one.
func CreateSeed(a identity.AccountID, operationID string) [32]byte {
	return sha256.Sum256([]byte("plainpost-create\x00" + a.String() + "\x00" + operationID))
}

// GoogleEventID is lowercase base32hex (alphabet 0-9a-v) of 16 seed bytes: 26
// characters, within what events.insert accepts for a client-chosen id.
func GoogleEventID(seed [32]byte) string {
	return strings.ToLower(base32.HexEncoding.WithPadding(base32.NoPadding).EncodeToString(seed[:16]))
}

// CalDAVUID is the iCalendar UID of a new CalDAV event.
func CalDAVUID(seed [32]byte) string { return hex.EncodeToString(seed[:16]) + "@plainpost" }

// CalDAVResourceName is the new event's resource name inside its collection.
func CalDAVResourceName(seed [32]byte) string { return hex.EncodeToString(seed[:16]) + ".ics" }

// CalendarInstant is the instant a calendar time names in its own zone; a date
// is that day's start.
func CalendarInstant(v CalendarTime) (time.Time, error) {
	t, _, err := parseCalendarTime(v)
	return t, err
}

// RepeatRule builds the RRULE value of a repeat preset from the event's start.
// "none" has no rule.
func RepeatRule(preset string, start CalendarTime) (string, error) {
	t, err := CalendarInstant(start)
	if err != nil {
		return "", err
	}
	switch preset {
	case "none":
		return "", nil
	case "daily":
		return "FREQ=DAILY", nil
	case "weekdays":
		return "FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR", nil
	case "weekly":
		return "FREQ=WEEKLY;BYDAY=" + strings.ToUpper(t.Weekday().String()[:2]), nil
	case "monthly":
		return "FREQ=MONTHLY;BYMONTHDAY=" + t.Format("2"), nil
	case "yearly":
		return "FREQ=YEARLY", nil
	}
	return "", errors.New("invalid_create_repeat")
}
