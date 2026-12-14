package calendar

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// zoneRoots are the platform zoneinfo directories time.LoadLocation searches.
// On a case-insensitive filesystem they resolve miscased names, so a name found
// there must also match the directory entries exactly.
var zoneRoots = []string{"/usr/share/zoneinfo", "/usr/share/lib/zoneinfo", "/usr/lib/locale/TZ", "/etc/zoneinfo"}

var canonicalZones sync.Map // exact names already proven canonical

// CanonicalTimeZone reports whether name is an exact IANA identifier on every
// host: it loads, is not Local, and its case matches the zone database.
func CanonicalTimeZone(name string) bool {
	if name == "" || name == "Local" || len(name) > 255 || strings.Contains(name, "..") || strings.HasPrefix(name, "/") {
		return false
	}
	if _, ok := canonicalZones.Load(name); ok {
		return true
	}
	if _, err := time.LoadLocation(name); err != nil {
		return false
	}
	if name != "UTC" && !exactZoneCase(name) {
		return false
	}
	canonicalZones.Store(name, struct{}{})
	return true
}

// EmittedTimeZone is the zone a producer (the iCalendar projection, Google's sync and projection) labels a
// CalendarTime with, and its location: the first candidate CanonicalTimeZone takes, else UTC. time.LoadLocation
// alone also resolves Local and, on a case-insensitive filesystem, miscased names (europe/berlin), which
// calendar-time-v1's strict reader refuses (zone-local, zone-lowercase).
func EmittedTimeZone(candidates ...string) (string, *time.Location) {
	for _, name := range candidates {
		if location, err := calendarLocation(name); err == nil {
			return name, location
		}
	}
	return "UTC", time.UTC
}

func exactZoneCase(name string) bool {
	for _, root := range zoneRoots {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			continue
		}
		dir := root
		for _, part := range strings.Split(name, "/") {
			entries, err := os.ReadDir(dir)
			if err != nil {
				return false
			}
			found := false
			for _, entry := range entries {
				if entry.Name() == part {
					found = true
					break
				}
			}
			if !found {
				return false
			}
			dir = filepath.Join(dir, part)
		}
		return true
	}
	// Not in a platform directory: resolved from a zoneinfo zip (ZONEINFO, the
	// Go root or embedded tzdata), whose lookups are case-sensitive.
	return true
}

// ViewLocation is the location of a view zone (a window's, the apps' display zone): a canonical IANA name, else an
// error, as a window's timezone is checked (ValidateWindow).
func ViewLocation(name string) (*time.Location, error) {
	return calendarLocation(name)
}
