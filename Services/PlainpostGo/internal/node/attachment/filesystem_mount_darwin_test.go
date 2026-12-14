//go:build darwin

package attachment

import (
	"os"
	"testing"
)

func TestFilesystemRejectsMountOrDeviceCrossing(t *testing.T) {
	if os.Getenv("PLAINPOST_REQUIRE_PRIVILEGED_FILESYSTEM") == "1" {
		t.Fatal("required privileged filesystem mount lane requires the Linux deployment target")
	}
	t.Skip("privileged mount proof runs on the Linux deployment target")
}
