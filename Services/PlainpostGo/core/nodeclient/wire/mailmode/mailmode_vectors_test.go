package mailmode

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func nodeSyncFixturePath(t testing.TB, parts ...string) string {
	t.Helper()
	dir, err := contracttest.ProtocolDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(append([]string{dir, "node-sync-v1"}, parts...)...)
}

// TestVectorMailModeContract is the Go reader of the mail-mode contract
// vectors, with the same semantics as the Node's clientapi
// TestMailModeContractVectors for the strict codec: an accept vector decodes
// and re-encodes to the identical bytes; a reject vector fails to decode.
// Where a vector gives the device reader's own answer (`reader: accept`), the
// forward-compatible Read…V1 reader accepts it while the strict codec does
// not, as Swift's testSharedContractVectors checks; for every other vector of
// a relaxed family the reader (then the strict encoder) gives the strict
// answer. Every vector is checked and an unknown family fails the test. The mailbox-page and view-page requests'
// vectors, which only the Go core sends, are fixtures of their own (mailbox-page-request-v1.json,
// view-page-request-v1.json), read the same way.
func TestVectorMailModeContract(t *testing.T) {
	var fixture struct {
		Vectors []struct{ Name, Family, Wire, Expect, Reader string } `json:"vectors"`
	}
	for _, file := range []string{"mail-mode-v1.json", "mailbox-page-request-v1.json", "view-page-request-v1.json"} {
		raw, err := os.ReadFile(nodeSyncFixturePath(t, "fixtures", file))
		if err != nil {
			t.Fatal(err)
		}
		var one struct {
			Kind          string                                                `json:"kind"`
			SchemaVersion int                                                   `json:"schemaVersion"`
			Vectors       []struct{ Name, Family, Wire, Expect, Reader string } `json:"vectors"`
		}
		if err := json.Unmarshal(raw, &one); err != nil || one.Kind != "node-sync-v1.mail-mode-vectors" || one.SchemaVersion != 1 || len(one.Vectors) == 0 {
			t.Fatalf("%s: invalid fixture: %v", file, err)
		}
		fixture.Vectors = append(fixture.Vectors, one.Vectors...)
	}
	checked, readerAccepted, families := 0, 0, map[string]int{}
	for _, vector := range fixture.Vectors {
		wire, err := base64.RawURLEncoding.DecodeString(vector.Wire)
		if err != nil {
			t.Fatalf("%s: %v", vector.Name, err)
		}
		canonical, decodeErr := roundTripMailModeFamily(vector.Family, wire)
		readCanonical, readErr, relaxed := readMailModeFamily(vector.Family, wire)
		switch vector.Reader {
		case "accept":
			if vector.Expect != "reject" || !relaxed {
				t.Fatalf("%s: a reader vector is a strict reject of a relaxed family", vector.Name)
			}
			if decodeErr == nil && bytes.Equal(canonical, wire) {
				t.Fatalf("%s: the strict codec accepted it", vector.Name)
			}
			if readErr != nil {
				t.Fatalf("%s: the reader rejected it: %v", vector.Name, readErr)
			}
			readerAccepted++
			checked++
			families[vector.Family]++
			continue
		case "":
		default:
			t.Fatalf("%s: unknown reader expectation %q", vector.Name, vector.Reader)
		}
		if relaxed {
			// Without a reader answer, the reader (then the strict encoder) answers as the strict codec does.
			if accepted := readErr == nil && bytes.Equal(readCanonical, wire); accepted != (vector.Expect == "accept") {
				t.Fatalf("%s: reader accepted=%v (%v), want %s", vector.Name, accepted, readErr, vector.Expect)
			}
		}
		switch vector.Expect {
		case "accept":
			if decodeErr != nil || !bytes.Equal(canonical, wire) {
				t.Fatalf("%s: accept failed: %v", vector.Name, decodeErr)
			}
		case "reject":
			if decodeErr == nil {
				t.Fatalf("%s: rejected vector decoded", vector.Name)
			}
		default:
			t.Fatalf("%s: unknown expectation %q", vector.Name, vector.Expect)
		}
		checked++
		families[vector.Family]++
	}
	if readerAccepted < 21 {
		t.Fatalf("reader vectors = %d, want the 21 reader: accept vectors", readerAccepted)
	}
	if checked != len(fixture.Vectors) || len(families) != 18 {
		t.Fatalf("checked %d of %d vectors over %d families, want every vector over 18 families", checked, len(fixture.Vectors), len(families))
	}
	t.Logf("checked %d mail-mode vectors over %d families", checked, len(families))
}

