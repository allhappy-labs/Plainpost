package config

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestReleaseContractRejectsUnsafeInputs catches a release builder accepting a
// non-immutable source selector or an output path it could overwrite.
func TestReleaseContractRejectsUnsafeInputs(t *testing.T) {
	repository := repositoryRoot(t)
	builder := filepath.Join(repository, "Deploy", "sync-node", "scripts", "build-release.sh")
	verifier := filepath.Join(repository, "Deploy", "sync-node", "scripts", "verify-release.sh")
	schema := filepath.Join(repository, "Deploy", "sync-node", "release-manifest.schema.json")
	for _, path := range []string{builder, verifier, schema} {
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			t.Fatalf("required immutable release asset is unavailable: %s", filepath.Base(path))
		}
	}
	schemaBytes, err := os.ReadFile(schema)
	if err != nil {
		t.Fatal(err)
	}
	var parsedSchema map[string]any
	if err := json.Unmarshal(schemaBytes, &parsedSchema); err != nil || parsedSchema["$schema"] == "" {
		t.Fatalf("release manifest schema is malformed: %v", err)
	}
	for _, arguments := range [][]string{
		{"HEAD", "/private/tmp/plainpost-release-head/build-a"},
		{"0123456789012345678901234567890123456789", "relative-output"},
		{"0123456789012345678901234567890123456789", repository},
	} {
		command := exec.Command("bash", append([]string{builder}, arguments...)...)
		output, err := command.CombinedOutput()
		if err == nil {
			t.Fatalf("release builder accepted unsafe input %q: %s", arguments, output)
		}
	}
}

func TestReleaseContractCarriesCommitScopedBootstrapProvisioner(t *testing.T) {
	repository := repositoryRoot(t)
	builderBytes, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "build-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	verifierBytes, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "verify-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	builder, verifier := string(builderBytes), string(verifierBytes)
	for _, required := range []string{
		`git show "$commit:Deploy/sync-node/scripts/provision-owner-bootstrap.py"`,
		`chmod 0755 "$output/provision-owner-bootstrap.py"`,
		"provision-owner-bootstrap.py release-manifest.json",
	} {
		if !strings.Contains(builder, required) {
			t.Fatalf("release builder lacks commit-scoped bootstrap provisioner contract %q", required)
		}
	}
	for _, required := range []string{
		"provision-owner-bootstrap.py release-manifest.json",
		`git show "$commit:Deploy/sync-node/scripts/provision-owner-bootstrap.py"`,
		`cmp -s "$verification_workspace/provision-owner-bootstrap.py" "$release/provision-owner-bootstrap.py"`,
		`provisioner_mode=$(stat -f '%Lp' "$release/provision-owner-bootstrap.py" 2>/dev/null || true)`,
		`provisioner_mode=$(stat -c '%a' "$release/provision-owner-bootstrap.py")`,
		`[[ $provisioner_mode == 755 ]]`,
	} {
		if !strings.Contains(verifier, required) {
			t.Fatalf("release verifier lacks bootstrap provisioner contract %q", required)
		}
	}
}

func TestUnraidOwnerBootstrapDeliveryContract(t *testing.T) {
	repository := repositoryRoot(t)
	runbookBytes, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "runbooks", "unraid-install.md"))
	if err != nil {
		t.Fatal(err)
	}
	runbook := string(runbookBytes)
	for _, required := range []string{
		"exactly 22 private leaves",
		"public inventory is exactly six files",
		"node-bootstrap-verifier.json` | `65532`",
		"owner-bootstrap` directory are mode `0700`",
		"files remain mode `0600`",
		"Transfer only `node-bootstrap-verifier.json`",
		"rollback is roll-forward only",
		"preserve both databases, all application data, the exact local",
		"An older or\nimage-only release",
	} {
		if !strings.Contains(runbook, required) {
			t.Fatalf("Unraid owner-bootstrap runbook lacks %q", required)
		}
	}
}

