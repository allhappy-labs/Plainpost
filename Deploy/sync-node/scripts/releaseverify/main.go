// releaseverify is the offline, non-mutating OCI release-artifact inspector.
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxArchiveEntry   = 512 << 20
	ociManifest       = "application/vnd.oci.image.manifest.v1+json"
	dockerManifest    = "application/vnd.docker.distribution.manifest.v2+json"
	ociIndex          = "application/vnd.oci.image.index.v1+json"
	dockerIndex       = "application/vnd.docker.distribution.manifest.list.v2+json"
	buildKitBuildType = "https://github.com/moby/buildkit/blob/master/docs/attestations/slsa-definitions.md"
)

// inspectionLimits bound hostile-but-well-formed OCI inputs. Production
// ceilings are intentionally far above the two scratch runtime images while
// keeping offline verification from consuming unbounded disk or memory.
type inspectionLimits struct {
	MaxArchiveBytes        int64
	MaxArchiveEntries      int
	MaxArchivePayloadBytes int64
	MaxDescriptorTraversal int
	MaxRunnableLayers      int
	MaxAttestationLayers   int
	MaxLayerEntries        int
	MaxLayerRegularBytes   int64
}

var productionInspectionLimits = inspectionLimits{
	MaxArchiveBytes:        1 << 30,
	MaxArchiveEntries:      16_384,
	MaxArchivePayloadBytes: 1 << 30,
	MaxDescriptorTraversal: 4_096,
	MaxRunnableLayers:      256,
	MaxAttestationLayers:   64,
	MaxLayerEntries:        65_536,
	MaxLayerRegularBytes:   1 << 30,
}

var expectedMaterialURIPrefix = map[string]string{
	"ae4f3b554449e7e25548e7d8ccc029d17357348e30c6e3df01b92bc93654d6a9": "pkg:docker/docker/buildkit-syft-scanner@stable-1?digest=sha256:",
	"dc40a13b61304647ed7e5d581d246b86413dfc29d63c6d018310feb93cd98fc0": "pkg:docker/golang@1.26.11-bookworm?digest=sha256:",
	"63f52bd27b6aa6555f5d56500b70d7bb0afe51c654905be88a2c1cf967a77b1a": "pkg:docker/gcr.io/distroless/base-debian12@nonroot?digest=sha256:",
	"1c59e2c3c818eaa0f0628f695b36e7c9e362d6b219b36a54a32df645cbd7e1af": "pkg:docker/postgres@18.6-bookworm?digest=sha256:",
}

var (
	digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	secretPattern = regexp.MustCompile(`(?i)(secret|password|token|api[_-]?key|private[_-]?key)`)
)

type descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Platform    *platform         `json:"platform,omitempty"`
}
type platform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
}
type index struct {
	Manifests []descriptor `json:"manifests"`
}
type manifest struct {
	Config descriptor   `json:"config"`
	Layers []descriptor `json:"layers"`
}
type imageConfig struct {
	Created      string        `json:"created,omitempty"`
	Architecture string        `json:"architecture"`
	OS           string        `json:"os"`
	Config       runtimeConfig `json:"config"`
	RootFS       rootFS        `json:"rootfs"`
	History      []history     `json:"history"`
}
type runtimeConfig struct {
	User         string              `json:"User"`
	Env          []string            `json:"Env"`
	Labels       map[string]string   `json:"Labels"`
	Entrypoint   []string            `json:"Entrypoint"`
	Cmd          []string            `json:"Cmd"`
	Healthcheck  json.RawMessage     `json:"Healthcheck"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts"`
	WorkingDir   string              `json:"WorkingDir"`
	StopSignal   string              `json:"StopSignal"`
	Volumes      map[string]struct{} `json:"Volumes"`
}
type rootFS struct {
	Type    string   `json:"type"`
	DiffIDs []string `json:"diff_ids"`
}
type history struct {
	Created    string `json:"created,omitempty"`
	CreatedBy  string `json:"created_by,omitempty"`
	Author     string `json:"author,omitempty"`
	Comment    string `json:"comment,omitempty"`
	EmptyLayer bool   `json:"empty_layer,omitempty"`
}
type semanticHistory struct {
	CreatedBy  string `json:"created_by,omitempty"`
	Author     string `json:"author,omitempty"`
	Comment    string `json:"comment,omitempty"`
	EmptyLayer bool   `json:"empty_layer,omitempty"`
}
type configSemantic struct {
	Architecture string            `json:"architecture"`
	OS           string            `json:"os"`
	Config       runtimeConfig     `json:"config"`
	RootFS       rootFS            `json:"rootfs"`
	History      []semanticHistory `json:"history"`
}
type fileEvidence struct {
	Path   string `json:"path"`
	Type   string `json:"type"`
	SHA256 string `json:"sha256,omitempty"`
	Mode   int64  `json:"mode"`
	UID    int    `json:"uid"`
	GID    int    `json:"gid"`
	Link   string `json:"link,omitempty"`
}
type result struct {
	ArchiveSHA256          string         `json:"archive_sha256"`
	IndexSHA256            string         `json:"index_sha256"`
	RunnableManifestSHA256 string         `json:"runnable_manifest_sha256"`
	ConfigSHA256           string         `json:"config_sha256"`
	BinarySHA256           string         `json:"binary_sha256"`
	CABundleSHA256         string         `json:"ca_bundle_sha256"`
	SBOMSHA256             string         `json:"sbom_sha256"`
	ProvenanceSHA256       string         `json:"provenance_sha256"`
	Platform               string         `json:"platform"`
	User                   string         `json:"user"`
	Revision               string         `json:"revision"`
	Source                 string         `json:"source"`
	Files                  []fileEvidence `json:"files"`
	ConfigSemantic         configSemantic `json:"config_semantic"`
}

type canonicalClaims struct {
	Commit, TreeSHA256, ContextTarSHA256, CreatedUTC string
	SourceDateEpoch                                  int64
	BuilderImage, SBOMGenerator                      string
	CentralAccount, SyncNode                         string
}

