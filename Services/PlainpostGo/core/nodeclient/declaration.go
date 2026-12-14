package nodeclient

import (
	"net/http"
	"runtime"

	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
)

// ClientFeatures are the feature strings this core understands in a Sync Node's answers, ascending (the
// Plainpost-Features header). A string is added in the commit that teaches the core to read what it names.
// BulkMailListingSummary came with wire.DecodeScheduledJobs and the apps' NodeSyncPlatformCodec reading a bulk_mail
// job's size and digest in place of its payload (#46): the apps' sweep listing goes through this core's proxy.
var ClientFeatures = []string{handshake.BulkMailListingSummary, handshake.DeltaAccountReset, handshake.MutationRecorded, handshake.UserRecordGeneration}

// HandshakeClient is what this core tells a Sync Node about itself on every request (protocol/handshake): the
// platform it was built for, the app's release as the host gave it (Config.appVersion; "0" when it gave none), this
// code's protocol level and the features it understands.
func HandshakeClient(appVersion string) handshake.Client {
	if appVersion == "" {
		appVersion = "0"
	}
	return handshake.Client{Platform: clientPlatform(runtime.GOOS), Version: appVersion, Level: handshake.Level, Features: ClientFeatures}
}

// clientPlatform names the client kind for a GOOS: darwin is the Mac, as the iPhone's is "ios".
func clientPlatform(goos string) string {
	switch goos {
	case "darwin":
		return "macos"
	case "ios", "android", "windows", "linux":
		return goos
	}
	return "other"
}

// NodeAhead reports whether an answer came from a Node above this core's protocol level (its Plainpost-Node): a
// strict decode failure of such an answer is one a newer client reads, so the person has to update Plainpost, not
// an invalid response (handshake.JudgeDecodeFailure).
func NodeAhead(header http.Header) bool {
	return handshake.JudgeDecodeFailure(handshake.Level, handshake.ParseNode(header.Get(handshake.NodeHeader))) == handshake.UpdateClient
}
