// Package search owns authenticated, restart-stable PostgreSQL mail search.
package search

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var (
	ErrInvalidRequest = errors.New("search request is invalid")
	ErrInvalidCursor  = errors.New("search cursor is invalid")
	ErrStaleCursor    = errors.New("search cursor is stale")
)

const (
	cursorVersion      byte = 6 // 6: the rank score with the exact tier (4: its best rank and newest time; 2 before)
	cursorExpiry            = 24 * time.Hour
	maximumCursorBytes      = 4096
	maximumPageSize         = 200
)

// ScopeKind is closed deliberately: selected mailboxes never silently expand
// to all current mailboxes when a caller accidentally supplies an empty slice.
type ScopeKind string

const (
	ScopeAllCurrent ScopeKind = "all_current"
	ScopeSelected   ScopeKind = "selected"
	// ScopePrimary is the legacy empty-filter search of a mail-mode account:
	// exactly the primary logical mailbox. Its cursor context is the
	// historical all-current context, so a cursor issued while the account had
	// one provider account continues; the revision vector binds the logical
	// mailbox, so a changed primary makes such a cursor stale.
	ScopePrimary ScopeKind = "primary"
)

// Scope narrows a search to active logical mailboxes. Its identifiers are
// private input to the node and are HMACed before entering a pagination token.
type Scope struct {
	Kind      ScopeKind
	Mailboxes []identity.LogicalMailboxID
}

// Request is the internal bounded search request. Task 8 will translate the
// accepted public DTO onto it; this package exposes no SQL or tsquery input.
type Request struct {
	Scope  Scope
	Query  string
	Limit  int
	Cursor string
}

// Page exposes only committed search identities and an opaque next cursor.
type Page struct {
	Results          []mail.SearchResult
	NextCursor       string
	Revision         [sha256.Size]byte
	MaxScopeRevision uint64
}

type searchStore interface {
	SearchPage(context.Context, identity.AccountID, bool, []identity.LogicalMailboxID, string, *mail.SearchBoundary, int) (mail.SearchPage, error)
	ReadMessage(context.Context, identity.AccountID, mail.MessageID) (mail.Message, error)
	// Search v2: the mail accounts' body index settings, the projection's
	// messages for provider refs, whether a query has words, and which IDs
	// the index matches.
	SearchPageAndSettings(context.Context, identity.AccountID, bool, []identity.LogicalMailboxID, string, *mail.SearchBoundary, int) (mail.SearchPage, postgres.SearchSettings, error)
	MessagesForProviderRefs(context.Context, identity.AccountID, identity.LogicalMailboxID, []provider.ProviderMessageRef) ([]postgres.ProviderHit, error)
	HasSearchWords(context.Context, string) (bool, error)
	SearchIndexMatches(context.Context, identity.AccountID, []mail.MessageID, string) ([]mail.MessageID, error)
}

// Search is the deep module boundary for database-only, authenticated search.
// Its PostgreSQL dependency and cursor HMAC key never leave the package.
type Search struct {
	store   searchStore
	account identity.AccountID
	key     [sha256.Size]byte
	now     func() time.Time
}

// New constructs production search from the accepted account-scoped
// SecretStore cursor key. Startup owns first-install; this read-only query
// module neither accepts raw key material nor creates a parallel key DTO.
func New(ctx context.Context, repository *postgres.Repository, account identity.AccountID, store secrets.SecretStore) (*Search, error) {
	if ctx == nil || repository == nil || store == nil || account.IsZero() {
		return nil, ErrInvalidRequest
	}
	copied, err := loadCursorKey(ctx, account, store)
	if err != nil {
		return nil, err
	}
	return newService(repositoryStore{repository: repository}, account, copied, time.Now)
}

