//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// The definitions through the ABI (P6-u2): DefinitionWrite and ImportUserRecords on the writer, Definitions on a writer
// and a reader, and NotificationFilterRecord over stored definitions answering as over the same ones inline.

func TestDefinitionsThroughTheABI(t *testing.T) {
	writer, dir := openCore(t, nil, Host{})
	written := readOK(t, writer, `{"kind":"DefinitionWrite","ops":[
        {"kind":"PutMailRule","rule":{"kind":"mail_rule.v1","id":"r1","name":" Block ","isEnabled":true,"scope":{"type":"allAccounts"},
            "conditions":[{"id":"c1","field":"from","operator":"domainIs","value":"@Spam.example"}],"actions":["moveToJunk"],"labelIDs":[],
            "createdAt":"2026-10-01T09:00:00Z","updatedAt":"2026-10-01T09:00:00Z"}},
        {"kind":"PutInboxSplit","split":{"id":"news","title":"News","source":{"kind":"category","categories":["newsletter"]},"position":2,"alsoShowInImportant":false},"updatedAt":1800000000},
        {"kind":"PutInboxSplit","split":{"id":"trips","title":"Trips","source":{"kind":"label","labelID":"lab"},"position":3,"alsoShowInImportant":true},"updatedAt":1800000000},
        {"kind":"MoveInboxSplit","splitID":"trips","toIndex":0,"now":1800000100},
        {"kind":"SetSenderSplitOverride","address":"Ann <ANN@x.example>","target":"news","updatedAt":1800000000},
        {"kind":"PutReminderReturn","jobID":"j1","accountID":"acc","rfcMessageIDs":["<a@x>"],"subject":"Plans","sender":"Ada","returnedAt":1800000000},
        {"kind":"MarkReminderReturnSeen","jobID":"j1","seenAt":1800000500},
        {"kind":"SettleReminderAlerts","jobIDs":["j1"]},
        {"kind":"SetNotificationPolicy","accountID":"acc","policy":"none"},
        {"kind":"PutMailRuleStatus","ruleID":"r1","revision":2,"payloadJSON":"{\"applied\":1}"},
        {"kind":"DeleteInboxSplit","splitID":"missing"},
        {"kind":"ClearSenderSplitOverride","address":"nobody@x.example"}]}`).DefinitionWriteResult
	if written == nil || !reflect.DeepEqual(written.Changed, []bool{true, true, true, true, true, true, true, true, true, true, false, false}) ||
		written.Seq == 0 {
		t.Fatalf("DefinitionWrite = %+v", written)
	}
	want := `{"kind":"DefinitionsResult",` +
		`"mailRules":[{"kind":"mail_rule.v1","id":"r1","name":"Block","isEnabled":true,"scope":{"type":"allAccounts"},"conditions":[{"id":"c1","field":"from","operator":"domainIs","value":"spam.example"}],"actions":["moveToJunk"],"labelIDs":[],"createdAt":"2026-10-01T09:00:00Z","updatedAt":"2026-10-01T09:00:00Z"}],` +
		`"mailRuleStatuses":[{"ruleID":"r1","revision":2,"payloadJSON":"{\"applied\":1}"}],` +
		`"inboxSplits":[{"split":{"id":"trips","title":"Trips","source":{"kind":"label","labelID":"lab"},"position":1,"alsoShowInImportant":true},"updatedAt":1800000100},` +
		`{"split":{"id":"news","title":"News","source":{"kind":"category","categories":["newsletter"]},"position":2,"alsoShowInImportant":false},"updatedAt":1800000000}],` +
		`"senderSplitOverrides":[{"address":"ann@x.example","target":"news","updatedAt":1800000000}],` +
		`"reminderReturns":[{"jobID":"j1","accountID":"acc","rfcMessageIDs":["<a@x>"],"subject":"Plans","sender":"Ada","returnedAt":1800000000,"seenAt":1800000500,"alertSettled":true}],` +
		`"notificationPolicies":[{"accountID":"acc","policy":"none"}]}`
	all := `{"kind":"Definitions","parts":["mailRules","mailRuleStatuses","inboxSplits","senderSplitOverrides","reminderReturns","notificationPolicies"]}`
	for name, handle := range map[string]int64{"writer": writer, "reader": mustReader(t, dir)} {
		got, _ := json.Marshal(readOK(t, handle, all).DefinitionsResult)
		if !jsonSame(t, got, []byte(want)) {
			t.Errorf("%s Definitions:\n got %s\nwant %s", name, got, want)
		}
	}
	// Only the parts asked for.
	if got := readOK(t, writer, `{"kind":"Definitions","parts":["notificationPolicies"]}`).DefinitionsResult; got.MailRules != nil ||
		len(got.NotificationPolicies) != 1 {
		t.Fatalf("one part = %+v", got)
	}

	// The import from an app-DB export (core/store/sqlite's fixture), with its marker.
	raw, err := os.ReadFile("../store/sqlite/testdata/definitions-app-export.json")
	if err != nil {
		t.Fatal(err)
	}
	// The fixture's records carry its own notes (expect, canonical, note) beside the request's members, which the
	// generated UserRecordImport refuses: read each as the request's members only.
	var export struct {
		Records []struct {
			RecordKind  string  `json:"recordKind"`
			RecordID    string  `json:"recordID"`
			PayloadJSON string  `json:"payloadJSON"`
			AccountID   *string `json:"accountID"`
			Expect      string  `json:"expect"`
		} `json:"records"`
		NotificationPolicies []api.AccountNotificationPolicy `json:"notificationPolicies"`
	}
	if err := json.Unmarshal(raw, &export); err != nil {
		t.Fatal(err)
	}
	marked, now := true, 1_800_000_000.0
	request := api.ImportUserRecords{NotificationPolicies: export.NotificationPolicies, MarkImported: &marked, Now: &now}
	for _, r := range export.Records {
		request.Records = append(request.Records, api.UserRecordImport{RecordKind: r.RecordKind, RecordID: r.RecordID,
			PayloadJSON: r.PayloadJSON, AccountID: r.AccountID})
	}
	body, _ := json.Marshal(api.Request{ImportUserRecords: &request})
	imported := readOK(t, writer, string(body)).ImportUserRecordsResult
	if imported == nil || imported.ImportedAt == nil || *imported.ImportedAt != now || len(imported.Outcomes) != len(export.Records) {
		t.Fatalf("import = %+v", imported)
	}
	for i, r := range export.Records {
		if string(imported.Outcomes[i]) != r.Expect {
			t.Errorf("%s %s: %s, want %s", r.RecordKind, r.RecordID, imported.Outcomes[i], r.Expect)
		}
	}
	// acc keeps the policy it had: the import doesn't replace one.
	result := readOK(t, writer, `{"kind":"Definitions","parts":["notificationPolicies"]}`).DefinitionsResult
	if result.ImportedAt == nil || result.NotificationPolicies[0].Policy != "none" || len(result.NotificationPolicies) != 3 {
		t.Fatalf("after the import: %+v", result)
	}
	// A reader can't write; a submitted write answers the same as a call.
	reader := mustReader(t, dir)
	if response := readCall(t, reader, `{"kind":"DefinitionWrite","ops":[{"kind":"DeleteMailRule","ruleID":"r1"}]}`); response.Ok ||
		response.Error.Code != api.CoreErrorCodeForbidden {
		t.Fatalf("reader write = %+v", response)
	}
}

