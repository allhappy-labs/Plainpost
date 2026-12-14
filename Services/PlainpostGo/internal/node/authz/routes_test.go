package authz

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// routeSources are the packages that serve the Node's client listener: the client
// API, the trust, Central link and erase authorization routes beside it, and the HTTP
// server's unauthenticated routes. Every "/v1/" path they spell is a route.
var routeSources = []string{"../clientapi", "../accounttrust", "../centrallink", "../eraseauth", "../httpserver"}

// outboundPaths are "/v1/" literals in those packages that the Node calls on another
// service rather than serves.
var outboundPaths = map[string]string{
	"/v1/links/self":              "centrallink's client: Central's link route",
	"/v1/links/self/credential":   "centrallink's client: Central's link route",
	"/v1/links/self/recipients":   "centrallink's client: Central's link route",
	"/v1/links/self/entitlements": "centrallink's client: Central's link route",
}

// TestRouteTableIsComplete fails when a served path has no route in the table: a new
// route has to say which act it performs before it can ship.
func TestRouteTableIsComplete(t *testing.T) {
	literals := servedPathLiterals(t)
	if len(literals) < len(Routes)/2 {
		t.Fatalf("found %d path literals; the source scan is broken", len(literals))
	}
	table := append(append([]Route{}, Routes...), Unauthenticated...)
	for _, literal := range literals {
		if _, outbound := outboundPaths[literal.value]; outbound {
			continue
		}
		if !coveredByTable(table, literal.value) {
			t.Errorf("%s: %q is served but has no route in authz.Routes", literal.position, literal.value)
		}
	}
	// And the reverse: a route in the table is one a handler serves.
	for _, route := range table {
		if !servedBySource(literals, route.Pattern) {
			t.Errorf("route %s %s is in the table but no handler spells it", route.Method, route.Pattern)
		}
	}
}

// coveredByTable: an exact path matches a route, and a dispatch prefix ("/v1/mail/")
// leads to at least one route.
func coveredByTable(table []Route, literal string) bool {
	for _, route := range table {
		if strings.HasSuffix(literal, "/") {
			if strings.HasPrefix(route.Pattern, literal) {
				return true
			}
			continue
		}
		if Matches(route.Pattern, literal) {
			return true
		}
	}
	return false
}

// servedBySource: the pattern is spelled whole, or its fixed part starts with a
// dispatch prefix a handler spells (user records match "changes" after their prefix).
func servedBySource(literals []pathLiteral, pattern string) bool {
	fixed, _, _ := strings.Cut(pattern, "{")
	for _, literal := range literals {
		if literal.value == pattern || (strings.HasSuffix(literal.value, "/") && strings.HasPrefix(fixed, literal.value)) {
			return true
		}
	}
	return false
}

type pathLiteral struct {
	value, position string
}

func servedPathLiterals(t *testing.T) []pathLiteral {
	t.Helper()
	var literals []pathLiteral
	files := token.NewFileSet()
	for _, directory := range routeSources {
		names, err := filepath.Glob(filepath.Join(directory, "*.go"))
		if err != nil || len(names) == 0 {
			t.Fatalf("no sources in %s: %v", directory, err)
		}
		for _, name := range names {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			source, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			file, err := parser.ParseFile(files, name, source, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(file, func(node ast.Node) bool {
				literal, ok := node.(*ast.BasicLit)
				if !ok || literal.Kind != token.STRING {
					return true
				}
				value, err := strconv.Unquote(literal.Value)
				if err == nil && strings.HasPrefix(value, "/v1/") {
					literals = append(literals, pathLiteral{value: value, position: files.Position(literal.Pos()).String()})
				}
				return true
			})
		}
	}
	return literals
}

func TestRouteTableIsWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, route := range Routes {
		key := route.Method + " " + route.Pattern
		if seen[key] {
			t.Errorf("%s is listed twice", key)
		}
		seen[key] = true
		if _, ok := matrix[route.Act]; !ok {
			t.Errorf("%s performs %q, which the matrix doesn't know", key, route.Act)
		}
		if route.Family == 0 {
			t.Errorf("%s has no problem family", key)
		}
		switch route.Method {
		case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete:
		default:
			t.Errorf("%s: unexpected method", key)
		}
		// No two routes answer the same request: Lookup's first match is the only one.
		concrete := strings.NewReplacer("{", "", "}", "").Replace(route.Pattern)
		for _, other := range Routes {
			if other != route && other.Method == route.Method && Matches(other.Pattern, concrete) {
				t.Errorf("%s and %s %s overlap", key, other.Method, other.Pattern)
			}
		}
	}
	for _, route := range Unauthenticated {
		if _, found := Lookup(route.Method, strings.NewReplacer("{", "", "}", "").Replace(route.Pattern)); found {
			t.Errorf("unauthenticated %s %s is also an authenticated route", route.Method, route.Pattern)
		}
	}
}

func TestLookup(t *testing.T) {
	cases := []struct {
		method, path string
		act          Act
		found        bool
	}{
		{http.MethodGet, "/v1/account/data-export", ActAccountExport, true},
		{http.MethodPost, "/v1/account/data-export", "", false},
		{http.MethodPost, "/v1/operations/backup", ActBackup, true},
		{http.MethodPost, "/v1/operations/erase", ActTenantErase, true},
		{http.MethodPost, "/v1/account/erase-authorization", ActTenantErase, true},
		{http.MethodPost, "/v1/account/erase-schedule/cancel", ActEraseCancel, true},
		{http.MethodGet, "/v1/mailboxes/assignments", ActMailRead, true},
		{http.MethodPut, "/v1/mailboxes/assignments", ActProvidersConfigure, true},
		{http.MethodGet, "/v1/messages/abc", ActMailRead, true},
		{http.MethodGet, "/v1/messages/", "", false},
		{http.MethodGet, "/v1/messages/a/b", "", false},
		{http.MethodPut, "/v1/user-records/template.v1/r1", ActSettingsChange, true},
		{http.MethodPost, "/v1/user-records/changes", ActMailRead, true},
		{http.MethodPost, "/v1/conversation-objects/changes", ActMailRead, true},
		{http.MethodPost, "/v1/conversation-objects/write", ActMailChange, true},
		{http.MethodGet, "/v1/conversation-objects/changes", "", false},
		{http.MethodPost, "/v1/conversation-objects/other", "", false},
		{http.MethodGet, "/v1/mail/messages/m/x", ActMailRead, true},
		{http.MethodGet, "/v1/mail/messages/m/", "", false},
		{http.MethodGet, "/v1/trust/join-offers/o", ActTrustRead, true},
		{http.MethodPost, "/v1/central/link/deletion-order", ActTenantErase, true},
		{http.MethodPost, "/v1/unknown", "", false},
	}
	for _, test := range cases {
		route, found := Lookup(test.method, test.path)
		if found != test.found || route.Act != test.act {
			t.Errorf("%s %s = %q %v, want %q %v", test.method, test.path, route.Act, found, test.act, test.found)
		}
	}
}

// TestRouteActsSummary keeps the table's shape visible in test output (go test -v).
func TestRouteActsSummary(t *testing.T) {
	counts := map[Act]int{}
	for _, route := range Routes {
		counts[route.Act]++
	}
	acts := Acts()
	sort.Slice(acts, func(i, j int) bool { return acts[i] < acts[j] })
	for _, act := range acts {
		t.Logf("%-20s %d routes", act, counts[act])
	}
}
