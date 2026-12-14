package backup

import nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"

// CurrentNodeSchemaAuthority derives restore validation from the embedded Node
// migration authority used by normal startup, never a caller-supplied max
// version. It should be captured while composing the coordinator.
func CurrentNodeSchemaAuthority() (SchemaAuthority, error) {
	entries, err := nodepostgres.CurrentMigrationAuthority()
	if err != nil {
		return SchemaAuthority{}, err
	}
	result := SchemaAuthority{Entries: make([]Migration, len(entries))}
	for i, entry := range entries {
		result.Entries[i] = Migration{Version: entry.Version, Name: entry.Name, Checksum: entry.Checksum}
		result.Version = entry.Version
	}
	return result, nil
}
