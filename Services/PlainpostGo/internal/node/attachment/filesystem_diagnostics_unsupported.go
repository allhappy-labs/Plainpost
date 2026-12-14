//go:build !darwin && !linux

package attachment

// FilesystemFailureDiagnostics keeps the startup logging API portable even
// where the descriptor-pinned filesystem adapter is unavailable.
func FilesystemFailureDiagnostics(error) (string, string) {
	return "unknown", "other"
}
