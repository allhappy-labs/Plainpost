package provider

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"unicode/utf8"

	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
)

// TextSearchMailbox is one active provider mailbox of a logical mailbox with
// its role. The role is not part of MailboxRef; the caller reads it from the
// mailbox assignments.
type TextSearchMailbox struct {
	// Ref.ExpectedUIDValidity, when nonzero, is the UIDVALIDITY of the epoch
	// the caller maps UIDs onto. A mailbox whose EXAMINE answers another value
	// is not searched: the whole search is unanswered (ErrSearchUnsupported),
	// since its UIDs would name unrelated messages.
	Ref  MailboxRef
	Role SpecialUse
}

// TextSearch asks the provider which messages contain Query.
type TextSearch struct {
	Query string
	// Limit is 1…MaxTextSearchLimit.
	Limit int
	// Mailboxes are the active provider mailboxes of one logical mailbox.
	Mailboxes []TextSearchMailbox
}

// TextSearchResult holds provider message references, mailboxes in request
// order and, within one mailbox, the newest (highest) UID first, at most Limit
// in all. Each ref's Mailbox.ExpectedUIDValidity is the UIDVALIDITY the
// provider reported when it answered, so a later lookup can refuse a UID from
// another epoch.
type TextSearchResult struct {
	Refs []ProviderMessageRef
}

// TextSearcher is implemented by sessions that can search message text at the
// provider. It is optional: a caller type-asserts the session and treats a
// session without it as not having answered.
type TextSearcher interface {
	SearchText(ctx context.Context, request TextSearch) (TextSearchResult, error)
}

const (
	// MaxTextSearchLimit is the largest TextSearch.Limit.
	MaxTextSearchLimit = 200
	// MaxTextSearchBytes bounds TextSearch.Query (UTF-8 bytes).
	MaxTextSearchBytes = imapwire.MaxSearchLiteralBytes
	// MaxTextSearchMailboxes bounds TextSearch.Mailboxes.
	MaxTextSearchMailboxes = 64
)

// ErrInvalidSearchText is wrapped by every refusal of a query before any
// command is sent. Refused: an empty query; one longer than MaxTextSearchBytes;
// invalid UTF-8; and every control character, that is the C0 controls (NUL,
// CR, LF, TAB, …), DEL and the C1 controls, plus the Unicode line and
// paragraph separators U+2028/U+2029. A query is sent as one IMAP literal, so
// none of these could inject a command; they are refused anyway because they
// never occur in a user's search and some servers mishandle them.
var ErrInvalidSearchText = errors.New("search text contains a line break")

// ErrSearchUnsupported means the provider did not answer the search: it
// refused the charset or the key, or a mailbox's UIDVALIDITY no longer matches.
var ErrSearchUnsupported = errors.New("provider cannot search this text")

// ValidateSearchText applies the ErrInvalidSearchText rules.
func ValidateSearchText(query string) error {
	switch {
	case query == "":
		return fmt.Errorf("%w: empty", ErrInvalidSearchText)
	case len(query) > MaxTextSearchBytes:
		return fmt.Errorf("%w: longer than %d bytes", ErrInvalidSearchText, MaxTextSearchBytes)
	case !utf8.ValidString(query):
		return fmt.Errorf("%w: not UTF-8", ErrInvalidSearchText)
	}
	for _, value := range query {
		if value < 0x20 || value == 0x7f || value >= 0x80 && value < 0xa0 || value == 0x2028 || value == 0x2029 {
			return fmt.Errorf("%w: control character U+%04X", ErrInvalidSearchText, value)
		}
	}
	return nil
}

