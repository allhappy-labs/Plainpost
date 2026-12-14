package providertest

import "testing"

// LIST honours its pattern (RFC 3501 §6.3.8): * crosses the delimiter, %
// does not, an exact name lists only itself, INBOX matches in any case.
func TestListMatchesThePattern(t *testing.T) {
	for _, c := range []struct {
		pattern, name string
		want          bool
	}{
		{"*", "Plainpost/Snoozed", true},
		{"%", "Plainpost/Snoozed", false},
		{"%", "Archive", true},
		{"Plainpost/%", "Plainpost/Snoozed", true},
		{"Plainpost/Snoozed", "Plainpost/Snoozed", true},
		{"Plainpost/Snoozed", "INBOX", false},
		{"inbox", "INBOX", true},
		{"INBOX/Plainpost/Snoozed", "Plainpost/Snoozed", false},
	} {
		if got := listMatches(c.pattern, c.name); got != c.want {
			t.Errorf("listMatches(%q, %q) = %t; want %t", c.pattern, c.name, got, c.want)
		}
	}
}