func main() {
	validateSchema := flag.Bool("validate-schema", false, "validate JSON against checked schema")
	schemaPath := flag.String("schema", "", "checked schema JSON")
	documentPath := flag.String("document", "", "JSON document")
	archive := flag.String("archive", "", "OCI archive tar")
	binary := flag.String("binary", "", "absolute binary path in image")
	revision := flag.String("revision", "", "required git revision")
	sourceEpoch := flag.String("source-date-epoch", "", "required SOURCE_DATE_EPOCH")
	sourceCreated := flag.String("source-created", "", "required canonical SOURCE_CREATED")
	materials := flag.String("expected-materials", "", "comma-separated required sha256 build materials")
	output := flag.String("output", "", "result JSON path, or - for stdout")
	sbomOutput := flag.String("sbom-output", "", "optional raw SPDX statement output")
	provenanceOutput := flag.String("provenance-output", "", "optional raw SLSA statement output")
	canonicalDiagnostics := flag.Bool("canonical-diagnostics", false, "print fixed field names for canonical manifest mismatches")
	canonicalCommit := flag.String("canonical-commit", "", "expected canonical source commit")
	canonicalTree := flag.String("canonical-tree", "", "expected canonical source tree sha256")
	canonicalContext := flag.String("canonical-context", "", "expected canonical archived context sha256")
	canonicalCreated := flag.String("canonical-created", "", "expected canonical source creation time")
	canonicalEpoch := flag.Int64("canonical-epoch", -1, "expected canonical source epoch")
	canonicalBuilder := flag.String("canonical-builder", "", "expected pinned BuildKit image")
	canonicalScanner := flag.String("canonical-scanner", "", "expected pinned SBOM generator")
	canonicalAccount := flag.String("canonical-account", "", "expected account migration head")
	canonicalNode := flag.String("canonical-node", "", "expected sync-node migration head")
	flag.Parse()
	if *canonicalDiagnostics {
		if *documentPath == "" || *canonicalCommit == "" || *canonicalTree == "" || *canonicalContext == "" || *canonicalCreated == "" || *canonicalEpoch < 0 || *canonicalBuilder == "" || *canonicalScanner == "" || *canonicalAccount == "" || *canonicalNode == "" || flag.NArg() != 0 {
			fail(errors.New("usage: releaseverify --canonical-diagnostics --document <manifest.json> --canonical-commit <40hex> --canonical-tree <sha256> --canonical-context <sha256> --canonical-created <utc> --canonical-epoch <epoch> --canonical-builder <image> --canonical-scanner <image> --canonical-account <migration> --canonical-node <migration>"))
		}
		mismatches, err := canonicalManifestMismatchesFile(*documentPath, canonicalClaims{
			Commit: *canonicalCommit, TreeSHA256: *canonicalTree, ContextTarSHA256: *canonicalContext, CreatedUTC: *canonicalCreated, SourceDateEpoch: *canonicalEpoch,
			BuilderImage: *canonicalBuilder, SBOMGenerator: *canonicalScanner, CentralAccount: *canonicalAccount, SyncNode: *canonicalNode,
		})
		if err != nil {
			fail(err)
		}
		for _, field := range mismatches {
			fmt.Printf("canonical evidence mismatch %s\n", field)
		}
		return
	}
	if *validateSchema {
		if *schemaPath == "" || *documentPath == "" || flag.NArg() != 0 {
			fail(errors.New("usage: releaseverify --validate-schema --schema <schema.json> --document <document.json>"))
		}
		if err := validateCheckedSchema(*schemaPath, *documentPath); err != nil {
			fail(err)
		}
		return
	}
	if *archive == "" || *binary == "" || *revision == "" || *sourceEpoch == "" || *sourceCreated == "" || *output == "" || flag.NArg() != 0 {
		fail(errors.New("usage: releaseverify --archive <oci.tar> --binary </binary> --revision <40hex> --output <result.json|- >"))
	}
	if !regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(*revision) {
		fail(errors.New("revision must be lowercase 40-hex"))
	}
	if (*sbomOutput == "") != (*provenanceOutput == "") {
		fail(errors.New("SBOM and provenance outputs must be supplied together"))
	}
	uniqueMaterials := map[string]bool{}
	for _, material := range strings.Split(*materials, ",") {
		if !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(material) || uniqueMaterials[material] {
			fail(errors.New("expected materials must be sha256 digests"))
		}
		uniqueMaterials[material] = true
	}
	r, err := inspect(*archive, *binary, *revision, *sourceEpoch, *sourceCreated, strings.Split(*materials, ","))
	if err != nil {
		fail(err)
	}
	encoded, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		fail(err)
	}
	encoded = append(encoded, '\n')
	if *output == "-" {
		_, err = os.Stdout.Write(encoded)
	} else {
		err = os.WriteFile(*output, encoded, 0o600)
	}
	if err != nil {
		fail(err)
	}
	if *sbomOutput != "" {
		sbom, provenance, err := rawAttestationStatements(*archive)
		if err != nil {
			fail(err)
		}
		if err := os.WriteFile(*sbomOutput, sbom, 0o600); err != nil {
			fail(err)
		}
		if err := os.WriteFile(*provenanceOutput, provenance, 0o600); err != nil {
			fail(err)
		}
	}
}

func canonicalManifestMismatches(document []byte, expected canonicalClaims) ([]string, error) {
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("canonical manifest contains trailing JSON values")
	}
	root, ok := value.(map[string]any)
	if !ok {
		return []string{"manifest.shape"}, nil
	}
	mismatches := map[string]bool{}
	add := func(field string) { mismatches[field] = true }
	if !hasExactKeys(root, []string{"attestations", "builder", "images", "migrations", "platform", "required_user", "schema_version", "source"}) {
		add("manifest.shape")
	}
	if !matchesNumber(root["schema_version"], 1) {
		add("schema_version")
	}
	if root["platform"] != "linux/amd64" {
		add("platform")
	}
	if root["required_user"] != "65532:65532" {
		add("required_user")
	}
	expectedSource := map[string]any{"commit": expected.Commit, "tree_sha256": expected.TreeSHA256, "context_tar_sha256": expected.ContextTarSHA256, "created_utc": expected.CreatedUTC}
	source, ok := root["source"].(map[string]any)
	if !ok || !hasExactKeys(source, []string{"commit", "tree_sha256", "context_tar_sha256", "created_utc", "source_date_epoch"}) {
		add("source.shape")
	} else {
		for key, want := range expectedSource {
			if source[key] != want {
				add("source." + key)
			}
		}
		if !matchesNumber(source["source_date_epoch"], expected.SourceDateEpoch) {
			add("source.source_date_epoch")
		}
	}
	builder, ok := root["builder"].(map[string]any)
	if !ok {
		add("builder.shape")
	} else {
		if builder["driver"] != "docker-container" {
			add("builder.driver")
		}
		if builder["version"] != "v0.29.0" {
			add("builder.version")
		}
		if builder["image"] != expected.BuilderImage {
			add("builder.image")
		}
		if name, ok := builder["name"].(string); !ok || name == "" {
			add("builder.name")
		}
	}
	if !reflect.DeepEqual(root["attestations"], map[string]any{"sbom_generator": expected.SBOMGenerator, "provenance": "BuildKit mode=max"}) {
		add("attestations")
	}
	if !reflect.DeepEqual(root["migrations"], map[string]any{"central_account": expected.CentralAccount, "sync_node": expected.SyncNode}) {
		add("migrations")
	}
	images, ok := root["images"].(map[string]any)
	if !ok || !hasExactKeys(images, []string{"api", "sync_node"}) {
		add("images.shape")
	} else {
		imageKeys := []string{"archive_sha256", "base_image_digests", "binary_sha256", "ca_bundle_sha256", "config_semantic", "config_sha256", "dockerfile_sha256", "files", "index_sha256", "platform", "provenance_sha256", "revision", "runnable_manifest_sha256", "sbom_sha256", "source", "user"}
		for _, image := range []string{"api", "sync_node"} {
			entry, ok := images[image].(map[string]any)
			if !ok || !hasExactKeys(entry, imageKeys) {
				add("images." + image + ".shape")
			}
		}
	}
	fields := make([]string, 0, len(mismatches))
	for field := range mismatches {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	return fields, nil
}

func canonicalManifestMismatchesFile(documentPath string, expected canonicalClaims) ([]string, error) {
	return canonicalManifestMismatchesFileWithReader(documentPath, expected, 16<<20, os.ReadFile)
}

func canonicalManifestMismatchesFileWithReader(documentPath string, expected canonicalClaims, maximum int64, reader func(string) ([]byte, error)) ([]string, error) {
	document, err := readRegularFileLimited(documentPath, maximum, reader)
	if err != nil {
		return nil, err
	}
	return canonicalManifestMismatches(document, expected)
}

func hasExactKeys(object map[string]any, expected []string) bool {
	if len(object) != len(expected) {
		return false
	}
	for _, key := range expected {
		if _, ok := object[key]; !ok {
			return false
		}
	}
	return true
}

func matchesNumber(value any, expected int64) bool {
	number, ok := value.(json.Number)
	return ok && number.String() == strconv.FormatInt(expected, 10)
}

func validateCheckedSchema(schemaPath, documentPath string) error {
	return validateCheckedSchemaWithLimits(schemaPath, documentPath, 1<<20, 16<<20)
}

