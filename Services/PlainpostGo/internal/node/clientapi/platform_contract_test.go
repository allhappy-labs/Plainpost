package clientapi

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type platformVectorFile struct {
	Kind          string
	SchemaVersion int
	Vectors       []struct{ Family, Expect, JSON string }
}

func loadPlatformVectors(t *testing.T) platformVectorFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "node-sync-v1", "fixtures", "platform-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file platformVectorFile
	if err := json.Unmarshal(raw, &file); err != nil || file.Kind != "node-sync-v1.platform-vectors" || file.SchemaVersion != 1 {
		t.Fatalf("platform vectors: %v", err)
	}
	return file
}

// platformVectorCodecs maps a fixture family to a strict decode+re-encode.
// Plans 2 and 3 add their families here.
var platformVectorCodecs = map[string]func([]byte) ([]byte, error){
	"capabilities": func(raw []byte) ([]byte, error) {
		value, err := DecodeNodeCapabilitiesV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeNodeCapabilitiesV1(value)
	},
	"userRecordChangesRequest": func(raw []byte) ([]byte, error) {
		v, err := DecodeUserRecordChangesRequestV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeUserRecordChangesRequestV1(v)
	},
	"userRecordChangesResult": func(raw []byte) ([]byte, error) {
		v, err := DecodeUserRecordChangesResultV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeUserRecordChangesResultV1(v)
	},
	"userRecordPutRequest": func(raw []byte) ([]byte, error) {
		v, err := DecodeUserRecordPutRequestV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeUserRecordPutRequestV1(v)
	},
	"userRecordDeleteRequest": func(raw []byte) ([]byte, error) {
		v, err := DecodeUserRecordDeleteRequestV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeUserRecordDeleteRequestV1(v)
	},
	"userRecordResult": func(raw []byte) ([]byte, error) {
		v, err := DecodeUserRecordResultV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeUserRecordResultV1(v)
	},
	"userRecordConflict": func(raw []byte) ([]byte, error) {
		v, err := DecodeUserRecordConflictV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeUserRecordConflictV1(v)
	},
	"scheduledJobsReadRequest": func(raw []byte) ([]byte, error) {
		v, err := DecodeScheduledJobsReadRequestV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeScheduledJobsReadRequestV1(v)
	},
	"scheduledJobsResult": func(raw []byte) ([]byte, error) {
		v, err := DecodeScheduledJobsResultV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeScheduledJobsResultV1(v)
	},
	"bulkMailJobReadRequest": func(raw []byte) ([]byte, error) {
		v, err := DecodeBulkMailJobReadRequestV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeBulkMailJobReadRequestV1(v)
	},
	"bulkMailJobResult": func(raw []byte) ([]byte, error) {
		v, err := DecodeBulkMailJobResultV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeBulkMailJobResultV1(v)
	},
	"heldDraftReadRequest": func(raw []byte) ([]byte, error) {
		v, err := DecodeHeldDraftReadRequestV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeHeldDraftReadRequestV1(v)
	},
	"heldDraft": func(raw []byte) ([]byte, error) {
		v, err := DecodeHeldDraftV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeHeldDraftV1(v)
	},
	"heldDraftChunkRequest": func(raw []byte) ([]byte, error) {
		v, err := DecodeHeldDraftChunkRequestV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeHeldDraftChunkRequestV1(v)
	},
	"heldDraftChunk": func(raw []byte) ([]byte, error) {
		v, err := DecodeHeldDraftChunkV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeHeldDraftChunkV1(v)
	},
	"draftUploadReadRequest": func(raw []byte) ([]byte, error) {
		v, err := DecodeDraftUploadReadRequestV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeDraftUploadReadRequestV1(v)
	},
	"draftUploadChunk": func(raw []byte) ([]byte, error) {
		v, err := DecodeDraftUploadChunkV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeDraftUploadChunkV1(v)
	},
	"draftUpload": func(raw []byte) ([]byte, error) {
		v, err := DecodeDraftUploadStatusV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeDraftUploadStatusV1(v)
	},
	"mailUnreadCounts": func(raw []byte) ([]byte, error) {
		v, err := DecodeMailUnreadCountsV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeMailUnreadCountsV1(v)
	},
	"searchSettings": func(raw []byte) ([]byte, error) {
		v, err := DecodeSearchSettingsV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeSearchSettingsV1(v)
	},
	"searchSettingsUpdate": func(raw []byte) ([]byte, error) {
		v, err := DecodeSearchSettingsUpdateV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeSearchSettingsUpdateV1(v)
	},
	"deviceActivity": func(raw []byte) ([]byte, error) {
		v, err := DecodeDeviceActivityV1(raw)
		if err != nil {
			return nil, err
		}
		return EncodeDeviceActivityV1(v)
	},
}

func TestPlatformSchemaMatchesProtocol(t *testing.T) {
	authoritative, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "node-sync-v1", "node-sync-platform.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(authoritative, platformSchemaJSON) {
		t.Fatal("internal/node/clientapi/platform_schema.json differs from Protocol/node-sync-v1/node-sync-platform.schema.json")
	}
	if nodeSync, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "node-sync-v1", "node-sync.schema.json")); err != nil || !bytes.Equal(nodeSync, nodeSyncSchemaJSON) {
		t.Fatalf("internal/node/clientapi/node_sync_schema.json differs from Protocol/node-sync-v1/node-sync.schema.json (%v)", err)
	}
	if loadedPlatformSchema.families["node-sync.capabilities.v1"] != "capabilities" {
		t.Fatalf("platform families = %v", loadedPlatformSchema.families)
	}
}

func TestPlatformVectorsDecodeExactlyAsTheFixtureSays(t *testing.T) {
	for index, vector := range loadPlatformVectors(t).Vectors {
		codec, ok := platformVectorCodecs[vector.Family]
		if !ok {
			t.Fatalf("vector %d: unknown family %q", index, vector.Family)
		}
		got, err := codec([]byte(vector.JSON))
		switch vector.Expect {
		case "valid":
			if err != nil || !bytes.Equal(got, []byte(vector.JSON)) {
				t.Fatalf("vector %d (%s) = %q, %v", index, vector.Family, got, err)
			}
		case "invalid":
			if err == nil {
				t.Fatalf("vector %d (%s) decoded: %s", index, vector.Family, vector.JSON)
			}
		default:
			t.Fatalf("vector %d: expect %q", index, vector.Expect)
		}
	}
}

func TestMailModeSchemaStillLoadsThroughTheSharedLoader(t *testing.T) {
	if len(loadedMailModeSchema.families) != 18 {
		t.Fatalf("mail-mode families = %d", len(loadedMailModeSchema.families))
	}
}
