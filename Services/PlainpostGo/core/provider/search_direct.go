package provider

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
)

// DirectSearchMailbox is one windowed mailbox of a Direct account to search on the server.
type DirectSearchMailbox struct {
	// Ref.ExpectedUIDValidity, when nonzero, is the UIDVALIDITY of the epoch the caller holds.
	Ref  MailboxRef
	Role SpecialUse
	// Floor is the mailbox's sync floor (>0): on standard IMAP, only UID 1:Floor is searched since
	// everything above Floor is already indexed locally on this device.
	Floor uint32
}

// DirectSearch asks a Direct account's IMAP server for older messages matching Query.
type DirectSearch struct {
	Query           searchquery.ParsedQuery
	Limit           int
	Mailboxes       []DirectSearchMailbox
	ScopedMailboxes bool
}

// DirectSearchResult holds provider message references (newest UID first per mailbox, at most Limit in all),
// whether any mailbox was truncated at Limit (so older matches may exist on the server), and whether any
// mailbox failed or was skipped (so the account was only partially searched).
type DirectSearchResult struct {
	Refs      []ProviderMessageRef
	Truncated bool
	Partial   bool
}

// DirectSearcher is implemented by sessions that can run structured IMAP searches for Direct accounts.
type DirectSearcher interface {
	SearchDirect(ctx context.Context, request DirectSearch) (DirectSearchResult, error)
}

// UIDFetcher fetches specific UIDs from one mailbox (used by Direct search to download missing hits).
type UIDFetcher interface {
	FetchMailboxUIDs(ctx context.Context, mailbox MailboxRef, uids []uint32) (SyncPage, error)
}