func loadCursorKey(ctx context.Context, account identity.AccountID, store secrets.SecretStore) ([sha256.Size]byte, error) {
	var copied [sha256.Size]byte
	if ctx == nil || store == nil || account.IsZero() {
		return copied, ErrInvalidRequest
	}
	ref, err := secrets.NewAccountSecretRef(account, secrets.SecretKindSearchCursorAuthenticationKey)
	if err != nil {
		return copied, ErrInvalidRequest
	}
	key, err := store.Get(ctx, ref)
	if err != nil || len(key) != sha256.Size {
		wipeKey(key)
		return copied, ErrInvalidRequest
	}
	defer wipeKey(key)
	copy(copied[:], key)
	return copied, nil
}

func wipeKey(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

type repositoryStore struct{ repository *postgres.Repository }

func (store repositoryStore) SearchPage(ctx context.Context, account identity.AccountID, allCurrent bool, selected []identity.LogicalMailboxID, query string, after *mail.SearchBoundary, limit int) (mail.SearchPage, error) {
	return store.repository.SearchPage(ctx, account, allCurrent, selected, query, after, limit)
}
func (store repositoryStore) ReadMessage(ctx context.Context, account identity.AccountID, id mail.MessageID) (mail.Message, error) {
	return store.repository.ReadMessage(ctx, account, id)
}
func (store repositoryStore) SearchPageAndSettings(ctx context.Context, account identity.AccountID, allCurrent bool, selected []identity.LogicalMailboxID, query string, after *mail.SearchBoundary, limit int) (mail.SearchPage, postgres.SearchSettings, error) {
	return store.repository.SearchPageAndSettings(ctx, account, allCurrent, selected, query, after, limit)
}
func (store repositoryStore) MessagesForProviderRefs(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, refs []provider.ProviderMessageRef) ([]postgres.ProviderHit, error) {
	return store.repository.MessagesForProviderRefs(ctx, account, logical, refs)
}
func (store repositoryStore) HasSearchWords(ctx context.Context, query string) (bool, error) {
	return store.repository.HasSearchWords(ctx, query)
}
func (store repositoryStore) SearchIndexMatches(ctx context.Context, account identity.AccountID, ids []mail.MessageID, query string) ([]mail.MessageID, error) {
	return store.repository.SearchIndexMatches(ctx, account, ids, query)
}

func newService(store searchStore, account identity.AccountID, key [sha256.Size]byte, now func() time.Time) (*Search, error) {
	if store == nil || account.IsZero() || zeroKey(key) || now == nil {
		return nil, ErrInvalidRequest
	}
	return &Search{store: store, account: account, key: key, now: now}, nil
}

// Search returns up to Request.Limit records and signs a total-order boundary
// only when an extra committed record exists. The database query uses
// limit+one, avoiding offset drift and duplicate page entries at rank ties.
func (service *Search) Search(ctx context.Context, request Request) (Page, error) {
	if service == nil || ctx == nil || ctx.Err() != nil {
		if ctx != nil && ctx.Err() != nil {
			return Page{}, ctx.Err()
		}
		return Page{}, ErrInvalidRequest
	}
	scope, decoded, issuedAt, err := service.prepare(request, cursorVersion)
	if err != nil {
		return Page{}, err
	}
	var boundary *mail.SearchBoundary
	if decoded != nil {
		boundary = &mail.SearchBoundary{Rank: decoded.rank, ReceivedAt: decoded.receivedAt, MessageID: decoded.messageID,
			BestRank: decoded.bestRank, NewestAt: decoded.newestAt}
	}
	result, err := service.store.SearchPage(ctx, service.account, scope.Kind == ScopeAllCurrent, scope.Mailboxes, request.Query, boundary, request.Limit+1)
	if scope.Kind == ScopePrimary && errors.Is(err, mail.ErrNotFound) {
		// A primary account without an active provider mailbox is the empty
		// all-current set, not a missing selection.
		result, err = mail.SearchPage{}, nil
	}
	if err != nil {
		return Page{}, mapStoreError(err)
	}
	contextValues := service.cursorContext(scope, request.Query, result.ScopeRevisions)
	if decoded != nil {
		if !hmac.Equal(decoded.revisionHash[:], contextValues.revisionHash[:]) {
			return Page{}, ErrStaleCursor
		}
	}
	page := Page{Results: append([]mail.SearchResult(nil), result.Results...), Revision: contextValues.revisionHash}
	for _, revision := range result.ScopeRevisions {
		if revision.Revision > page.MaxScopeRevision {
			page.MaxScopeRevision = revision.Revision
		}
	}
	if len(page.Results) <= request.Limit {
		return page, nil
	}
	page.Results = page.Results[:request.Limit]
	last := page.Results[len(page.Results)-1]
	page.NextCursor, err = service.encodeCursor(cursor{
		issuedAt:     issuedAt,
		accountHash:  contextValues.accountHash,
		scopeHash:    contextValues.scopeHash,
		queryHash:    contextValues.queryHash,
		revisionHash: contextValues.revisionHash,
		limit:        uint16(request.Limit),
		rank:         last.Rank,
		receivedAt:   last.ReceivedAt.UTC(),
		bestRank:     last.BestRank,
		newestAt:     last.NewestAt.UTC(),
		messageID:    last.MessageID,
	})
	if err != nil {
		return Page{}, ErrInvalidRequest
	}
	return page, nil
}

// AccountID identifies the account fixed at Search construction. Client API
// adapters use this narrow fact to reject an accidentally substituted account
// factory result without gaining the cursor key or storage dependency.
func (service *Search) AccountID() identity.AccountID {
	if service == nil {
		return identity.AccountID{}
	}
	return service.account
}

// Read returns a current committed projection record. It does not wait for a
// provider command and therefore remains concurrent with sync and mutations.
func (service *Search) Read(ctx context.Context, id mail.MessageID) (mail.Message, error) {
	if service == nil || ctx == nil || id.Validate() != nil {
		return mail.Message{}, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return mail.Message{}, err
	}
	message, err := service.store.ReadMessage(ctx, service.account, id)
	if err != nil {
		return mail.Message{}, mapStoreError(err)
	}
	return message, nil
}

func mapStoreError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, mail.ErrNotFound):
		return mail.ErrNotFound
	case errors.Is(err, mail.ErrConflict), errors.Is(err, mail.ErrRevisionMismatch), errors.Is(err, mail.ErrStaleEpoch):
		return ErrInvalidRequest
	default:
		return err
	}
}

