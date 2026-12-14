package provider

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	providerImportPath     = "github.com/allhappy-labs/plainpost/services/core/provider"
	providertestImportPath = providerImportPath + "/providertest"
)

// The *ForTest seams (fixed endpoints, extra trust anchors) exist only for
// providertest and tests. No production file may call them or import
// providertest: production keeps the fixed provider endpoints and the system
// trust store.
func TestNoProductionFileUsesTheProviderTestSeams(t *testing.T) {
	seams := providerTestSeams(t)
	if len(seams) < 2 {
		t.Fatalf("found seams %v in testseams.go", seams)
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name := entry.Name(); name == "testdata" || name == "vendor" || strings.HasPrefix(name, ".") && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		relative, _ := filepath.Rel(root, path)
		relative = filepath.ToSlash(relative)
		if strings.HasPrefix(relative, "core/provider/providertest/") || relative == "core/provider/testseams.go" {
			return nil
		}
		source, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		checked++
		for _, problem := range seamUses(source, relative == "core/provider/"+filepath.Base(path), seams) {
			// The standalone fake provider is a test tool and a command: it may
			// import providertest (but still not call the seams itself).
			// The core's DebugStartIMAPFixture (debugHooks only) serves providertest to the bridge tests,
			// and the iPhone e2e's host fixture (a test command too) serves it to the simulator.
			if problem == "imports providertest" && (strings.HasPrefix(relative, "cmd/plainpost-provider-fake/") ||
				strings.HasPrefix(relative, "cmd/plainpost-ios-mail-fixture/") || relative == "core/ffi/debugimap.go") {
				continue
			}
			t.Errorf("%s: %s", relative, problem)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 100 {
		t.Fatalf("checked only %d files under %s", checked, root)
	}
}

// The guard itself catches each kind of use.
func TestTheSeamGuardCatchesUses(t *testing.T) {
	seams := providerTestSeams(t)
	for name, test := range map[string]struct {
		source     string
		inProvider bool
	}{
		"selector":     {source: `package main; import p "` + providerImportPath + `"; func f() { p.WithFixedEndpointsForTest("gmail", p.Endpoint{}, p.Endpoint{}) }`},
		"import":       {source: `package main; import _ "` + providertestImportPath + `"`},
		"same package": {source: `package provider; func f() { TrustCertificateForTest(nil) }`, inProvider: true},
	} {
		parsed, err := parser.ParseFile(token.NewFileSet(), name+".go", test.source, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		if len(seamUses(parsed, test.inProvider, seams)) == 0 {
			t.Fatalf("%s: the guard missed it", name)
		}
	}
}

func providerTestSeams(t *testing.T) map[string]bool {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), "testseams.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	seams := map[string]bool{}
	for _, declaration := range parsed.Decls {
		if function, ok := declaration.(*ast.FuncDecl); ok && function.Recv == nil && strings.HasSuffix(function.Name.Name, "ForTest") && ast.IsExported(function.Name.Name) {
			seams[function.Name.Name] = true
		}
	}
	return seams
}

// seamUses lists one file's imports of providertest and references to a seam:
// through the provider package's import name, or directly inside package
// provider.
func seamUses(source *ast.File, inProvider bool, seams map[string]bool) []string {
	var problems []string
	providerName := ""
	for _, spec := range source.Imports {
		path, _ := strconv.Unquote(spec.Path.Value)
		switch path {
		case providertestImportPath:
			problems = append(problems, "imports providertest")
		case providerImportPath:
			providerName = "provider"
			if spec.Name != nil {
				providerName = spec.Name.Name
			}
		}
	}
	ast.Inspect(source, func(node ast.Node) bool {
		switch typed := node.(type) {
		case *ast.SelectorExpr:
			if ident, ok := typed.X.(*ast.Ident); ok && providerName != "" && ident.Name == providerName && seams[typed.Sel.Name] {
				problems = append(problems, "uses provider."+typed.Sel.Name)
			}
		case *ast.Ident:
			if inProvider && seams[typed.Name] {
				problems = append(problems, "uses "+typed.Name)
			}
		}
		return true
	})
	return problems
}
