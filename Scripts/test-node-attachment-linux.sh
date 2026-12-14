#!/usr/bin/env bash
# Runs the Linux-only parts of the Node attachment and tenant-erase tests.
#
# The filesystem blob store behaves differently on Linux (openat2 RESOLVE_BENEATH, directory
# descriptor offsets) than on the macOS machines the Go tests usually run on, so a macOS-only
# run can miss Linux bugs. This cross-compiles the test binaries for linux/<host arch> and runs
# each one in the pinned distroless image used by the hosted staging stack. The repository is
# mounted read-only at its host path, so the tests that read source files (they locate it with
# runtime.Caller) see the same tree and pass; the working directory is the package directory,
# as with `go test`. TMPDIR stays on the container's own root filesystem (no tmpfs):
# the filesystem store refuses a root that crosses a mount boundary. Needs Go and Docker; the image is pulled by digest if absent.
set -euo pipefail

readonly image='gcr.io/distroless/base-debian12:nonroot@sha256:63f52bd27b6aa6555f5d56500b70d7bb0afe51c654905be88a2c1cf967a77b1a'
readonly packages=(./internal/node/attachment/... ./internal/node/tenanterase/...)

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
go_dir="$repo_root/Services/PlainpostGo"

case "$(uname -m)" in
	arm64 | aarch64) goarch=arm64 ;;
	x86_64 | amd64) goarch=amd64 ;;
	*) echo "unsupported host architecture: $(uname -m)" >&2; exit 2 ;;
esac

out="$(mktemp -d "${TMPDIR:-/tmp}/plainpost-node-linux.XXXXXX")"
trap 'rm -rf "$out"' EXIT

cd "$go_dir"
import_paths=()
while IFS= read -r line; do import_paths+=("$line"); done < <(go list "${packages[@]}")
ran=0
for import_path in "${import_paths[@]}"; do
	rel="${import_path#*/services/}"
	dir="$go_dir/$rel"
	name="$(echo "$rel" | tr '/' '_')"
	CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" go test -c -o "$out/$name.test" "$import_path"
	[[ -f "$out/$name.test" ]] || continue # a package without tests
	echo "== $import_path (linux/$goarch)"
	docker run --rm --pull=missing \
		--cap-drop=ALL --security-opt=no-new-privileges \
		--mount "type=bind,src=$repo_root,dst=$repo_root,readonly" \
		--mount "type=bind,src=$out,dst=/linux-tests,readonly" \
		--workdir "$dir" \
		--env TMPDIR=/tmp \
		--entrypoint "/linux-tests/$name.test" \
		"$image" -test.count=1
	ran=$((ran + 1))
done
[[ "$ran" -gt 0 ]] || { echo "no test binaries ran" >&2; exit 1; }
echo "linux attachment and tenanterase tests passed ($ran packages)"
