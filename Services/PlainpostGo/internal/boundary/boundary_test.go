package boundary

import (
	"bytes"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
)

const module = "github.com/allhappy-labs/plainpost/services"

func moduleRoot(t *testing.T) string {
	t.Helper()
	cmd := exec.Command("go", "env", "GOMOD")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("go env GOMOD: %v: %s", err, errb.String())
	}
	mod := strings.TrimSpace(out.String())
	if mod == "" || mod == os.DevNull {
		t.Fatal("go env GOMOD is empty")
	}
	return filepath.Dir(mod)
}

// listTags are the build tags the core builds with (Scripts, the apps' cgo build). Without them a cgo `go list`
// skips every file marked `//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5`, and the boundary checks would never
// see those files' imports.
const listTags = "-tags=libsqlite3,sqlite_omit_load_extension"

// goCommand is a go command in the module root with the core's build tags (and no other GOFLAGS from the caller).
func goCommand(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("go", args...)
	cmd.Dir = moduleRoot(t)
	cmd.Env = append(os.Environ(), "GOFLAGS="+listTags)
	return cmd
}

// R7: the lists the boundary checks read see the tagged files: a known file built only with the core's tags is
// listed, and no ignored file's build constraint holds under those tags.
func TestBoundaryListsSeeTaggedFiles(t *testing.T) {
	const known = "internal/acceptance/userrecords_test.go"
	cmd := goCommand(t, "list", "-f", "{{range .IgnoredGoFiles}}ignored {{$.Dir}}/{{.}}\n{{end}}"+
		"{{range .TestGoFiles}}built {{$.Dir}}/{{.}}\n{{end}}{{range .XTestGoFiles}}built {{$.Dir}}/{{.}}\n{{end}}", "./...")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("go list: %v: %s", err, errb.String())
	}
	root := moduleRoot(t)
	sawKnown := false
	for _, line := range strings.Split(out.String(), "\n") {
		kind, file, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		if kind == "built" {
			sawKnown = sawKnown || file == filepath.Join(root, filepath.FromSlash(known))
			continue
		}
		if builtWithCoreTags(t, file) {
			t.Errorf("%s builds with the core's tags but the boundary's go list ignores it", file)
		}
	}
	if !sawKnown {
		t.Errorf("go list (%s) doesn't list %s, which builds with the core's tags", listTags, known)
	}
}

// builtWithCoreTags: file's //go:build line holds with the core's tags (listTags), cgo and this platform.
func builtWithCoreTags(t *testing.T, file string) bool {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	tags := map[string]bool{"cgo": true, runtime.GOOS: true, runtime.GOARCH: true, "unix": runtime.GOOS != "windows"}
	for _, tag := range strings.Split(strings.TrimPrefix(listTags, "-tags="), ",") {
		tags[tag] = true
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "package ") {
			break
		}
		if !constraint.IsGoBuild(line) {
			continue
		}
		expr, err := constraint.Parse(line)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		return expr.Eval(func(tag string) bool { return tags[tag] })
	}
	return false
}

func goList(t *testing.T, args ...string) []string {
	t.Helper()
	full := append([]string{"list", "-f", "{{.ImportPath}}"}, args...)
	cmd := goCommand(t, full...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("go %s: %v: %s", strings.Join(full, " "), err, errb.String())
	}
	set := map[string]bool{}
	for _, line := range strings.Split(out.String(), "\n") {
		f := strings.Fields(line)
		if len(f) > 0 {
			set[f[0]] = true
		}
	}
	if len(set) == 0 {
		t.Fatalf("go %s: no output", strings.Join(full, " "))
	}
	paths := make([]string, 0, len(set))
	for p := range set {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

func under(paths []string, prefix string) []string {
	var got []string
	for _, p := range paths {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			got = append(got, p)
		}
	}
	return got
}

func TestUnderMatchesWholePathSegments(t *testing.T) {
	got := under([]string{module + "/internal/central", module + "/internal/central/account",
		module + "/internal/centralx", module + "/protocol/account"}, module+"/internal/central")
	want := []string{module + "/internal/central", module + "/internal/central/account"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestSyncNodeBinaryDoesNotImportCentral(t *testing.T) {
	deps := goList(t, "-deps", "./cmd/plainpost-sync-node")
	for _, p := range under(deps, module+"/internal/central") {
		t.Errorf("sync node binary imports Central package %s", p)
	}
}

func TestOSSTreeTestsDoNotImportCentral(t *testing.T) {
	deps := goList(t, "-deps", "-test", "./...")
	for _, p := range under(deps, module+"/internal/central") {
		t.Errorf("OSS tree (tests included) imports Central package %s", p)
	}
	for _, p := range under(deps, hostedModule) {
		t.Errorf("OSS tree (tests included) imports hosted package %s", p)
	}
}

func TestProtocolTreeImportsNoInternalPackage(t *testing.T) {
	deps := goList(t, "-deps", "-test", "./protocol/...")
	for _, p := range under(deps, module+"/internal") {
		t.Errorf("public protocol tree imports internal package %s", p)
	}
}

const hostedModule = "github.com/allhappy-labs/plainpost/hosted"

func TestOSSModuleHoldsNoCentralCode(t *testing.T) {
	root := moduleRoot(t)
	for _, rel := range []string{"internal/central", "cmd/plainpost-api", "cmd/plainpost-verify-key-authority", "Dockerfile.api"} {
		if _, err := os.Stat(filepath.Join(root, rel)); err == nil {
			t.Errorf("OSS module holds Central path %s", rel)
		} else if !os.IsNotExist(err) {
			t.Errorf("stat %s: %v", rel, err)
		}
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly|parser.ParseComments)
		if err != nil {
			t.Errorf("parse %s: %v", path, err)
			return nil
		}
		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, "\"`")
			if p == hostedModule || strings.HasPrefix(p, hostedModule+"/") ||
				p == module+"/internal/central" || strings.HasPrefix(p, module+"/internal/central/") {
				t.Errorf("%s imports Central/hosted package %s", path, p)
			}
		}
		for _, cg := range f.Comments {
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, "//go:build") && strings.Contains(c.Text, "plainpost_oss") {
					t.Errorf("%s has build line mentioning plainpost_oss: %s", path, c.Text)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOSSModuleDoesNotRequireHosted(t *testing.T) {
	cmd := exec.Command("go", "list", "-m", "all")
	cmd.Dir = moduleRoot(t)
	cmd.Env = append(os.Environ(), "GOFLAGS=")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("go list -m all: %v: %s", err, errb.String())
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(line, hostedModule) {
			t.Errorf("OSS module requires hosted module: %s", line)
		}
	}
}
