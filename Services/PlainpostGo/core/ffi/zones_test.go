package ffi

import (
	"os"
	"testing"
	"time"
)

// The grammars' zones come from the platform's zoneinfo when it has the zone, so their dates follow the OS's tz
// updates (P5-S2b): Cuba's 2026 rule (Havana stays at -4 from March 2026) is in macOS's 2026f files but not in Go
// 1.26's embedded 2025c, which moves Havana to -5 in November.
func TestZonesPreferThePlatformsZoneinfo(t *testing.T) {
	data, err := os.ReadFile("/usr/share/zoneinfo/America/Havana")
	if err != nil {
		t.Skip("no platform zoneinfo here")
	}
	platform, err := time.LoadLocationFromTZData("America/Havana", data)
	if err != nil {
		t.Fatal(err)
	}
	loc, err := loadZone("America/Havana")
	if err != nil {
		t.Fatal(err)
	}
	november := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	_, want := november.In(platform).Zone()
	_, got := november.In(loc).Zone()
	if got != want {
		t.Fatalf("Havana on 2026-11-15: offset %d, the platform's zoneinfo says %d", got, want)
	}
	if version, err := os.ReadFile("/usr/share/zoneinfo/+VERSION"); err == nil && string(version) >= "2026f" && got != -4*3600 {
		t.Fatalf("Havana on 2026-11-15 with tzdata %s: offset %d, want -4h", version, got)
	}
}

// Without readable platform files a zone still loads (Go's own sources, then the embedded copy), and a name that
// isn't a zone never reads a file outside the zoneinfo directory.
func TestZonesFallBackAndRefusePaths(t *testing.T) {
	saved := systemZoneDirs
	t.Cleanup(func() { systemZoneDirs = saved })
	systemZoneDirs = []string{t.TempDir() + "/"}
	if _, err := loadZone("Europe/Berlin"); err != nil {
		t.Fatalf("fallback: %v", err)
	}
	for _, name := range []string{"../../etc/passwd", "/etc/passwd", `..\x`, "Local", ""} {
		if validZoneName(name) {
			t.Errorf("%q passed as a zone name", name)
		}
	}
	if _, err := loadSearchLocation("Local"); err == nil {
		t.Error("Local accepted")
	}
}