func TestBootstrapProvisionerOutputLoadsThroughGoDescriptorDecoder(t *testing.T) {
	repository := repositoryRoot(t)
	identity := filepath.Join(t.TempDir(), "installation-identity.json")
	const identityWire = `{"kind":"sync-node.installation-identity.v1","nodeDeviceID":"11111111-1111-4111-8111-111111111111","signingPublicKey":"BGsX0fLhLEJH-Lzm5WOkQPJ3A32BLeszoPShOUXYmMKWT-NC4v4af5uO5-tKfA-eFivOM1drMV7Oy7ZAaDe_UfU","signingKeyDigest":"aYvqY9xEo0RmP_FCmuoQhC3ye2uZHvJYZrLGwCzcxb4"}` + "\n"
	if err := os.WriteFile(identity, []byte(identityWire), 0o600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "owner-bootstrap")
	command := exec.Command("python3", filepath.Join(repository, "Deploy", "sync-node", "scripts", "provision-owner-bootstrap.py"), identity, "https://node.tailnet.ts.net:18443", output)
	if receipt, err := command.CombinedOutput(); err != nil {
		t.Fatalf("bootstrap provisioner failed without exposing artifacts: %v (receipt bytes %d)", err, len(receipt))
	}
	descriptor, err := (Config{BootstrapVerifierFile: filepath.Join(output, "node-bootstrap-verifier.json")}).LoadBootstrapVerifier()
	if err != nil {
		t.Fatalf("real Go descriptor decoder rejected provisioner output: %v", err)
	}
	if descriptor.CanonicalOrigin != "https://node.tailnet.ts.net:18443" || descriptor.NodeDeviceID.String() != "11111111-1111-4111-8111-111111111111" || descriptor.Purpose != "genesis" {
		t.Fatal("decoded provisioner output lost its public installation binding")
	}
}

