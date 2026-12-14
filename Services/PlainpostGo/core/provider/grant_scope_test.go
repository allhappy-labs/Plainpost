package provider

import "testing"

// GrantHoldsMailScope is the one mail-grant rule (the router's mayFallBack and the token check's Google answer).
func TestGrantHoldsMailScopeIgnoresTheCalendarScopes(t *testing.T) {
	calendar := GoogleCalendarScopes()
	cases := []struct {
		name     string
		provider string
		scopes   []string
		want     bool
	}{
		{"a mail-and-calendar grant", "google", append([]string{GmailMailScope}, calendar...), true},
		{"a missing calendar scope never refuses mail", "google", []string{GmailMailScope}, true},
		{"the provider kind spells it gmail", "Gmail", []string{GmailMailScope}, true},
		{"a space-delimited grant", "google", []string{calendar[0] + " " + GmailMailScope}, true},
		{"a calendar-only grant isn't a mail grant", "google", calendar, false},
		{"no scopes", "google", nil, false},
		{"exact tokens, never a prefix", "google", []string{GmailMailScope + "x"}, false},
		{"another provider's stored grant is a mail grant", "imap", nil, true},
	}
	for _, c := range cases {
		if got := GrantHoldsMailScope(c.provider, c.scopes); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
