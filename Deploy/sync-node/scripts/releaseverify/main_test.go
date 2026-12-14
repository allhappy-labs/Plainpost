package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInspectionLimitsRejectOversizedArchiveBeforeRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.oci.tar")
	if err := os.WriteFile(path, []byte("xx"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readArchiveFile(path, inspectionLimits{MaxArchiveBytes: 1}); err == nil {
		t.Fatal("archive reader accepted an oversized archive before reading it")
	}
}

func TestInspectionLimitsRecheckArchiveLengthAfterRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.oci.tar")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readArchiveFileWithReader(path, inspectionLimits{MaxArchiveBytes: 1}, func(string) ([]byte, error) { return []byte("xx"), nil }); err == nil {
		t.Fatal("archive reader accepted bytes that grew after its metadata check")
	}
}

func TestCanonicalManifestDiagnosticsNamesOnlyMismatchedSourceClaim(t *testing.T) {
	var document map[string]any
	if err := json.Unmarshal([]byte(helperShapedManifest), &document); err != nil {
		t.Fatal(err)
	}
	source := document["source"].(map[string]any)
	claimed := source["tree_sha256"].(string)
	recomputed := strings.Repeat("b", len(claimed))
	source["tree_sha256"] = recomputed
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	mismatches, err := canonicalManifestMismatches(encoded, helperShapedCanonicalClaims())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(mismatches, ",") != "source.tree_sha256" {
		t.Fatalf("unexpected canonical diagnostics: %q", mismatches)
	}
	output := strings.Join(mismatches, "\n")
	if strings.Contains(output, claimed) || strings.Contains(output, recomputed) {
		t.Fatal("canonical diagnostics leaked a claimed or recomputed evidence value")
	}
}

func TestCanonicalManifestDiagnosticsStaySilentForCanonicalFixture(t *testing.T) {
	mismatches, err := canonicalManifestMismatches([]byte(helperShapedManifest), helperShapedCanonicalClaims())
	if err != nil {
		t.Fatal(err)
	}
	if len(mismatches) != 0 {
		t.Fatalf("canonical fixture emitted diagnostics: %q", mismatches)
	}
}

func TestCanonicalManifestDiagnosticsRejectsTrailingJSON(t *testing.T) {
	_, err := canonicalManifestMismatches([]byte(helperShapedManifest+" {}"), helperShapedCanonicalClaims())
	if err == nil {
		t.Fatal("canonical diagnostics accepted trailing JSON")
	}
}