// TestReleaseContractVerifierRejectsUntrustedManifest catches a verifier that
// treats a syntactically plausible release claim as evidence without parsing
// and hashing its OCI archives.
func TestReleaseContractVerifierRejectsUntrustedManifest(t *testing.T) {
	repository := repositoryRoot(t)
	verifier := filepath.Join(repository, "Deploy", "sync-node", "scripts", "verify-release.sh")
	release := t.TempDir()
	manifest := `{
  "schema_version": 1,
  "source": {"commit":"0123456789012345678901234567890123456789","tree_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","created_utc":"2026-08-20T00:00:00Z","source_date_epoch":0},
  "platform":"linux/amd64", "required_user":"65532:65532",
  "migrations":{"central_account":"0066_drop_account_apple_digest.sql","sync_node":"0128_auto_done_record_retention.sql"},
  "images":{"api":{},"sync_node":{}}
}`
	if err := os.WriteFile(filepath.Join(release, "release-manifest.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("bash", verifier, release)
	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatalf("verifier trusted a manifest without OCI archives: %s", output)
	}
}

// TestReleaseContractVerifierNamesOnlyMismatchedEvidence keeps release
// diagnosis useful without leaking claimed or recomputed digest values.
func TestReleaseContractVerifierNamesOnlyMismatchedEvidence(t *testing.T) {
	repository := repositoryRoot(t)
	contents, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "verify-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(contents)
	if !strings.Contains(text, "evidence mismatch \\($image).\\($k)") {
		t.Fatal("verifier does not identify the mismatched evidence field")
	}
	if strings.Contains(text, "claimed evidence:") || strings.Contains(text, "recomputed evidence:") {
		t.Fatal("verifier diagnostic exposes evidence values")
	}
}

func TestReleaseContractVerifierNamesOnlyCanonicalSourceMismatches(t *testing.T) {
	repository := repositoryRoot(t)
	contents, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "verify-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(contents)
	for _, required := range []string{"--canonical-diagnostics", `printf '%s\n' "$canonical_diagnostics"`} {
		if !strings.Contains(text, required) {
			t.Fatalf("verifier lacks names-only canonical diagnostic %q", required)
		}
	}
	if strings.Contains(text, "canonical claimed") || strings.Contains(text, "canonical recomputed") {
		t.Fatal("verifier canonical diagnostic exposes evidence values")
	}
}

// TestReleaseContractVerifierNormalizesHyphenatedImageKeys catches a verifier
// comparing the sync-node archive against a nonexistent JSON key rather than
// the canonical sync_node manifest evidence.
func TestReleaseContractVerifierNormalizesHyphenatedImageKeys(t *testing.T) {
	repository := repositoryRoot(t)
	contents, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "verify-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contents), "manifest_image=${image//-/_}") {
		t.Fatal("verifier does not normalize archive image names to manifest keys")
	}
}

// TestReleaseContractVerifierLeavesReleaseDirectoryUntouched catches an
// offline verifier writing its recomputed evidence beside immutable artifacts.
func TestReleaseContractVerifierLeavesReleaseDirectoryUntouched(t *testing.T) {
	repository := repositoryRoot(t)
	contents, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "verify-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(contents)
	if !strings.Contains(text, "verification_workspace=$(mktemp -d") || strings.Contains(text, "inspect=$release/") {
		t.Fatal("verifier writes recomputed evidence into the release directory")
	}
}

// TestReleaseContractPinsNonRootAMD64Images catches a release image that can
// drift its base, compile for a different platform, or run as root.
func TestReleaseContractPinsNonRootAMD64Images(t *testing.T) {
	repository := repositoryRoot(t)
	name := "Dockerfile.sync-node"
	contents, err := os.ReadFile(filepath.Join(repository, "Services", "PlainpostGo", name))
	if err != nil {
		t.Fatal(err)
	}
	text := string(contents)
	for _, requirement := range []string{"FROM ", "@sha256:", "-trimpath", "USER 65532:65532", "org.opencontainers.image.revision"} {
		if !strings.Contains(text, requirement) {
			t.Fatalf("%s lacks release invariant %q", name, requirement)
		}
	}
	if strings.Contains(text, "USER root") || strings.Contains(text, "USER 0:") {
		t.Fatalf("%s permits a root runtime user", name)
	}
	for _, requirement := range []string{"FROM scratch", "AS runtime-assets", "/etc/ssl/certs/ca-certificates.crt"} {
		if !strings.Contains(text, requirement) {
			t.Fatalf("%s does not have the verified scratch runtime boundary %q", name, requirement)
		}
	}
	if !strings.Contains(text, "COPY --from=runtime-assets --chmod=0444") || !strings.Contains(text, "COPY --from=build --chown=65532:65532 --chmod=0755") {
		t.Fatalf("%s does not pin final-rootfs file modes", name)
	}
	// COPY --chmod applies to parents created in scratch too.  Building the
	// CA tree in one 0444 COPY therefore leaves etc/ssl/certs unreadable as
	// directories.  The rootfs assembly stage must create those parents as
	// root:root 0755 before replacing only the certificate with mode 0444.
	rootfsAssembly := []string{
		"FROM scratch AS runtime-rootfs",
		"COPY --from=runtime-assets --chmod=0755 /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt",
		"COPY --from=runtime-assets --chmod=0444 /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt",
		"FROM scratch",
		"COPY --from=runtime-rootfs / /",
	}
	position := 0
	for _, step := range rootfsAssembly {
		next := strings.Index(text[position:], step)
		if next < 0 {
			t.Fatalf("%s does not safely assemble final-rootfs directories: missing %q", name, step)
		}
		position += next + len(step)
	}
}

func TestReleaseContractPackagesPostgreSQL18BackupTools(t *testing.T) {
	repository := repositoryRoot(t)
	contents, err := os.ReadFile(filepath.Join(repository, "Services", "PlainpostGo", "Dockerfile.sync-node"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(contents)
	for _, required := range []string{
		"FROM postgres:18.6-bookworm@sha256:1c59e2c3c818eaa0f0628f695b36e7c9e362d6b219b36a54a32df645cbd7e1af AS postgres-runtime",
		"cp -L /usr/lib/postgresql/18/bin/pg_dump /runtime/usr/lib/postgresql/18/bin/pg_dump",
		"cp -L /usr/lib/postgresql/18/bin/pg_restore /runtime/usr/lib/postgresql/18/bin/pg_restore",
		"cp -L /usr/lib/postgresql/18/bin/pg_dump /runtime/usr/bin/pg_dump",
		"cp -L /usr/lib/postgresql/18/bin/pg_restore /runtime/usr/bin/pg_restore",
		"COPY --from=postgres-runtime /runtime/ /",
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("Sync Node Dockerfile lacks PostgreSQL 18 backup-tools invariant %q", required)
		}
	}
	for _, forbidden := range []string{
		"COPY --from=postgres-tools /lib/x86_64-linux-gnu/ /lib/x86_64-linux-gnu/",
		"COPY --from=postgres-tools /usr/lib/x86_64-linux-gnu/ /usr/lib/x86_64-linux-gnu/",
	} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("Sync Node Dockerfile copies an unbounded PostgreSQL runtime prefix %q", forbidden)
		}
	}
	if strings.Contains(text, "postgres:17-") || strings.Contains(text, "/usr/lib/postgresql/17/") {
		t.Fatal("Sync Node Dockerfile retains PostgreSQL 17 backup-tool packaging")
	}
}