func validateCheckedSchemaWithLimits(schemaPath, documentPath string, maxSchemaBytes, maxDocumentBytes int64) error {
	schemaBytes, err := readRegularFileLimited(schemaPath, maxSchemaBytes, os.ReadFile)
	if err != nil {
		return err
	}
	documentBytes, err := readRegularFileLimited(documentPath, maxDocumentBytes, os.ReadFile)
	if err != nil {
		return err
	}
	var schema, document any
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		return fmt.Errorf("schema is invalid JSON: %w", err)
	}
	if err := json.Unmarshal(documentBytes, &document); err != nil {
		return fmt.Errorf("document is invalid JSON: %w", err)
	}
	root, ok := schema.(map[string]any)
	if !ok {
		return errors.New("schema root is not an object")
	}
	validator := checkedSchemaValidator{root: root}
	if err := validator.checkSchema(root, "#"); err != nil {
		return err
	}
	return validator.validate(root, document, "$", map[string]bool{})
}

// checkedSchemaValidator deliberately implements only the small, audited
// schema vocabulary used by release-manifest.schema.json. A newly introduced
// keyword is a verification failure, rather than silently weakening the
// release contract through a partial JSON Schema implementation.
type checkedSchemaValidator struct{ root map[string]any }

var supportedSchemaKeywords = map[string]bool{
	"$schema": true, "$defs": true, "$ref": true, "type": true,
	"properties": true, "required": true, "additionalProperties": true,
	"const": true, "pattern": true, "minLength": true, "minimum": true,
	"items": true, "minItems": true, "maxItems": true, "uniqueItems": true,
}

func (v checkedSchemaValidator) checkSchema(schema map[string]any, location string) error {
	for keyword := range schema {
		if !supportedSchemaKeywords[keyword] {
			return fmt.Errorf("unsupported schema keyword %q at %s", keyword, location)
		}
	}
	if reference, exists := schema["$ref"]; exists {
		if len(schema) != 1 {
			return fmt.Errorf("$ref cannot be combined with other keywords at %s", location)
		}
		if _, err := v.resolveReference(reference, location); err != nil {
			return err
		}
		return nil
	}
	if value, exists := schema["$schema"]; exists {
		if _, ok := value.(string); !ok {
			return fmt.Errorf("$schema must be a string at %s", location)
		}
	}
	if definitions, exists := schema["$defs"]; exists {
		entries, ok := definitions.(map[string]any)
		if !ok {
			return fmt.Errorf("$defs must be an object at %s", location)
		}
		for name, value := range entries {
			definition, ok := value.(map[string]any)
			if !ok || name == "" {
				return fmt.Errorf("invalid $defs entry at %s", location)
			}
			if err := v.checkSchema(definition, location+"/$defs/"+name); err != nil {
				return err
			}
		}
	}
	if value, exists := schema["type"]; exists {
		if err := checkSchemaTypes(value, location); err != nil {
			return err
		}
	}
	if value, exists := schema["properties"]; exists {
		properties, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("properties must be an object at %s", location)
		}
		for name, nested := range properties {
			child, ok := nested.(map[string]any)
			if !ok || name == "" {
				return fmt.Errorf("invalid property schema at %s", location)
			}
			if err := v.checkSchema(child, location+"/properties/"+name); err != nil {
				return err
			}
		}
	}
	if value, exists := schema["required"]; exists {
		if _, err := schemaStrings(value, "required", location); err != nil {
			return err
		}
	}
	if value, exists := schema["additionalProperties"]; exists {
		if allowed, ok := value.(bool); !ok || allowed {
			return fmt.Errorf("additionalProperties must be false at %s", location)
		}
	}
	if value, exists := schema["pattern"]; exists {
		pattern, ok := value.(string)
		if !ok {
			return fmt.Errorf("pattern must be a string at %s", location)
		}
		if _, err := regexp.Compile(pattern); err != nil {
			return fmt.Errorf("invalid pattern at %s: %w", location, err)
		}
	}
	if value, exists := schema["minLength"]; exists {
		if _, err := nonnegativeInteger(value, "minLength", location); err != nil {
			return err
		}
	}
	if value, exists := schema["minimum"]; exists {
		if _, ok := value.(float64); !ok {
			return fmt.Errorf("minimum must be a number at %s", location)
		}
	}
	if value, exists := schema["items"]; exists {
		items, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("items must be an object at %s", location)
		}
		if err := v.checkSchema(items, location+"/items"); err != nil {
			return err
		}
	}
	for _, keyword := range []string{"minItems", "maxItems"} {
		if value, exists := schema[keyword]; exists {
			if _, err := nonnegativeInteger(value, keyword, location); err != nil {
				return err
			}
		}
	}
	if value, exists := schema["uniqueItems"]; exists {
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("uniqueItems must be a boolean at %s", location)
		}
	}
	return nil
}

func checkSchemaTypes(value any, location string) error {
	values := []any{value}
	if list, ok := value.([]any); ok {
		values = list
	}
	if len(values) == 0 {
		return fmt.Errorf("type cannot be empty at %s", location)
	}
	seen := map[string]bool{}
	for _, value := range values {
		name, ok := value.(string)
		if !ok || !supportedJSONType(name) || seen[name] {
			return fmt.Errorf("unsupported type at %s", location)
		}
		seen[name] = true
	}
	return nil
}

func supportedJSONType(name string) bool {
	return name == "object" || name == "array" || name == "string" || name == "number" || name == "integer" || name == "boolean" || name == "null"
}

func schemaStrings(value any, keyword, location string) ([]string, error) {
	values, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an array at %s", keyword, location)
	}
	result, seen := make([]string, 0, len(values)), map[string]bool{}
	for _, value := range values {
		entry, ok := value.(string)
		if !ok || entry == "" || seen[entry] {
			return nil, fmt.Errorf("%s must contain unique nonempty strings at %s", keyword, location)
		}
		seen[entry] = true
		result = append(result, entry)
	}
	return result, nil
}

func nonnegativeInteger(value any, keyword, location string) (int, error) {
	number, ok := value.(float64)
	if !ok || number < 0 || math.Trunc(number) != number || number > float64(math.MaxInt) {
		return 0, fmt.Errorf("%s must be a nonnegative integer at %s", keyword, location)
	}
	return int(number), nil
}

func (v checkedSchemaValidator) resolveReference(value any, location string) (map[string]any, error) {
	reference, ok := value.(string)
	if !ok || !strings.HasPrefix(reference, "#/$defs/") || strings.TrimPrefix(reference, "#/$defs/") == "" || strings.Contains(strings.TrimPrefix(reference, "#/$defs/"), "/") {
		return nil, fmt.Errorf("unsupported $ref at %s", location)
	}
	definitions, ok := v.root["$defs"].(map[string]any)
	if !ok {
		return nil, errors.New("schema has no object $defs")
	}
	target, ok := definitions[strings.TrimPrefix(reference, "#/$defs/")].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unresolved $ref %q at %s", reference, location)
	}
	return target, nil
}

