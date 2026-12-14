package tenant

import (
	"context"
	"testing"
)

func TestIDFromRejectsZeroAndMissing(t *testing.T) {
	if _, ok := IDFrom(context.Background()); ok {
		t.Fatal("missing tenant reported present")
	}
	if _, ok := IDFrom(WithID(context.Background(), ID{})); ok {
		t.Fatal("zero tenant reported present")
	}
	id := NewID()
	got, ok := IDFrom(WithID(context.Background(), id))
	if !ok || got != id {
		t.Fatal(got)
	}
}

func TestParseID(t *testing.T) {
	id := NewID()
	got, err := ParseID(id.String())
	if err != nil || got != id {
		t.Fatal(got, err)
	}
	for _, bad := range []string{"", "nope", "6BA7B810-9DAD-11D1-80B4-00C04FD430C8"} {
		if _, err := ParseID(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestLifecycleValid(t *testing.T) {
	for _, l := range []Lifecycle{Active, Paused, Suspended, Erasing} {
		if !l.Valid() {
			t.Fatal(l)
		}
	}
	if Lifecycle("").Valid() || Lifecycle("x").Valid() {
		t.Fatal("invalid lifecycle accepted")
	}
}

func TestCanonicalOrigin(t *testing.T) {
	ok := map[string]string{
		"abc.eu.sync.plainpost.dev":     "https://abc.eu.sync.plainpost.dev:443",
		"ABC.eu.sync.plainpost.dev:443": "https://abc.eu.sync.plainpost.dev:443",
		"abc.eu.sync.plainpost.dev.":    "https://abc.eu.sync.plainpost.dev:443",
		"abc.example:8443":              "https://abc.example:8443",
		"[::1]:8443":                    "https://[::1]:8443",
	}
	for in, want := range ok {
		got, err := CanonicalOrigin(in)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "a b", "[::1]x", "abc.example:0", "abc.example:99999", "user@abc.example", "abc.example:", "a..b"} {
		if got, err := CanonicalOrigin(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

func TestParseModeDefaultsToSingle(t *testing.T) {
	if m, err := ParseMode(""); err != nil || m != Single {
		t.Fatal(m, err)
	}
	if m, err := ParseMode("multi"); err != nil || m != Multi {
		t.Fatal(m, err)
	}
	if _, err := ParseMode("Multi"); err == nil {
		t.Fatal("Multi accepted")
	}
}
