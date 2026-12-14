package boundary

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	pathpkg "path"
	"path/filepath"
	"strings"
	"testing"
)

// The mail core (Spec A, A1) is shared by the Sync Node and, through the C ABI, the apps. The
// dependency runs one way: the Node imports the core, never the reverse, and the core reaches
// a store, a tenant or the environment only through its host ports (core/host).

// forbiddenForCore are the package trees no core package may depend on, tests included: the
// Node's internal tree and the Postgres drivers. modernc.org/sqlite bundles its own SQLite, and two
// SQLite copies in one process break POSIX locking (Spec A, A3), so it is forbidden everywhere.
var forbiddenForCore = []string{
	module + "/internal",
	"github.com/jackc/pgx",
	"github.com/lib/pq",
	"modernc.org/sqlite",
}

// coreStoreSQLite is the mail core's store, core-mail.sqlite: it links the platform's SQLite through
// github.com/mattn/go-sqlite3 (cgo) and uses database/sql (Spec A, A3; phase 4 plan, P4-a1).
const coreStoreSQLite = module + "/core/store/sqlite"

// coreCalendarSQLite is the device calendar's store, core-calendar.sqlite (phase 7 plan, decision 7): a separate
// package, so phase 6's hottest package stays untouched.
const coreCalendarSQLite = module + "/core/store/calendarsqlite"

// coreSQLPackages are the core packages allowed SQL, the allow-list TestOnlyCoreStoreSQLiteImportsSQL enforces.
var coreSQLPackages = []string{coreStoreSQLite, coreCalendarSQLite}

// sqlOnlyInCoreStore are what only coreSQLPackages may import directly. Other core packages reach the
// store through its ports (core/store); database/sql/driver alone is not listed: github.com/google/uuid
// imports it for its Scan/Value interfaces.
var sqlOnlyInCoreStore = []string{"github.com/mattn/go-sqlite3", "database/sql"}

// forbiddenForCoreProduction are forbidden in the core's production code only: tests may run a
// fixture process.
var forbiddenForCoreProduction = []string{"os/exec"}

func TestCoreImportsNoNodeDriverOrProcessPackage(t *testing.T) {
	deps := goList(t, "-deps", "./core/...")
	if len(under(deps, module+"/core")) == 0 {
		t.Fatal("go list -deps ./core/... lists no core package")
	}
	for _, prefix := range append(append([]string(nil), forbiddenForCore...), forbiddenForCoreProduction...) {
		for _, p := range under(deps, prefix) {
			t.Errorf("core (production) depends on %s", p)
		}
	}
}

func TestCoreTestsImportNoNodeOrDriverPackage(t *testing.T) {
	deps := goList(t, "-deps", "-test", "./core/...")
	for _, prefix := range forbiddenForCore {
		for _, p := range under(deps, prefix) {
			t.Errorf("core (tests included) depends on %s", p)
		}
	}
}

// TestOnlyCoreStoreSQLiteImportsSQL: no core package but the two stores (coreSQLPackages) imports the SQLite
// driver or database/sql, in its code or its tests. Each is compared exactly: a sub-package needs its own entry.
func TestOnlyCoreStoreSQLiteImportsSQL(t *testing.T) {
	imports := goListImports(t, "./core/...")
	allowed := map[string]bool{}
	for _, pkg := range coreSQLPackages {
		allowed[pkg] = true
	}
	found := map[string]bool{}
	for pkg, imported := range imports {
		if allowed[pkg] {
			found[pkg] = true
			continue
		}
		for _, p := range imported {
			for _, name := range sqlOnlyInCoreStore {
				if p == name || strings.HasPrefix(p, name+"/") {
					t.Errorf("%s imports %s: only %v may", pkg, p, coreSQLPackages)
				}
			}
		}
	}
	for _, pkg := range coreSQLPackages {
		if !found[pkg] {
			t.Fatalf("go list ./core/... doesn't list %s", pkg)
		}
	}
}

// TestNodeDoesNotDependOnCoreStoreSQLite: the Sync Node and every other package outside the core build
// with CGO_ENABLED=0, so none of them (tests included) depends on the core's SQLite store or its cgo
// driver (Spec A, A8).
func TestNodeDoesNotDependOnCoreStoreSQLite(t *testing.T) {
	var outside []string
	for _, p := range goList(t, "./...") {
		if len(under([]string{p}, module+"/core")) == 0 {
			outside = append(outside, p)
		}
	}
	if len(under(outside, module+"/internal")) == 0 {
		t.Fatal("go list ./... lists no internal package")
	}
	// internal/acceptance is where the core meets a real Node: its tests may open core files (P6-u1's user-record
	// sync against a live Node, built with the core's tags, opens core-mail.sqlite), and nothing ships it. Its own
	// (non-test) build is held to the rule like every other package; its tests are exempt only through the imports
	// they need (acceptanceSQLiteImports): every other import of theirs is held to the rule.
	const acceptance = module + "/internal/acceptance"
	var tested []string
	for _, p := range outside {
		if p != acceptance {
			tested = append(tested, p)
		}
	}
	deps := append(goList(t, append([]string{"-deps", "-test"}, tested...)...), goList(t, "-deps", acceptance)...)
	var acceptanceImports []string
	for _, p := range goListImports(t, acceptance)[acceptance] {
		if !acceptanceSQLiteImports[p] {
			acceptanceImports = append(acceptanceImports, p)
		}
	}
	if len(acceptanceImports) > 0 {
		deps = append(deps, goList(t, append([]string{"-deps"}, acceptanceImports...)...)...)
	}
	for _, prefix := range []string{coreStoreSQLite, coreCalendarSQLite, "github.com/mattn/go-sqlite3"} {
		for _, p := range under(deps, prefix) {
			t.Errorf("a package outside the core depends on %s", p)
		}
	}
}