func (v checkedSchemaValidator) validate(schema map[string]any, value any, location string, activeReferences map[string]bool) error {
	if reference, exists := schema["$ref"]; exists {
		referenceName := reference.(string)
		if activeReferences[referenceName] {
			return fmt.Errorf("recursive $ref %q at %s", referenceName, location)
		}
		target, err := v.resolveReference(reference, location)
		if err != nil {
			return err
		}
		activeReferences[referenceName] = true
		err = v.validate(target, value, location, activeReferences)
		delete(activeReferences, referenceName)
		return err
	}
	if types, exists := schema["type"]; exists && !matchesSchemaType(value, types) {
		return fmt.Errorf("type mismatch at %s", location)
	}
	if expected, exists := schema["const"]; exists && !reflect.DeepEqual(value, expected) {
		return fmt.Errorf("const mismatch at %s", location)
	}
	if stringValue, ok := value.(string); ok {
		if expression, exists := schema["pattern"]; exists {
			pattern := regexp.MustCompile(expression.(string))
			if !pattern.MatchString(stringValue) {
				return fmt.Errorf("pattern mismatch at %s", location)
			}
		}
		if minimum, exists := schema["minLength"]; exists {
			length, _ := nonnegativeInteger(minimum, "minLength", location)
			if utf8.RuneCountInString(stringValue) < length {
				return fmt.Errorf("string is too short at %s", location)
			}
		}
	}
	if number, ok := value.(float64); ok {
		if minimum, exists := schema["minimum"]; exists && number < minimum.(float64) {
			return fmt.Errorf("number is below minimum at %s", location)
		}
	}
	if object, ok := value.(map[string]any); ok {
		if err := v.validateObject(schema, object, location, activeReferences); err != nil {
			return err
		}
	}
	if array, ok := value.([]any); ok {
		if err := v.validateArray(schema, array, location, activeReferences); err != nil {
			return err
		}
	}
	return nil
}

func matchesSchemaType(value, schemaTypes any) bool {
	types := []any{schemaTypes}
	if list, ok := schemaTypes.([]any); ok {
		types = list
	}
	for _, candidate := range types {
		name := candidate.(string)
		switch name {
		case "null":
			if value == nil {
				return true
			}
		case "object":
			if _, ok := value.(map[string]any); ok {
				return true
			}
		case "array":
			if _, ok := value.([]any); ok {
				return true
			}
		case "string":
			if _, ok := value.(string); ok {
				return true
			}
		case "boolean":
			if _, ok := value.(bool); ok {
				return true
			}
		case "number":
			if _, ok := value.(float64); ok {
				return true
			}
		case "integer":
			if number, ok := value.(float64); ok && math.Trunc(number) == number {
				return true
			}
		}
	}
	return false
}

func (v checkedSchemaValidator) validateObject(schema map[string]any, object map[string]any, location string, activeReferences map[string]bool) error {
	properties, _ := schema["properties"].(map[string]any)
	if required, exists := schema["required"]; exists {
		for _, name := range required.([]any) {
			if _, exists := object[name.(string)]; !exists {
				return fmt.Errorf("missing required property %q at %s", name, location)
			}
		}
	}
	if schema["additionalProperties"] == false {
		for name := range object {
			if _, exists := properties[name]; !exists {
				return fmt.Errorf("unexpected property %q at %s", name, location)
			}
		}
	}
	for name, nested := range properties {
		if property, exists := object[name]; exists {
			if err := v.validate(nested.(map[string]any), property, location+"."+name, activeReferences); err != nil {
				return err
			}
		}
	}
	return nil
}

func (v checkedSchemaValidator) validateArray(schema map[string]any, array []any, location string, activeReferences map[string]bool) error {
	if minimum, exists := schema["minItems"]; exists {
		count, _ := nonnegativeInteger(minimum, "minItems", location)
		if len(array) < count {
			return fmt.Errorf("array has too few items at %s", location)
		}
	}
	if maximum, exists := schema["maxItems"]; exists {
		count, _ := nonnegativeInteger(maximum, "maxItems", location)
		if len(array) > count {
			return fmt.Errorf("array has too many items at %s", location)
		}
	}
	if schema["uniqueItems"] == true {
		seen := map[string]bool{}
		for _, item := range array {
			canonical, err := json.Marshal(item)
			if err != nil {
				return fmt.Errorf("cannot canonicalize array item at %s: %w", location, err)
			}
			if seen[string(canonical)] {
				return fmt.Errorf("array has duplicate item at %s", location)
			}
			seen[string(canonical)] = true
		}
	}
	if nested, exists := schema["items"]; exists {
		for index, item := range array {
			if err := v.validate(nested.(map[string]any), item, fmt.Sprintf("%s[%d]", location, index), activeReferences); err != nil {
				return err
			}
		}
	}
	return nil
}

func rawAttestationStatements(archivePath string) ([]byte, []byte, error) {
	archive, err := readArchiveFile(archivePath, productionInspectionLimits)
	if err != nil {
		return nil, nil, err
	}
	blobs, files, err := readOCIArchiveWithLimits(archive, productionInspectionLimits)
	if err != nil {
		return nil, nil, err
	}
	var root index
	if err := json.Unmarshal(files["index.json"], &root); err != nil {
		return nil, nil, err
	}
	runnable, attestations, err := locateDescriptorsWithLimits(root, blobs, productionInspectionLimits)
	if err != nil {
		return nil, nil, err
	}
	return rawAttestationPayloadsWithLimits(attestations, blobs, runnable, productionInspectionLimits)
}

func rawAttestationPayloadsWithLimits(attestations []descriptor, blobs map[string][]byte, runnable descriptor, limits inspectionLimits) ([]byte, []byte, error) {
	var sbom, provenance []byte
	processedLayers := 0
	for _, item := range attestations {
		if item.Annotations["vnd.docker.reference.type"] != "attestation-manifest" || item.Annotations["vnd.docker.reference.digest"] != runnable.Digest {
			return nil, nil, errors.New("attestation descriptor is not bound to runnable manifest")
		}
		contents, err := blob(blobs, item.Digest)
		if err != nil {
			return nil, nil, err
		}
		var attestation manifest
		if err := json.Unmarshal(contents, &attestation); err != nil {
			return nil, nil, err
		}
		for _, layer := range attestation.Layers {
			if err := consumeAttestationLayer(&processedLayers, limits); err != nil {
				return nil, nil, err
			}
			payload, err := blob(blobs, layer.Digest)
			if err != nil {
				return nil, nil, err
			}
			var statement struct {
				Type          string `json:"_type"`
				PredicateType string `json:"predicateType"`
			}
			if json.Unmarshal(payload, &statement) != nil || statement.Type != "https://in-toto.io/Statement/v0.1" {
				return nil, nil, errors.New("malformed attestation statement")
			}
			switch statement.PredicateType {
			case "https://spdx.dev/Document":
				if sbom != nil {
					return nil, nil, errors.New("multiple SBOM predicates")
				}
				sbom = payload
			case "https://slsa.dev/provenance/v1":
				if provenance != nil {
					return nil, nil, errors.New("multiple provenance predicates")
				}
				provenance = payload
			}
		}
	}
	if sbom == nil || provenance == nil {
		return nil, nil, errors.New("required attestation predicates are absent")
	}
	return sbom, provenance, nil
}

func fail(err error) { fmt.Fprintln(os.Stderr, "release verification:", err); os.Exit(1) }

