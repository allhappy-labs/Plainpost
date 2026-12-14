//go:build !cgo

package sqlite

// Without cgo there is no SQLite, and no typed error to read: only the messages classify (durability.go).
func sqliteCorrupt(error) bool { return false }

func sqliteCorruptVTab(error) bool { return false }
