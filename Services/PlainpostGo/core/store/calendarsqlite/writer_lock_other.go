//go:build !unix && !windows

package calendarsqlite

// lockWriter is a no-op where neither flock nor LockFileEx exists: the core's hosts are unix (macOS, iOS, Android,
// Linux) or Windows, and nothing else builds the core.
func lockWriter(string) (func(), error) { return func() {}, nil }
