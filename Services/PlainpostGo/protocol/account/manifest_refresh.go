package account

import (
	"errors"
	"time"
)

// Runtime refresh of the account bootstrap manifest on a device (#87; design
// docs/plans/2026-11-22-backup-root-design.md §6). The device holds one
// central.bootstrap-key-manifest-response.v1 document: the one its app bundles,
// or a newer one it fetched from Central and kept. These are the pure rules;
// the core's bootstrapkeys package fetches, persists and schedules. Vectors:
// Protocol/account-v1/fixtures/manifest-refresh-v1.json.

// ManifestSource says where the held response came from.
type ManifestSource string

const (
	// ManifestSourceBundled is the response the app shipped with.
	ManifestSourceBundled ManifestSource = "bundled"
	// ManifestSourceCentral is a response fetched from Central and kept.
	ManifestSourceCentral ManifestSource = "central"
)

// ManifestNeedsUpdateWindow is how close to its expiry the in-use manifest has
// to be before the app says it needs an update: the last 30 days.
const ManifestNeedsUpdateWindow = 30 * 24 * time.Hour

// HeldManifests is a root-authenticated manifest response: Current is its
// highest version, Manifests every manifest in it, current first.
type HeldManifests struct {
	Source    ManifestSource
	Document  []byte
	Current   SignedManifest
	Manifests []SignedManifest
}

// RefreshOutcome is what a fetched response did to the held one.
type RefreshOutcome string

const (
	// RefreshAdopted: the fetched response is newer and is now held.
	RefreshAdopted RefreshOutcome = "adopted"
	// RefreshUnchanged: the fetched response's current is the held one.
	RefreshUnchanged RefreshOutcome = "unchanged"
	// RefreshOlder: Central serves an older version than the device holds (an
	// app release bundled a newer one). Not a failure; nothing changes.
	RefreshOlder RefreshOutcome = "older"
	// RefreshRejected: the fetched response is refused (see RefreshReason).
	RefreshRejected RefreshOutcome = "rejected"
)

// RefreshReason says why a fetched response was refused.
type RefreshReason string

const (
	// RefreshReasonInvalid: it doesn't parse, or a manifest in it doesn't
	// verify under the pinned root it names (a retired or unknown root is not
	// pinned), or its versions aren't unique with current the highest.
	RefreshReasonInvalid RefreshReason = "invalid"
	// RefreshReasonNotCurrent: its current manifest isn't valid now or has no
	// active trust_pagination key now, or an overlap manifest isn't valid now.
	RefreshReasonNotCurrent RefreshReason = "not_current"
	// RefreshReasonConflict: it carries a version the device holds with other
	// contents: two signed manifests with one version.
	RefreshReasonConflict RefreshReason = "conflict"
)

// ParseHeldManifests authenticates a response document under roots: it parses,
// every manifest verifies under the pinned root it names, the versions are
// unique and current is the highest. Time isn't checked, so a held response
// stays readable after it expires (ManifestStatus reports that).
func ParseHeldManifests(roots RootSet, source ManifestSource, document []byte) (HeldManifests, error) {
	manifests, err := ParseManifestResponse(document)
	if err != nil {
		return HeldManifests{}, err
	}
	if _, err := NewManifestService(ManifestConfig{Roots: roots, Manifests: manifests}); err != nil {
		return HeldManifests{}, err
	}
	for _, overlap := range manifests[1:] {
		if overlap.Version >= manifests[0].Version {
			return HeldManifests{}, errors.New("an overlap manifest is not older than the current one")
		}
	}
	return HeldManifests{Source: source, Document: append([]byte(nil), document...), Current: manifests[0], Manifests: manifests}, nil
}

// ParseBundledManifest authenticates the single manifest document an app
// bundles (central.bootstrap-key-manifest.v1) and holds it as a response with
// no overlap.
func ParseBundledManifest(roots RootSet, document []byte) (HeldManifests, error) {
	manifest, err := ParseManifestDocument(document, false)
	if err != nil {
		return HeldManifests{}, err
	}
	response, err := EncodeManifestResponse(manifest, nil)
	if err != nil {
		return HeldManifests{}, err
	}
	return ParseHeldManifests(roots, ManifestSourceBundled, response)
}