func TestMailModeCredentialRequestsNeverFormatSecrets(t *testing.T) {
	request := GoogleTokenImportRequest{ExpectedProviderIdentity: "ada@example.test", RefreshToken: "1//refresh-secret"}
	for _, text := range []string{fmt.Sprint(request), fmt.Sprintf("%+v", request), fmt.Sprintf("%#v", request)} {
		if strings.Contains(text, "refresh-secret") {
			t.Fatalf("secret formatted: %s", text)
		}
	}
}

func TestMailModeCredentialRequestsRedactEveryFormatter(t *testing.T) {
	logical := mailModeTestLogical(7)
	archive := "Archive"
	google := GoogleTokenImportRequest{ExpectedProviderIdentity: "ada@example.test", LogicalMailboxID: logical, RefreshToken: "1//refresh-secret"}
	imap := IMAPProviderImportRequest{
		ExpectedProviderIdentity: "grace@example.test", IMAP: MailEndpoint{Host: "imap.example.test", Port: 993, Security: "implicit_tls"},
		SMTP: MailEndpoint{Host: "smtp.example.test", Port: 587, Security: "starttls"}, LogicalMailboxID: logical,
		Password: "app-password-secret", Username: "grace-login-secret",
		Roles: MailboxRolePaths{Archive: &archive, Drafts: "Drafts", Inbox: "INBOX", Sent: "Sent", Trash: "Trash"},
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	logger.Info("import", "google", google, "imap", imap, "pointer", &imap)
	texts := []string{logs.String()}
	for _, value := range []any{google, &google, imap, &imap, struct{ Nested IMAPProviderImportRequest }{imap}} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d", "%T"} {
			texts = append(texts, fmt.Sprintf(verb, value))
		}
		texts = append(texts, fmt.Sprint(value), fmt.Sprintln(value))
	}
	for _, text := range texts {
		for _, secret := range []string{"refresh-secret", "app-password-secret", "grace-login-secret", "example.test"} {
			if strings.Contains(text, secret) {
				t.Fatalf("formatted credential request revealed %q: %s", secret, text)
			}
		}
	}
	if !strings.Contains(logs.String(), redactedIMAPProviderImportRequest) || fmt.Sprint(google) != redactedGoogleTokenImportRequest {
		t.Fatalf("redacted form is not fixed: %s", logs.String())
	}
}

func TestMailModeGoEncodingMatchesNativeGoogleImportBytes(t *testing.T) {
	encoded, err := EncodeGoogleTokenImportRequestV1(GoogleTokenImportRequest{ExpectedProviderIdentity: "ada@example.test", LogicalMailboxID: mailModeTestLogical(7), RefreshToken: "1//refresh-secret"})
	want := `{"expectedProviderIdentity":"ada@example.test","kind":"node-sync.google-token-import-request.v1","logicalMailboxID":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc","refreshToken":"1//refresh-secret"}`
	if err != nil || string(encoded) != want {
		t.Fatalf("encoded=%s err=%v", encoded, err)
	}
	capabilities, err := EncodeMailCapabilitiesV1(MailCapabilities{GoogleImport: true, MultiAccount: true})
	if err != nil || string(capabilities) != `{"googleImport":true,"imapImport":false,"kind":"node-sync.mail-capabilities.v1","mirrorCoordinates":false,"multiAccount":true,"version":"1"}` {
		t.Fatalf("capabilities=%s err=%v", capabilities, err)
	}
}

