//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"os"
	"regexp"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
)

// The field suggestions' details are MailSearchFieldRegistry's descriptions, copied here because the field
// suggestions show them (the registry's help text otherwise stays in Swift, for the MCP and agent guides). This pins
// the copy to the Swift registry's source, and to the grammar's field list, until the Swift search goes (P5-S2b's
// bridge test pins the registry to the core's grammar).
func TestSearchFieldDescriptionsCoverTheGrammar(t *testing.T) {
	source, err := os.ReadFile("../../../../../Sources/PlainpostCore/MailSearchFieldRegistry.swift")
	if err != nil {
		t.Fatal(err)
	}
	entry := regexp.MustCompile(`(?s)\.init\(\s*name: "([a-z]+)",.*?description: "([^"]*)",`)
	swift := map[string]string{}
	for _, m := range entry.FindAllStringSubmatch(string(source), -1) {
		swift[m[1]] = m[2]
	}
	fields := searchquery.Fields()
	if len(swift) != len(fields) || len(searchFieldDescriptions) != len(fields) {
		t.Fatalf("Swift lists %d fields, the grammar %d, the descriptions %d", len(swift), len(fields),
			len(searchFieldDescriptions))
	}
	for _, field := range fields {
		if searchFieldDescriptions[field.Name] != swift[field.Name] || swift[field.Name] == "" {
			t.Errorf("%s: %q here, %q in MailSearchFieldRegistry", field.Name, searchFieldDescriptions[field.Name],
				swift[field.Name])
		}
	}
}