func (s *session) SearchText(ctx context.Context, request TextSearch) (TextSearchResult, error) {
	if err := ValidateSearchText(request.Query); err != nil {
		return TextSearchResult{}, err
	}
	if request.Limit < 1 || request.Limit > MaxTextSearchLimit || len(request.Mailboxes) == 0 || len(request.Mailboxes) > MaxTextSearchMailboxes {
		return TextSearchResult{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	seen := map[string]bool{}
	for _, mailbox := range request.Mailboxes {
		if err := s.validateMailbox(mailbox.Ref); err != nil || !mailbox.Role.Valid() || seen[mailbox.Ref.Provider.ID] {
			return TextSearchResult{}, NewError(TagInvalid, RetryNever, 0, nil)
		}
		seen[mailbox.Ref.Provider.ID] = true
	}
	request.Mailboxes = append([]TextSearchMailbox(nil), request.Mailboxes...)
	return withSessionRuntime(s, ctx, func(runtime sessionRuntime) (TextSearchResult, error) {
		searcher, ok := runtime.(TextSearcher)
		if !ok {
			return TextSearchResult{}, NewError(TagUnsupported, RetryNever, 0, nil)
		}
		return searcher.SearchText(ctx, request)
	})
}

var _ TextSearcher = (*session)(nil)

// SearchText EXAMINEs (never SELECTs, so nothing is marked \Seen) each chosen
// mailbox and runs UID SEARCH with the query as one literal.
//
// Gmail with X-GM-EXT-1 uses X-GM-RAW and, when a requested mailbox has the
// All Mail role, searches only that one; every other case uses TEXT in every
// requested mailbox. If any searched mailbox cannot answer the whole search is
// unanswered, so a caller never reports body hits it only partly searched.
func (r *liveRuntime) SearchText(ctx context.Context, request TextSearch) (TextSearchResult, error) {
	var result TextSearchResult
	unanswered := false
	err := r.imapRead(ctx, func(c *imapwire.Client) error {
		refs, answered, err := r.searchTextOn(ctx, c, request)
		if err != nil {
			// A failure after the command went out may leave the socket out
			// of step; the next command starts from a fresh login.
			r.dropIMAP(c)
			return err
		}
		result, unanswered = TextSearchResult{Refs: refs}, !answered
		return nil
	})
	if err != nil {
		return TextSearchResult{}, err
	}
	if unanswered {
		return TextSearchResult{}, ErrSearchUnsupported
	}
	return result, nil
}

func (r *liveRuntime) searchTextOn(ctx context.Context, c *imapwire.Client, request TextSearch) ([]ProviderMessageRef, bool, error) {
	key := "TEXT"
	chosen := request.Mailboxes
	if r.s.config.Provider == ProviderGmail && c.Capabilities().XGMExt1 {
		key = "X-GM-RAW"
		for _, mailbox := range request.Mailboxes {
			if mailbox.Role == SpecialUseAll {
				chosen = []TextSearchMailbox{mailbox}
				break
			}
		}
	}
	var refs []ProviderMessageRef
	for _, mailbox := range chosen {
		lines, err := c.Command(ctx, "EXAMINE "+imapwire.Quote(mailbox.Ref.Provider.ID))
		if err != nil {
			return nil, false, selectError(err)
		}
		validity := parseUIDValidity(lines)
		if validity == 0 {
			return nil, false, NewError(TagProtocol, RetryNever, 0, nil)
		}
		if expected := mailbox.Ref.ExpectedUIDValidity; expected != 0 && expected != validity {
			return nil, false, nil
		}
		uids, err := c.UIDSearchLiteral(ctx, key, request.Query)
		if err != nil {
			var failure *imapwire.TaggedFailure
			if errors.As(err, &failure) && (failure.Status == "BAD" || failure.Code == "BADCHARSET" || failure.Code == "CANNOT") {
				return nil, false, nil
			}
			return nil, false, err
		}
		sort.Slice(uids, func(i, j int) bool { return uids[i] > uids[j] })
		for index := 1; index < len(uids); index++ {
			if uids[index] == uids[index-1] {
				return nil, false, NewError(TagProtocol, RetryNever, 0, nil)
			}
		}
		if len(uids) > request.Limit {
			uids = uids[:request.Limit]
		}
		reference := mailbox.Ref
		reference.ExpectedUIDValidity = validity
		for _, uid := range uids {
			refs = append(refs, ProviderMessageRef{Mailbox: reference, RawID: strconv.FormatUint(uint64(uid), 10)})
		}
	}
	if len(refs) > request.Limit {
		refs = refs[:request.Limit]
	}
	return refs, true, nil
}