func validateScope(scope Scope) (Scope, error) {
	scope.Mailboxes = append([]identity.LogicalMailboxID(nil), scope.Mailboxes...)
	switch scope.Kind {
	case ScopeAllCurrent:
		if len(scope.Mailboxes) != 0 {
			return Scope{}, ErrInvalidRequest
		}
	case ScopePrimary:
		if len(scope.Mailboxes) != 1 || scope.Mailboxes[0] == (identity.LogicalMailboxID{}) {
			return Scope{}, ErrInvalidRequest
		}
	case ScopeSelected:
		if len(scope.Mailboxes) == 0 {
			return Scope{}, ErrInvalidRequest
		}
		for index, mailbox := range scope.Mailboxes {
			if mailbox == (identity.LogicalMailboxID{}) || index > 0 && string(scope.Mailboxes[index-1].Bytes()) >= string(mailbox.Bytes()) {
				return Scope{}, ErrInvalidRequest
			}
		}
	default:
		return Scope{}, ErrInvalidRequest
	}
	return scope, nil
}

func validQuery(query string) bool {
	if mail.ValidateSearchQuery(query) != nil {
		return false
	}
	for _, value := range query {
		if unicode.IsControl(value) {
			return false
		}
	}
	return true
}

type cursorContext struct {
	accountHash, scopeHash, queryHash, revisionHash [sha256.Size]byte
}

