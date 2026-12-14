package sqlite

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// swiftSchemaCopyPath is the Swift copy of schemaSQL (Sources/PlainpostDB/CoreStoreSchema.swift). The Swift tests
// attach a core file to every test store (P4-f0); test bundles that don't link the core's archive create that
// file from this copy, so it must be the core's schema exactly.
var swiftSchemaCopyPath = filepath.Join("..", "..", "..", "..", "..", "Sources", "PlainpostDB", "CoreStoreSchema.swift")

// swiftSchemaCopy renders the Swift file from schemaSQL and SchemaVersion.
func swiftSchemaCopy() string {
	var b strings.Builder
	b.WriteString("// Generated from Services/PlainpostGo/core/store/sqlite/schema.go by swift_schema_copy_test.go; do not edit.\n")
	b.WriteString("// Regenerate: cd Services/PlainpostGo && PLAINPOST_UPDATE_SWIFT_CORE_SCHEMA=1 \\\n")
	b.WriteString("//   go test -tags \"libsqlite3 sqlite_omit_load_extension\" -run TestSwiftCoreSchemaCopy ./core/store/sqlite\n\n")
	b.WriteString("/// The Go core's `core-mail.sqlite` schema (phase 4 plan, P4-f0), for test stores only: the tests create\n")
	b.WriteString("/// each store's core file from it (`SQLiteMailStore.CoreStoreAttachment.automatic`). The apps' file is\n")
	b.WriteString("/// always the writer core's. DEBUG only: no release build creates a core file (P4-f3).\n")
	b.WriteString("#if DEBUG\n")
	b.WriteString("enum CoreStoreSchema {\n")
	fmt.Fprintf(&b, "    /// The core's `PRAGMA user_version` (`SchemaVersion`).\n    static let version = %d\n\n", SchemaVersion)
	b.WriteString("    static let sql = #\"\"\"")
	b.WriteString(schemaSQL)
	b.WriteString("\"\"\"#\n}\n#endif\n")
	return b.String()
}

func TestSwiftCoreSchemaCopy(t *testing.T) {
	want := swiftSchemaCopy()
	if os.Getenv("PLAINPOST_UPDATE_SWIFT_CORE_SCHEMA") == "1" {
		if err := os.WriteFile(swiftSchemaCopyPath, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(swiftSchemaCopyPath)
	if err != nil {
		t.Fatalf("read the Swift schema copy: %v", err)
	}
	if string(got) != want {
		t.Fatalf("%s is stale: regenerate it with PLAINPOST_UPDATE_SWIFT_CORE_SCHEMA=1 go test -run TestSwiftCoreSchemaCopy ./core/store/sqlite", swiftSchemaCopyPath)
	}
}
