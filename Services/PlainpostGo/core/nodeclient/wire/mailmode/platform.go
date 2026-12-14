package mailmode

import _ "embed"

// platformSchemaJSON is an exact copy of
// Protocol/node-sync-v1/node-sync-platform.schema.json (a test enforces it).
// The Node platform families this package reads (capabilities, unread counts)
// are validated against it when decoded and emitted.
//
//go:embed platform_schema.json
var platformSchemaJSON []byte

// nodeSyncSchemaJSON is an exact copy of Protocol/node-sync-v1/node-sync.schema.json (a test enforces it): the
// platform schema's capabilities takes its protocol member from there (nodeProtocol, the version handshake).
//
//go:embed node_sync_schema.json
var nodeSyncSchemaJSON []byte

var loadedPlatformSchema = newContractSchema(platformSchemaJSON, "platform").
	withExternal("node-sync.schema.json", nodeSyncSchemaJSON)

// decodePlatformFamily validates raw bytes against the closed platform
// schema, then strictly decodes the wire struct, which must re-encode to the
// exact input bytes.
func decodePlatformFamily(raw []byte, kind string, wire any) error {
	if len(raw) == 0 || len(raw) > maxCanonicalFamilyBytes {
		return invalid("platform family size")
	}
	if err := loadedPlatformSchema.validateFamily(raw, kind); err != nil {
		return invalid("platform schema")
	}
	return decodeCanonical(raw, wire)
}

// encodePlatformFamily emits canonical bytes only for a schema-valid family.
func encodePlatformFamily(kind string, wire any) ([]byte, error) {
	raw, err := canonicalJSON(wire)
	if err != nil {
		return nil, err
	}
	if err := loadedPlatformSchema.validateFamily(raw, kind); err != nil {
		return nil, err
	}
	return raw, nil
}
