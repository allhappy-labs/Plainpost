package attachment

import (
	"encoding/hex"
	"strings"
)

// attachmentObjectStoragePrefix is the frozen opaque BlobKey layout shared by
// the filesystem and S3 adapters. The filesystem opens every component below
// descriptor-relative rather than ever accepting this string as a path.
//
// It is InstallationNamespace's prefix. A tenant namespace replaces the
// prefix only (namespace.go); the "<shard>/<hex>.blob" leaf below it, and the
// functions here that build and check it, are shared by every namespace.
const (
	attachmentObjectStoragePrefix = "plainpost/attachments/v1/"
	attachmentObjectStorageSuffix = ".blob"
)

func attachmentObjectStorageKey(key BlobKey) string {
	encoded := hex.EncodeToString(key.bytes[:])
	return attachmentObjectStoragePrefix + encoded[:2] + "/" + encoded + attachmentObjectStorageSuffix
}

func attachmentObjectStorageComponents(key BlobKey) (string, string, bool) {
	encoded := hex.EncodeToString(key.bytes[:])
	if len(encoded) != 64 {
		return "", "", false
	}
	return encoded[:2], encoded + attachmentObjectStorageSuffix, true
}

func parseAttachmentObjectStorageKey(value string) (BlobKey, bool) {
	if !strings.HasPrefix(value, attachmentObjectStoragePrefix) {
		return BlobKey{}, false
	}
	encoded := strings.TrimPrefix(value, attachmentObjectStoragePrefix)
	if len(encoded) != 2+1+64+len(attachmentObjectStorageSuffix) || encoded[2] != '/' || !strings.HasSuffix(encoded, attachmentObjectStorageSuffix) {
		return BlobKey{}, false
	}
	hexValue := strings.TrimSuffix(encoded[3:], attachmentObjectStorageSuffix)
	if encoded[:2] != hexValue[:2] {
		return BlobKey{}, false
	}
	decoded, err := hex.DecodeString(hexValue)
	if err != nil || len(decoded) != 32 {
		return BlobKey{}, false
	}
	if hex.EncodeToString(decoded) != hexValue {
		return BlobKey{}, false
	}
	var key BlobKey
	copy(key.bytes[:], decoded)
	return key, true
}