// acceptanceSQLiteImports are the SQLite-linked packages internal/acceptance's tests may import (userrecords_test.go:
// the core's mail store, and the user-record sync over it).
var acceptanceSQLiteImports = map[string]bool{
	coreStoreSQLite:                         true,
	module + "/core/nodeclient/userrecords": true,
}

// goListImports maps each package matched by args to its direct imports, its tests' included.
func goListImports(t *testing.T, args ...string) map[string][]string {
	t.Helper()
	full := append([]string{"list", "-f",
		"{{.ImportPath}}{{range .Imports}} {{.}}{{end}}{{range .TestImports}} {{.}}{{end}}{{range .XTestImports}} {{.}}{{end}}"},
		args...)
	cmd := goCommand(t, full...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("go %s: %v: %s", strings.Join(full, " "), err, errb.String())
	}
	got := map[string][]string{}
	for _, line := range strings.Split(out.String(), "\n") {
		if f := strings.Fields(line); len(f) > 0 {
			got[f[0]] = f[1:]
		}
	}
	if len(got) == 0 {
		t.Fatalf("go %s: no output", strings.Join(full, " "))
	}
	return got
}

func TestModuleDoesNotPullInModerncSQLite(t *testing.T) {
	deps := goList(t, "-deps", "-test", "./...")
	for _, p := range under(deps, "modernc.org/sqlite") {
		t.Errorf("module (tests included) depends on %s", p)
	}
}

// environmentReaders are the identifiers that read the process environment, directly or
// underneath: the directory helpers read TMPDIR, HOME and XDG_*, and net/http's default client
// and transport (and the package functions that use them) read HTTP(S)_PROXY. The core gets its
// configuration from its host (Config, host ports, an Opener's HTTP client), never from the
// environment.
var environmentReaders = map[string]map[string]bool{
	"os": {
		"Getenv": true, "LookupEnv": true, "Environ": true, "ExpandEnv": true,
		"TempDir": true, "UserHomeDir": true, "UserCacheDir": true, "UserConfigDir": true,
	},
	"syscall": {"Getenv": true, "Environ": true},
	"net/http": {
		"ProxyFromEnvironment": true, "DefaultClient": true, "DefaultTransport": true,
		"Get": true, "Head": true, "Post": true, "PostForm": true,
	},
	"golang.org/x/net/http/httpproxy": {"FromEnvironment": true},
}

func TestCoreProductionCodeReadsNoEnvironment(t *testing.T) {
	root := filepath.Join(moduleRoot(t), "core")
	checked := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		checked++
		for _, use := range environmentReads(t, path) {
			rel, _ := filepath.Rel(moduleRoot(t), path)
			t.Errorf("%s reads the environment: %s", filepath.ToSlash(rel), use)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 50 {
		t.Fatalf("checked only %d core files under %s", checked, root)
	}
}

// environmentReads lists the environment-reading calls in one file, by its import names.
func environmentReads(t *testing.T, path string) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	names := map[string]string{} // local name → package path
	var dotted []string          // packages imported with `import . "…"`
	for _, imp := range file.Imports {
		p := strings.Trim(imp.Path.Value, "\"`")
		if _, watched := environmentReaders[p]; !watched {
			continue
		}
		name := pathpkg.Base(p)
		if imp.Name != nil {
			name = imp.Name.Name
		}
		switch name {
		case ".":
			dotted = append(dotted, p)
		case "_":
		default:
			names[name] = p
		}
	}
	var uses []string
	// A selector's field (x.Getenv), a struct field's name or a composite literal's key isn't a
	// dot-imported Getenv. Parents are visited first, so they're marked before the identifier.
	selected := map[*ast.Ident]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.Field:
			for _, name := range node.Names {
				selected[name] = true
			}
		case *ast.KeyValueExpr:
			if key, ok := node.Key.(*ast.Ident); ok {
				selected[key] = true
			}
		case *ast.SelectorExpr:
			selected[node.Sel] = true
			if ident, ok := node.X.(*ast.Ident); ok {
				if p, ok := names[ident.Name]; ok && environmentReaders[p][node.Sel.Name] {
					uses = append(uses, p+"."+node.Sel.Name)
				}
			}
		case *ast.Ident:
			if selected[node] {
				return true
			}
			for _, p := range dotted {
				if environmentReaders[p][node.Name] {
					uses = append(uses, p+"."+node.Name+" (dot-imported)")
				}
			}
		}
		return true
	})
	return uses
}

