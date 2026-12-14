//go:build !linux

package main

// restrictKeyMemoryDumps does nothing outside Linux; the key arena is still
// mlocked where the platform allows (tenantkeys).
func restrictKeyMemoryDumps() error { return nil }
