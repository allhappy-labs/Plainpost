//go:build race

package bodytext

// raceEnabled: the race detector slows these scanners about tenfold, so the time limits widen with it.
const raceEnabled = true