func (s *session) SearchDirect(ctx context.Context, request DirectSearch) (DirectSearchResult, error) {
	if request.Limit < 1 || request.Limit > MaxTextSearchLimit || len(request.Mailboxes) == 0 || len(request.Mailboxes) > MaxTextSearchMailboxes {
		return DirectSearchResult{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	seen := map[string]bool{}
	for _, mailbox := range request.Mailboxes {
		if err := s.validateMailbox(mailbox.Ref); err != nil || !mailbox.Role.Valid() || seen[mailbox.Ref.Provider.ID] {
			return DirectSearchResult{}, NewError(TagInvalid, RetryNever, 0, nil)
		}
		seen[mailbox.Ref.Provider.ID] = true
	}
	request.Mailboxes = append([]DirectSearchMailbox(nil), request.Mailboxes...)
	return withSessionRuntime(s, ctx, func(runtime sessionRuntime) (DirectSearchResult, error) {
		searcher, ok := runtime.(DirectSearcher)
		if !ok {
			return DirectSearchResult{}, NewError(TagUnsupported, RetryNever, 0, nil)
		}
		return searcher.SearchDirect(ctx, request)
	})
}

func (s *session) FetchMailboxUIDs(ctx context.Context, mailbox MailboxRef, uids []uint32) (SyncPage, error) {
	if err := s.validateMailbox(mailbox); err != nil || len(uids) == 0 || len(uids) > maxPageChanges {
		return SyncPage{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	return withSessionRuntime(s, ctx, func(runtime sessionRuntime) (SyncPage, error) {
		fetcher, ok := runtime.(UIDFetcher)
		if !ok {
			return SyncPage{}, NewError(TagUnsupported, RetryNever, 0, nil)
		}
		return fetcher.FetchMailboxUIDs(ctx, mailbox, append([]uint32(nil), uids...))
	})
}

var (
	_ DirectSearcher = (*session)(nil)
	_ UIDFetcher     = (*session)(nil)
)

// SearchDirect EXAMINEs (read-only) each requested mailbox and runs a structured IMAP search.
// On Gmail with X-GM-EXT-1 it translates the query into X-GM-RAW (searching All Mail alone when not scoped
// to specific mailboxes). On standard IMAP it translates the query into RFC 3501 search tokens restricted
// to UID 1:Floor so only undownloaded messages are searched.
func (r *liveRuntime) SearchDirect(ctx context.Context, request DirectSearch) (DirectSearchResult, error) {
	var result DirectSearchResult
	unanswered := false
	err := r.imapRead(ctx, func(c *imapwire.Client) error {
		res, answered, err := r.searchDirectOn(ctx, c, request)
		if err != nil {
			r.dropIMAP(c)
			return err
		}
		result, unanswered = res, !answered
		return nil
	})
	if err != nil {
		return DirectSearchResult{}, err
	}
	if unanswered {
		return DirectSearchResult{}, ErrSearchUnsupported
	}
	return result, nil
}

func (r *liveRuntime) searchDirectOn(ctx context.Context, c *imapwire.Client, request DirectSearch) (DirectSearchResult, bool, error) {
	useGmail := r.s.config.Provider == ProviderGmail && c.Capabilities().XGMExt1
	var gmailQuery string
	chosen := request.Mailboxes
	if useGmail {
		q, ok := compileGmailSearch(request.Query.Expression)
		if !ok || ValidateSearchText(q) != nil {
			return DirectSearchResult{}, false, nil
		}
		gmailQuery = q
		if !request.ScopedMailboxes {
			for _, mailbox := range request.Mailboxes {
				if mailbox.Role == SpecialUseAll {
					chosen = []DirectSearchMailbox{mailbox}
					break
				}
			}
		}
	}
	var refs []ProviderMessageRef
	truncated := false
	partial := false
	searchedAny := false
	for _, mailbox := range chosen {
		lines, err := c.Command(ctx, "EXAMINE "+imapwire.Quote(mailbox.Ref.Provider.ID))
		if err != nil {
			var failure *imapwire.TaggedFailure
			if errors.As(err, &failure) {
				partial = true
				continue
			}
			return DirectSearchResult{}, false, selectError(err)
		}
		validity := parseUIDValidity(lines)
		if validity == 0 {
			partial = true
			continue
		}
		if expected := mailbox.Ref.ExpectedUIDValidity; expected != 0 && expected != validity {
			partial = true
			continue
		}
		var uids []uint32
		if useGmail {
			var tokens []imapwire.SearchToken
			if mailbox.Floor > 0 {
				tokens = append(tokens, imapwire.SearchToken{Raw: "UID 1:" + strconv.FormatUint(uint64(mailbox.Floor), 10)})
			}
			tokens = append(tokens, imapwire.SearchToken{Raw: "X-GM-RAW"}, imapwire.SearchToken{Literal: gmailQuery})
			uids, err = c.UIDSearchTokens(ctx, "UTF-8", tokens)
		} else {
			tokens, needsUTF8, ok := compileIMAPSearch(request.Query.Expression, mailbox.Floor)
			if !ok {
				return DirectSearchResult{}, false, nil
			}
			charset := ""
			if needsUTF8 {
				charset = "UTF-8"
			}
			uids, err = c.UIDSearchTokens(ctx, charset, tokens)
		}
		if err != nil {
			var failure *imapwire.TaggedFailure
			if errors.As(err, &failure) && (failure.Status == "BAD" || failure.Status == "NO" || failure.Code == "BADCHARSET" || failure.Code == "CANNOT") {
				partial = true
				continue
			}
			return DirectSearchResult{}, false, err
		}
		searchedAny = true
		sort.Slice(uids, func(i, j int) bool { return uids[i] > uids[j] })
		duplicate := false
		for index := 1; index < len(uids); index++ {
			if uids[index] == uids[index-1] {
				duplicate = true
				break
			}
		}
		if duplicate {
			partial = true
			continue
		}
		if len(uids) > request.Limit {
			uids = uids[:request.Limit]
			truncated = true
		}
		reference := mailbox.Ref
		reference.ExpectedUIDValidity = validity
		for _, uid := range uids {
			refs = append(refs, ProviderMessageRef{Mailbox: reference, RawID: strconv.FormatUint(uint64(uid), 10)})
		}
	}
	if !searchedAny && partial {
		return DirectSearchResult{}, false, nil
	}
	if len(refs) > request.Limit {
		refs = refs[:request.Limit]
		truncated = true
	}
	return DirectSearchResult{Refs: refs, Truncated: truncated, Partial: partial}, true, nil
}

// FetchMailboxUIDs EXAMINEs mailbox (read-only, never marks \Seen), verifies UIDVALIDITY, and fetches uids.
func (r *liveRuntime) FetchMailboxUIDs(ctx context.Context, mailbox MailboxRef, uids []uint32) (SyncPage, error) {
	var page SyncPage
	err := r.imapRead(ctx, func(c *imapwire.Client) error {
		lines, err := c.Command(ctx, "EXAMINE "+imapwire.Quote(mailbox.Provider.ID))
		if err != nil {
			return selectError(err)
		}
		validity := parseUIDValidity(lines)
		if validity == 0 {
			return NewError(TagProtocol, RetryNever, 0, nil)
		}
		if mailbox.ExpectedUIDValidity != 0 && mailbox.ExpectedUIDValidity != validity {
			page = SyncPage{Mailbox: mailbox, ObservedUIDValidity: validity, EpochReset: true}
			return nil
		}
		conn := &syncPageConnection{r: r, cached: c, current: c, mailbox: mailbox.Provider.ID, validity: validity}
		defer conn.release()
		changes, err := r.fetchMessages(ctx, conn, mailbox, uids)
		if err != nil {
			r.dropIMAP(c)
			return err
		}
		page = SyncPage{Mailbox: mailbox, ObservedUIDValidity: validity, Changes: changes}
		return nil
	})
	if err != nil {
		return SyncPage{}, err
	}
	return page, nil
}

// compileGmailSearch translates a parsed Plainpost search expression into a Gmail X-GM-RAW query string.
// Returns ("", false) when the query contains a clause Gmail cannot answer accurately.
func compileGmailSearch(expr searchquery.Expression) (string, bool) {
	return compileGmailExpr(expr, "")
}

func compileGmailExpr(expr searchquery.Expression, field string) (string, bool) {
	switch expr.Kind {
	case searchquery.KindMatchAll:
		return "", false
	case searchquery.KindTerm:
		if ValidateSearchText(expr.Text) != nil {
			return "", false
		}
		val := gmailValue(expr.Text)
		if field == "" {
			return val, true
		}
		return gmailFieldExpr(field, val), true
	case searchquery.KindPhrase:
		if ValidateSearchText(expr.Text) != nil {
			return "", false
		}
		val := `"` + strings.ReplaceAll(strings.ReplaceAll(expr.Text, `\`, `\\`), `"`, `\"`) + `"`
		if field == "" {
			return val, true
		}
		return gmailFieldExpr(field, val), true
	case searchquery.KindField:
		if len(expr.Children) != 1 {
			return "", false
		}
		switch expr.Field {
		case searchquery.FieldFrom, searchquery.FieldTo, searchquery.FieldCc, searchquery.FieldBcc,
			searchquery.FieldSubject, searchquery.FieldFilename, searchquery.FieldParticipants:
			return compileGmailExpr(expr.Children[0], string(expr.Field))
		default:
			return "", false
		}
	case searchquery.KindContent:
		if expr.Content == searchquery.ContentAttachment {
			return "has:attachment", true
		}
		return "", false
	case searchquery.KindState:
		switch expr.State {
		case searchquery.StateUnread:
			return "is:unread", true
		case searchquery.StateRead:
			return "is:read", true
		case searchquery.StateFlagged:
			return "is:starred", true
		default:
			return "", false
		}
	case searchquery.KindLocation:
		switch expr.Location {
		case searchquery.LocationInbox:
			return "in:inbox", true
		case searchquery.LocationSent:
			return "in:sent", true
		case searchquery.LocationTrash:
			return "in:trash", true
		default:
			return "", false
		}
	case searchquery.KindDate:
		// Gmail X-GM-RAW accepts Unix epoch seconds for exact timezone-independent bounds.
		var parts []string
		if expr.Interval.Lower != nil {
			parts = append(parts, "after:"+strconv.FormatInt(expr.Interval.Lower.Unix(), 10))
		}
		if expr.Interval.Upper != nil {
			parts = append(parts, "before:"+strconv.FormatInt(expr.Interval.Upper.Unix(), 10))
		}
		if len(parts) == 0 {
			return "", false
		}
		return strings.Join(parts, " "), true
	case searchquery.KindAll:
		parts := make([]string, 0, len(expr.Children))
		for _, child := range expr.Children {
			part, ok := compileGmailExpr(child, field)
			if !ok {
				return "", false
			}
			parts = append(parts, part)
		}
		if len(parts) == 0 {
			return "", false
		}
		return strings.Join(parts, " "), true
	case searchquery.KindAny:
		// In Gmail, OR binds tighter than implicit AND, so multi-clause children (KindAll, two-sided KindDate)
		// must be wrapped in parentheses to preserve precedence.
		parts := make([]string, 0, len(expr.Children))
		for _, child := range expr.Children {
			part, ok := compileGmailExpr(child, field)
			if !ok {
				return "", false
			}
			if child.Kind == searchquery.KindAll || (child.Kind == searchquery.KindDate && strings.Contains(part, " ")) {
				part = "(" + part + ")"
			}
			parts = append(parts, part)
		}
		if len(parts) == 0 {
			return "", false
		}
		return "(" + strings.Join(parts, " OR ") + ")", true
	case searchquery.KindNot:
		if len(expr.Children) != 1 {
			return "", false
		}
		part, ok := compileGmailExpr(expr.Children[0], field)
		if !ok {
			return "", false
		}
		return "-(" + part + ")", true
	default:
		return "", false
	}
}

// gmailValue always double-quotes user terms so words like OR, label:x, {a b}, or a leading - are never
// interpreted as Gmail search operators.
func gmailValue(text string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(text, `\`, `\\`), `"`, `\"`) + `"`
}

func gmailFieldExpr(field, val string) string {
	if field == string(searchquery.FieldParticipants) {
		return "(from:" + val + " OR to:" + val + " OR cc:" + val + ")"
	}
	return field + ":" + val
}

// compileIMAPSearch translates a parsed Plainpost search expression into RFC 3501 UID SEARCH tokens.
// When floor > 0, prepends "UID 1:<floor>" so the server searches only messages below the local sync window.
// Returns (nil, false, false) when the expression contains any clause standard IMAP cannot answer accurately.
func compileIMAPSearch(expr searchquery.Expression, floor uint32) ([]imapwire.SearchToken, bool, bool) {
	if expr.Kind == searchquery.KindMatchAll {
		return nil, false, false
	}
	var needsUTF8 bool
	body, ok := compileIMAPExpr(expr, "", &needsUTF8)
	if !ok || len(body) == 0 {
		return nil, false, false
	}
	var tokens []imapwire.SearchToken
	if floor > 0 {
		tokens = append(tokens, imapwire.SearchToken{Raw: "UID 1:" + strconv.FormatUint(uint64(floor), 10)})
	}
	tokens = append(tokens, body...)
	return tokens, needsUTF8, true
}

func compileIMAPExpr(expr searchquery.Expression, field searchquery.TextField, needsUTF8 *bool) ([]imapwire.SearchToken, bool) {
	switch expr.Kind {
	case searchquery.KindTerm, searchquery.KindPhrase:
		if ValidateSearchText(expr.Text) != nil {
			return nil, false
		}
		if !isASCII(expr.Text) {
			*needsUTF8 = true
		}
		return imapFieldLiteral(field, expr.Text)
	case searchquery.KindField:
		if len(expr.Children) != 1 {
			return nil, false
		}
		switch expr.Field {
		case searchquery.FieldFrom, searchquery.FieldTo, searchquery.FieldCc, searchquery.FieldBcc,
			searchquery.FieldSubject, searchquery.FieldParticipants:
			return compileIMAPExpr(expr.Children[0], expr.Field, needsUTF8)
		default:
			return nil, false
		}
	case searchquery.KindContent:
		return nil, false
	case searchquery.KindState:
		switch expr.State {
		case searchquery.StateUnread:
			return []imapwire.SearchToken{{Raw: "UNSEEN"}}, true
		case searchquery.StateRead:
			return []imapwire.SearchToken{{Raw: "SEEN"}}, true
		case searchquery.StateFlagged:
			return []imapwire.SearchToken{{Raw: "FLAGGED"}}, true
		default:
			return nil, false
		}
	case searchquery.KindLocation:
		return nil, false
	case searchquery.KindDate:
		// RFC 3501 SINCE/BEFORE compare server INTERNALDATE calendar dates (ignoring time/zone). Format in the
		// parser's timezone and widen conservatively by 1 day on each bound so timezone differences never drop
		// valid hits; downloaded hits are then re-verified locally against the exact [Lower, Upper) interval.
		var tokens []imapwire.SearchToken
		if expr.Interval.Lower != nil {
			lower := expr.Interval.Lower.AddDate(0, 0, -1)
			tokens = append(tokens, imapwire.SearchToken{Raw: "SINCE " + lower.Format("02-Jan-2006")})
		}
		if expr.Interval.Upper != nil {
			upper := *expr.Interval.Upper
			if upper.Hour() != 0 || upper.Minute() != 0 || upper.Second() != 0 || upper.Nanosecond() != 0 {
				upper = upper.AddDate(0, 0, 1)
			}
			upper = upper.AddDate(0, 0, 1)
			tokens = append(tokens, imapwire.SearchToken{Raw: "BEFORE " + upper.Format("02-Jan-2006")})
		}
		if len(tokens) == 0 {
			return nil, false
		}
		return tokens, true
	case searchquery.KindAll:
		var tokens []imapwire.SearchToken
		for _, child := range expr.Children {
			part, ok := compileIMAPExpr(child, field, needsUTF8)
			if !ok {
				return nil, false
			}
			tokens = append(tokens, part...)
		}
		return tokens, len(tokens) > 0
	case searchquery.KindAny:
		if len(expr.Children) == 0 {
			return nil, false
		}
		compiled := make([][]imapwire.SearchToken, len(expr.Children))
		for i, child := range expr.Children {
			part, ok := compileIMAPExpr(child, field, needsUTF8)
			if !ok {
				return nil, false
			}
			compiled[i] = wrapIMAPGroup(part)
		}
		// Right-associative RFC 3501 OR: OR a (OR b c)
		acc := compiled[len(compiled)-1]
		for i := len(compiled) - 2; i >= 0; i-- {
			var combined []imapwire.SearchToken
			combined = append(combined, imapwire.SearchToken{Raw: "OR"})
			combined = append(combined, compiled[i]...)
			combined = append(combined, acc...)
			acc = combined
		}
		return acc, true
	case searchquery.KindNot:
		if len(expr.Children) != 1 {
			return nil, false
		}
		part, ok := compileIMAPExpr(expr.Children[0], field, needsUTF8)
		if !ok {
			return nil, false
		}
		var tokens []imapwire.SearchToken
		tokens = append(tokens, imapwire.SearchToken{Raw: "NOT"})
		tokens = append(tokens, wrapIMAPGroup(part)...)
		return tokens, true
	default:
		return nil, false
	}
}

func imapFieldLiteral(field searchquery.TextField, text string) ([]imapwire.SearchToken, bool) {
	switch field {
	case "":
		return []imapwire.SearchToken{{Raw: "TEXT"}, {Literal: text}}, true
	case searchquery.FieldFrom:
		return []imapwire.SearchToken{{Raw: "FROM"}, {Literal: text}}, true
	case searchquery.FieldTo:
		return []imapwire.SearchToken{{Raw: "TO"}, {Literal: text}}, true
	case searchquery.FieldCc:
		return []imapwire.SearchToken{{Raw: "CC"}, {Literal: text}}, true
	case searchquery.FieldBcc:
		return []imapwire.SearchToken{{Raw: "BCC"}, {Literal: text}}, true
	case searchquery.FieldSubject:
		return []imapwire.SearchToken{{Raw: "SUBJECT"}, {Literal: text}}, true
	case searchquery.FieldParticipants:
		return []imapwire.SearchToken{
			{Raw: "("}, {Raw: "OR FROM"}, {Literal: text},
			{Raw: "OR TO"}, {Literal: text},
			{Raw: "CC"}, {Literal: text},
			{Raw: ")"},
		}, true
	default:
		return nil, false
	}
}

func wrapIMAPGroup(tokens []imapwire.SearchToken) []imapwire.SearchToken {
	if len(tokens) <= 1 {
		return tokens
	}
	out := make([]imapwire.SearchToken, 0, len(tokens)+2)
	out = append(out, imapwire.SearchToken{Raw: "("})
	out = append(out, tokens...)
	out = append(out, imapwire.SearchToken{Raw: ")"})
	return out
}
