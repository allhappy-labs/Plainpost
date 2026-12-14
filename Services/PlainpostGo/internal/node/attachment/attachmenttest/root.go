// Package attachmenttest provides fixtures for tests that build a filesystem
// attachment store from an absolute root.
package attachmenttest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Root returns a fresh, canonical, mode-0700 directory that the filesystem
// attachment store accepts as an absolute root, removed when t ends.
//
// The absolute-root constructor fails closed when any component above the
// root crosses onto another mount (deployments mount the data root and use the
// data-root-relative constructor instead). The default test temp directory
// sits on the root filesystem on macOS and in containers, but many Linux hosts
// mount /tmp as tmpfs. Root therefore uses PLAINPOST_TEST_TMPDIR when set,
// else prefers t.TempDir(), and falls back to /var/tmp and the user cache
// directory when that sits below a mount. With none usable it skips, naming
// the cause, rather than reporting the store's correct refusal as a failure.
func Root(t testing.TB) string {
	t.Helper()
	var bases []string
	if override := os.Getenv("PLAINPOST_TEST_TMPDIR"); override != "" {
		bases = append(bases, override)
	} else if root := canonical(t, t.TempDir()); !belowMount(root) {
		return private(t, root)
	}
	bases = append(bases, "/var/tmp")
	if cache, err := os.UserCacheDir(); err == nil {
		bases = append(bases, cache)
	}
	for _, base := range bases {
		base, err := filepath.EvalSymlinks(base)
		if err != nil || belowMount(filepath.Join(base, "child")) {
			continue
		}
		dir, err := os.MkdirTemp(base, "plainpost-attachment-test-")
		if err != nil {
			continue
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		return private(t, dir)
	}
	t.Skip("no temporary directory on the root filesystem for an attachment root: the temp directory is below a mount (such as a tmpfs /tmp), which the store correctly refuses; set PLAINPOST_TEST_TMPDIR to a directory on the root filesystem")
	return ""
}

func canonical(t testing.TB, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal("canonicalize attachment test root")
	}
	return resolved
}

func private(t testing.TB, root string) string {
	t.Helper()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal("restrict attachment test root")
	}
	return root
}

// belowMount reports whether a component of path above its final one lies on
// a different device than "/", which the absolute-root constructor rejects.
func belowMount(path string) bool {
	slash, ok := device("/")
	if !ok {
		return true
	}
	components := strings.Split(strings.TrimPrefix(path, "/"), "/")
	prefix := ""
	for _, component := range components[:len(components)-1] {
		prefix += "/" + component
		dev, ok := device(prefix)
		if !ok || dev != slash {
			return true
		}
	}
	return false
}
