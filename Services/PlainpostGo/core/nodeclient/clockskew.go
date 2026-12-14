package nodeclient

import (
	"fmt"
	"net/http"
	"time"
)

// ClockSkewThreshold is how far the Node's Date may be from the device clock before a node-auth-rejected reads as
// a wrong clock. The Node takes an issuedAt within 5 minutes of its own clock; a minute less leaves room for the
// Date's whole seconds and the answer's time on the wire.
const ClockSkewThreshold = 4 * time.Minute

// AuthRejection is the error for a node-auth-rejected answer received at now: ErrClockSkew (wrapped with
// ErrAuthenticationRejected) when the answer's Date is more than ClockSkewThreshold off now, else
// ErrAuthenticationRejected. An answer without a readable Date says nothing about the clock (node-session-v1's
// clock-skew-v1; session.Channel and nodetest's lane read it the same way).
func AuthRejection(header http.Header, now time.Time) error {
	if skew, ok := clockSkew(header, now); ok {
		direction := "ahead of"
		if skew < 0 {
			direction, skew = "behind", -skew
		}
		return fmt.Errorf("%w: %w (the device clock is %s %s the Node's)", ErrClockSkew, ErrAuthenticationRejected,
			skew.Truncate(time.Second), direction)
	}
	return ErrAuthenticationRejected
}

// clockSkew is how far now is ahead of the answer's Date (negative: behind), and whether it is past
// ClockSkewThreshold either way.
func clockSkew(header http.Header, now time.Time) (time.Duration, bool) {
	text := header.Get("Date")
	if text == "" {
		return 0, false
	}
	date, err := http.ParseTime(text)
	if err != nil {
		return 0, false
	}
	skew := now.Sub(date)
	return skew, skew > ClockSkewThreshold || skew < -ClockSkewThreshold
}