func inspect(archivePath, binaryPath, revision, sourceEpoch, sourceCreated string, materials []string) (result, error) {
	archive, err := readArchiveFile(archivePath, productionInspectionLimits)
	if err != nil {
		return result{}, err
	}
	blobs, files, err := readOCIArchiveWithLimits(archive, productionInspectionLimits)
	if err != nil {
		return result{}, err
	}
	indexBytes := files["index.json"]
	if len(indexBytes) == 0 {
		return result{}, errors.New("OCI index.json is missing")
	}
	var root index
	if err := json.Unmarshal(indexBytes, &root); err != nil {
		return result{}, fmt.Errorf("parse OCI index: %w", err)
	}
	runnable, attestations, err := locateDescriptorsWithLimits(root, blobs, productionInspectionLimits)
	if err != nil {
		return result{}, err
	}
	manifestBytes, err := blob(blobs, runnable.Digest)
	if err != nil {
		return result{}, err
	}
	var runnableManifest manifest
	if err := json.Unmarshal(manifestBytes, &runnableManifest); err != nil {
		return result{}, fmt.Errorf("parse runnable manifest: %w", err)
	}
	configBytes, err := blob(blobs, runnableManifest.Config.Digest)
	if err != nil {
		return result{}, err
	}
	var config imageConfig
	if err := json.Unmarshal(configBytes, &config); err != nil {
		return result{}, fmt.Errorf("parse runnable config: %w", err)
	}
	if config.OS != "linux" || config.Architecture != "amd64" || config.Config.User != "65532:65532" {
		return result{}, errors.New("runnable config is not linux/amd64 user 65532:65532")
	}
	if config.Config.Labels["org.opencontainers.image.revision"] != revision {
		return result{}, errors.New("runnable revision label does not match source commit")
	}
	if config.Config.Labels["org.opencontainers.image.source"] == "" {
		return result{}, errors.New("runnable source label is absent")
	}
	for _, entry := range config.Config.Env {
		if secretPattern.MatchString(strings.SplitN(entry, "=", 2)[0]) {
			return result{}, errors.New("runnable config has secret-shaped environment")
		}
	}
	sbom, provenance, err := attestationsEvidence(attestations, blobs, runnable, revision, sourceEpoch, sourceCreated, materials)
	if err != nil {
		return result{}, err
	}
	fs, err := applyLayersWithLimits(runnableManifest.Layers, blobs, productionInspectionLimits)
	if err != nil {
		return result{}, err
	}
	binaryFile, ok := fs[strings.TrimPrefix(binaryPath, "/")]
	if !ok || binaryFile.Type != "file" {
		return result{}, errors.New("application binary is absent from final rootfs")
	}
	caBundle, err := validateFinalRootfs(fs, strings.TrimPrefix(binaryPath, "/"))
	if err != nil {
		return result{}, err
	}
	evidence := make([]fileEvidence, 0, len(fs))
	for _, item := range fs {
		evidence = append(evidence, item)
	}
	sort.Slice(evidence, func(i, j int) bool { return evidence[i].Path < evidence[j].Path })
	return result{ArchiveSHA256: hash(archive), IndexSHA256: hash(indexBytes), RunnableManifestSHA256: trimDigest(runnable.Digest), ConfigSHA256: trimDigest(runnableManifest.Config.Digest), BinarySHA256: binaryFile.SHA256, CABundleSHA256: caBundle, SBOMSHA256: sbom, ProvenanceSHA256: provenance, Platform: "linux/amd64", User: config.Config.User, Revision: revision, Source: config.Config.Labels["org.opencontainers.image.source"], Files: evidence, ConfigSemantic: canonicalConfig(config)}, nil
}

func canonicalConfig(config imageConfig) configSemantic {
	history := make([]semanticHistory, len(config.History))
	for i, item := range config.History {
		history[i] = semanticHistory{CreatedBy: item.CreatedBy, Author: item.Author, Comment: item.Comment, EmptyLayer: item.EmptyLayer}
	}
	return configSemantic{Architecture: config.Architecture, OS: config.OS, Config: config.Config, RootFS: config.RootFS, History: history}
}

func validateFinalRootfs(fs map[string]fileEvidence, binary string) (string, error) {
	const caPath = "etc/ssl/certs/ca-certificates.crt"
	ca, ok := fs[caPath]
	if !ok || ca.Type != "file" || ca.SHA256 == "" || ca.Mode != 0o444 || ca.UID != 0 || ca.GID != 0 {
		return "", errors.New("final rootfs CA bundle is absent")
	}
	for name, item := range fs {
		if secretPattern.MatchString(name) {
			return "", fmt.Errorf("secret-shaped layer path %q", name)
		}
		if name == binary && item.Type == "file" && item.Mode == 0o755 && item.UID == 65532 && item.GID == 65532 ||
			name == caPath && item.Type == "file" && item.Mode == 0o444 && item.UID == 0 && item.GID == 0 ||
			caRuntimeEntry(name, item) ||
			binary == "plainpost-sync-node" && postgresRuntimeEntry(name, item, fs) {
			continue
		}
		return "", fmt.Errorf("final rootfs contains an unexpected %s %q", item.Type, name)
	}
	if binary == "plainpost-sync-node" {
		if err := validatePostgreSQL18Tools(fs); err != nil {
			return "", err
		}
	}
	return ca.SHA256, nil
}

func caRuntimeEntry(name string, item fileEvidence) bool {
	if name != "etc" && name != "etc/ssl" && name != "etc/ssl/certs" {
		return false
	}
	return item.Type == "dir" && item.Mode == 0o755 && item.UID == 0 && item.GID == 0
}

func validatePostgreSQL18Tools(fs map[string]fileEvidence) error {
	binDirectory, ok := fs["usr/lib/postgresql/18/bin"]
	if !ok || binDirectory.Type != "dir" || binDirectory.Mode != 0o755 || binDirectory.UID != 0 || binDirectory.GID != 0 {
		return errors.New("final rootfs is missing the PostgreSQL 18 bin directory")
	}
	required := map[string]string{
		"lib64/ld-linux-x86-64.so.2":           "PostgreSQL 18 dynamic loader",
		"usr/bin/pg_dump":                      "PostgreSQL 18 pg_dump wrapper",
		"usr/bin/pg_restore":                   "PostgreSQL 18 pg_restore wrapper",
		"usr/lib/postgresql/18/bin/pg_dump":    "versioned PostgreSQL 18 pg_dump",
		"usr/lib/postgresql/18/bin/pg_restore": "versioned PostgreSQL 18 pg_restore",
	}
	for path, description := range required {
		item, ok := fs[path]
		if !ok || item.Type != "file" || item.SHA256 == "" || (item.Mode != 0o555 && item.Mode != 0o755) || item.UID != 0 || item.GID != 0 {
			return fmt.Errorf("final rootfs is missing required %s at %q", description, path)
		}
	}
	for _, tool := range []string{"pg_dump", "pg_restore"} {
		unversioned := fs["usr/bin/"+tool].SHA256
		versioned := fs["usr/lib/postgresql/18/bin/"+tool].SHA256
		if unversioned != versioned {
			return fmt.Errorf("final rootfs %s hash does not match its PostgreSQL 18 versioned binary", tool)
		}
	}
	return nil
}