func (service *Search) cursorContext(scope Scope, query string, revisions []mail.SearchScopeRevision) cursorContext {
	context := service.baseCursorContext(scope, query)
	revisions = append([]mail.SearchScopeRevision(nil), revisions...)
	sort.Slice(revisions, func(left, right int) bool {
		return strings.Compare(string(revisions[left].LogicalMailbox.Bytes()), string(revisions[right].LogicalMailbox.Bytes())) < 0
	})
	revisionPayload := make([]byte, 0, len(revisions)*96)
	for _, revision := range revisions {
		revisionPayload = appendLength(revisionPayload, revision.LogicalMailbox.Bytes())
		revisionPayload = appendUint64(revisionPayload, revision.Revision)
	}
	context.revisionHash = service.digest("revision", revisionPayload)
	return context
}

func (service *Search) baseCursorContext(scope Scope, query string) cursorContext {
	context := cursorContext{}
	context.accountHash = service.digest("account", []byte(service.account.String()))
	values := append([]identity.LogicalMailboxID(nil), scope.Mailboxes...)
	if scope.Kind == ScopePrimary {
		scope, values = Scope{Kind: ScopeAllCurrent}, nil
	}
	scopePayload := []byte(string(scope.Kind))
	for _, logical := range values {
		scopePayload = appendLength(scopePayload, logical.Bytes())
	}
	context.scopeHash = service.digest("scope", scopePayload)
	context.queryHash = service.digest("query", []byte(query))
	return context
}

func (service *Search) digest(label string, value []byte) [sha256.Size]byte {
	mac := hmac.New(sha256.New, service.key[:])
	_, _ = mac.Write([]byte("Plainpost.NodeSearch." + label + ".v1\x00"))
	_, _ = mac.Write(value)
	var result [sha256.Size]byte
	copy(result[:], mac.Sum(nil))
	return result
}

type cursor struct {
	// version is cursorVersion (v1) or cursorVersionV2; phase is set only
	// in a v2 cursor.
	version byte
	phase   byte
	// unanswered (v2) is sticky: some mail account's provider didn't answer
	// on a page of the chain, so no later page claims bodySearched.
	// providerDigest (v2 provider phase) is the digest of the provider hits
	// the chain is paging through.
	unanswered                                      bool
	providerDigest                                  [sha256.Size]byte
	issuedAt                                        time.Time
	accountHash, scopeHash, queryHash, revisionHash [sha256.Size]byte
	limit                                           uint16
	rank                                            float64
	receivedAt                                      time.Time
	// bestRank and newestAt (a keyset cursor's) are what the first page ranked
	// against: the best text rank and the newest received time of its matches.
	bestRank  float64
	newestAt  time.Time
	messageID mail.MessageID
}

func (service *Search) encodeCursor(value cursor) (string, error) {
	if value.version == 0 {
		value.version = cursorVersion
	}
	if value.issuedAt.IsZero() || value.issuedAt.After(service.now().UTC()) || !validCursorPosition(value) {
		return "", ErrInvalidCursor
	}
	if len(value.messageID) > 512 {
		return "", ErrInvalidCursor
	}
	payload := make([]byte, 0, 1+8+4*sha256.Size+2+2+sha256.Size+8+8+8+8+2+len(value.messageID))
	payload = append(payload, value.version)
	payload = appendInt64(payload, value.issuedAt.Unix())
	payload = append(payload, value.accountHash[:]...)
	payload = append(payload, value.scopeHash[:]...)
	payload = append(payload, value.queryHash[:]...)
	payload = append(payload, value.revisionHash[:]...)
	var limit [2]byte
	binary.BigEndian.PutUint16(limit[:], value.limit)
	payload = append(payload, limit[:]...)
	if value.version == cursorVersionV2 {
		flags := byte(0)
		if value.unanswered {
			flags = cursorFlagUnanswered
		}
		payload = append(payload, value.phase, flags)
		payload = append(payload, value.providerDigest[:]...)
	}
	payload = appendUint64(payload, math.Float64bits(value.rank))
	receivedAt := int64(0)
	if !value.receivedAt.IsZero() {
		receivedAt = value.receivedAt.UnixNano()
	}
	payload = appendInt64(payload, receivedAt)
	payload = appendUint64(payload, math.Float64bits(value.bestRank))
	newestAt := int64(0)
	if !value.newestAt.IsZero() {
		newestAt = value.newestAt.UnixNano()
	}
	payload = appendInt64(payload, newestAt)
	payload = appendLength(payload, []byte(value.messageID))
	tag := service.cursorTag(payload)
	payload = append(payload, tag[:]...)
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	if len(encoded) > maximumCursorBytes {
		return "", ErrInvalidCursor
	}
	return encoded, nil
}