func TestEnvironmentReadsCatchesEachForm(t *testing.T) {
	dir := t.TempDir()
	for source, want := range map[string]int{
		"package x\nimport \"os\"\nvar _ = os.Getenv(\"A\")\n":                                           1,
		"package x\nimport o \"os\"\nvar _, _ = o.LookupEnv(\"A\")\nvar _ = o.Environ()\n":               2,
		"package x\nimport \"syscall\"\nvar _, _ = syscall.Getenv(\"A\")\n":                              1,
		"package x\nimport \"os\"\nvar _ = os.Getpid()\n":                                                0,
		"package x\nimport \"os\"\nvar _ = os.TempDir()\nvar _, _ = os.UserHomeDir()\n":                  2,
		"package x\nimport \"os\"\nvar _, _ = os.UserCacheDir()\nvar _, _ = os.UserConfigDir()\n":        2,
		"package x\nimport . \"os\"\nvar _ = Getenv(\"A\")\nvar _ = TempDir()\n":                         2,
		"package x\nimport . \"os\"\ntype t struct{ Getenv int }\nvar _ = t{}.Getenv\n":                  0,
		"package x\nimport \"net/http\"\nvar _ = http.DefaultClient\n":                                   1,
		"package x\nimport h \"net/http\"\nvar _ = h.ProxyFromEnvironment\nvar _ = h.DefaultTransport\n": 2,
		"package x\nimport \"net/http\"\nvar _, _ = http.Get(\"https://x.invalid\")\n":                   1,
		"package x\nimport \"net/http\"\nvar _ = &http.Client{}\n":                                       0,
	} {
		path := filepath.Join(dir, "x.go")
		if err := writeFile(path, source); err != nil {
			t.Fatal(err)
		}
		if got := environmentReads(t, path); len(got) != want {
			t.Errorf("environmentReads(%q) = %v, want %d", source, got, want)
		}
	}
}

func writeFile(path, contents string) error { return os.WriteFile(path, []byte(contents), 0o600) }

// abiOnlyPackages are the core's ABI packages (Spec A, A2/A8): the apps' C archive and its Go logic. The Sync
// Node imports the core directly and builds with CGO_ENABLED=0, so nothing outside them depends on them.
var abiOnlyPackages = []string{module + "/core/cmd", module + "/core/ffi"}

func TestNodeImportsNoCoreABIPackage(t *testing.T) {
	var outside []string
	for _, p := range goList(t, "./...") {
		if len(under([]string{p}, module+"/core/cmd")) == 0 && len(under([]string{p}, module+"/core/ffi")) == 0 {
			outside = append(outside, p)
		}
	}
	deps := goList(t, append([]string{"-deps", "-test"}, outside...)...)
	for _, prefix := range abiOnlyPackages {
		for _, p := range under(deps, prefix) {
			if !strings.HasSuffix(p, ".test") && !strings.HasSuffix(p, "_test") {
				t.Errorf("a package outside the core's ABI depends on %s", p)
			}
		}
	}
}

// TestOnlyCoreCmdUsesCgo keeps cgo in one place: core/cmd/libplainpostcore is the only core package with
// `import "C"`, so the rest of the core (and the Node) builds with CGO_ENABLED=0. core/store/sqlite links
// SQLite through mattn's cgo package without `import "C"` of its own; without cgo it builds, and its tests
// skip.
func TestOnlyCoreCmdUsesCgo(t *testing.T) {
	root := filepath.Join(moduleRoot(t), "core")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		file, parseErr := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if parseErr != nil {
			return parseErr
		}
		rel, _ := filepath.Rel(moduleRoot(t), path)
		rel = filepath.ToSlash(rel)
		for _, imp := range file.Imports {
			if imp.Path.Value == `"C"` && !strings.HasPrefix(rel, "core/cmd/") {
				t.Errorf("%s imports \"C\": cgo belongs in core/cmd only", rel)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestNodeSessionIsSharedByCoreAndNode: protocol/nodesession (the session envelope's model and transcript, phase 6
// decision 2) is imported by both the Node's sessionauth and the core's Node client, so it, tests included, depends
// on neither side: no Node internal package and no core package.
func TestNodeSessionIsSharedByCoreAndNode(t *testing.T) {
	deps := goList(t, "-deps", "-test", "./protocol/nodesession")
	if len(under(deps, module+"/protocol/nodesession")) == 0 {
		t.Fatal("go list -deps ./protocol/nodesession doesn't list protocol/nodesession")
	}
	for _, prefix := range []string{module + "/internal", module + "/core"} {
		for _, p := range under(deps, prefix) {
			t.Errorf("protocol/nodesession (tests included) depends on %s", p)
		}
	}
}
