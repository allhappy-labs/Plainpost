package provider

import "testing"

// TestMarkerSearchKeepsByteOffsets: a server line with invalid UTF-8 before a marker must not panic the response
// parsers. strings.ToUpper turned "\xa0" into a three-byte U+FFFD, so the marker's offset in the upper-cased copy
// sliced the line out of range (found by FuzzIMAPFetchResponse: "\xa0FLAGS ").
func TestMarkerSearchKeepsByteOffsets(t *testing.T) {
	for _, tc := range []struct {
		s, upper string
		want     int
	}{
		{"\xa0FLAGS ", "FLAGS ", 1},
		{"\xa0\xa0* 1 fetch (flags (\\Seen))", "FLAGS ", 13},
		{"* OK [uidnext 7]", "[UIDNEXT ", 5},
		{"FLAG", "FLAGS ", -1},
		{"", "FLAGS ", -1},
		{"\xa0[HIGHESTMODSEQ 9]", "[HIGHESTMODSEQ ", 1},
	} {
		if got := indexASCIIFold(tc.s, tc.upper); got != tc.want {
			t.Errorf("indexASCIIFold(%q, %q) = %d, want %d", tc.s, tc.upper, got, tc.want)
		}
	}

	hostile := []string{"\xa0FLAGS ", "* \xa0\xa0[UIDNEXT ", "* \xa0OK [HIGHESTMODSEQ ", "* \xa0OK [COPYUID ", "\xa0BODYSTRUCTURE "}
	for _, line := range hostile {
		_, _ = parseCurrentIMAPFlags([]string{line})
		_ = parseSelection([]string{line})
		_ = parseCopyUID([]string{line})
		_, _, _ = imapFetchValue(line, "BODYSTRUCTURE")
	}
	if flags, err := parseCurrentIMAPFlags([]string{"* 1 FETCH (\xa0 flags (\\Seen \\Flagged))"}); err != nil || len(flags) != 2 {
		t.Fatalf("flags after an invalid byte = %v %v, want both read", flags, err)
	}
	if next := parseUIDNext([]string{"* OK \xa0[UIDNEXT 42] predicted"}); next != 42 {
		t.Fatalf("UIDNEXT after an invalid byte = %d, want 42", next)
	}
}
