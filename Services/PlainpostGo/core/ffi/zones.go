package ffi

import (
	"os"
	"strings"
	"time"
)

// systemZoneDirs are the platform's zoneinfo directories, read before Go's own sources. Go reads
// /usr/share/zoneinfo on macOS, but on iOS (GOOS=ios) it has no platform source at all and goes
// straight to the tzdata the archive embeds (core/cmd/libplainpostcore), whose rules are those of
// the Go release that built it. The platform's files follow the OS's tz updates, as Foundation's
// zones do, so the grammars' dates agree with the zones the apps show (P5-S2b: Go 1.26's tzdata
// is 2025c, which still moves Cuba to -5 in November 2026; macOS and iOS 26 carry 2026f, where
// Havana stays at -4). /var/db/timezone/zoneinfo is where iOS keeps them (/usr/share/zoneinfo
// links to it).
//
// Android and Windows need no entry here: Go's LoadLocation reads Android's own zoneinfo sources and, on Windows, which
// has no IANA files, falls back to the embedded tzdata.
var systemZoneDirs = []string{"/usr/share/zoneinfo/", "/var/db/timezone/zoneinfo/"}

// loadZone is the IANA zone name names: from the platform's zoneinfo when it is readable, else
// Go's LoadLocation (on iOS, the embedded tzdata; on macOS, the same files again, then it).
func loadZone(name string) (*time.Location, error) {
	if validZoneName(name) {
		for _, dir := range systemZoneDirs {
			data, err := os.ReadFile(dir + name)
			if err != nil {
				continue
			}
			if loc, err := time.LoadLocationFromTZData(name, data); err == nil {
				return loc, nil
			}
		}
	}
	return time.LoadLocation(name)
}

// validZoneName is a name LoadLocation would look up as a file: not empty, UTC or Local, never a
// path out of the zoneinfo directory.
func validZoneName(name string) bool {
	return name != "" && name != "UTC" && name != "Local" && !strings.Contains(name, "..") &&
		!strings.HasPrefix(name, "/") && !strings.Contains(name, `\`)
}