func mustReader(t *testing.T, dir string) int64 {
	t.Helper()
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	return reader
}

func jsonSame(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		t.Fatalf("not JSON: %s / %s", a, b)
	}
	return reflect.DeepEqual(x, y)
}

// TestNotificationFilterRecordFromStoredDefinitions: left out, the policies are each context account's stored one
// (important without one), and the splits and overrides the stored ones; the record is the inline request's.
func TestNotificationFilterRecordFromStoredDefinitions(t *testing.T) {
	writer, _ := openCore(t, nil, Host{})
	readOK(t, writer, `{"kind":"DefinitionWrite","ops":[
        {"kind":"PutInboxSplit","split":{"id":"news","title":"News","source":{"kind":"category","categories":["newsletter","receipt"]},"position":1,"alsoShowInImportant":false},"updatedAt":1},
        {"kind":"PutInboxSplit","split":{"id":"team","title":"Team","source":{"kind":"category","categories":["social"]},"position":2,"alsoShowInImportant":true},"updatedAt":1},
        {"kind":"SetSenderSplitOverride","address":"boss@work.example","target":"important","updatedAt":5},
        {"kind":"SetSenderSplitOverride","address":"ads@shop.example","target":"news","updatedAt":6},
        {"kind":"SetNotificationPolicy","accountID":"acc-b","policy":"all"}]}`)
	context := `"smartInboxEnabled":true,"accounts":[{"accountID":"acc-a","address":"a@example.test"},{"accountID":"acc-b","address":"b@example.test"}],"returns":[],"now":0,"timeZone":"UTC"`
	stored := readOK(t, writer, `{"kind":"NotificationFilterRecord","triage":{`+context+`}}`).NotificationFilterRecordResult
	inline := readOK(t, writer, `{"kind":"NotificationFilterRecord","policies":[{"address":"a@example.test","policy":"important"},{"address":"b@example.test","policy":"all"}],
        "triage":{"splits":[{"id":"news","title":"News","source":{"kind":"category","categories":["newsletter","receipt"]},"position":1,"alsoShowInImportant":false},
            {"id":"team","title":"Team","source":{"kind":"category","categories":["social"]},"position":2,"alsoShowInImportant":true}],
        "overrides":[{"address":"ads@shop.example","target":"news","updatedAt":6},{"address":"boss@work.example","target":"important","updatedAt":5}],`+context+`}}`).NotificationFilterRecordResult
	got, _ := json.Marshal(stored)
	want, _ := json.Marshal(inline)
	if string(got) != string(want) || len(stored.Accounts) != 2 || len(stored.Accounts[0].ClaimingCategories) == 0 {
		t.Fatalf("stored:\n%s\ninline:\n%s", got, want)
	}
	// Still pure when everything is inline: a reader whose file doesn't exist answers it.
	reader, _ := openCore(t, map[string]any{"role": "reader"}, Host{})
	readOK(t, reader, `{"kind":"NotificationFilterRecord","policies":[],"triage":{"splits":[],"overrides":[],`+context+`}}`)
	if response := readCall(t, reader, `{"kind":"NotificationFilterRecord","triage":{`+context+`}}`); response.Ok ||
		response.Error.Code != api.CoreErrorCodeStoreUnavailable {
		t.Fatalf("stored on a reader without its file = %+v", response)
	}
}