func TestReleaseContractCarriesPostgreSQL18ToolsEvidence(t *testing.T) {
	repository := repositoryRoot(t)
	const digest = "sha256:1c59e2c3c818eaa0f0628f695b36e7c9e362d6b219b36a54a32df645cbd7e1af"
	for _, relative := range []string{"Deploy/sync-node/scripts/build-release.sh", "Deploy/sync-node/scripts/verify-release.sh"} {
		contents, err := os.ReadFile(filepath.Join(repository, relative))
		if err != nil {
			t.Fatal(err)
		}
		text := string(contents)
		if !strings.Contains(text, digest) || !strings.Contains(text, "base_image_digests") {
			t.Fatalf("%s does not bind PostgreSQL 18 tools digest into release base-image evidence", relative)
		}
	}
}

func TestUnraidReleaseEnablesNotificationAuthorityAndDocumentsTokenKeyRetirement(t *testing.T) {
	repository := repositoryRoot(t)
	composeBytes, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "compose.unraid.yml"))
	if err != nil {
		t.Fatal(err)
	}
	compose := string(composeBytes)
	for _, required := range []string{
		"PLAINPOST_NOTIFICATION_APNS: enabled",
		"PLAINPOST_NOTIFICATION_APNS_TEAM_ID:",
		"PLAINPOST_NOTIFICATION_APNS_KEY_ID:",
		"PLAINPOST_NOTIFICATION_APNS_KEY_FILE: /run/secrets/central-apns-signing-key.p8",
		"target: /run/secrets/central-apns-signing-key.p8",
	} {
		if !strings.Contains(compose, required) {
			t.Fatalf("Unraid Compose does not fail closed on notification authority requirement %q", required)
		}
	}

	runbookBytes, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "runbooks", "unraid-install.md"))
	if err != nil {
		t.Fatal(err)
	}
	runbook := string(runbookBytes)
	for _, required := range []string{
		"central-notification-token-keyring",
		"central-apns-signing-key.p8",
		"apns_token_key_version",
		"Do not remove the prior key version",
		"migrations 0023 through 0030",
	} {
		if !strings.Contains(runbook, required) {
			t.Fatalf("Unraid notification key retirement procedure lacks %q", required)
		}
	}
}

