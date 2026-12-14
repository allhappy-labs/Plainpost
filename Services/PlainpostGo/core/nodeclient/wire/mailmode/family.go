package mailmode

// The node-sync family primitives other device codecs build on (P6-n: wire/search.go's search v2), exported so
// the core keeps one strict canonical JSON reader and writer for the node-sync families rather than a copy per
// package.

// DecodeCanonicalFamily reads raw strictly into value: UTF-8 within the family size, no duplicate key, no trailing
// data, every string well formed, and raw byte-identical to value's canonical encoding (so an unknown member, a
// missing one or a reordering is refused). Errors wrap ErrInvalidWire.
func DecodeCanonicalFamily(raw []byte, value any) error { return decodeCanonical(raw, value) }

// CanonicalFamilyJSON is value's canonical encoding (declaration order, no HTML escaping, no newline), refused past
// the family size.
func CanonicalFamilyJSON(value any) ([]byte, error) { return canonicalJSON(value) }

// Validate is the snapshot request's bounds: a limit of 1…MaxPageSize and a well-formed cursor.
func (value SnapshotRequest) Validate() error { return value.validate() }

// Validate is the snapshot page's bounds: at most MaxPageSize valid messages, a positive decimal revision and a
// well-formed cursor.
func (value SnapshotPage) Validate() error { return value.validate() }

// ValidOptionalText is the families' text rule: at most maximum bytes of UTF-8 without NUL.
func ValidOptionalText(value string, maximum int) bool { return validOptionalText(value, maximum) }

// InvalidWire is an ErrInvalidWire naming what was refused.
func InvalidWire(what string) error { return invalid(what) }
