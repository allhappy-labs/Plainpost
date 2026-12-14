// Package identity defines the opaque identities shared by central and node services.
package identity

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAccountIDUsesFrozenUUIDBacking(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "identity.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, declaration := range file.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok || general.Tok != token.TYPE {
			continue
		}
		for _, specification := range general.Specs {
			typeSpecification, ok := specification.(*ast.TypeSpec)
			if !ok || typeSpecification.Name.Name != "AccountID" {
				continue
			}
			selector, ok := typeSpecification.Type.(*ast.SelectorExpr)
			if !ok {
				t.Fatalf("AccountID backing = %T, want uuid.UUID", typeSpecification.Type)
			}
			qualifier, ok := selector.X.(*ast.Ident)
			if !ok {
				t.Fatalf("AccountID backing qualifier = %T, want uuid", selector.X)
			}
			if qualifier.Name != "uuid" || selector.Sel.Name != "UUID" {
				t.Fatalf("AccountID backing = %s.%s, want uuid.UUID", qualifier.Name, selector.Sel.Name)
			}
			return
		}
	}
	t.Fatal("AccountID type declaration not found")
}

func TestAccountIDParsesOnlyCanonicalLowercaseUUID(t *testing.T) {
	const canonical = "00000000-0000-4000-8000-000000000001"
	id, err := ParseAccountID(canonical)
	if err != nil {
		t.Fatalf("ParseAccountID(%q) = %v", canonical, err)
	}
	if id.String() != canonical {
		t.Fatalf("AccountID.String() = %q, want %q", id.String(), canonical)
	}
	if _, err := ParseAccountID("00000000-0000-4000-8000-00000000000A"); err == nil {
		t.Fatal("ParseAccountID accepted an uppercase UUID spelling")
	}
}

func TestDeviceIDParsesOnlyCanonicalLowercaseUUID(t *testing.T) {
	const canonical = "00000000-0000-4000-8000-000000000002"
	id, err := ParseDeviceID(canonical)
	if err != nil {
		t.Fatalf("ParseDeviceID(%q) = %v", canonical, err)
	}
	if id.String() != canonical {
		t.Fatalf("DeviceID.String() = %q, want %q", id.String(), canonical)
	}
	if _, err := ParseDeviceID("00000000-0000-4000-8000-00000000000A"); err == nil {
		t.Fatal("ParseDeviceID accepted an uppercase UUID spelling")
	}
}

func TestClaimIDParsesOnlyCanonicalLowercaseUUID(t *testing.T) {
	const canonical = "00000000-0000-4000-8000-000000000003"
	id, err := ParseClaimID(canonical)
	if err != nil {
		t.Fatalf("ParseClaimID(%q) = %v", canonical, err)
	}
	if id.String() != canonical {
		t.Fatalf("ClaimID.String() = %q, want %q", id.String(), canonical)
	}
	if _, err := ParseClaimID("00000000-0000-4000-8000-00000000000A"); err == nil {
		t.Fatal("ParseClaimID accepted an uppercase UUID spelling")
	}
}

func TestTrustEpochRejectsZero(t *testing.T) {
	if _, err := NewTrustEpoch(0); err == nil {
		t.Fatal("NewTrustEpoch accepted zero")
	}
	epoch, err := NewTrustEpoch(1)
	if err != nil {
		t.Fatal(err)
	}
	if epoch.Uint64() != 1 {
		t.Fatalf("TrustEpoch.Uint64() = %d, want 1", epoch.Uint64())
	}
}

func TestAccountDeviceAndTrustEpochAreDistinctNamedTypes(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "identity.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"AccountID": "uuid.UUID", "DeviceID": "uuid.UUID", "TrustEpoch": "uint64"}
	found := map[string]string{}
	for _, declaration := range file.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok || general.Tok != token.TYPE {
			continue
		}
		for _, specification := range general.Specs {
			typeSpecification, ok := specification.(*ast.TypeSpec)
			if !ok {
				continue
			}
			if typeSpecification.Assign.IsValid() {
				t.Fatalf("%s must be a distinct named type, not an alias", typeSpecification.Name.Name)
			}
			switch value := typeSpecification.Type.(type) {
			case *ast.SelectorExpr:
				qualifier, _ := value.X.(*ast.Ident)
				if qualifier != nil {
					found[typeSpecification.Name.Name] = qualifier.Name + "." + value.Sel.Name
				}
			case *ast.Ident:
				found[typeSpecification.Name.Name] = value.Name
			}
		}
	}
	for name, backing := range want {
		if found[name] != backing {
			t.Fatalf("%s backing = %q, want %q", name, found[name], backing)
		}
	}
}

func TestSwiftProtocolRetainsMatchingDistinctIdentityVocabulary(t *testing.T) {
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("identity test source path unavailable")
	}
	path := filepath.Clean(filepath.Join(filepath.Dir(sourceFile), "../../../../Sources/PlainpostAccountProtocol/AccountModels.swift"))
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read Swift identity definitions: %v", err)
	}
	for _, name := range []string{"PlainpostAccountID", "AccountDeviceID", "AccountTrustEpoch"} {
		if !strings.Contains(string(source), "struct "+name) {
			t.Fatalf("Swift protocol no longer defines distinct %s", name)
		}
	}
}

func TestLogicalMailboxIDRequiresExactly32Bytes(t *testing.T) {
	if _, err := NewLogicalMailboxID(make([]byte, 31)); err == nil {
		t.Fatal("NewLogicalMailboxID accepted 31 bytes")
	}
	id, err := NewLogicalMailboxID(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if len(id.Bytes()) != 32 {
		t.Fatalf("LogicalMailboxID.Bytes() length = %d, want 32", len(id.Bytes()))
	}
}

func TestLogicalMailboxIDStringSpellingRoundTripsAndIsCanonical(t *testing.T) {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i + 1)
	}
	id, err := NewLogicalMailboxID(raw)
	if err != nil {
		t.Fatal(err)
	}
	encoded := EncodeLogicalMailboxID(id)
	if len(encoded) != 43 {
		t.Fatalf("encoded = %q", encoded)
	}
	parsed, err := ParseLogicalMailboxID(encoded)
	if err != nil || parsed != id {
		t.Fatalf("parsed = %v, %v", parsed, err)
	}
	for _, bad := range []string{"", encoded + "=", encoded[:42], EncodeLogicalMailboxID(LogicalMailboxID{}), "!" + encoded[1:]} {
		if _, err := ParseLogicalMailboxID(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}