func TestMailModeEncodersNormalizeCollectionsAndRejectInvalidValues(t *testing.T) {
	a, b := mailModeTestLogical(7), mailModeTestLogical(8)
	accounts, err := EncodeMailAccountsResultV1(MailAccountsResult{})
	if !errors.Is(err, ErrInvalidWire) {
		t.Fatalf("accounts without primary state = %s, %v; want invalid", accounts, err)
	}
	accounts, err = EncodeMailAccountsResultV1(MailAccountsResult{PrimaryState: MailPrimaryNone})
	if err != nil || string(accounts) != `{"accounts":[],"kind":"node-sync.mail-accounts-result.v1","primaryState":"none"}` {
		t.Fatalf("empty accounts=%s err=%v", accounts, err)
	}
	result, err := EncodeMirrorCoordinatesResultV1(MirrorCoordinatesResult{Records: []MirrorCoordinate{{MessageID: "m1", Memberships: []MirrorMembership{{LogicalMailboxID: a, MailboxPath: "INBOX", UID: 4294967295, UIDValidity: 1}}}}})
	if err != nil || string(result) != `{"kind":"node-sync.mirror-coordinates-result.v1","records":[{"memberships":[{"flags":[],"logicalMailboxID":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc","mailboxPath":"INBOX","uid":"4294967295","uidValidity":"1"}],"messageID":"m1","rfcMessageID":null}]}` {
		t.Fatalf("coordinates=%s err=%v", result, err)
	}
	endpoint := MailEndpoint{Host: "imap.example.test", Port: 993, Security: "implicit_tls"}
	roles := MailboxRolePaths{Drafts: "Drafts", Inbox: "INBOX", Sent: "Sent", Trash: "Trash"}
	imap := IMAPProviderImportRequest{ExpectedProviderIdentity: "ada@example.test", IMAP: endpoint, SMTP: endpoint, LogicalMailboxID: a, Password: "p", Username: "u", Roles: roles}
	account := func(logical identity.LogicalMailboxID, identity string, primary bool) MailAccount {
		return MailAccount{LogicalMailboxID: logical, ProviderIdentity: identity, Primary: primary, ProviderKind: "gmail", State: MailAccountReady}
	}
	withIMAP := func(change func(*IMAPProviderImportRequest)) IMAPProviderImportRequest {
		value := imap
		change(&value)
		return value
	}
	duplicateRole := "INBOX"
	failures := map[string]func() error{
		"zero logical mailbox": func() error {
			_, err := EncodeProviderRemoveRequestV1(ProviderRemoveRequest{ExpectedProviderIdentity: "ada@example.test"})
			return err
		},
		"upper-case identity": func() error {
			_, err := EncodeProviderRemoveRequestV1(ProviderRemoveRequest{ExpectedProviderIdentity: "Ada@example.test", LogicalMailboxID: a})
			return err
		},
		"refresh token line feed": func() error {
			_, err := EncodeGoogleTokenImportRequestV1(GoogleTokenImportRequest{ExpectedProviderIdentity: "ada@example.test", LogicalMailboxID: a, RefreshToken: "a\nb"})
			return err
		},
		"oversized refresh token": func() error {
			_, err := EncodeGoogleTokenImportRequestV1(GoogleTokenImportRequest{ExpectedProviderIdentity: "ada@example.test", LogicalMailboxID: a, RefreshToken: strings.Repeat("x", 16385)})
			return err
		},
		"zero port": func() error {
			_, err := EncodeIMAPProviderImportRequestV1(withIMAP(func(v *IMAPProviderImportRequest) { v.SMTP.Port = 0 }))
			return err
		},
		"unknown security": func() error {
			_, err := EncodeIMAPProviderImportRequestV1(withIMAP(func(v *IMAPProviderImportRequest) { v.IMAP.Security = "tls" }))
			return err
		},
		"upper-case host": func() error {
			_, err := EncodeIMAPProviderImportRequestV1(withIMAP(func(v *IMAPProviderImportRequest) { v.IMAP.Host = "IMAP.example.test" }))
			return err
		},
		"duplicate role path": func() error {
			_, err := EncodeIMAPProviderImportRequestV1(withIMAP(func(v *IMAPProviderImportRequest) { v.Roles.Archive = &duplicateRole }))
			return err
		},
		"two primaries": func() error {
			_, err := EncodeMailAccountsResultV1(MailAccountsResult{Accounts: []MailAccount{account(a, "ada@example.test", true), account(b, "grace@example.test", true)}, PrimaryState: MailPrimaryAvailable})
			return err
		},
		"no primary": func() error {
			_, err := EncodeMailAccountsResultV1(MailAccountsResult{Accounts: []MailAccount{account(a, "ada@example.test", false)}, PrimaryState: MailPrimaryAvailable})
			return err
		},
		"unavailable primary listed": func() error {
			_, err := EncodeMailAccountsResultV1(MailAccountsResult{Accounts: []MailAccount{account(a, "ada@example.test", true)}, PrimaryState: MailPrimaryUnavailable})
			return err
		},
		"none with accounts": func() error {
			_, err := EncodeMailAccountsResultV1(MailAccountsResult{Accounts: []MailAccount{account(a, "ada@example.test", false)}, PrimaryState: MailPrimaryNone})
			return err
		},
		"foreign assignment": func() error {
			value := account(a, "ada@example.test", true)
			value.Assignments = []DiscoveredMailbox{{DisplayName: "Inbox", LogicalMailboxID: &b, MailboxHandle: "h", Role: "inbox"}}
			_, err := EncodeMailAccountsResultV1(MailAccountsResult{Accounts: []MailAccount{value}, PrimaryState: MailPrimaryAvailable})
			return err
		},
		"change of a waiting account": func() error {
			id := "m1"
			_, err := EncodeMailDeltaPageV1(MailDeltaPage{Changes: []Change{{Kind: "tombstoned", LogicalMailboxID: b, MessageID: &id}}, Revision: "1", WaitingAccounts: []identity.LogicalMailboxID{b}})
			return err
		},
		"unsorted waiting accounts": func() error {
			_, err := EncodeMailDeltaPageV1(MailDeltaPage{Revision: "1", WaitingAccounts: []identity.LogicalMailboxID{b, a}})
			return err
		},
		"unknown import state": func() error {
			_, err := EncodeProviderImportResultV1(ProviderImportResult{LogicalMailboxID: a, ProviderIdentity: "ada@example.test", State: "merged"})
			return err
		},
		"unknown removal state": func() error {
			_, err := EncodeProviderRemoveResultV1(ProviderRemoveResult{LogicalMailboxID: a, State: "deleted"})
			return err
		},
		"page limit": func() error {
			_, err := EncodeAccountSnapshotRequestV1(AccountSnapshotRequest{Limit: 201, LogicalMailboxID: a})
			return err
		},
		"unsorted message IDs": func() error {
			_, err := EncodeMirrorCoordinatesRequestV1(MirrorCoordinatesRequest{MessageIDs: []string{"m2", "m1"}})
			return err
		},
		"empty message IDs": func() error {
			_, err := EncodeMirrorCoordinatesRequestV1(MirrorCoordinatesRequest{})
			return err
		},
		"zero UID": func() error {
			_, err := EncodeMirrorCoordinatesResultV1(MirrorCoordinatesResult{Records: []MirrorCoordinate{{MessageID: "m1", Memberships: []MirrorMembership{{LogicalMailboxID: a, MailboxPath: "INBOX", UIDValidity: 1}}}}})
			return err
		},
		"unsorted memberships": func() error {
			_, err := EncodeMirrorCoordinatesResultV1(MirrorCoordinatesResult{Records: []MirrorCoordinate{{MessageID: "m1", Memberships: []MirrorMembership{
				{LogicalMailboxID: b, MailboxPath: "INBOX", UID: 1, UIDValidity: 1}, {LogicalMailboxID: a, MailboxPath: "INBOX", UID: 1, UIDValidity: 1},
			}}}})
			return err
		},
	}
	for name, run := range failures {
		if err := run(); !errors.Is(err, ErrInvalidWire) {
			t.Errorf("%s: err=%v, want ErrInvalidWire", name, err)
		}
	}
}
func TestVectorMailModeSchemaMatchesProtocolAndFixtureFamilies(t *testing.T) {
	authoritative, err := os.ReadFile(nodeSyncFixturePath(t, "node-sync-mail-mode.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(authoritative, mailModeSchemaJSON) {
		t.Fatal("mailmode/mail_mode_schema.json differs from Protocol/node-sync-v1/node-sync-mail-mode.schema.json")
	}
	var fixture struct {
		Families map[string]string
		Vectors  []struct{ Family, Expect string }
	}
	fixture.Families = map[string]string{}
	for _, file := range []string{"mail-mode-v1.json", "mailbox-page-request-v1.json", "view-page-request-v1.json"} {
		raw, err := os.ReadFile(nodeSyncFixturePath(t, "fixtures", file))
		if err != nil {
			t.Fatal(err)
		}
		var one struct {
			Families map[string]string
			Vectors  []struct{ Family, Expect string }
		}
		if err := json.Unmarshal(raw, &one); err != nil {
			t.Fatal(err)
		}
		for family, kind := range one.Families {
			if _, twice := fixture.Families[family]; twice {
				t.Fatalf("family %s is in two fixtures", family)
			}
			fixture.Families[family] = kind
		}
		fixture.Vectors = append(fixture.Vectors, one.Vectors...)
	}
	if len(fixture.Families) != 18 || len(loadedMailModeSchema.families) != 18 {
		t.Fatalf("families fixture=%d schema=%d", len(fixture.Families), len(loadedMailModeSchema.families))
	}
	outcomes := map[string]map[string]bool{}
	for family, kind := range fixture.Families {
		if loadedMailModeSchema.families[kind] != family {
			t.Fatalf("fixture family %s kind %s is not a schema family", family, kind)
		}
		outcomes[family] = map[string]bool{}
	}
	for _, vector := range fixture.Vectors {
		if outcomes[vector.Family] == nil {
			t.Fatalf("vector for unknown family %s", vector.Family)
		}
		outcomes[vector.Family][vector.Expect] = true
	}
	for family, seen := range outcomes {
		if !seen["accept"] || !seen["reject"] {
			t.Fatalf("family %s lacks accept or reject vectors", family)
		}
	}
}

func mailModeTestLogical(value byte) identity.LogicalMailboxID {
	var result identity.LogicalMailboxID
	for index := range result {
		result[index] = value
	}
	return result
}

// roundTripMailModeFamily decodes one vector with the family's strict
// decoder and re-encodes the typed value with the family's encoder.
// readMailModeFamily is the forward-compatible reader of a relaxed family (err is the reader's), then the strict
// encoder (canonical is nil when it refuses what was read, an unknown state or reason); relaxed is false for a family
// the device reads strictly.
func readMailModeFamily(family string, wire []byte) (canonical []byte, err error, relaxed bool) {
	switch family {
	case "mailCapabilities":
		value, err := ReadMailCapabilitiesV1(wire)
		if err != nil {
			return nil, err, true
		}
		canonical, _ = EncodeMailCapabilitiesV1(value)
		return canonical, nil, true
	case "mailAccountsResult":
		value, err := ReadMailAccountsResultV1(wire)
		if err != nil {
			return nil, err, true
		}
		canonical, _ = EncodeMailAccountsResultV1(value)
		return canonical, nil, true
	case "googleProviderCapabilities":
		value, err := ReadGoogleProviderCapabilitiesV1(wire)
		if err != nil {
			return nil, err, true
		}
		canonical, _ = EncodeGoogleProviderCapabilitiesV1(value)
		return canonical, nil, true
	case "providerImportResult":
		value, err := ReadProviderImportResultV1(wire)
		if err != nil {
			return nil, err, true
		}
		canonical, _ = EncodeProviderImportResultV1(value)
		return canonical, nil, true
	case "mailDeltaPage":
		// Strict, except that a change of an unknown kind is left out.
		value, _, err := ReadMailDeltaPageV1(wire)
		if err != nil {
			return nil, err, true
		}
		canonical, _ = EncodeMailDeltaPageV1(value)
		return canonical, nil, true
	}
	return nil, nil, false
}

func roundTripMailModeFamily(family string, wire []byte) ([]byte, error) {
	switch family {
	case "mailCapabilities":
		value, err := DecodeMailCapabilitiesV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeMailCapabilitiesV1(value)
	case "mailAccountsResult":
		value, err := DecodeMailAccountsResultV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeMailAccountsResultV1(value)
	case "googleTokenImportRequest":
		value, err := DecodeGoogleTokenImportRequestV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeGoogleTokenImportRequestV1(value)
	case "imapProviderImportRequest":
		value, err := DecodeIMAPProviderImportRequestV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeIMAPProviderImportRequestV1(value)
	case "providerImportResult":
		value, err := DecodeProviderImportResultV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeProviderImportResultV1(value)
	case "providerRemoveRequest":
		value, err := DecodeProviderRemoveRequestV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeProviderRemoveRequestV1(value)
	case "providerRemoveResult":
		value, err := DecodeProviderRemoveResultV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeProviderRemoveResultV1(value)
	case "accountSnapshotRequest":
		value, err := DecodeAccountSnapshotRequestV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeAccountSnapshotRequestV1(value)
	case "mirrorCoordinatesRequest":
		value, err := DecodeMirrorCoordinatesRequestV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeMirrorCoordinatesRequestV1(value)
	case "mirrorCoordinatesResult":
		value, err := DecodeMirrorCoordinatesResultV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeMirrorCoordinatesResultV1(value)
	case "mailDeltaPage":
		value, err := DecodeMailDeltaPageV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeMailDeltaPageV1(value)
	case "googleProviderCapabilities":
		value, err := DecodeGoogleProviderCapabilitiesV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeGoogleProviderCapabilitiesV1(value)
	case "googleAuthorizeRequest":
		value, err := DecodeGoogleAuthorizeRequestV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeGoogleAuthorizeRequestV1(value)
	case "gmailPasswordImportRequest":
		value, err := DecodeGmailPasswordImportRequestV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeGmailPasswordImportRequestV1(value)
	case "microsoftProviderCapabilities":
		value, err := DecodeMicrosoftProviderCapabilitiesV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeMicrosoftProviderCapabilitiesV1(value)
	case "microsoftAuthorizeRequest":
		value, err := DecodeMicrosoftAuthorizeRequestV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeMicrosoftAuthorizeRequestV1(value)
	case "mailboxPageRequest":
		value, err := DecodeMailboxPageRequestV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeMailboxPageRequestV1(value)
	case "viewPageRequest":
		value, err := DecodeViewPageRequestV1(wire)
		if err != nil {
			return nil, err
		}
		return EncodeViewPageRequestV1(value)
	}
	return nil, fmt.Errorf("unknown mail-mode family %q", family)
}
func TestGoogleAuthorizeRequestIsCanonicalLoopbackOnlyAndRedacted(t *testing.T) {
	request := GoogleAuthorizeRequest{
		AuthorizationCode: "4/synthetic-code-marker", CodeVerifier: "verifier-marker-" + strings.Repeat("v", 30),
		ExpectedProviderIdentity: "ada@example.test", LogicalMailboxID: mailModeTestLogical(7), RedirectURI: "http://127.0.0.1:49152/oauth/mail/google",
	}
	encoded, err := EncodeGoogleAuthorizeRequestV1(request)
	want := `{"authorizationCode":"4/synthetic-code-marker","codeVerifier":"verifier-marker-vvvvvvvvvvvvvvvvvvvvvvvvvvvvvv","expectedProviderIdentity":"ada@example.test","kind":"node-sync.google-authorize-request.v1","logicalMailboxID":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc","redirectURI":"http://127.0.0.1:49152/oauth/mail/google"}`
	if err != nil || string(encoded) != want {
		t.Fatalf("encoded=%s err=%v", encoded, err)
	}
	if decoded, err := DecodeGoogleAuthorizeRequestV1(encoded); err != nil || decoded != request {
		t.Fatalf("decoded=%v err=%v", decoded, err)
	}
	ipv6 := request
	ipv6.RedirectURI = "http://[::1]:8080/"
	if _, err := EncodeGoogleAuthorizeRequestV1(ipv6); err != nil {
		t.Fatalf("IPv6 loopback redirect refused: %v", err)
	}
	for _, redirect := range []string{"https://127.0.0.1:8080/", "http://localhost:8080/", "http://example.test:8080/", "http://127.0.0.1:80/", "http://127.0.0.1:8080", "http://127.0.0.1:8080/?x=1", "plainpost://oauth"} {
		bad := request
		bad.RedirectURI = redirect
		if _, err := EncodeGoogleAuthorizeRequestV1(bad); err == nil {
			t.Fatalf("redirect %q encoded", redirect)
		}
		wire := strings.Replace(want, "http://127.0.0.1:49152/oauth/mail/google", redirect, 1)
		if _, err := DecodeGoogleAuthorizeRequestV1([]byte(wire)); err == nil {
			t.Fatalf("redirect %q decoded", redirect)
		}
	}
	for _, verifier := range []string{"short", strings.Repeat("v", 129), strings.Repeat("v", 42) + "+"} {
		bad := request
		bad.CodeVerifier = verifier
		if _, err := EncodeGoogleAuthorizeRequestV1(bad); err == nil {
			t.Fatalf("verifier %q encoded", verifier)
		}
	}

	var logs bytes.Buffer
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("authorize", "request", request, "pointer", &request)
	texts := []string{logs.String()}
	for _, value := range []any{request, &request, struct{ Nested GoogleAuthorizeRequest }{request}} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
			texts = append(texts, fmt.Sprintf(verb, value))
		}
	}
	for _, text := range texts {
		for _, secret := range []string{"synthetic-code-marker", "verifier-marker", "example.test", "49152"} {
			if strings.Contains(text, secret) {
				t.Fatalf("formatted authorize request revealed %q: %s", secret, text)
			}
		}
	}
	if fmt.Sprint(request) != redactedGoogleAuthorizeRequest {
		t.Fatalf("redacted form is not fixed: %s", fmt.Sprint(request))
	}
}

