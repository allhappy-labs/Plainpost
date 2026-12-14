package account

// Writes Protocol/account-v1/fixtures/manifest-refresh-v1.json. The
// expectations are written by hand from the design
// (docs/plans/2026-11-22-backup-root-design.md §6); this file only builds and
// signs the manifests, with the root-set fixture's test-only keys and RFC 6979
// signatures. TestManifestRefreshFixtureIsCurrent fails when the file differs;
// PLAINPOST_WRITE_MANIFEST_REFRESH_FIXTURE=1 rewrites it.

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

const manifestRefreshFixtureEnv = "PLAINPOST_WRITE_MANIFEST_REFRESH_FIXTURE"

func TestManifestRefreshFixtureIsCurrent(t *testing.T) {
	generated := generateManifestRefreshFixture(t)
	path := filepath.Join(filepath.Dir(rootSetFixturePath(t)), "manifest-refresh-v1.json")
	if os.Getenv(manifestRefreshFixtureEnv) == "1" {
		if err := os.WriteFile(path, generated, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(current, generated) {
		t.Fatalf("%s is stale: run %s=1 go test ./protocol/account -run TestManifestRefreshFixtureIsCurrent", path, manifestRefreshFixtureEnv)
	}
}

func generateManifestRefreshFixture(t *testing.T) []byte {
	t.Helper()
	day := 24 * time.Hour
	at := func(year int, month time.Month, dayOfMonth int) time.Time {
		return time.Date(year, month, dayOfMonth, 0, 0, 0, 0, time.UTC)
	}
	primary, backup, successor, stranger := fixtureKey("primary"), fixtureKey("backup"), fixtureKey("successor"), fixtureKey("stranger")
	root := func(id string, key *ecdsa.PrivateKey) map[string]string {
		return map[string]string{"rootKeyID": id, "suite": SuiteP256V1, "publicKey": fixturePublic(key)}
	}
	pinnedPB := []any{root("root-primary", primary), root("root-backup", backup)}
	pinnedBS := []any{root("root-backup", backup), root("root-successor", successor)}

	type window struct{ from, to time.Time }
	v1Window := window{at(2026, 9, 6), at(2027, 9, 6)}
	v2Window := window{at(2027, 6, 15), at(2028, 9, 6)}
	v3Window := window{at(2027, 8, 1), at(2028, 12, 1)}
	// manifest signs a manifest naming rootID with signer; purpose is its
	// single leaf's purpose.
	manifest := func(rootID string, signer *ecdsa.PrivateKey, version uint64, w window, label string, purpose KeyPurpose) SignedManifest {
		leaf := fixtureKey("refresh-leaf-" + label)
		value := SignedManifest{RootKeyID: rootID, Version: version, NotBefore: w.from, ExpiresAt: w.to, Keys: []ManifestKey{{
			ID: "pagination-" + label, Purpose: purpose, PublicKey: elliptic.Marshal(elliptic.P256(), leaf.X, leaf.Y),
			NotBefore: w.from, ExpiresAt: w.to, Status: KeyActive,
		}}}
		value.RootSignature = fixtureSign(signer, ManifestTranscript(value))
		return value
	}
	document := func(value SignedManifest) json.RawMessage {
		encoded, err := EncodeManifestDocument(value)
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	response := func(current SignedManifest, overlap ...SignedManifest) json.RawMessage {
		encoded, err := EncodeManifestResponse(current, overlap)
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}

	v1P := manifest("root-primary", primary, 1, v1Window, "v1", PurposeTrustPagination)
	v2P := manifest("root-primary", primary, 2, v2Window, "v2", PurposeTrustPagination)
	v2Other := manifest("root-primary", primary, 2, v2Window, "v2-other", PurposeTrustPagination)
	v2B := manifest("root-backup", backup, 2, v2Window, "v2b", PurposeTrustPagination)
	v3B := manifest("root-backup", backup, 3, v3Window, "v3", PurposeTrustPagination)
	v3P := manifest("root-primary", primary, 3, v3Window, "v3p", PurposeTrustPagination)
	v2Future := manifest("root-primary", primary, 2, window{at(2027, 9, 6), at(2028, 9, 6)}, "v2-future", PurposeTrustPagination)
	v2NoPagination := manifest("root-primary", primary, 2, v2Window, "v2-challenge", PurposeBootstrapChallenge)
	v3Stranger := manifest("root-stranger", stranger, 3, v3Window, "v3s", PurposeTrustPagination)
	tampered := v2P
	tampered.Keys = append([]ManifestKey(nil), v2P.Keys...)
	tampered.Keys[0].ExpiresAt = tampered.Keys[0].ExpiresAt.Add(-time.Hour)

	type refreshInput struct {
		Op      string          `json:"op"`
		Roots   []any           `json:"roots"`
		Bundled json.RawMessage `json:"bundled"`
		Kept    json.RawMessage `json:"kept"`
		Fetched any             `json:"fetched"`
		Now     string          `json:"now"`
	}
	in := func(roots []any, bundled SignedManifest, kept json.RawMessage, fetched any, now time.Time) refreshInput {
		if kept == nil {
			kept = json.RawMessage("null")
		}
		return refreshInput{Op: "refresh", Roots: roots, Bundled: document(bundled), Kept: kept, Fetched: fetched, Now: now.Format(time.RFC3339)}
	}
	// held describes the outcome: what start chose for the kept response, the
	// fetch's outcome (none without a fetch), and the status after both.
	held := func(kept, outcome, reason string, source ManifestSource, current SignedManifest, now time.Time) map[string]any {
		result := map[string]any{
			"result": "ok", "kept": kept, "outcome": outcome,
			"source": string(source), "current": strconv.FormatUint(current.Version, 10),
			"expiresAt":   current.ExpiresAt.Format(time.RFC3339),
			"valid":       manifestValidAt(current, now),
			"needsUpdate": !now.Before(current.ExpiresAt.Add(-ManifestNeedsUpdateWindow)),
		}
		if reason != "" {
			result["reason"] = reason
		}
		return result
	}
	early := at(2026, 11, 22).Add(12 * time.Hour)
	renewal := at(2027, 8, 10)
	afterV1 := at(2027, 9, 7)

	cases := []rootSetFixtureCase{
		// Start: the bundled manifest and the kept one.
		{ID: "bundled-only", Doc: "Nothing kept, nothing fetched: the bundled manifest is in use.", Input: in(pinnedPB, v1P, nil, nil, early), Expect: held("none", "none", "", ManifestSourceBundled, v1P, early)},
		{ID: "bundled-31-days-left", Doc: "Thirty-one days before expiry the app doesn't ask for an update yet.", Input: in(pinnedPB, v1P, nil, nil, v1Window.to.Add(-31*day)), Expect: held("none", "none", "", ManifestSourceBundled, v1P, v1Window.to.Add(-31*day))},
		{ID: "bundled-30-days-left-needs-update", Doc: "In the last 30 days of the in-use manifest the app asks for an update.", Input: in(pinnedPB, v1P, nil, nil, v1Window.to.Add(-30*day)), Expect: held("none", "none", "", ManifestSourceBundled, v1P, v1Window.to.Add(-30*day))},
		{ID: "bundled-expired", Doc: "An expired in-use manifest stays held, not valid, and needs an update.", Input: in(pinnedPB, v1P, nil, nil, afterV1), Expect: held("none", "none", "", ManifestSourceBundled, v1P, afterV1)},
		{ID: "bundled-unpinned-refused", Doc: "A bundled manifest the pinned roots don't authenticate is a broken build.", Input: in(pinnedBS, v1P, nil, nil, early), Expect: map[string]any{"result": "rejected"}},
		{ID: "kept-newer-used", Doc: "A kept response newer than the bundled one is used.", Input: in(pinnedPB, v1P, response(v2P, v1P), nil, renewal), Expect: held("used", "none", "", ManifestSourceCentral, v2P, renewal)},
		{ID: "kept-same-version-dropped", Doc: "A kept response no newer than the bundled one is dropped: the release caught up.", Input: in(pinnedPB, v2P, response(v2P, v1P), nil, renewal), Expect: held("dropped", "none", "", ManifestSourceBundled, v2P, renewal)},
		{ID: "kept-older-dropped", Doc: "A release that bundles a newer version than the kept one drops the kept one.", Input: in(pinnedPB, v3P, response(v2P, v1P), nil, renewal), Expect: held("dropped", "none", "", ManifestSourceBundled, v3P, renewal)},
		{ID: "kept-retired-root-dropped", Doc: "After a release that retires the primary, a kept response it signed no longer authenticates and is dropped.", Input: in(pinnedBS, v2B, response(v3P), nil, renewal), Expect: held("dropped", "none", "", ManifestSourceBundled, v2B, renewal)},
		{ID: "kept-tampered-dropped", Doc: "A kept response that doesn't verify is dropped.", Input: in(pinnedPB, v1P, response(tampered), nil, renewal), Expect: held("dropped", "none", "", ManifestSourceBundled, v1P, renewal)},
		{ID: "kept-expired-still-used", Doc: "Time doesn't drop a kept response: an expired newer one stays in use until something newer arrives.", Input: in(pinnedPB, v1P, response(v2P), nil, v2Window.to.Add(day)), Expect: held("used", "none", "", ManifestSourceCentral, v2P, v2Window.to.Add(day))},

		// Fetch: what a response from Central does.
		{ID: "fetch-renewal-adopted", Doc: "The 2027 renewal reaches the app without a release: v2 with v1 as overlap is adopted and the update prompt goes away.", Input: in(pinnedPB, v1P, nil, response(v2P, v1P), renewal), Expect: held("none", "adopted", "", ManifestSourceCentral, v2P, renewal)},
		{ID: "fetch-after-expiry-adopted", Doc: "Verification is under the pinned roots, so a device whose manifest expired still adopts the new one.", Input: in(pinnedPB, v1P, nil, response(v2P), afterV1), Expect: held("none", "adopted", "", ManifestSourceCentral, v2P, afterV1)},
		{ID: "fetch-backup-promotion-adopted", Doc: "A promoted backup's manifest, with the primary's overlap, is adopted by apps that pin both.", Input: in(pinnedPB, v1P, nil, response(v2B, v1P), renewal), Expect: held("none", "adopted", "", ManifestSourceCentral, v2B, renewal)},
		{ID: "fetch-skipped-version-adopted", Doc: "Versions may be skipped: v3 replaces a held v1.", Input: in(pinnedPB, v1P, nil, response(v3P), renewal), Expect: held("none", "adopted", "", ManifestSourceCentral, v3P, renewal)},
		{ID: "fetch-same-unchanged", Doc: "Central serves the held version: nothing changes.", Input: in(pinnedPB, v1P, nil, response(v1P), early), Expect: held("none", "unchanged", "", ManifestSourceBundled, v1P, early)},
		{ID: "fetch-older-ignored", Doc: "Central still serves v2 while the app holds v3: never go back.", Input: in(pinnedPB, v1P, response(v3P), response(v2P), renewal), Expect: held("used", "older", "", ManifestSourceCentral, v3P, renewal)},
		{ID: "fetch-same-version-conflict", Doc: "Another manifest under a held version is refused: one version, one manifest.", Input: in(pinnedPB, v1P, response(v2P, v1P), response(v2Other, v1P), renewal), Expect: held("used", "rejected", "conflict", ManifestSourceCentral, v2P, renewal)},
		{ID: "fetch-overlap-conflict", Doc: "A newer response whose overlap differs from a held version is refused too.", Input: in(pinnedPB, v1P, response(v2P, v1P), response(v3P, v2Other), renewal), Expect: held("used", "rejected", "conflict", ManifestSourceCentral, v2P, renewal)},
		{ID: "fetch-retired-root-refused", Doc: "With the primary retired, a response still carrying its overlap is refused as a whole.", Input: in(pinnedBS, v2B, nil, response(v3B, v2P), renewal), Expect: held("none", "rejected", "invalid", ManifestSourceBundled, v2B, renewal)},
		{ID: "fetch-unpinned-root-refused", Doc: "A manifest signed by a root the app doesn't pin is refused.", Input: in(pinnedPB, v1P, nil, response(v3Stranger), renewal), Expect: held("none", "rejected", "invalid", ManifestSourceBundled, v1P, renewal)},
		{ID: "fetch-tampered-refused", Doc: "A changed manifest breaks the root signature.", Input: in(pinnedPB, v1P, nil, response(tampered), renewal), Expect: held("none", "rejected", "invalid", ManifestSourceBundled, v1P, renewal)},
		{ID: "fetch-garbage-refused", Doc: "A body that isn't a manifest response is refused.", Input: in(pinnedPB, v1P, nil, "<html>captive portal</html>", early), Expect: held("none", "rejected", "invalid", ManifestSourceBundled, v1P, early)},
		{ID: "fetch-overlap-not-older-refused", Doc: "Overlap manifests are older than the current one.", Input: in(pinnedPB, v1P, nil, response(v2P, v3P), renewal), Expect: held("none", "rejected", "invalid", ManifestSourceBundled, v1P, renewal)},
		{ID: "fetch-not-yet-valid-refused", Doc: "A current manifest whose window hasn't started is refused (Central serves only current ones).", Input: in(pinnedPB, v1P, nil, response(v2Future), renewal), Expect: held("none", "rejected", "not_current", ManifestSourceBundled, v1P, renewal)},
		{ID: "fetch-expired-overlap-refused", Doc: "Every manifest in a fetched response is valid now.", Input: in(pinnedPB, v1P, nil, response(v2P, v1P), afterV1), Expect: held("none", "rejected", "not_current", ManifestSourceBundled, v1P, afterV1)},
		{ID: "fetch-no-pagination-refused", Doc: "The current manifest needs an active trust_pagination key: it verifies Central's link documents.", Input: in(pinnedPB, v1P, nil, response(v2NoPagination, v1P), renewal), Expect: held("none", "rejected", "not_current", ManifestSourceBundled, v1P, renewal)},
	}

	var out bytes.Buffer
	out.WriteString("{\n  \"kind\": \"account-v1.vectors\",\n  \"schemaVersion\": 1,\n")
	out.WriteString("  \"description\": \"Runtime refresh of the account bootstrap manifest on a device (docs/plans/2026-11-22-backup-root-design.md §6, #87). A refresh case starts from the bundled manifest document and the kept response (null when none), then applies the fetched body (null when no fetch; a string is the body's exact text) at now under the pinned roots. kept is none, used or dropped; outcome is none, adopted, unchanged, older or rejected (with reason invalid, not_current or conflict); source, current, expiresAt, valid and needsUpdate describe the held response afterwards. A bundled manifest the roots don't authenticate is result rejected. Readers: Go protocol/account/manifest_refresh_vectors_test.go; Swift ManifestRefreshVectorTests (PlainpostAccountProtocolTests), from the apps' side: the core decides kept, outcome, reason and needsUpdate, and Swift authenticates the held response it reports (current, expiresAt, valid) under its pinned roots and refuses an invalid body too. Written by protocol/account/manifest_refresh_fixture_test.go with the root-set fixture's test-only keys.\",\n")
	out.WriteString("  \"source\": \"spec\",\n  \"cases\": [\n")
	for index, c := range cases {
		encoded, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		out.WriteString("    ")
		out.Write(encoded)
		if index < len(cases)-1 {
			out.WriteString(",")
		}
		out.WriteString("\n")
	}
	out.WriteString("  ]\n}\n")
	return out.Bytes()
}