func (service *Search) decodeCursor(encoded string) (cursor, error) {
	return service.decodeCursorVersion(encoded, cursorVersion)
}

// decodeCursorVersion reads a cursor of version alone: a v1 request never
// continues a v2 cursor, nor a v2 request a v1 one.
func (service *Search) decodeCursorVersion(encoded string, version byte) (cursor, error) {
	result := cursor{version: version}
	if encoded == "" || len(encoded) > maximumCursorBytes || strings.ContainsAny(encoded, "=+/\r\n\t ") {
		return result, ErrInvalidCursor
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || base64.RawURLEncoding.EncodeToString(payload) != encoded {
		return result, ErrInvalidCursor
	}
	const fixed = 1 + 8 + 4*sha256.Size + 2 + 8 + 8 + 8 + 8 + 2 + sha256.Size
	if len(payload) < fixed || payload[0] != version {
		return result, ErrInvalidCursor
	}
	unsigned := payload[:len(payload)-sha256.Size]
	var tag [sha256.Size]byte
	copy(tag[:], payload[len(payload)-sha256.Size:])
	expectedTag := service.cursorTag(unsigned)
	if !hmac.Equal(tag[:], expectedTag[:]) {
		return result, ErrInvalidCursor
	}
	offset := 1
	issuedAt, next, ok := readInt64(unsigned, offset)
	if !ok {
		return result, ErrInvalidCursor
	}
	offset = next
	if issuedAt <= 0 {
		return result, ErrInvalidCursor
	}
	result.issuedAt = time.Unix(issuedAt, 0).UTC()
	if result.issuedAt.After(service.now().UTC()) || !service.now().UTC().Before(result.issuedAt.Add(cursorExpiry)) {
		return result, ErrInvalidCursor
	}
	for _, target := range []*[sha256.Size]byte{&result.accountHash, &result.scopeHash, &result.queryHash, &result.revisionHash} {
		if offset+sha256.Size > len(unsigned) {
			return cursor{}, ErrInvalidCursor
		}
		copy(target[:], unsigned[offset:offset+sha256.Size])
		offset += sha256.Size
	}
	if offset+2 > len(unsigned) {
		return cursor{}, ErrInvalidCursor
	}
	result.limit = binary.BigEndian.Uint16(unsigned[offset : offset+2])
	offset += 2
	if result.limit == 0 || result.limit > maximumPageSize {
		return cursor{}, ErrInvalidCursor
	}
	if version == cursorVersionV2 {
		if offset+2+sha256.Size > len(unsigned) {
			return cursor{}, ErrInvalidCursor
		}
		result.phase = unsigned[offset]
		flags := unsigned[offset+1]
		if flags&^cursorFlagUnanswered != 0 {
			return cursor{}, ErrInvalidCursor
		}
		result.unanswered = flags == cursorFlagUnanswered
		copy(result.providerDigest[:], unsigned[offset+2:offset+2+sha256.Size])
		offset += 2 + sha256.Size
	}
	bits, next, ok := readUint64(unsigned, offset)
	if !ok {
		return cursor{}, ErrInvalidCursor
	}
	offset = next
	result.rank = math.Float64frombits(bits)
	receivedAt, next, ok := readInt64(unsigned, offset)
	if !ok || receivedAt < 0 {
		return cursor{}, ErrInvalidCursor
	}
	offset = next
	if receivedAt != 0 {
		result.receivedAt = time.Unix(0, receivedAt).UTC()
	}
	bestBits, next, ok := readUint64(unsigned, offset)
	if !ok {
		return cursor{}, ErrInvalidCursor
	}
	offset = next
	result.bestRank = math.Float64frombits(bestBits)
	newestAt, next, ok := readInt64(unsigned, offset)
	if !ok || newestAt < 0 {
		return cursor{}, ErrInvalidCursor
	}
	offset = next
	if newestAt != 0 {
		result.newestAt = time.Unix(0, newestAt).UTC()
	}
	messageID, next, ok := readLength(unsigned, offset)
	if !ok {
		return cursor{}, ErrInvalidCursor
	}
	offset = next
	result.messageID = mail.MessageID(messageID)
	if offset != len(unsigned) || !validCursorPosition(result) {
		return cursor{}, ErrInvalidCursor
	}
	return result, nil
}

// validCursorPosition checks a cursor's boundary for its version and phase:
// a v1 cursor and a v2 index-phase cursor carry a (rank, received, ID)
// keyset; a v2 provider-phase cursor carries a (received, ID) boundary, or
// none at all at the start of the provider phase.
func validCursorPosition(value cursor) bool {
	keyset := validRank(value.rank) && !value.receivedAt.IsZero() && value.messageID != "" && value.messageID.Validate() == nil
	// An index keyset also carries what its first page ranked against; a
	// provider-phase cursor carries neither.
	indexKeyset := keyset && validRank(value.bestRank) && !value.newestAt.IsZero()
	noRanking := value.bestRank == 0 && value.newestAt.IsZero()
	switch {
	case value.version == cursorVersion:
		return value.phase == 0 && !value.unanswered && value.providerDigest == [sha256.Size]byte{} && indexKeyset
	case value.version != cursorVersionV2:
		return false
	}
	switch value.phase {
	case cursorPhaseIndex:
		// The index phase pages no provider hits yet.
		return value.providerDigest == [sha256.Size]byte{} && indexKeyset
	case cursorPhaseProviderAfter:
		return value.rank == 0 && keyset && noRanking
	case cursorPhaseProviderStart:
		return value.rank == 0 && value.receivedAt.IsZero() && value.messageID == "" && noRanking
	}
	return false
}

func (service *Search) cursorTag(payload []byte) [sha256.Size]byte {
	mac := hmac.New(sha256.New, service.key[:])
	_, _ = mac.Write([]byte("Plainpost.NodeSearch.Cursor.v1\x00"))
	_, _ = mac.Write(payload)
	var result [sha256.Size]byte
	copy(result[:], mac.Sum(nil))
	return result
}

func appendLength(dst, value []byte) []byte {
	if len(value) > math.MaxUint16 {
		return nil
	}
	var length [2]byte
	binary.BigEndian.PutUint16(length[:], uint16(len(value)))
	dst = append(dst, length[:]...)
	return append(dst, value...)
}

func appendUint64(dst []byte, value uint64) []byte {
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], value)
	return append(dst, raw[:]...)
}

func appendInt64(dst []byte, value int64) []byte { return appendUint64(dst, uint64(value)) }

func readUint64(value []byte, offset int) (uint64, int, bool) {
	if offset < 0 || offset+8 > len(value) {
		return 0, offset, false
	}
	return binary.BigEndian.Uint64(value[offset : offset+8]), offset + 8, true
}

func readInt64(value []byte, offset int) (int64, int, bool) {
	result, next, ok := readUint64(value, offset)
	return int64(result), next, ok
}

func readLength(value []byte, offset int) (string, int, bool) {
	if offset < 0 || offset+2 > len(value) {
		return "", offset, false
	}
	length := int(binary.BigEndian.Uint16(value[offset : offset+2]))
	offset += 2
	if length > len(value)-offset {
		return "", offset, false
	}
	return string(value[offset : offset+length]), offset + length, true
}

func validRank(value float64) bool { return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0 }

func zeroKey(key [sha256.Size]byte) bool {
	var value byte
	for _, part := range key {
		value |= part
	}
	return value == 0
}

var _ searchStore = repositoryStore{}