func TestGoogleProviderCapabilitiesIsItsOwnClosedFamily(t *testing.T) {
	for value, want := range map[bool]string{
		true:  `{"googleAuthorize":true,"kind":"node-sync.google-provider-capabilities.v1"}`,
		false: `{"googleAuthorize":false,"kind":"node-sync.google-provider-capabilities.v1"}`,
	} {
		encoded, err := EncodeGoogleProviderCapabilitiesV1(GoogleProviderCapabilities{GoogleAuthorize: value})
		if err != nil || string(encoded) != want {
			t.Fatalf("encoded=%s err=%v", encoded, err)
		}
		if decoded, err := DecodeGoogleProviderCapabilitiesV1(encoded); err != nil || decoded.GoogleAuthorize != value {
			t.Fatalf("decoded=%+v err=%v", decoded, err)
		}
	}
	// The client ID is published only by the calendar Google availability.
	if _, err := DecodeGoogleProviderCapabilitiesV1([]byte(`{"clientID":"desktop","googleAuthorize":true,"kind":"node-sync.google-provider-capabilities.v1"}`)); err == nil {
		t.Fatal("google provider capabilities accepted a client ID")
	}
	// The v1 mail capabilities family is closed and unchanged: deployed apps
	// reject unknown members, so the new flag lives in its own family.
	if _, err := DecodeMailCapabilitiesV1([]byte(`{"googleAuthorize":true,"googleImport":true,"imapImport":true,"kind":"node-sync.mail-capabilities.v1","mirrorCoordinates":true,"multiAccount":true,"version":"1"}`)); err == nil {
		t.Fatal("mail capabilities v1 accepted an unknown member")
	}
}

