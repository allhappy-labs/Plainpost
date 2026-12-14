package postgres

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
)

// The mail projection (core/mail) clamps to these Go bounds so a provider message can never
// fail a node_messages or node_memberships CHECK. The CHECKs live in SQL, so
// this test reads the migration and fails when the two drift apart.
func TestProjectionBoundsMatchTheMigrationChecks(t *testing.T) {
	contents, err := os.ReadFile(filepath.Join("migrations", "0009_continuous_sync_ledger.sql"))
	if err != nil {
		t.Fatal(err)
	}
	sql := string(contents)
	for _, want := range []string{
		fmt.Sprintf("jsonb_array_length(value) <= %d", mail.MaxListEntries),
		fmt.Sprintf("pg_column_size(value) <= %d", mail.MaxJSONColumnBytes),
		fmt.Sprintf("octet_length(element.value->>'display_name') > %d", mail.MaxAddressPartBytes),
		fmt.Sprintf("octet_length(element.value->>'mailbox') > %d", mail.MaxAddressPartBytes),
		fmt.Sprintf("octet_length(rfc_message_id) BETWEEN %d AND %d", mail.MinRFCMessageIDBytes, mail.MaxRFCMessageIDBytes),
		fmt.Sprintf("node_valid_bounded_strings(message_references,%d,%d,%d)", mail.MaxListEntries, mail.MaxRFCMessageIDBytes, mail.MaxJSONColumnBytes),
		fmt.Sprintf("node_valid_bounded_strings(in_reply_to,%d,%d,%d)", mail.MaxListEntries, mail.MaxRFCMessageIDBytes, mail.MaxJSONColumnBytes),
		fmt.Sprintf("octet_length(element.value->>'id') NOT BETWEEN 1 AND %d", mail.MaxLabelIDBytes),
		fmt.Sprintf("octet_length(element.value->>'display_name') > %d", mail.MaxLabelNameBytes),
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("migration 0009 no longer contains %q; update the mail projection bounds with it", want)
		}
	}
}