var postgresRuntimeLibraries = map[string]string{
	"lib/x86_64-linux-gnu/ld-linux-x86-64.so.2":  "",
	"lib/x86_64-linux-gnu/libc.so.6":             "",
	"lib/x86_64-linux-gnu/libcom_err.so.2":       "libcom_err.so.2.1",
	"lib/x86_64-linux-gnu/libcom_err.so.2.1":     "",
	"lib/x86_64-linux-gnu/libcrypto.so.3":        "",
	"lib/x86_64-linux-gnu/libffi.so.8":           "libffi.so.8.1.2",
	"lib/x86_64-linux-gnu/libffi.so.8.1.2":       "",
	"lib/x86_64-linux-gnu/libgmp.so.10":          "libgmp.so.10.4.1",
	"lib/x86_64-linux-gnu/libgmp.so.10.4.1":      "",
	"lib/x86_64-linux-gnu/libgnutls.so.30":       "libgnutls.so.30.34.3",
	"lib/x86_64-linux-gnu/libgnutls.so.30.34.3":  "",
	"lib/x86_64-linux-gnu/libgssapi_krb5.so.2":   "libgssapi_krb5.so.2.2",
	"lib/x86_64-linux-gnu/libgssapi_krb5.so.2.2": "",
	"lib/x86_64-linux-gnu/libhogweed.so.6":       "libhogweed.so.6.6",
	"lib/x86_64-linux-gnu/libhogweed.so.6.6":     "",
	"lib/x86_64-linux-gnu/libidn2.so.0":          "libidn2.so.0.3.8",
	"lib/x86_64-linux-gnu/libidn2.so.0.3.8":      "",
	"lib/x86_64-linux-gnu/libk5crypto.so.3":      "libk5crypto.so.3.1",
	"lib/x86_64-linux-gnu/libk5crypto.so.3.1":    "",
	"lib/x86_64-linux-gnu/libkeyutils.so.1":      "libkeyutils.so.1.10",
	"lib/x86_64-linux-gnu/libkeyutils.so.1.10":   "",
	"lib/x86_64-linux-gnu/libkrb5.so.3":          "libkrb5.so.3.3",
	"lib/x86_64-linux-gnu/libkrb5.so.3.3":        "",
	"lib/x86_64-linux-gnu/libkrb5support.so.0":   "libkrb5support.so.0.1",
	"lib/x86_64-linux-gnu/libkrb5support.so.0.1": "",
	"lib/x86_64-linux-gnu/liblber-2.5.so.0":      "liblber-2.5.so.0.1.8",
	"lib/x86_64-linux-gnu/liblber-2.5.so.0.1.8":  "",
	"lib/x86_64-linux-gnu/libldap-2.5.so.0":      "libldap-2.5.so.0.1.8",
	"lib/x86_64-linux-gnu/libldap-2.5.so.0.1.8":  "",
	"lib/x86_64-linux-gnu/liblz4.so.1":           "liblz4.so.1.9.4",
	"lib/x86_64-linux-gnu/liblz4.so.1.9.4":       "",
	"lib/x86_64-linux-gnu/libm.so.6":             "",
	"lib/x86_64-linux-gnu/libnettle.so.8":        "libnettle.so.8.6",
	"lib/x86_64-linux-gnu/libnettle.so.8.6":      "",
	"lib/x86_64-linux-gnu/libnss_dns.so.2":       "",
	"lib/x86_64-linux-gnu/libnss_files.so.2":     "",
	"lib/x86_64-linux-gnu/libp11-kit.so.0":       "libp11-kit.so.0.3.0",
	"lib/x86_64-linux-gnu/libp11-kit.so.0.3.0":   "",
	"lib/x86_64-linux-gnu/libpq.so.5":            "libpq.so.5.18",
	"lib/x86_64-linux-gnu/libpq.so.5.18":         "",
	"lib/x86_64-linux-gnu/libresolv.so.2":        "",
	"lib/x86_64-linux-gnu/libsasl2.so.2":         "libsasl2.so.2.0.25",
	"lib/x86_64-linux-gnu/libsasl2.so.2.0.25":    "",
	"lib/x86_64-linux-gnu/libssl.so.3":           "",
	"lib/x86_64-linux-gnu/libtasn1.so.6":         "libtasn1.so.6.6.3",
	"lib/x86_64-linux-gnu/libtasn1.so.6.6.3":     "",
	"lib/x86_64-linux-gnu/libunistring.so.2":     "libunistring.so.2.2.0",
	"lib/x86_64-linux-gnu/libunistring.so.2.2.0": "",
	"lib/x86_64-linux-gnu/libz.so.1":             "libz.so.1.2.13",
	"lib/x86_64-linux-gnu/libz.so.1.2.13":        "",
	"lib/x86_64-linux-gnu/libzstd.so.1":          "libzstd.so.1.5.4",
	"lib/x86_64-linux-gnu/libzstd.so.1.5.4":      "",
}

func postgresRuntimeEntry(name string, item fileEvidence, fs map[string]fileEvidence) bool {
	_, isLibrary := postgresRuntimeLibraries[name]
	directories := map[string]bool{
		"etc": true, "etc/ssl": true, "etc/ssl/certs": true,
		"lib": true, "lib64": true, "usr": true, "usr/bin": true, "usr/lib": true,
		"usr/lib/postgresql": true, "usr/lib/postgresql/18": true, "usr/lib/postgresql/18/bin": true,
		"lib/x86_64-linux-gnu": true,
	}
	if directories[name] {
		return item.Type == "dir" && item.Mode == 0o755 && item.UID == 0 && item.GID == 0
	}
	allowed := name == "lib64/ld-linux-x86-64.so.2" || name == "usr/bin/pg_dump" || name == "usr/bin/pg_restore" ||
		name == "usr/lib/postgresql/18/bin/pg_dump" || name == "usr/lib/postgresql/18/bin/pg_restore" ||
		isLibrary
	if !allowed || item.UID != 0 || item.GID != 0 {
		return false
	}
	if target := postgresRuntimeLibraries[name]; target != "" {
		if item.Type != "symlink" || item.Link != target {
			return false
		}
		targetPath := path.Join(path.Dir(name), target)
		targetItem, ok := fs[targetPath]
		return ok && targetItem.Type == "file" && targetItem.UID == 0 && targetItem.GID == 0
	}
	if isLibrary {
		return item.Type == "file" && (item.Mode == 0o444 || item.Mode == 0o555 || item.Mode == 0o644 || item.Mode == 0o755)
	}
	switch item.Type {
	case "dir":
		return item.Mode == 0o755
	case "file":
		return item.Mode == 0o444 || item.Mode == 0o555 || item.Mode == 0o644 || item.Mode == 0o755
	case "symlink":
		return item.Link != ""
	default:
		return false
	}
}

func readArchiveFile(archivePath string, limits inspectionLimits) ([]byte, error) {
	return readArchiveFileWithReader(archivePath, limits, os.ReadFile)
}

func readArchiveFileWithReader(archivePath string, limits inspectionLimits, reader func(string) ([]byte, error)) ([]byte, error) {
	return readRegularFileLimited(archivePath, limits.MaxArchiveBytes, reader)
}

func readRegularFileLimited(filePath string, maximum int64, reader func(string) ([]byte, error)) ([]byte, error) {
	info, err := os.Lstat(filePath)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("input must be a regular file")
	}
	if maximum > 0 && info.Size() > maximum {
		return nil, errors.New("input exceeds size limit")
	}
	contents, err := reader(filePath)
	if err != nil {
		return nil, err
	}
	if maximum > 0 && int64(len(contents)) > maximum {
		return nil, errors.New("input exceeds size limit after read")
	}
	return contents, nil
}

func readOCIArchive(archive []byte) (map[string][]byte, map[string][]byte, error) {
	return readOCIArchiveWithLimits(archive, productionInspectionLimits)
}

func readOCIArchiveWithLimits(archive []byte, limits inspectionLimits) (map[string][]byte, map[string][]byte, error) {
	blobs, files := map[string][]byte{}, map[string][]byte{}
	seen := map[string]bool{}
	entries := 0
	var payloadBytes int64
	tr := tar.NewReader(bytes.NewReader(archive))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		entries++
		if limits.MaxArchiveEntries > 0 && entries > limits.MaxArchiveEntries {
			return nil, nil, errors.New("OCI archive has too many entries")
		}
		if err := safeArchiveEntry(h); err != nil {
			return nil, nil, err
		}
		contents, err := io.ReadAll(io.LimitReader(tr, maxArchiveEntry+1))
		if err != nil {
			return nil, nil, err
		}
		if int64(len(contents)) > maxArchiveEntry {
			return nil, nil, errors.New("OCI archive entry exceeds size limit")
		}
		payloadBytes += int64(len(contents))
		if limits.MaxArchivePayloadBytes > 0 && payloadBytes > limits.MaxArchivePayloadBytes {
			return nil, nil, errors.New("OCI archive payload exceeds aggregate size limit")
		}
		name := strings.TrimPrefix(path.Clean(h.Name), "./")
		if seen[name] {
			return nil, nil, fmt.Errorf("duplicate OCI archive entry %q", name)
		}
		seen[name] = true
		if strings.HasPrefix(name, "blobs/sha256/") {
			digest := "sha256:" + strings.TrimPrefix(name, "blobs/sha256/")
			if !digestPattern.MatchString(digest) || hash(contents) != trimDigest(digest) {
				return nil, nil, fmt.Errorf("invalid OCI blob %q", name)
			}
			blobs[digest] = contents
		} else if h.Typeflag == tar.TypeReg {
			files[name] = contents
		}
	}
	return blobs, files, nil
}

