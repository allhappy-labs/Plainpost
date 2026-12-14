//go:build !race

package ffi

// raceEnabled: the race detector slows the read path many times over, so its time budget isn't checked then.
const raceEnabled = false
