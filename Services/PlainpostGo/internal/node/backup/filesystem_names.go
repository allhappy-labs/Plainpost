package backup

// These names are the intentionally narrow on-disk contract of the Unix
// attachment filesystem backend. They are shared by snapshot and restore so
// a backend-produced manifest cannot be rejected (or broaden generic restore
// validation) merely because its object files have a suffix.
func filesystemObjectShardName(name string) bool {
	if len(name) != 2 {
		return false
	}
	return lowerHex(name[0]) && lowerHex(name[1])
}

func filesystemObjectNameForShard(shard, name string) bool {
	if !filesystemObjectShardName(shard) || len(name) != 69 || name[:2] != shard || name[64:] != ".blob" {
		return false
	}
	for index := 0; index < 64; index++ {
		if !lowerHex(name[index]) {
			return false
		}
	}
	return true
}

func validFilesystemBackendPath(components []string) bool {
	return len(components) == 5 && components[0] == "plainpost" && components[1] == "attachments" && components[2] == "v1" && filesystemObjectNameForShard(components[3], components[4])
}

func validRestoreTreeComponent(prefix []string, name string) bool {
	if validAttachmentComponent(name) {
		return true
	}
	if len(prefix) != 4 {
		return false
	}
	components := append(append([]string(nil), prefix...), name)
	return validFilesystemBackendPath(components)
}

func lowerHex(value byte) bool {
	return (value >= '0' && value <= '9') || (value >= 'a' && value <= 'f')
}