func safeArchiveEntry(h *tar.Header) error {
	if err := safePath(h.Name); err != nil {
		return err
	}
	if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir {
		return fmt.Errorf("unsafe archive entry type for %q", h.Name)
	}
	return nil
}

func safePath(name string) error {
	clean := path.Clean(name)
	if name == "" || path.IsAbs(name) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("unsafe archive path %q", name)
	}
	return nil
}

func locateDescriptors(root index, blobs map[string][]byte) (descriptor, []descriptor, error) {
	return locateDescriptorsWithLimits(root, blobs, productionInspectionLimits)
}

func locateDescriptorsWithLimits(root index, blobs map[string][]byte, limits inspectionLimits) (descriptor, []descriptor, error) {
	var runnable []descriptor
	var attestations []descriptor
	queue := append([]descriptor(nil), root.Manifests...)
	visited := map[string]bool{}
	traversed := 0
	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]
		traversed++
		if limits.MaxDescriptorTraversal > 0 && traversed > limits.MaxDescriptorTraversal {
			return descriptor{}, nil, errors.New("OCI descriptor traversal exceeds limit")
		}
		if supportedIndexMediaType(item.MediaType) {
			if item.Platform != nil || visited[item.Digest] {
				return descriptor{}, nil, errors.New("OCI index contains an unsafe nested index descriptor")
			}
			visited[item.Digest] = true
			contents, err := blob(blobs, item.Digest)
			if err != nil {
				return descriptor{}, nil, err
			}
			var nested index
			if err := json.Unmarshal(contents, &nested); err != nil || len(nested.Manifests) == 0 {
				return descriptor{}, nil, errors.New("OCI nested index is malformed")
			}
			queue = append(queue, nested.Manifests...)
			continue
		}
		if item.Platform != nil && item.Platform.OS == "linux" && item.Platform.Architecture == "amd64" && supportedManifestMediaType(item.MediaType) {
			runnable = append(runnable, item)
			continue
		}
		if item.Platform != nil && item.Platform.OS == "unknown" && item.Platform.Architecture == "unknown" && supportedManifestMediaType(item.MediaType) {
			attestations = append(attestations, item)
			continue
		}
		return descriptor{}, nil, errors.New("OCI index contains mutable or unsupported platform descriptor")
	}
	if len(runnable) != 1 {
		return descriptor{}, nil, errors.New("OCI index must contain exactly one linux/amd64 runnable descriptor")
	}
	if len(attestations) == 0 {
		return descriptor{}, nil, errors.New("OCI index has no BuildKit attestations")
	}
	return runnable[0], attestations, nil
}

func supportedManifestMediaType(value string) bool {
	return value == ociManifest || value == dockerManifest
}

func supportedIndexMediaType(value string) bool { return value == ociIndex || value == dockerIndex }

func attestationsEvidence(attestations []descriptor, blobs map[string][]byte, runnable descriptor, revision, sourceEpoch, sourceCreated string, expectedMaterials []string) (string, string, error) {
	return attestationsEvidenceWithLimits(attestations, blobs, runnable, revision, sourceEpoch, sourceCreated, expectedMaterials, productionInspectionLimits)
}

func attestationsEvidenceWithLimits(attestations []descriptor, blobs map[string][]byte, runnable descriptor, revision, sourceEpoch, sourceCreated string, expectedMaterials []string, limits inspectionLimits) (string, string, error) {
	var sbom, provenance string
	processedLayers := 0
	for _, item := range attestations {
		if item.Annotations["vnd.docker.reference.type"] != "attestation-manifest" || item.Annotations["vnd.docker.reference.digest"] != runnable.Digest {
			return "", "", errors.New("attestation descriptor is not bound to runnable manifest")
		}
		attestationBytes, err := blob(blobs, item.Digest)
		if err != nil {
			return "", "", err
		}
		var attestation manifest
		if err := json.Unmarshal(attestationBytes, &attestation); err != nil {
			return "", "", fmt.Errorf("parse attestation manifest: %w", err)
		}
		if _, err := blob(blobs, attestation.Config.Digest); err != nil {
			return "", "", fmt.Errorf("attestation config is invalid: %w", err)
		}
		for _, layer := range attestation.Layers {
			if err := consumeAttestationLayer(&processedLayers, limits); err != nil {
				return "", "", err
			}
			payload, err := blob(blobs, layer.Digest)
			if err != nil {
				return "", "", err
			}
			var statement struct {
				Type          string          `json:"_type"`
				PredicateType string          `json:"predicateType"`
				Subject       json.RawMessage `json:"subject"`
				Predicate     json.RawMessage `json:"predicate"`
			}
			if err := json.Unmarshal(payload, &statement); err != nil || statement.Type != "https://in-toto.io/Statement/v0.1" || len(statement.Predicate) == 0 || !json.Valid(statement.Predicate) {
				return "", "", errors.New("malformed attestation predicate")
			}
			subjectJSON := bytes.TrimSpace(statement.Subject)
			if len(subjectJSON) == 0 || bytes.Equal(subjectJSON, []byte("null")) {
				return "", "", errors.New("attestation subject must be present and non-null")
			}
			var subject []struct {
				Name   string            `json:"name"`
				Digest map[string]string `json:"digest"`
			}
			if err := json.Unmarshal(subjectJSON, &subject); err != nil {
				return "", "", errors.New("attestation subject is not an array")
			}
			if len(subject) > 0 && (len(subject) != 1 || subject[0].Name == "" || subject[0].Digest["sha256"] != trimDigest(runnable.Digest) || len(subject[0].Digest) != 1) {
				return "", "", errors.New("attestation subject does not exactly bind runnable manifest")
			}
			if statement.PredicateType != "https://spdx.dev/Document" && statement.PredicateType != "https://slsa.dev/provenance/v1" {
				return "", "", errors.New("unsupported attestation predicate")
			}
			if statement.PredicateType == "https://spdx.dev/Document" {
				if sbom != "" {
					return "", "", errors.New("multiple SBOM predicates")
				}
				var document struct {
					SPDXID      string            `json:"SPDXID"`
					SPDXVersion string            `json:"spdxVersion"`
					Packages    []json.RawMessage `json:"packages"`
				}
				if json.Unmarshal(statement.Predicate, &document) != nil || document.SPDXID != "SPDXRef-DOCUMENT" || document.SPDXVersion == "" || len(document.Packages) == 0 {
					return "", "", errors.New("SBOM predicate is not a meaningful SPDX document")
				}
				sbom = trimDigest(layer.Digest)
			}
			if statement.PredicateType == "https://slsa.dev/provenance/v1" {
				if provenance != "" {
					return "", "", errors.New("multiple provenance predicates")
				}
				var provenanceStatement struct {
					BuildDefinition struct {
						BuildType          string `json:"buildType"`
						ExternalParameters struct {
							Request struct {
								Frontend string            `json:"frontend"`
								Args     map[string]string `json:"args"`
							} `json:"request"`
						} `json:"externalParameters"`
						ResolvedDependencies []struct {
							URI    string            `json:"uri"`
							Digest map[string]string `json:"digest"`
						} `json:"resolvedDependencies"`
					} `json:"buildDefinition"`
					RunDetails struct {
						Builder struct {
							ID json.RawMessage `json:"id"`
						} `json:"builder"`
					} `json:"runDetails"`
				}
				if json.Unmarshal(statement.Predicate, &provenanceStatement) != nil || provenanceStatement.BuildDefinition.BuildType != buildKitBuildType || provenanceStatement.BuildDefinition.ExternalParameters.Request.Frontend != "dockerfile.v0" || len(provenanceStatement.BuildDefinition.ResolvedDependencies) == 0 {
					return "", "", errors.New("provenance predicate is not a meaningful BuildKit statement")
				}
				args := provenanceStatement.BuildDefinition.ExternalParameters.Request.Args
				builderID := bytes.TrimSpace(provenanceStatement.RunDetails.Builder.ID)
				if len(builderID) == 0 || bytes.Equal(builderID, []byte("null")) {
					return "", "", errors.New("provenance builder id must be present and non-null")
				}
				var builderIDString string
				if err := json.Unmarshal(builderID, &builderIDString); err != nil {
					return "", "", errors.New("provenance builder id must be a string")
				}
				if builderIDString != "" {
					return "", "", errors.New("provenance builder id must be the accepted local value")
				}
				if len(args) != 3 || args["build-arg:SOURCE_REVISION"] != revision || args["build-arg:SOURCE_DATE_EPOCH"] != sourceEpoch || args["build-arg:SOURCE_CREATED"] != sourceCreated {
					return "", "", errors.New("provenance build arguments do not exactly match source")
				}
				for key := range provenanceStatement.BuildDefinition.ExternalParameters.Request.Args {
					if secretPattern.MatchString(key) {
						return "", "", errors.New("provenance has secret-shaped build argument")
					}
				}
				materials := map[string]bool{}
				for _, dependency := range provenanceStatement.BuildDefinition.ResolvedDependencies {
					if !strings.HasPrefix(dependency.URI, "pkg:docker/") || dependency.Digest["sha256"] == "" || len(dependency.Digest) != 1 {
						return "", "", errors.New("provenance has unsupported build material")
					}
					if prefix, known := expectedMaterialURIPrefix[dependency.Digest["sha256"]]; known && !strings.HasPrefix(dependency.URI, prefix+dependency.Digest["sha256"]) {
						return "", "", errors.New("provenance material URI does not bind expected digest")
					}
					if materials[dependency.Digest["sha256"]] {
						return "", "", errors.New("provenance has duplicate build material")
					}
					materials[dependency.Digest["sha256"]] = true
				}
				for _, digest := range expectedMaterials {
					if !materials[digest] {
						return "", "", errors.New("provenance is missing pinned build material")
					}
				}
				if len(materials) != len(expectedMaterials) {
					return "", "", errors.New("provenance has unexpected build material")
				}
				provenance = trimDigest(layer.Digest)
			}
		}
	}
	if sbom == "" || provenance == "" {
		return "", "", errors.New("required SBOM or provenance predicate is absent or malformed")
	}
	return sbom, provenance, nil
}