func TestReleaseManifestAllowsExpandedSyncNodeRuntimeEvidence(t *testing.T) {
	repository := repositoryRoot(t)
	schemaBytes, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "release-manifest.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs map[string]struct {
			Properties struct {
				API struct {
					Ref string `json:"$ref"`
				} `json:"api"`
				SyncNode struct {
					Ref string `json:"$ref"`
				} `json:"sync_node"`
				Files struct {
					MinItems int `json:"minItems"`
					MaxItems int `json:"maxItems"`
				} `json:"files"`
			} `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		t.Fatal(err)
	}
	images := schema.Defs["images"].Properties
	if images.API.Ref != "#/$defs/api_image" || images.SyncNode.Ref != "#/$defs/sync_node_image" {
		t.Fatalf("release schema image refs are not distinct: API=%q SyncNode=%q", images.API.Ref, images.SyncNode.Ref)
	}
	api := schema.Defs["api_image"].Properties.Files
	if api.MinItems != 5 || api.MaxItems != 5 {
		t.Fatalf("API release schema files bounds = %d..%d, want exactly 5", api.MinItems, api.MaxItems)
	}
	syncNode := schema.Defs["sync_node_image"].Properties.Files
	if syncNode.MinItems != 5 || syncNode.MaxItems != 4096 {
		t.Fatalf("Sync Node release schema files bounds = %d..%d, want 5..4096", syncNode.MinItems, syncNode.MaxItems)
	}
}

func TestPostgreSQLToolsImageContractFailsClosedOnCleanup(t *testing.T) {
	repository := repositoryRoot(t)
	contents, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "test-postgresql-tools-image.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(contents)
	for _, required := range []string{"inspect_owned", "docker image inspect", "cleanup failed", "owned resource remains"} {
		if !strings.Contains(text, required) {
			t.Fatalf("tools image contract lacks fail-closed cleanup evidence %q", required)
		}
	}
	if strings.Contains(text, "docker rm --force \"$helper_dump\" \"$helper_restore\" >/dev/null 2>&1 || true") || strings.Contains(text, "docker image rm --force \"$tools_image\" >/dev/null 2>&1 || true") {
		t.Fatal("tools image contract suppresses cleanup failures")
	}
}

// TestReleaseContractPinsItsSBOMGenerator catches a build that delegates the
// mandatory SBOM to a floating scanner image and therefore cannot reproduce
// what examined the final root filesystem.
func TestReleaseContractPinsItsSBOMGenerator(t *testing.T) {
	repository := repositoryRoot(t)
	builder, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "build-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(builder)
	if strings.Contains(text, "--sbom=true") || !strings.Contains(text, "--attest") || !strings.Contains(text, "docker.io/docker/buildkit-syft-scanner:stable-1@sha256:") {
		t.Fatal("release builder does not pin its SBOM generator")
	}
}

// TestReleaseContractBuildsOnlyArchivedCommitContext catches a release build
// copying ignored or untracked files from the live worktree.
func TestReleaseContractBuildsOnlyArchivedCommitContext(t *testing.T) {
	repository := repositoryRoot(t)
	contents, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "build-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(contents)
	for _, required := range []string{
		`dockerfile=$context/PlainpostHosted/Dockerfile.api`,
		`dockerfile=$context/PlainpostGo/Dockerfile.sync-node`,
		`--file "$dockerfile"`,
		`"$image_context"`,
		"0066_drop_account_apple_digest.sql",
		"0128_auto_done_record_retention.sql",
		"PLAINPOST_RUN_SCHEMA_ISOLATION",
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("release builder lacks immutable-source gate %q", required)
		}
	}
	if strings.Contains(text, "0015_client_sequence_digest.sql") {
		t.Fatal("release builder still attests the stale pre-integration Sync Node migration head")
	}
}

func TestReleaseContractDisablesPythonBytecodeForSourceTests(t *testing.T) {
	repository := repositoryRoot(t)
	contents, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "build-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(contents)
	bytecodeBoundary := strings.Index(text, "export PYTHONDONTWRITEBYTECODE=1")
	firstSourceTest := strings.Index(text, "go test ./internal/node/config")
	if bytecodeBoundary < 0 || firstSourceTest < 0 || bytecodeBoundary > firstSourceTest {
		t.Fatal("release source-test boundary does not disable Python bytecode writes before Go tests")
	}
}

func TestReleaseContractUsesCurrentMigrationHeads(t *testing.T) {
	repository := repositoryRoot(t)
	for directory, head := range map[string]string{
		filepath.Join(repository, "Services", "PlainpostGo", "internal", "node", "postgres", "migrations"): "0128_auto_done_record_retention.sql",
	} {
		entries, err := os.ReadDir(directory)
		if err != nil || len(entries) == 0 {
			t.Fatalf("read migrations %s: %v", directory, err)
		}
		if newest := entries[len(entries)-1].Name(); newest != head {
			t.Fatalf("release migration head %q is not the newest migration %q", head, newest)
		}
	}
	currentHeads := map[string][]string{
		filepath.Join(repository, "Deploy", "sync-node", "scripts", "build-release.sh"): {
			"central_account_migration=0066_drop_account_apple_digest.sql",
			"node_migration_head=0128_auto_done_record_retention.sql",
		},
		filepath.Join(repository, "Deploy", "sync-node", "scripts", "verify-release.sh"): {
			"central_account=0066_drop_account_apple_digest.sql",
			"sync_node_migration=0128_auto_done_record_retention.sql",
		},
		filepath.Join(repository, "Deploy", "sync-node", "release-manifest.schema.json"): {
			`"const": "0066_drop_account_apple_digest.sql"`,
			`"const": "0128_auto_done_record_retention.sql"`,
		},
	}
	for path, required := range currentHeads {
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, requirement := range required {
			if !strings.Contains(string(contents), requirement) {
				t.Fatalf("%s does not declare current migration head %q", filepath.Base(path), requirement)
			}
		}
	}
}

func TestReleaseContractAcceptsEveryPinnedSyncNodeBaseImage(t *testing.T) {
	repository := repositoryRoot(t)
	schemaBytes, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "release-manifest.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs struct {
			SyncNodeImage struct {
				Properties struct {
					BaseImageDigests struct {
						MinItems int `json:"minItems"`
						MaxItems int `json:"maxItems"`
					} `json:"base_image_digests"`
				} `json:"properties"`
			} `json:"sync_node_image"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		t.Fatal(err)
	}
	limits := schema.Defs.SyncNodeImage.Properties.BaseImageDigests
	if limits.MinItems != 2 || limits.MaxItems != 3 {
		t.Fatalf("release schema base_image_digests limits = %d..%d, want two to three pinned image bases", limits.MinItems, limits.MaxItems)
	}
}

