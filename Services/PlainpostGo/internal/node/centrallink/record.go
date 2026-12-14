// Package centrallink is the Sync Node's side of the Central link (design
// §5, Batch 7): the optional add-on that lets the Node send push through
// Plainpost's relay. It never gates trust, mail or any local feature:
// Central being down or the link missing only holds push back.
package centrallink

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
)

// Record is the Node's link. State is linkwire.StateOn, StateStopped
// (Central refused the credential for good: push through the link stopped
// until a member device turns it on again), StateTurningOff (push stopped;
// the Node still holds the credential only to delete the link at Central)
// or StateOff (the link was turned off and deleted at Central).
type Record struct {
	State               string
	LinkID              [16]byte
	Origin              string
	Credential          [32]byte
	CredentialIssuedAt  time.Time
	CredentialExpiresAt time.Time
	CentralKey          *linkwire.PinnedKey
	// Entitlements is the last Central entitlements document the Node
	// verified (a linkwire.CentralDocument wire), or nil.
	Entitlements []byte
	// Unsupported is set while Central answers the link's routes 404 or 405
	// (a Central rolled back to a release without links): the link is kept
	// and tried again hourly, but push doesn't go through it.
	Unsupported bool
}

// Active reports whether push goes through this link.
func (record Record) Active() bool { return record.State == linkwire.StateOn && !record.Unsupported }

type recordWire struct {
	CentralKey          *pinnedKeyWire `json:"centralKey,omitempty"`
	Credential          string         `json:"credential,omitempty"`
	CredentialExpiresAt string         `json:"credentialExpiresAt,omitempty"`
	CredentialIssuedAt  string         `json:"credentialIssuedAt,omitempty"`
	Entitlements        string         `json:"entitlements,omitempty"`
	Kind                string         `json:"kind"`
	LinkID              string         `json:"linkID,omitempty"`
	Origin              string         `json:"origin,omitempty"`
	State               string         `json:"state"`
	Unsupported         bool           `json:"unsupported,omitempty"`
}

type pinnedKeyWire struct {
	PublicKey   string `json:"publicKey"`
	ServerKeyID string `json:"serverKeyID"`
}

func formatTime(value time.Time) string {
	return value.UTC().Truncate(time.Second).Format(time.RFC3339)
}

// EncodeRecord is the canonical node.central-link-record.v1 document.
func EncodeRecord(record Record) ([]byte, error) {
	wire := recordWire{Kind: linkwire.StoredLinkKind, State: record.State}
	switch record.State {
	case linkwire.StateOn, linkwire.StateTurningOff, linkwire.StateStopped:
		if record.LinkID == [16]byte{} || !linkwire.ValidOrigin(record.Origin) || record.Credential == [32]byte{} || record.CredentialExpiresAt.IsZero() || record.CredentialIssuedAt.IsZero() {
			return nil, ErrInvalid
		}
		wire.LinkID = identity.DeviceID(record.LinkID).String()
		wire.Origin = record.Origin
		wire.Unsupported = record.Unsupported
		wire.Credential = base64.RawURLEncoding.EncodeToString(record.Credential[:])
		wire.CredentialExpiresAt = formatTime(record.CredentialExpiresAt)
		wire.CredentialIssuedAt = formatTime(record.CredentialIssuedAt)
		if record.CentralKey != nil {
			wire.CentralKey = &pinnedKeyWire{PublicKey: base64.RawURLEncoding.EncodeToString(record.CentralKey.PublicKey), ServerKeyID: record.CentralKey.ServerKeyID}
		}
		if len(record.Entitlements) > 0 {
			wire.Entitlements = base64.RawURLEncoding.EncodeToString(record.Entitlements)
		}
	case linkwire.StateOff:
	default:
		return nil, ErrInvalid
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(wire); err != nil {
		return nil, ErrInvalid
	}
	return bytes.TrimRight(buffer.Bytes(), "\n"), nil
}

// DecodeRecord accepts only the canonical document.
func DecodeRecord(document []byte) (Record, error) {
	var wire recordWire
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&wire) != nil || decoder.Decode(&struct{}{}) != io.EOF || wire.Kind != linkwire.StoredLinkKind {
		return Record{}, ErrInvalid
	}
	record := Record{State: wire.State, Origin: wire.Origin, Unsupported: wire.Unsupported}
	if wire.LinkID != "" {
		link, err := identity.ParseDeviceID(wire.LinkID)
		if err != nil {
			return Record{}, ErrInvalid
		}
		record.LinkID = [16]byte(link)
	}
	if wire.Credential != "" {
		credential, err := base64.RawURLEncoding.Strict().DecodeString(wire.Credential)
		if err != nil || len(credential) != 32 {
			return Record{}, ErrInvalid
		}
		copy(record.Credential[:], credential)
	}
	for _, field := range []struct {
		value  string
		target *time.Time
	}{{wire.CredentialExpiresAt, &record.CredentialExpiresAt}, {wire.CredentialIssuedAt, &record.CredentialIssuedAt}} {
		if field.value == "" {
			continue
		}
		parsed, err := time.Parse(time.RFC3339, field.value)
		if err != nil {
			return Record{}, ErrInvalid
		}
		*field.target = parsed.UTC()
	}
	if wire.CentralKey != nil {
		key, err := base64.RawURLEncoding.Strict().DecodeString(wire.CentralKey.PublicKey)
		if err != nil {
			return Record{}, ErrInvalid
		}
		record.CentralKey = &linkwire.PinnedKey{PublicKey: key, ServerKeyID: wire.CentralKey.ServerKeyID}
	}
	if wire.Entitlements != "" {
		entitlements, err := base64.RawURLEncoding.Strict().DecodeString(wire.Entitlements)
		if err != nil {
			return Record{}, ErrInvalid
		}
		record.Entitlements = entitlements
	}
	again, err := EncodeRecord(record)
	if err != nil || !bytes.Equal(again, document) {
		return Record{}, ErrInvalid
	}
	return record, nil
}