func consumeAttestationLayer(processed *int, limits inspectionLimits) error {
	*processed = *processed + 1
	if limits.MaxAttestationLayers > 0 && *processed > limits.MaxAttestationLayers {
		return errors.New("attestation layer descriptor count exceeds limit")
	}
	return nil
}

func applyLayers(layers []descriptor, blobs map[string][]byte) (map[string]fileEvidence, error) {
	return applyLayersWithLimits(layers, blobs, productionInspectionLimits)
}

func applyLayersWithLimits(layers []descriptor, blobs map[string][]byte, limits inspectionLimits) (map[string]fileEvidence, error) {
	if limits.MaxRunnableLayers > 0 && len(layers) > limits.MaxRunnableLayers {
		return nil, errors.New("runnable image has too many layers")
	}
	fs := map[string]fileEvidence{}
	entries := 0
	var regularBytes int64
	for _, layer := range layers {
		compressed, err := blob(blobs, layer.Digest)
		if err != nil {
			return nil, err
		}
		gz, err := gzip.NewReader(bytes.NewReader(compressed))
		if err != nil {
			return nil, fmt.Errorf("layer is not a gzip tar: %w", err)
		}
		tr := tar.NewReader(gz)
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				gz.Close()
				return nil, err
			}
			entries++
			if limits.MaxLayerEntries > 0 && entries > limits.MaxLayerEntries {
				gz.Close()
				return nil, errors.New("decompressed layer entry count exceeds limit")
			}
			if err := safeLayerEntry(h); err != nil {
				gz.Close()
				return nil, err
			}
			name := strings.TrimPrefix(path.Clean(h.Name), "./")
			base := path.Base(name)
			if strings.HasPrefix(base, ".wh.") {
				applyWhiteout(fs, name)
				continue
			}
			if h.Mode&0o6000 != 0 || hasCapability(h.PAXRecords) {
				gz.Close()
				return nil, fmt.Errorf("unsafe setid or capability file %q", name)
			}
			item := fileEvidence{Path: name, Mode: h.Mode & 0o7777, UID: h.Uid, GID: h.Gid}
			switch h.Typeflag {
			case tar.TypeReg, tar.TypeRegA:
				content, readErr := io.ReadAll(io.LimitReader(tr, maxArchiveEntry+1))
				if readErr != nil || int64(len(content)) > maxArchiveEntry {
					gz.Close()
					return nil, fmt.Errorf("unsafe layer file %q", name)
				}
				regularBytes += int64(len(content))
				if limits.MaxLayerRegularBytes > 0 && regularBytes > limits.MaxLayerRegularBytes {
					gz.Close()
					return nil, errors.New("decompressed layer regular-file bytes exceed aggregate limit")
				}
				item.Type, item.SHA256 = "file", hash(content)
			case tar.TypeDir:
				item.Type = "dir"
			case tar.TypeSymlink:
				if path.IsAbs(h.Linkname) || strings.HasPrefix(path.Clean(path.Join(path.Dir(name), h.Linkname)), "../") {
					gz.Close()
					return nil, fmt.Errorf("unsafe layer symlink %q", name)
				}
				item.Type, item.Link = "symlink", h.Linkname
			default:
				gz.Close()
				return nil, fmt.Errorf("unsafe layer entry type for %q", name)
			}
			if secretPattern.MatchString(name) {
				gz.Close()
				return nil, fmt.Errorf("secret-shaped layer path %q", name)
			}
			fs[name] = item
		}
		if err := gz.Close(); err != nil {
			return nil, err
		}
	}
	return fs, nil
}

func safeLayerEntry(h *tar.Header) error {
	if err := safePath(h.Name); err != nil {
		return err
	}
	if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir && h.Typeflag != tar.TypeSymlink {
		return fmt.Errorf("unsafe layer entry type for %q", h.Name)
	}
	return nil
}
func hasCapability(records map[string]string) bool {
	for key := range records {
		if strings.HasSuffix(strings.ToLower(key), "security.capability") {
			return true
		}
	}
	return false
}
func applyWhiteout(fs map[string]fileEvidence, name string) {
	dir, base := path.Dir(name), path.Base(name)
	if base == ".wh..wh..opq" {
		for key := range fs {
			if strings.HasPrefix(key, dir+"/") {
				delete(fs, key)
			}
		}
		return
	}
	target := strings.TrimPrefix(base, ".wh.")
	prefix := path.Join(dir, target)
	for key := range fs {
		if key == prefix || strings.HasPrefix(key, prefix+"/") {
			delete(fs, key)
		}
	}
}
func blob(blobs map[string][]byte, digest string) ([]byte, error) {
	if !digestPattern.MatchString(digest) {
		return nil, fmt.Errorf("invalid descriptor digest %q", digest)
	}
	value, ok := blobs[digest]
	if !ok {
		return nil, fmt.Errorf("missing OCI blob %s", digest)
	}
	if hash(value) != trimDigest(digest) {
		return nil, fmt.Errorf("OCI blob digest mismatch %s", digest)
	}
	return value, nil
}
func hash(value []byte) string       { sum := sha256.Sum256(value); return hex.EncodeToString(sum[:]) }
func trimDigest(value string) string { return strings.TrimPrefix(value, "sha256:") }