func TestCanonicalManifestDiagnosticsRejectsSymlinkedDocument(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "manifest.json")
	if err := os.WriteFile(target, []byte(helperShapedManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(directory, "manifest-link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := canonicalManifestMismatchesFile(link, helperShapedCanonicalClaims()); err == nil {
		t.Fatal("canonical diagnostics accepted a symlinked manifest")
	}
}

func TestCanonicalManifestDiagnosticsBoundsDocumentBeforeRead(t *testing.T) {
	documentPath := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(documentPath, []byte("xx"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := canonicalManifestMismatchesFileWithReader(documentPath, helperShapedCanonicalClaims(), 1, os.ReadFile); err == nil {
		t.Fatal("canonical diagnostics accepted an oversized manifest before reading it")
	}
}

func TestCanonicalDiagnosticsCLIModeEmitsNamesOnly(t *testing.T) {
	var document map[string]any
	if err := json.Unmarshal([]byte(helperShapedManifest), &document); err != nil {
		t.Fatal(err)
	}
	source := document["source"].(map[string]any)
	claimed := source["tree_sha256"].(string)
	recomputed := strings.Repeat("b", len(claimed))
	source["tree_sha256"] = recomputed
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	documentPath := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(documentPath, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	expected := helperShapedCanonicalClaims()
	command := exec.Command("go", "run", ".", "--canonical-diagnostics", "--document", documentPath,
		"--canonical-commit", expected.Commit, "--canonical-tree", expected.TreeSHA256, "--canonical-context", expected.ContextTarSHA256,
		"--canonical-created", expected.CreatedUTC, "--canonical-epoch", "0", "--canonical-builder", expected.BuilderImage,
		"--canonical-scanner", expected.SBOMGenerator, "--canonical-account", expected.CentralAccount,
		"--canonical-node", expected.SyncNode)
	command.Env = append(os.Environ(), "GO111MODULE=off")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("canonical diagnostics CLI failed: %v: %s", err, output)
	}
	if string(output) != "canonical evidence mismatch source.tree_sha256\n" {
		t.Fatalf("unexpected canonical diagnostics CLI output: %q", output)
	}
	if bytes.Contains(output, []byte(claimed)) || bytes.Contains(output, []byte(recomputed)) {
		t.Fatal("canonical diagnostics CLI leaked evidence values")
	}
}

func TestValidateCheckedSchemaBoundsBothInputs(t *testing.T) {
	directory := t.TempDir()
	schemaPath := filepath.Join(directory, "schema.json")
	documentPath := filepath.Join(directory, "manifest.json")
	if err := os.WriteFile(schemaPath, []byte(`{"type":"object"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(documentPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateCheckedSchemaWithLimits(schemaPath, documentPath, 1, 16); err == nil {
		t.Fatal("schema reader accepted an oversized schema")
	}
	if err := validateCheckedSchemaWithLimits(schemaPath, documentPath, 64, 1); err == nil {
		t.Fatal("schema reader accepted an oversized document")
	}
}

func TestInspectionLimitsRejectAttestationLayerBudgetInBothPaths(t *testing.T) {
	runnable := descriptor{Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	payload := []byte(`{"_type":"https://in-toto.io/Statement/v0.1","predicateType":"https://spdx.dev/Document","subject":[],"predicate":{"SPDXID":"SPDXRef-DOCUMENT","spdxVersion":"SPDX-2.3","packages":[{}]}}`)
	payloadDigest, configDigest := digestFor(payload), digestFor([]byte(`{}`))
	contents, err := json.Marshal(manifest{Config: descriptor{Digest: configDigest}, Layers: []descriptor{{Digest: payloadDigest}, {Digest: payloadDigest}}})
	if err != nil {
		t.Fatal(err)
	}
	attestationDigest := digestFor(contents)
	attestations := []descriptor{{Digest: attestationDigest, Annotations: map[string]string{"vnd.docker.reference.type": "attestation-manifest", "vnd.docker.reference.digest": runnable.Digest}}}
	blobs := map[string][]byte{attestationDigest: contents, configDigest: []byte(`{}`), payloadDigest: payload}
	if _, _, err := rawAttestationPayloadsWithLimits(attestations, blobs, runnable, inspectionLimits{MaxAttestationLayers: 1}); err == nil || !strings.Contains(err.Error(), "attestation layer descriptor count") {
		t.Fatalf("raw attestation exporter did not reject the layer budget: %v", err)
	}
	if _, _, err := attestationsEvidenceWithLimits(attestations, blobs, runnable, "", "", "", nil, inspectionLimits{MaxAttestationLayers: 1}); err == nil || !strings.Contains(err.Error(), "attestation layer descriptor count") {
		t.Fatalf("attestation verifier did not reject the layer budget: %v", err)
	}
}

func TestInspectionLimitsRejectArchiveEntryAndPayloadBudgets(t *testing.T) {
	archive := tarArchive(t, map[string][]byte{"index.json": []byte("{}"), "oci-layout": []byte("{}")})
	if _, _, err := readOCIArchiveWithLimits(archive, inspectionLimits{MaxArchiveEntries: 1, MaxArchivePayloadBytes: 8}); err == nil {
		t.Fatal("OCI parser accepted too many archive entries")
	}
	if _, _, err := readOCIArchiveWithLimits(archive, inspectionLimits{MaxArchiveEntries: 2, MaxArchivePayloadBytes: 3}); err == nil {
		t.Fatal("OCI parser accepted aggregate archive payload over the limit")
	}
}

func TestInspectionLimitsRejectDescriptorAndRunnableLayerBudgets(t *testing.T) {
	root := index{Manifests: []descriptor{
		{MediaType: ociManifest, Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Platform: &platform{OS: "linux", Architecture: "amd64"}},
		{MediaType: ociManifest, Digest: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Platform: &platform{OS: "unknown", Architecture: "unknown"}},
	}}
	if _, _, err := locateDescriptorsWithLimits(root, nil, inspectionLimits{MaxDescriptorTraversal: 1}); err == nil {
		t.Fatal("descriptor traversal exceeded its limit")
	}
	if _, err := applyLayersWithLimits([]descriptor{{}, {}}, nil, inspectionLimits{MaxRunnableLayers: 1}); err == nil {
		t.Fatal("runnable layer count exceeded its limit")
	}
}

func TestInspectionLimitsRejectDecompressedLayerBudgets(t *testing.T) {
	layer := gzipLayer(t, map[string][]byte{"one": []byte("aa"), "two": []byte("bb")})
	digest := digestFor(layer)
	if _, err := applyLayersWithLimits([]descriptor{{Digest: digest}}, map[string][]byte{digest: layer}, inspectionLimits{MaxRunnableLayers: 1, MaxLayerEntries: 1, MaxLayerRegularBytes: 8}); err == nil {
		t.Fatal("decompressed layer entry count exceeded its limit")
	}
	if _, err := applyLayersWithLimits([]descriptor{{Digest: digest}}, map[string][]byte{digest: layer}, inspectionLimits{MaxRunnableLayers: 1, MaxLayerEntries: 2, MaxLayerRegularBytes: 3}); err == nil {
		t.Fatal("decompressed regular files exceeded their aggregate limit")
	}
}

func tarArchive(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	for name, contents := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(contents)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(contents); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

func gzipLayer(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	tw := tar.NewWriter(gz)
	for name, contents := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(contents)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(contents); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return compressed.Bytes()
}

func TestValidateCheckedSchemaAcceptsHelperShapedManifest(t *testing.T) {
	directory := t.TempDir()
	schemaPath := filepath.Join(directory, "schema.json")
	documentPath := filepath.Join(directory, "manifest.json")
	if err := os.WriteFile(schemaPath, []byte(checkedReleaseManifestSchema(t)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(documentPath, []byte(helperShapedManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateCheckedSchema(schemaPath, documentPath); err != nil {
		t.Fatalf("helper-shaped manifest rejected: %v", err)
	}
}

func TestValidateSchemaCLIMode(t *testing.T) {
	directory := t.TempDir()
	writeSchemaFixture(t, directory, checkedReleaseManifestSchema(t), json.RawMessage(helperShapedManifest))
	command := exec.Command("go", "run", ".", "--validate-schema", "--schema", filepath.Join(directory, "schema.json"), "--document", filepath.Join(directory, "manifest.json"))
	command.Env = append(os.Environ(), "GO111MODULE=off")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("schema CLI mode failed: %v: %s", err, output)
	}
}

func TestValidateCheckedSchemaRejectsBadEvidence(t *testing.T) {
	for name, mutation := range map[string]func(map[string]any){
		"wrong digest":   func(document map[string]any) { document["source"].(map[string]any)["tree_sha256"] = "not-a-digest" },
		"wrong type":     func(document map[string]any) { document["source"].(map[string]any)["source_date_epoch"] = "0" },
		"extra property": func(document map[string]any) { document["unexpected"] = true },
		"extra nested port": func(document map[string]any) {
			config := document["images"].(map[string]any)["api"].(map[string]any)["config_semantic"].(map[string]any)["config"].(map[string]any)
			config["ExposedPorts"].(map[string]any)["8443/tcp"] = map[string]any{}
		},
		"missing property": func(document map[string]any) {
			delete(document["images"].(map[string]any)["api"].(map[string]any), "archive_sha256")
		},
	} {
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			var document map[string]any
			if err := json.Unmarshal([]byte(helperShapedManifest), &document); err != nil {
				t.Fatal(err)
			}
			mutation(document)
			writeSchemaFixture(t, directory, checkedReleaseManifestSchema(t), document)
			if err := validateCheckedSchema(filepath.Join(directory, "schema.json"), filepath.Join(directory, "manifest.json")); err == nil {
				t.Fatal("invalid manifest was accepted")
			}
		})
	}
}

func TestValidateCheckedSchemaRejectsUnsupportedKeyword(t *testing.T) {
	directory := t.TempDir()
	writeSchemaFixture(t, directory, `{"type":"object","additionalProperties":false,"properties":{"value":{"type":"string","maxLength":1}}}`, map[string]any{"value": "x"})
	if err := validateCheckedSchema(filepath.Join(directory, "schema.json"), filepath.Join(directory, "manifest.json")); err == nil {
		t.Fatal("unsupported schema keyword was accepted")
	}
}

func writeSchemaFixture(t *testing.T, directory, schema string, document any) {
	t.Helper()
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "schema.json"), []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "manifest.json"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}

func checkedReleaseManifestSchema(t *testing.T) string {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join("..", "..", "release-manifest.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(contents)
}

const digest64 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

const buildKitImage = "moby/buildkit:v0.29.0@sha256:0039c1d47e8748b5afea56f4e85f14febaf34452bd99d9552d2daa82262b5cc5"
const sbomGeneratorImage = "docker.io/docker/buildkit-syft-scanner:stable-1@sha256:ae4f3b554449e7e25548e7d8ccc029d17357348e30c6e3df01b92bc93654d6a9"

func helperShapedCanonicalClaims() canonicalClaims {
	return canonicalClaims{
		Commit: "0123456789012345678901234567890123456789", TreeSHA256: digest64, ContextTarSHA256: digest64, CreatedUTC: "2026-08-20T00:00:00Z", SourceDateEpoch: 0,
		BuilderImage: buildKitImage, SBOMGenerator: sbomGeneratorImage, CentralAccount: "0066_drop_account_apple_digest.sql", SyncNode: "0128_auto_done_record_retention.sql",
	}
}

var helperShapedManifest = `{
  "schema_version":1,
  "source":{"commit":"0123456789012345678901234567890123456789","tree_sha256":"` + digest64 + `","context_tar_sha256":"` + digest64 + `","created_utc":"2026-08-20T00:00:00Z","source_date_epoch":0},
  "builder":{"name":"release-builder","driver":"docker-container","version":"v0.29.0","image":"` + buildKitImage + `"},
  "attestations":{"sbom_generator":"` + sbomGeneratorImage + `","provenance":"BuildKit mode=max"},
  "platform":"linux/amd64","required_user":"65532:65532",
  "migrations":{"central_account":"0066_drop_account_apple_digest.sql","sync_node":"0128_auto_done_record_retention.sql"},
  "images":{"api":` + helperShapedAPIImage + `,"sync_node":` + helperShapedImage + `}
}`

var helperShapedAPIImage = strings.Replace(helperShapedImage, `"Healthcheck":null`, `"Healthcheck":{"Test":["CMD","/plainpost-api","healthcheck"],"Interval":30000000000,"Timeout":3000000000,"StartPeriod":10000000000,"Retries":3}`, 1)

const helperShapedImage = `{
  "archive_sha256":"` + digest64 + `","index_sha256":"` + digest64 + `","runnable_manifest_sha256":"` + digest64 + `","config_sha256":"` + digest64 + `","binary_sha256":"` + digest64 + `","ca_bundle_sha256":"` + digest64 + `","sbom_sha256":"` + digest64 + `","provenance_sha256":"` + digest64 + `",
  "platform":"linux/amd64","user":"65532:65532","revision":"0123456789012345678901234567890123456789","source":"github.com/allhappy-labs/Plainpost",
  "files":[{"path":"etc","type":"dir","mode":493,"uid":0,"gid":0},{"path":"etc/ssl","type":"dir","mode":493,"uid":0,"gid":0},{"path":"etc/ssl/certs","type":"dir","mode":493,"uid":0,"gid":0},{"path":"etc/ssl/certs/ca-certificates.crt","type":"file","sha256":"` + digest64 + `","mode":292,"uid":0,"gid":0},{"path":"plainpost-api","type":"file","sha256":"` + digest64 + `","mode":493,"uid":65532,"gid":65532}],
  "config_semantic":{"architecture":"amd64","os":"linux","config":{"User":"65532:65532","Env":["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"],"Labels":{"org.opencontainers.image.created":"2026-08-20T00:00:00Z","org.opencontainers.image.revision":"0123456789012345678901234567890123456789","org.opencontainers.image.source":"github.com/allhappy-labs/Plainpost"},"Entrypoint":["/plainpost-api"],"Cmd":null,"Healthcheck":null,"ExposedPorts":{"8080/tcp":{}},"WorkingDir":"","StopSignal":"","Volumes":null},"rootfs":{"type":"layers","diff_ids":["sha256:` + digest64 + `"]},"history":[{"created_by":"COPY"}]},
  "dockerfile_sha256":"` + digest64 + `","base_image_digests":["sha256:` + digest64 + `","sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"]
}`

// TestLocateDescriptorsAcceptsDockerDistributionManifests catches the
// verifier rejecting a valid Buildx OCI export merely because Buildx selected
// Docker distribution media types for its runnable and attestation manifests.
func TestLocateDescriptorsAcceptsDockerDistributionManifests(t *testing.T) {
	runnable, attestations, err := locateDescriptors(index{Manifests: []descriptor{
		{MediaType: "application/vnd.docker.distribution.manifest.v2+json", Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Platform: &platform{OS: "linux", Architecture: "amd64"}},
		{MediaType: "application/vnd.docker.distribution.manifest.v2+json", Digest: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Platform: &platform{OS: "unknown", Architecture: "unknown"}},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if runnable.Platform.OS != "linux" || runnable.Platform.Architecture != "amd64" || len(attestations) != 1 {
		t.Fatalf("descriptor selection = %#v, %#v", runnable, attestations)
	}
}

// TestLocateDescriptorsFollowsBuildxOuterIndex catches treating Buildx's
// archive wrapper index as the runnable image identity.
func TestLocateDescriptorsFollowsBuildxOuterIndex(t *testing.T) {
	nested := index{Manifests: []descriptor{
		{MediaType: ociManifest, Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Platform: &platform{OS: "linux", Architecture: "amd64"}},
		{MediaType: ociManifest, Digest: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Platform: &platform{OS: "unknown", Architecture: "unknown"}},
	}}
	contents, err := json.Marshal(nested)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(contents)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	runnable, attestations, err := locateDescriptors(index{Manifests: []descriptor{{MediaType: ociIndex, Digest: digest}}}, map[string][]byte{digest: contents})
	if err != nil || runnable.Digest == "" || len(attestations) != 1 {
		t.Fatalf("nested descriptor selection = %#v, %#v, %v", runnable, attestations, err)
	}
}

func TestValidateFinalRootfsRejectsUnexpectedRuntimeFile(t *testing.T) {
	fs := map[string]fileEvidence{
		"etc": {Path: "etc", Type: "dir"}, "etc/ssl": {Path: "etc/ssl", Type: "dir"}, "etc/ssl/certs": {Path: "etc/ssl/certs", Type: "dir"},
		"etc/ssl/certs/ca-certificates.crt": {Path: "etc/ssl/certs/ca-certificates.crt", Type: "file", SHA256: "ca"},
		"plainpost-api":                     {Path: "plainpost-api", Type: "file", SHA256: "binary"}, "var/local": {Path: "var/local", Type: "dir"},
	}
	if _, err := validateFinalRootfs(fs, "plainpost-api"); err == nil {
		t.Fatal("final-rootfs verifier accepted an unexpected runtime directory")
	}
}

func TestValidateFinalRootfsAcceptsAPIRuntimeTree(t *testing.T) {
	fs := map[string]fileEvidence{
		"etc":                               {Path: "etc", Type: "dir", Mode: 0o755, UID: 0, GID: 0},
		"etc/ssl":                           {Path: "etc/ssl", Type: "dir", Mode: 0o755, UID: 0, GID: 0},
		"etc/ssl/certs":                     {Path: "etc/ssl/certs", Type: "dir", Mode: 0o755, UID: 0, GID: 0},
		"etc/ssl/certs/ca-certificates.crt": {Path: "etc/ssl/certs/ca-certificates.crt", Type: "file", SHA256: "ca", Mode: 0o444, UID: 0, GID: 0},
		"plainpost-api":                     {Path: "plainpost-api", Type: "file", SHA256: "binary", Mode: 0o755, UID: 65532, GID: 65532},
	}
	if _, err := validateFinalRootfs(fs, "plainpost-api"); err != nil {
		t.Fatalf("API final-rootfs verifier rejected its CA runtime tree: %v", err)
	}
}

func TestValidateFinalRootfsAcceptsPostgreSQL18ToolRuntimeTree(t *testing.T) {
	fs := postgresRuntimeFixture()
	if _, err := validateFinalRootfs(fs, "plainpost-sync-node"); err != nil {
		t.Fatalf("final-rootfs verifier rejected PostgreSQL 18 tool runtime tree: %v", err)
	}
}

func postgresRuntimeFixture() map[string]fileEvidence {
	return map[string]fileEvidence{
		"etc": {Path: "etc", Type: "dir", Mode: 0o755}, "etc/ssl": {Path: "etc/ssl", Type: "dir", Mode: 0o755}, "etc/ssl/certs": {Path: "etc/ssl/certs", Type: "dir", Mode: 0o755},
		"etc/ssl/certs/ca-certificates.crt": {Path: "etc/ssl/certs/ca-certificates.crt", Type: "file", SHA256: "ca", Mode: 0o444},
		"plainpost-sync-node":               {Path: "plainpost-sync-node", Type: "file", SHA256: "binary", Mode: 0o755, UID: 65532, GID: 65532},
		"lib64":                             {Path: "lib64", Type: "dir", Mode: 0o755}, "lib64/ld-linux-x86-64.so.2": {Path: "lib64/ld-linux-x86-64.so.2", Type: "file", SHA256: "loader", Mode: 0o755},
		"lib": {Path: "lib", Type: "dir", Mode: 0o755}, "lib/x86_64-linux-gnu": {Path: "lib/x86_64-linux-gnu", Type: "dir", Mode: 0o755}, "lib/x86_64-linux-gnu/libc.so.6": {Path: "lib/x86_64-linux-gnu/libc.so.6", Type: "file", SHA256: "libc", Mode: 0o755},
		"usr": {Path: "usr", Type: "dir", Mode: 0o755}, "usr/bin": {Path: "usr/bin", Type: "dir", Mode: 0o755}, "usr/bin/pg_dump": {Path: "usr/bin/pg_dump", Type: "file", SHA256: "dump", Mode: 0o755}, "usr/bin/pg_restore": {Path: "usr/bin/pg_restore", Type: "file", SHA256: "restore", Mode: 0o755},
		"usr/lib": {Path: "usr/lib", Type: "dir", Mode: 0o755}, "lib/x86_64-linux-gnu/libpq.so.5.18": {Path: "lib/x86_64-linux-gnu/libpq.so.5.18", Type: "file", SHA256: "libpq", Mode: 0o644}, "lib/x86_64-linux-gnu/libpq.so.5": {Path: "lib/x86_64-linux-gnu/libpq.so.5", Type: "symlink", Link: "libpq.so.5.18", Mode: 0o777},
		"usr/lib/postgresql": {Path: "usr/lib/postgresql", Type: "dir", Mode: 0o755}, "usr/lib/postgresql/18": {Path: "usr/lib/postgresql/18", Type: "dir", Mode: 0o755}, "usr/lib/postgresql/18/bin": {Path: "usr/lib/postgresql/18/bin", Type: "dir", Mode: 0o755}, "usr/lib/postgresql/18/bin/pg_dump": {Path: "usr/lib/postgresql/18/bin/pg_dump", Type: "file", SHA256: "dump", Mode: 0o755}, "usr/lib/postgresql/18/bin/pg_restore": {Path: "usr/lib/postgresql/18/bin/pg_restore", Type: "file", SHA256: "restore", Mode: 0o755},
	}
}

func TestValidateFinalRootfsRejectsPostgreSQLRuntimeForAPI(t *testing.T) {
	fs := postgresRuntimeFixture()
	delete(fs, "plainpost-sync-node")
	fs["plainpost-api"] = fileEvidence{Path: "plainpost-api", Type: "file", SHA256: "binary", Mode: 0o755, UID: 65532, GID: 65532}
	if _, err := validateFinalRootfs(fs, "plainpost-api"); err == nil {
		t.Fatal("API final-rootfs verifier accepted a PostgreSQL runtime entry")
	}
}

func TestValidateFinalRootfsRequiresPostgreSQL18RuntimeFiles(t *testing.T) {
	for _, missing := range []string{"lib64/ld-linux-x86-64.so.2", "usr/bin/pg_dump", "usr/bin/pg_restore", "usr/lib/postgresql/18/bin/pg_dump", "usr/lib/postgresql/18/bin/pg_restore"} {
		fs := postgresRuntimeFixture()
		delete(fs, missing)
		if _, err := validateFinalRootfs(fs, "plainpost-sync-node"); err == nil {
			t.Fatalf("Sync Node verifier accepted missing required PostgreSQL runtime entry %q", missing)
		}
	}
}

func TestValidateFinalRootfsBindsUnversionedPostgreSQLToolHashes(t *testing.T) {
	for _, path := range []string{"usr/bin/pg_dump", "usr/bin/pg_restore"} {
		fs := postgresRuntimeFixture()
		item := fs[path]
		item.SHA256 = "different"
		fs[path] = item
		if _, err := validateFinalRootfs(fs, "plainpost-sync-node"); err == nil {
			t.Fatalf("Sync Node verifier accepted hash mismatch for %q", path)
		}
	}
}

func TestValidateFinalRootfsRejectsUnexpectedPostgreSQLRuntimeEntry(t *testing.T) {
	fs := postgresRuntimeFixture()
	fs["lib/x86_64-linux-gnu/libunexpected.so"] = fileEvidence{
		Path: "lib/x86_64-linux-gnu/libunexpected.so", Type: "file", SHA256: "unexpected", Mode: 0o755, UID: 0, GID: 0,
	}
	if _, err := validateFinalRootfs(fs, "plainpost-sync-node"); err == nil {
		t.Fatal("Sync Node verifier accepted an unexpected PostgreSQL runtime entry")
	}
}

func TestValidateFinalRootfsRejectsUnexpectedPostgreSQLRuntimeSymlink(t *testing.T) {
	fs := postgresRuntimeFixture()
	item := fs["lib/x86_64-linux-gnu/libpq.so.5"]
	item.Link = "libc.so.6"
	fs[item.Path] = item
	if _, err := validateFinalRootfs(fs, "plainpost-sync-node"); err == nil {
		t.Fatal("Sync Node verifier accepted a PostgreSQL runtime symlink outside its fixed target")
	}
}

func TestValidateFinalRootfsRequiresExecutablePostgreSQLTools(t *testing.T) {
	for _, path := range []string{"lib64/ld-linux-x86-64.so.2", "usr/bin/pg_dump", "usr/bin/pg_restore", "usr/lib/postgresql/18/bin/pg_dump", "usr/lib/postgresql/18/bin/pg_restore"} {
		fs := postgresRuntimeFixture()
		item := fs[path]
		item.Mode = 0o644
		fs[path] = item
		if _, err := validateFinalRootfs(fs, "plainpost-sync-node"); err == nil {
			t.Fatalf("Sync Node verifier accepted non-executable required PostgreSQL runtime entry %q", path)
		}
	}
}

func TestValidateFinalRootfsRejectsWrongOwnershipAndModes(t *testing.T) {
	fs := map[string]fileEvidence{
		"etc": {Path: "etc", Type: "dir", Mode: 0o755}, "etc/ssl": {Path: "etc/ssl", Type: "dir", Mode: 0o755}, "etc/ssl/certs": {Path: "etc/ssl/certs", Type: "dir", Mode: 0o755},
		"etc/ssl/certs/ca-certificates.crt": {Path: "etc/ssl/certs/ca-certificates.crt", Type: "file", SHA256: "ca", Mode: 0o555},
		"plainpost-api":                     {Path: "plainpost-api", Type: "file", SHA256: "binary", Mode: 0o755, UID: 65532, GID: 65532},
	}
	if _, err := validateFinalRootfs(fs, "plainpost-api"); err == nil {
		t.Fatal("final-rootfs verifier accepted executable CA bundle")
	}
	fs["etc/ssl/certs/ca-certificates.crt"] = fileEvidence{Path: "etc/ssl/certs/ca-certificates.crt", Type: "file", SHA256: "ca", Mode: 0o444}
	fs["plainpost-api"] = fileEvidence{Path: "plainpost-api", Type: "file", SHA256: "binary", Mode: 0o755, UID: 0, GID: 0}
	if _, err := validateFinalRootfs(fs, "plainpost-api"); err == nil {
		t.Fatal("final-rootfs verifier accepted root-owned application binary")
	}
}

func TestApplyWhiteoutOpaqueRemovesNestedChildren(t *testing.T) {
	fs := map[string]fileEvidence{
		"etc": {Path: "etc", Type: "dir"}, "etc/ssl": {Path: "etc/ssl", Type: "dir"}, "etc/ssl/certs": {Path: "etc/ssl/certs", Type: "dir"},
		"etc/ssl/certs/ca-certificates.crt": {Path: "etc/ssl/certs/ca-certificates.crt", Type: "file"},
	}
	applyWhiteout(fs, "etc/.wh..wh..opq")
	if _, ok := fs["etc/ssl/certs/ca-certificates.crt"]; ok {
		t.Fatal("opaque whiteout retained nested child")
	}
}

func TestReadOCIArchiveRejectsDuplicateNormalizedEntries(t *testing.T) {
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	for _, name := range []string{"index.json", "./index.json"} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: 2, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte("{}")); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readOCIArchive(archive.Bytes()); err == nil {
		t.Fatal("OCI archive parser accepted duplicate normalized entry")
	}
}

func TestHasCapabilityRejectsCapabilityNamespaceVariants(t *testing.T) {
	if !hasCapability(map[string]string{"SCHILY.xattr.security.capability": "x"}) ||
		!hasCapability(map[string]string{"SCHILY.xattr.user.security.capability": "x"}) ||
		!hasCapability(map[string]string{"LIBARCHIVE.xattr.security.capability": "x"}) {
		t.Fatal("capability detector accepted a capability xattr namespace")
	}
}

func TestCanonicalConfigRetainsRunnableSemanticsExceptWallClock(t *testing.T) {
	config := imageConfig{Architecture: "amd64", OS: "linux", RootFS: rootFS{Type: "layers", DiffIDs: []string{"sha256:diff"}}, History: []history{{Created: "volatile", CreatedBy: "COPY", Comment: "runtime"}}}
	config.Config = runtimeConfig{User: "65532:65532", Entrypoint: []string{"/plainpost-api"}, Cmd: []string{"healthcheck"}, WorkingDir: "/work", StopSignal: "SIGTERM", ExposedPorts: map[string]struct{}{"8080/tcp": {}}, Volumes: map[string]struct{}{"/data": {}}}
	semantic := canonicalConfig(config)
	if len(semantic.Config.Entrypoint) != 1 || semantic.Config.WorkingDir != "/work" || semantic.RootFS.DiffIDs[0] != "sha256:diff" || semantic.History[0].CreatedBy != "COPY" {
		t.Fatal("canonical config omitted runnable semantics")
	}
	encoded, err := json.Marshal(semantic)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte("volatile")) {
		t.Fatal("canonical config retained volatile wall-clock history")
	}
}

func TestExpectedMaterialURIForPostgreSQL18ToolsStage(t *testing.T) {
	const digest = "1c59e2c3c818eaa0f0628f695b36e7c9e362d6b219b36a54a32df645cbd7e1af"
	want := "pkg:docker/postgres@18.6-bookworm?digest=sha256:"
	if got := expectedMaterialURIPrefix[digest]; got != want {
		t.Fatalf("PostgreSQL 18 tools-stage material URI prefix = %q, want %q", got, want)
	}
}

func TestAttestationsEvidenceRejectsUnboundAttachedManifest(t *testing.T) {
	spdx := []byte(`{"_type":"https://in-toto.io/Statement/v0.1","predicateType":"https://spdx.dev/Document","subject":[],"predicate":{"SPDXID":"SPDXRef-DOCUMENT","spdxVersion":"SPDX-2.3","packages":[{}]}}`)
	provenance := []byte(`{"_type":"https://in-toto.io/Statement/v0.1","predicateType":"https://slsa.dev/provenance/v1","subject":[],"predicate":{"buildDefinition":{"buildType":"dockerfile","externalParameters":{"request":{"frontend":"dockerfile.v0","args":{}}},"resolvedDependencies":[{}]},"runDetails":{"builder":{"id":""}}}}`)
	spdxDigest, provenanceDigest := digestFor(spdx), digestFor(provenance)
	config := []byte(`{}`)
	configDigest := digestFor(config)
	contents, err := json.Marshal(manifest{Config: descriptor{Digest: configDigest}, Layers: []descriptor{{Digest: spdxDigest}, {Digest: provenanceDigest}}})
	if err != nil {
		t.Fatal(err)
	}
	attestationDigest := digestFor(contents)
	blobs := map[string][]byte{spdxDigest: spdx, provenanceDigest: provenance, configDigest: config, attestationDigest: contents}
	_, _, err = attestationsEvidence([]descriptor{{Digest: attestationDigest}}, blobs, descriptor{Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, "0123456789012345678901234567890123456789", "1", "created", nil)
	if err == nil {
		t.Fatal("attestation verifier accepted an unbound attached manifest")
	}
}

func TestAttestationsEvidenceRejectsWrongBuildKitBuildType(t *testing.T) {
	runnable := descriptor{Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	spdx := []byte(`{"_type":"https://in-toto.io/Statement/v0.1","predicateType":"https://spdx.dev/Document","subject":[],"predicate":{"SPDXID":"SPDXRef-DOCUMENT","spdxVersion":"SPDX-2.3","packages":[{}]}}`)
	provenance := []byte(`{"_type":"https://in-toto.io/Statement/v0.1","predicateType":"https://slsa.dev/provenance/v1","subject":[],"predicate":{"buildDefinition":{"buildType":"wrong","externalParameters":{"request":{"frontend":"dockerfile.v0","args":{}}},"resolvedDependencies":[{}]},"runDetails":{"builder":{"id":""}}}}`)
	spdxDigest, provenanceDigest, configDigest := digestFor(spdx), digestFor(provenance), digestFor([]byte(`{}`))
	config := []byte(`{}`)
	contents, err := json.Marshal(manifest{Config: descriptor{Digest: configDigest}, Layers: []descriptor{{Digest: spdxDigest}, {Digest: provenanceDigest}}})
	if err != nil {
		t.Fatal(err)
	}
	attestationDigest := digestFor(contents)
	blobs := map[string][]byte{spdxDigest: spdx, provenanceDigest: provenance, configDigest: config, attestationDigest: contents}
	attached := descriptor{Digest: attestationDigest, Annotations: map[string]string{"vnd.docker.reference.type": "attestation-manifest", "vnd.docker.reference.digest": runnable.Digest}}
	if _, _, err := attestationsEvidence([]descriptor{attached}, blobs, runnable, "0123456789012345678901234567890123456789", "1", "created", nil); err == nil {
		t.Fatal("attestation verifier accepted wrong BuildKit buildType")
	}
}

func TestAttestationsEvidenceRejectsUnsupportedPredicate(t *testing.T) {
	runnable := descriptor{Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	payload := []byte(`{"_type":"https://in-toto.io/Statement/v0.1","predicateType":"https://example.invalid/extra","subject":[],"predicate":{}}`)
	config := []byte(`{}`)
	payloadDigest, configDigest := digestFor(payload), digestFor(config)
	contents, err := json.Marshal(manifest{Config: descriptor{Digest: configDigest}, Layers: []descriptor{{Digest: payloadDigest}}})
	if err != nil {
		t.Fatal(err)
	}
	digest := digestFor(contents)
	_, _, err = attestationsEvidence([]descriptor{{Digest: digest, Annotations: map[string]string{"vnd.docker.reference.type": "attestation-manifest", "vnd.docker.reference.digest": runnable.Digest}}}, map[string][]byte{digest: contents, configDigest: config, payloadDigest: payload}, runnable, "0123456789012345678901234567890123456789", "1", "created", nil)
	if err == nil {
		t.Fatal("attestation verifier accepted unsupported predicate")
	}
}

func TestAttestationsEvidenceRequiresPresentNonNullSubject(t *testing.T) {
	for name, subject := range map[string]string{
		"omitted":  "",
		"null":     `null`,
		"multiple": `[{"name":"plainpost","digest":{"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},{"name":"plainpost","digest":{"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}]`,
		"wrong":    `[{"name":"plainpost","digest":{"sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}]`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := fixtureAttestationsEvidence(subject, subject, `{"id":""}`); err == nil {
				t.Fatal("attestation verifier accepted an invalid subject")
			}
		})
	}
	for name, subject := range map[string]string{
		"attached empty": `[]`,
		"exact runnable": `[{"name":"plainpost","digest":{"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}]`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := fixtureAttestationsEvidence(subject, subject, `{"id":""}`); err != nil {
				t.Fatalf("attestation verifier rejected a valid subject: %v", err)
			}
		})
	}
}

func TestAttestationsEvidenceRequiresBuilderIDFieldString(t *testing.T) {
	for name, builder := range map[string]string{
		"omitted":  "",
		"null":     `"id":null`,
		"number":   `"id":1`,
		"nonempty": `"id":"untrusted"`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := fixtureAttestationsEvidence(`[]`, `[]`, `{`+builder+`}`); err == nil {
				t.Fatal("attestation verifier accepted an invalid builder id")
			}
		})
	}
	if err := fixtureAttestationsEvidence(`[]`, `[]`, `{"id":""}`); err != nil {
		t.Fatalf("attestation verifier rejected an empty local builder id: %v", err)
	}
}

func fixtureAttestationsEvidence(spdxSubject, provenanceSubject, builderFields string) error {
	const runnableDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const material = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	spdx, err := fixtureStatement("https://spdx.dev/Document", spdxSubject, map[string]any{"SPDXID": "SPDXRef-DOCUMENT", "spdxVersion": "SPDX-2.3", "packages": []any{map[string]any{}}})
	if err != nil {
		return err
	}
	var builder any
	if err := json.Unmarshal([]byte(builderFields), &builder); err != nil {
		return err
	}
	provenance, err := fixtureStatement("https://slsa.dev/provenance/v1", provenanceSubject, map[string]any{
		"buildDefinition": map[string]any{
			"buildType":            buildKitBuildType,
			"externalParameters":   map[string]any{"request": map[string]any{"frontend": "dockerfile.v0", "args": map[string]string{"build-arg:SOURCE_REVISION": "0123456789012345678901234567890123456789", "build-arg:SOURCE_DATE_EPOCH": "1", "build-arg:SOURCE_CREATED": "created"}}},
			"resolvedDependencies": []any{map[string]any{"uri": "pkg:docker/example@digest=sha256:" + material, "digest": map[string]string{"sha256": material}}},
		},
		"runDetails": map[string]any{"builder": builder},
	})
	if err != nil {
		return err
	}
	spdxDigest, provenanceDigest, configDigest := digestFor(spdx), digestFor(provenance), digestFor([]byte(`{}`))
	contents, err := json.Marshal(manifest{Config: descriptor{Digest: configDigest}, Layers: []descriptor{{Digest: spdxDigest}, {Digest: provenanceDigest}}})
	if err != nil {
		return err
	}
	attestationDigest := digestFor(contents)
	attached := descriptor{Digest: attestationDigest, Annotations: map[string]string{"vnd.docker.reference.type": "attestation-manifest", "vnd.docker.reference.digest": runnableDigest}}
	_, _, err = attestationsEvidence([]descriptor{attached}, map[string][]byte{attestationDigest: contents, configDigest: []byte(`{}`), spdxDigest: spdx, provenanceDigest: provenance}, descriptor{Digest: runnableDigest}, "0123456789012345678901234567890123456789", "1", "created", []string{material})
	return err
}

func fixtureStatement(predicateType, subject string, predicate any) ([]byte, error) {
	statement := map[string]any{"_type": "https://in-toto.io/Statement/v0.1", "predicateType": predicateType, "predicate": predicate}
	if subject != "" {
		var value any
		if err := json.Unmarshal([]byte(subject), &value); err != nil {
			return nil, err
		}
		statement["subject"] = value
	}
	return json.Marshal(statement)
}

func digestFor(value []byte) string {
	sum := sha256.Sum256(value)
	return "sha256:" + hex.EncodeToString(sum[:])
}