var (
	// ErrInvalid is a malformed record or request.
	ErrInvalid = errors.New("central link value is invalid")
	// ErrConflict is a lost compare-and-swap on the stored record.
	ErrConflict = errors.New("central link record changed concurrently")
	// ErrUnavailable is a store or Central failure that a retry may cure.
	ErrUnavailable = errors.New("central link is unavailable")
)

// Store keeps the record by compare-and-swap; revision 0 means none.
type Store interface {
	Load(context.Context) (Record, uint64, bool, error)
	Save(context.Context, uint64, Record) (uint64, error)
}

// PostgresStore keeps the record in the encrypted node_central_link
// singleton, bound to the account and Node.
type PostgresStore struct {
	secrets *secrets.PostgresSecretStore
	account identity.AccountID
	node    identity.DeviceID
}

func NewPostgresStore(store *secrets.PostgresSecretStore, account identity.AccountID, node identity.DeviceID) (*PostgresStore, error) {
	if store == nil || account.IsZero() || node.IsZero() {
		return nil, ErrInvalid
	}
	return &PostgresStore{secrets: store, account: account, node: node}, nil
}

func (store *PostgresStore) Load(ctx context.Context) (Record, uint64, bool, error) {
	stored, found, err := store.secrets.LoadCentralLink(ctx, store.account, store.node)
	if err != nil {
		return Record{}, 0, false, ErrUnavailable
	}
	if !found {
		return Record{}, 0, false, nil
	}
	record, err := DecodeRecord(stored.Plaintext)
	if err != nil {
		return Record{}, 0, false, err
	}
	return record, stored.Revision, true, nil
}

func (store *PostgresStore) Save(ctx context.Context, expected uint64, record Record) (uint64, error) {
	document, err := EncodeRecord(record)
	if err != nil {
		return 0, err
	}
	saved, err := store.secrets.CompareAndSwapCentralLink(ctx, store.account, store.node, expected, document)
	if errors.Is(err, secrets.ErrConflict) {
		return 0, ErrConflict
	}
	if err != nil {
		return 0, ErrUnavailable
	}
	return saved.Revision, nil
}

// MemoryStore is the in-process Store for tests.
type MemoryStore struct {
	mu       sync.Mutex
	document []byte
	revision uint64
}

func (store *MemoryStore) Load(context.Context) (Record, uint64, bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.revision == 0 {
		return Record{}, 0, false, nil
	}
	record, err := DecodeRecord(store.document)
	return record, store.revision, err == nil, err
}

func (store *MemoryStore) Save(_ context.Context, expected uint64, record Record) (uint64, error) {
	document, err := EncodeRecord(record)
	if err != nil {
		return 0, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if expected != store.revision {
		return 0, ErrConflict
	}
	store.document, store.revision = document, store.revision+1
	return store.revision, nil
}