// A change of a kind this reader does not know is left out, counted, and the rest of the page is what the Node sent.
func TestReadMailDeltaPageLeavesOutUnknownKinds(t *testing.T) {
	known := `{"kind":"upsert","logicalMailboxID":"` + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)) + `","messageID":"m1","threadID":"t1"}`
	page := func(changes string) []byte {
		return []byte(`{"changes":[` + changes + `],"kind":"node-sync.mail-delta-page.v1","nextCursor":"cursor-2","revision":"9","waitingAccounts":[]}`)
	}
	got, skipped, err := ReadMailDeltaPageV1(page(`{"a":1,"kind":"assignment_changed"},` + known + `,{"kind":"comment_added"}`))
	if err != nil || skipped != 2 || len(got.Changes) != 1 || got.Changes[0].Kind != "upsert" || got.NextCursor != "cursor-2" || got.Revision != "9" {
		t.Fatalf("ReadMailDeltaPageV1() = %+v, skipped %d, %v", got, skipped, err)
	}
	if got, skipped, err = ReadMailDeltaPageV1(page(known)); err != nil || skipped != 0 || len(got.Changes) != 1 {
		t.Fatalf("a page of known kinds = %+v, skipped %d, %v", got, skipped, err)
	}
	if _, _, err := ReadMailDeltaPageV1(page(`{"kind":"assignment_changed"},{"kind":"upsert"}`)); err == nil {
		t.Fatal("a known kind out of shape was read because an unknown kind stood beside it")
	}
}