// SelectHeldManifests picks what the device uses at start: the kept response
// when it authenticates under roots and its current version is higher than the
// bundled one's; otherwise the bundled one. keep is false when the kept
// response should be deleted (it no longer authenticates, after a release that
// changed the pinned roots, or the release bundled the same or a newer version).
func SelectHeldManifests(roots RootSet, bundled HeldManifests, kept []byte) (held HeldManifests, keep bool) {
	if len(kept) == 0 {
		return bundled, false
	}
	cached, err := ParseHeldManifests(roots, ManifestSourceCentral, kept)
	if err != nil || cached.Current.Version <= bundled.Current.Version {
		return bundled, false
	}
	return cached, true
}

// DecideManifestRefresh applies a fetched response to the held one at now.
// Versions only go up: a newer current version is adopted, the same version
// must be the same manifest, and an older one changes nothing. A fetched
// response must authenticate under roots (a manifest naming a retired root is
// refused with it), its current manifest must be valid now with an active
// trust_pagination key, and every overlap manifest valid now, the rules
// Central's own Distribution follows.
func DecideManifestRefresh(roots RootSet, held HeldManifests, fetched []byte, now time.Time) (HeldManifests, RefreshOutcome, RefreshReason) {
	candidate, err := ParseHeldManifests(roots, ManifestSourceCentral, fetched)
	if err != nil {
		return held, RefreshRejected, RefreshReasonInvalid
	}
	for _, manifest := range candidate.Manifests {
		if !manifestValidAt(manifest, now) {
			return held, RefreshRejected, RefreshReasonNotCurrent
		}
	}
	if !hasActivePagination(candidate.Current, now) {
		return held, RefreshRejected, RefreshReasonNotCurrent
	}
	heldDigests := make(map[uint64][32]byte, len(held.Manifests))
	for _, manifest := range held.Manifests {
		heldDigests[manifest.Version] = ManifestDigest(manifest)
	}
	for _, manifest := range candidate.Manifests {
		if digest, found := heldDigests[manifest.Version]; found && digest != ManifestDigest(manifest) {
			return held, RefreshRejected, RefreshReasonConflict
		}
	}
	switch {
	case candidate.Current.Version > held.Current.Version:
		return candidate, RefreshAdopted, ""
	case candidate.Current.Version == held.Current.Version:
		return held, RefreshUnchanged, ""
	default:
		return held, RefreshOlder, ""
	}
}

// ManifestStatus is what the app is told about the held response at now.
type ManifestStatus struct {
	Source    ManifestSource
	Version   uint64
	NotBefore time.Time
	ExpiresAt time.Time
	// Valid: the current manifest is valid now.
	Valid bool
	// NeedsUpdate: the current manifest expires within
	// ManifestNeedsUpdateWindow (or has expired), so the app asks the person to
	// update it.
	NeedsUpdate bool
}

// HeldManifestStatus reports the held response's current manifest at now.
func HeldManifestStatus(held HeldManifests, now time.Time) ManifestStatus {
	return ManifestStatus{
		Source:      held.Source,
		Version:     held.Current.Version,
		NotBefore:   held.Current.NotBefore,
		ExpiresAt:   held.Current.ExpiresAt,
		Valid:       manifestValidAt(held.Current, now),
		NeedsUpdate: !now.Before(held.Current.ExpiresAt.Add(-ManifestNeedsUpdateWindow)),
	}
}

func manifestValidAt(manifest SignedManifest, now time.Time) bool {
	return !now.Before(manifest.NotBefore) && now.Before(manifest.ExpiresAt)
}

func hasActivePagination(manifest SignedManifest, now time.Time) bool {
	for _, key := range manifest.Keys {
		if key.Purpose == PurposeTrustPagination && key.Status == KeyActive && !now.Before(key.NotBefore) && now.Before(key.ExpiresAt) {
			return true
		}
	}
	return false
}