// TestReleaseContractUsesOneStableCommitScopedContextArchive catches a
// release build hashing a bare-tree archive (whose tar metadata can vary with
// wall-clock time), or extracting a second archive different from the one it
// recorded as evidence.
func TestReleaseContractUsesOneStableCommitScopedContextArchive(t *testing.T) {
	repository := repositoryRoot(t)
	builder, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "build-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "verify-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	const stableArchive = `git archive --format=tar "$commit" -- Services/PlainpostGo Services/PlainpostHosted`
	const unstableBareTreeArchive = `git archive --format=tar "$commit:Services/PlainpostGo"`
	for name, contents := range map[string]string{"builder": string(builder), "verifier": string(verifier)} {
		if !strings.Contains(contents, stableArchive) {
			t.Fatalf("%s does not use the deterministic commit-scoped context archive", name)
		}
		if strings.Contains(contents, unstableBareTreeArchive) {
			t.Fatalf("%s still uses the wall-clock-sensitive bare-tree archive", name)
		}
	}
	for _, required := range []string{
		`context_tar="$build_workspace/plainpost-go-context.tar"`,
		`>"$context_tar"`,
		`context_tar_sha256=$(shasum -a 256 "$context_tar" | awk '{print $1}')`,
		`tar -x -f "$context_tar" -C "$context" --strip-components=1`,
		`[[ -f $context/PlainpostGo/go.mod && -f $context/PlainpostGo/Dockerfile.sync-node && -f $context/PlainpostHosted/go.mod && -f $context/PlainpostHosted/Dockerfile.api ]]`,
	} {
		if !strings.Contains(string(builder), required) {
			t.Fatalf("builder does not hash and extract the same stable context tar: %q", required)
		}
	}
}

func TestReleaseContractCleansSuccessfulTemporaryBuildState(t *testing.T) {
	repository := repositoryRoot(t)
	contents, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "build-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contents), "rm -rf -- \"$context\" \"$build_workspace\"") {
		t.Fatal("successful release build leaves archived context or build workspace behind")
	}
}

func TestReleaseContractRejectsSymlinkOutputParent(t *testing.T) {
	repository := repositoryRoot(t)
	contents, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "scripts", "build-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contents), "output parent must not be a symlink") || !strings.Contains(string(contents), "cd -P \"$parent\"") {
		t.Fatal("release builder can follow a symlinked output parent")
	}
}

func TestReleaseContractSchemaClosesRecursiveEvidence(t *testing.T) {
	repository := repositoryRoot(t)
	contents, err := os.ReadFile(filepath.Join(repository, "Deploy", "sync-node", "release-manifest.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(contents)
	for _, definition := range []string{"\"file_evidence\"", "\"config_semantic\"", "\"runtime_config\"", "\"rootfs\"", "\"history\""} {
		if !strings.Contains(text, definition) {
			t.Fatalf("schema lacks closed recursive definition %s", definition)
		}
	}
}

// TestReleaseContractOwnsExactOCIFunctionalAdapters catches a release gate
// that verifies only source-built health or accepts a mutable image selector.
func TestReleaseContractOwnsExactOCIFunctionalAdapters(t *testing.T) {
	repository := repositoryRoot(t)
	assets := map[string][]string{
		filepath.Join(repository, "Scripts", "test-sync-node-native-tls-release.sh"): {
			"PLAINPOST_NATIVE_TLS_TAILSCALE_IPV4", "PLAINPOST_NATIVE_TLS_TAILSCALE_HOSTNAME", "PLAINPOST_NATIVE_TLS_FIXTURE_ROOT", "exercise-unraid-native-tls.sh", "runnable_manifest_sha256",
		},
	}
	for path, required := range assets {
		info, err := os.Stat(path)
		executable := strings.HasSuffix(path, ".sh")
		if err != nil || info.IsDir() || (executable && info.Mode()&0o111 == 0) {
			t.Fatalf("release adapter is unavailable or not executable: %s", path)
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, needle := range required {
			if !strings.Contains(string(contents), needle) {
				t.Fatalf("%s lacks exact release invariant %q", filepath.Base(path), needle)
			}
		}
	}
}
