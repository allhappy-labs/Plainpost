package provider

// The live runtime deliberately keeps provider sockets below ProviderSession.
// Each command gets a bounded authenticated connection: this avoids sharing a
// selected mailbox between concurrent logical operations and makes cancellation
// close the exact socket on which the command is blocked.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"github.com/allhappy-labs/plainpost/services/core/provider/nosigpipe"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
	"github.com/allhappy-labs/plainpost/services/core/provider/netfailure"
	smtpwire "github.com/allhappy-labs/plainpost/services/core/provider/smtp/wire"
)

const (
	runtimeCommandLimit = 30 * time.Second
	runtimePollMinimum  = 30 * time.Second
)

// Tests lower this package-private lease without exposing a production knob.
// Production callers always retain the frozen renew-before-25-minute value.
var runtimeIDLERenewal = 24 * time.Minute

var errConditionalStoreUnsupported = errors.New("conditional store unsupported")

// runtimeTLSConfig is fixed to the system trust store in production. Package
// tests replace it briefly with a local CA so their scripted protocol servers
// still exercise a verified TLS handshake.
var runtimeTLSConfig = func(host string) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
}

// runtimeDialContext does not change a provider endpoint. Tests use it only to
// route the fixed endpoint selected by the profile into a local TLS listener.
var runtimeDialContext = nosigpipe.Dialer(net.Dialer{}).DialContext

// runtimeOAuthHTTPClient retains the fixed Gmail token endpoint policy while
// allowing package tests to route that endpoint to a verified local peer. It is
// the core's own client, used when the host gave the opener none
// (Opener.SetHTTPClient): the default transport's settings without its
// ProxyFromEnvironment, because the core reads nothing from the process
// environment (internal/boundary pins it).
var runtimeOAuthHTTPClient = &http.Client{Transport: coreHTTPTransport()}

// coreHTTPTransport has http.DefaultTransport's settings except Proxy, which stays nil.
func coreHTTPTransport() *http.Transport {
	return &http.Transport{
		DialContext:           nosigpipe.Dialer(net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// runtimeMIMEAggregateBytes remains the production 100 MiB limit. Package
// tests lower it only to make the same public sync/lazy-fetch path prove its
// exact cross-reader accounting without material test allocations.
var runtimeMIMEAggregateBytes uint64 = maxMIMEAggregateBytes

type liveRuntime struct {
	s            *session
	mu           sync.Mutex
	closed       bool
	imapSession  *imapwire.Client
	smtpSession  net.Conn
	partSessions map[*imapwire.Client]struct{}
	lastPoll     time.Time
	pollInterval time.Duration
	now          func() time.Time
	// partDescriptors caches the part descriptors of the messages this
	// session synced most recently (partDescriptorOrder, oldest first, at
	// most partDescriptorCacheMessages), so opening a new message's part
	// needs no BODYSTRUCTURE. Any other part re-reads its descriptor.
	partDescriptors     map[ProviderMessageRef]map[string]synchronizedPart
	partDescriptorOrder []ProviderMessageRef
	// partDescriptorsAt is when the cache last took a message; a session
	// that synced nothing for partDescriptorIdleRelease drops the cache.
	partDescriptorsAt time.Time
	partBudgets       map[ProviderMessageRef]*lazyMIMEBudget
	// condstoreRefused records a server that answered SELECT (CONDSTORE)
	// with BAD despite advertising CONDSTORE.
	condstoreRefused bool
	// qresyncRefused records a server that advertised QRESYNC and refused ENABLE QRESYNC.
	qresyncRefused bool
	// uidNext is the UIDNEXT each mailbox's last wait saw when it selected
	// the mailbox, so mail that arrived while another folder held the IDLE is
	// noticed at once, and each UIDNEXT value is reported at most once.
	uidNext map[mail.ProviderMailbox]uint32
}

// partDescriptorCacheMessages bounds a session's descriptor cache. It used
// to hold every message the session ever synced: about 900 bytes a message,
// 450 KiB a 500-message account for the session's lifetime, and 417 MB of
// the Node's heap while 2,000 tenants were on their first sync. What it saves
// is one BODYSTRUCTURE when a part of a just-arrived message is opened, so
// the newest few are enough: at 256 a session, 1,000 tenants still held
// 230 MB after their first syncs.
const partDescriptorCacheMessages = 32

// partDescriptorIdleRelease is how long a session keeps its descriptor cache
// after it last synced a message. The cache is for opening mail that just
// arrived; an account that has been quiet this long holds up to 32
// messages' descriptors (tens of KiB) for nothing, which across an idle
// Node's tenants is most of what a first sync leaves behind. A part opened
// after it reads its descriptor again (one BODYSTRUCTURE).
const partDescriptorIdleRelease = 10 * time.Minute

type synchronizedPart struct {
	descriptor       PartDescriptor
	transferEncoding string
}

func newLiveRuntime(s *session) (sessionRuntime, error) {
	if s == nil {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	return &liveRuntime{s: s}, nil
}

func (r *liveRuntime) Close() error {
	r.mu.Lock()
	imap := r.imapSession
	smtp := r.smtpSession
	parts := make([]*imapwire.Client, 0, len(r.partSessions))
	for client := range r.partSessions {
		parts = append(parts, client)
	}
	r.imapSession = nil
	r.smtpSession = nil
	r.partSessions = nil
	r.partBudgets = nil
	r.closed = true
	r.mu.Unlock()
	if imap != nil {
		_ = imap.Close()
	}
	if smtp != nil {
		_ = smtp.Close()
	}
	for _, part := range parts {
		_ = part.Close()
	}
	return nil
}
func (r *liveRuntime) unavailable(ctx context.Context) error {
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed {
		return NewError(TagClosed, RetryNever, 0, nil)
	}
	if err := ctx.Err(); err != nil {
		return NewError(TagUnavailable, RetryNever, 0, err)
	}
	return nil
}

func (r *liveRuntime) DiscoverMailboxes(ctx context.Context) (MailboxCatalog, error) {
	var lines []string
	err := r.imapRead(ctx, func(c *imapwire.Client) error {
		var err error
		lines, err = c.CommandQuotingLiterals(ctx, listCommand(c.Capabilities()))
		return err
	})
	if err != nil {
		return MailboxCatalog{}, err
	}
	result := mailboxCatalogFromList(lines)
	if r.s != nil && r.s.config.Provider == ProviderGeneric {
		result = applyGenericImportedRoles(result, r.s.config.Generic)
	}
	if err := result.Validate(); err != nil {
		return MailboxCatalog{}, err
	}
	return result, nil
}

// listCommand asks for special-use flags only when the authenticated server
// advertises both SPECIAL-USE and LIST-EXTENDED (RFC 6154 section 5.1). A
// server lacking either answers RETURN (SPECIAL-USE) with BAD, and Purelymail
// then hangs up, so the extended form is never sent on the chance it works.
func listCommand(capabilities imapwire.Capabilities) string {
	if capabilities.SpecialUse && capabilities.ListExtended {
		return `LIST "" "*" RETURN (SPECIAL-USE)`
	}
	return `LIST "" "*"`
}

// imapRead reopens one cached session after a transport loss. Provider
// restarts invalidate the socket retained by the long-lived session owner;
// read-only discovery can safely be replayed on a fresh authenticated
// connection, while mutating calls remain behind their operation-specific
// reconciliation boundary.
func (r *liveRuntime) imapRead(ctx context.Context, call func(*imapwire.Client) error) error {
	r.mu.Lock()
	cached := r.imapSession != nil
	r.mu.Unlock()
	err := r.imap(ctx, call)
	if err == nil || !cached {
		return err
	}
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) || providerErr.Tag != TagUnavailable || providerErr.Retry != RetrySafe {
		return err
	}
	return r.imap(ctx, call)
}

// Synchronize reads one page on the session's cached connection: SELECT, UID
// SEARCH and every message fetch share one login, so a page costs at most one
// LOGIN however many messages it carries. The session owner serializes every
// provider call, so no other command interleaves on that connection.
func (r *liveRuntime) Synchronize(ctx context.Context, request SyncRequest) (SyncPage, error) {
	var page SyncPage
	err := r.imap(ctx, func(c *imapwire.Client) error {
		connection := &syncPageConnection{r: r, mailbox: request.Mailbox.Provider.ID, cached: c, current: c}
		defer connection.release()
		var err error
		page, err = r.synchronizeOn(ctx, connection, request)
		if err != nil {
			// A failed page may leave unread bytes or a dead socket behind;
			// the next page starts from a fresh login.
			r.dropIMAP(c)
		}
		return err
	})
	if err != nil {
		return SyncPage{}, err
	}
	return page, nil
}

func (r *liveRuntime) synchronizeOn(ctx context.Context, connection *syncPageConnection, request SyncRequest) (SyncPage, error) {
	c := connection.cached
	plain := "SELECT " + imapwire.Quote(request.Mailbox.Provider.ID)
	condstore := c.Capabilities().Condstore && !r.condstoreSelectRefused()
	command := plain
	if condstore {
		// HIGHESTMODSEQ in the answer is what lets a steady-state sync read
		// only the messages whose flags or labels changed.
		command += " (CONDSTORE)"
	}
	lines, err := c.Command(ctx, command)
	var tagged *imapwire.TaggedFailure
	if err != nil && condstore && errors.As(err, &tagged) && tagged.Status == "BAD" {
		// A server that advertises CONDSTORE but refuses the SELECT
		// parameter is synced without modseqs from now on.
		r.refuseCondstoreSelect()
		lines, err = c.Command(ctx, plain)
	}
	if err != nil {
		return SyncPage{}, selectError(err)
	}
	selection := parseSelection(lines)
	if selection.uidValidity == 0 {
		return SyncPage{}, NewError(TagProtocol, RetryNever, 0, nil)
	}
	connection.validity = selection.uidValidity
	checkpoint := cursorCheckpoint{}
	if request.Cursor != "" {
		parsed, oldValidity, err := parseCursorCheckpoint(request.Cursor, r.s.config.Provider, request.Mailbox)
		if err != nil {
			return SyncPage{}, err
		}
		if oldValidity != selection.uidValidity {
			return SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: selection.uidValidity, EpochReset: true}, nil
		}
		checkpoint = parsed
	}
	if request.Mode == SyncBaseline {
		return r.synchronizeBaseline(ctx, connection, request, checkpoint, selection)
	}
	if request.Mode == SyncOlder {
		return r.synchronizeOlder(ctx, connection, request, selection)
	}
	return r.synchronizeSteady(ctx, connection, request, checkpoint, selection)
}

// synchronizeOlder reads one page below a device's floor (SyncOlder): the PageSize highest UIDs at or below it (with
// an OlderSearch, those matching it; with Since, the window-widening slice down to Since), the ones the caller doesn't
// hold fetched in full. A UID the caller holds counts toward the page and only moves the floor. The cursor is the
// request's: the steady state's checkpoint already covers every UID above the floor.
func (r *liveRuntime) synchronizeOlder(ctx context.Context, connection *syncPageConnection, request SyncRequest, selection mailboxSelection) (SyncPage, error) {
	if request.Since != nil {
		return r.synchronizeOlderSince(ctx, connection, request, selection)
	}
	var below []uint32
	var err error
	if request.OlderSearch != nil {
		below, err = olderViewUIDs(ctx, connection, request.Floor, *request.OlderSearch)
	} else {
		below, err = olderSpanUIDs(ctx, connection, request, selection)
	}
	if err != nil {
		return SyncPage{}, err
	}
	values, err := request.Membership(ctx)
	if err != nil {
		return SyncPage{}, err
	}
	known, err := knownUIDs(values)
	if err != nil {
		return SyncPage{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	held := make(map[uint32]struct{}, len(known))
	for _, uid := range known {
		held[uid] = struct{}{}
	}
	start := max(len(below)-int(request.PageSize), 0)
	var take []uint32
	for _, uid := range below[start:] {
		if _, ok := held[uid]; !ok {
			take = append(take, uid)
		}
	}
	var floor uint32
	if start > 0 {
		floor = below[start-1]
	}
	changes, err := r.fetchMessages(ctx, connection, request.Mailbox, take)
	if err != nil {
		return SyncPage{}, err
	}
	// Remaining counts the span's UIDs below the page: all of them once the span reached UID 1, else at least one.
	return SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: selection.uidValidity, Changes: changes,
		NextCursor: request.Cursor, Remaining: uint32(start), Floor: floor}, nil
}

// sinceOutlierGap is the maximum number of older (unmatched) messages allowed between two SINCE-matched UIDs
// before treating lower UIDs as misdated outliers (e.g., an old imported message with a broken future date).
const sinceOutlierGap = 500

// minQuietFolderBaseline is the minimum number of newest messages kept on first sync of a quiet folder that has
// no mail within the configured time window, so folders like Sent or Archive don't appear misleadingly empty.
const minQuietFolderBaseline = 20

// pickSinceCutoff returns the lowest non-outlier UID from matchedSorted relative to allSorted (both ascending):
// walks downward from the newest match and stops if more than sinceOutlierGap unmatched messages lie between
// consecutive matched UIDs.
func pickSinceCutoff(matchedSorted, allSorted []uint32) uint32 {
	if len(matchedSorted) == 0 || len(allSorted) == 0 {
		return 0
	}
	// Collect positions of matched UIDs that exist in allSorted (in ascending order).
	type pos struct {
		uid uint32
		idx int
	}
	positions := make([]pos, 0, len(matchedSorted))
	j := 0
	for _, uid := range matchedSorted {
		for j < len(allSorted) && allSorted[j] < uid {
			j++
		}
		if j < len(allSorted) && allSorted[j] == uid {
			positions = append(positions, pos{uid: uid, idx: j})
		}
	}
	if len(positions) == 0 {
		return 0
	}
	cutoff := positions[len(positions)-1].uid
	for i := len(positions) - 1; i > 0; i-- {
		unmatchedBetween := positions[i].idx - positions[i-1].idx - 1
		if unmatchedBetween > sinceOutlierGap {
			break
		}
		cutoff = positions[i-1].uid
	}
	return cutoff
}

// imapSearchDate formats t as an RFC 3501 IMAP date-text (dd-Mon-yyyy in UTC, English month names).
func imapSearchDate(t time.Time) string {
	return t.UTC().Format("02-Jan-2006")
}

// synchronizeOlderSince backfills one page of UIDs at or below request.Floor that lie at or above the lowest
// non-outlier UID matching UID SEARCH SINCE request.Since. Keeps the mailbox's floor gap-free; sets HasMore
// while more pages remain above the cutoff floor, and sets Floor to 0 if no older UIDs exist below the cutoff.
func (r *liveRuntime) synchronizeOlderSince(ctx context.Context, connection *syncPageConnection, request SyncRequest, selection mailboxSelection) (SyncPage, error) {
	sinceCriteria := "UID 1:" + strconv.FormatUint(uint64(request.Floor), 10) + " SINCE " + imapSearchDate(*request.Since)
	matched, err := connection.cached.UIDSearch(ctx, sinceCriteria)
	if err != nil {
		return SyncPage{}, imapError(err)
	}
	if !distinctUIDs(matched) {
		return SyncPage{}, NewError(TagProtocol, RetryNever, 0, nil)
	}
	var inRange []uint32
	for _, uid := range matched {
		if uid > 0 && uid <= request.Floor {
			inRange = append(inRange, uid)
		}
	}
	if len(inRange) == 0 {
		// Nothing at or below floor is on or after Since: floor stays put, nothing more to backfill.
		return SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: selection.uidValidity,
			NextCursor: request.Cursor, Floor: request.Floor, HasMore: false}, nil
	}
	slices.Sort(inRange)
	// Walk downward from the newest match and skip low-UID outliers separated by more than sinceOutlierGap
	// unmatched older messages (e.g., an old imported message with a corrupted future INTERNALDATE).
	minSinceUID := inRange[len(inRange)-1]
	for i := len(inRange) - 1; i > 0; i-- {
		high, low := inRange[i], inRange[i-1]
		if high-low > sinceOutlierGap+1 {
			gapUIDs, gapErr := connection.cached.UIDSearch(ctx, "UID "+strconv.FormatUint(uint64(low+1), 10)+":"+strconv.FormatUint(uint64(high-1), 10))
			if gapErr != nil {
				return SyncPage{}, imapError(gapErr)
			}
			if !distinctUIDs(gapUIDs) {
				return SyncPage{}, NewError(TagProtocol, RetryNever, 0, nil)
			}
			gapCount := 0
			for _, u := range gapUIDs {
				if u > low && u < high {
					gapCount++
				}
			}
			if gapCount > sinceOutlierGap {
				break
			}
		}
		minSinceUID = low
	}
	// Fetch every existing UID in [minSinceUID, request.Floor] so the floor invariant stays gap-free.
	spanCriteria := "UID " + strconv.FormatUint(uint64(minSinceUID), 10) + ":" + strconv.FormatUint(uint64(request.Floor), 10)
	below, err := connection.cached.UIDSearch(ctx, spanCriteria)
	if err != nil {
		return SyncPage{}, imapError(err)
	}
	if !distinctUIDs(below) {
		return SyncPage{}, NewError(TagProtocol, RetryNever, 0, nil)
	}
	var filtered []uint32
	for _, uid := range below {
		if uid >= minSinceUID && uid <= request.Floor {
			filtered = append(filtered, uid)
		}
	}
	slices.Sort(filtered)
	values, err := request.Membership(ctx)
	if err != nil {
		return SyncPage{}, err
	}
	known, err := knownUIDs(values)
	if err != nil {
		return SyncPage{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	held := make(map[uint32]struct{}, len(known))
	for _, uid := range known {
		held[uid] = struct{}{}
	}
	start := max(len(filtered)-int(request.PageSize), 0)
	var take []uint32
	for _, uid := range filtered[start:] {
		if _, ok := held[uid]; !ok {
			take = append(take, uid)
		}
	}
	changes, err := r.fetchMessages(ctx, connection, request.Mailbox, take)
	if err != nil {
		return SyncPage{}, err
	}
	if start > 0 {
		return SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: selection.uidValidity, Changes: changes,
			NextCursor: request.Cursor, Remaining: uint32(start), Floor: filtered[start-1], HasMore: true}, nil
	}
	// Reached minSinceUID: determine if any older UID exists below it so we know whether the mailbox is now whole.
	var nextFloor uint32
	if minSinceUID > 1 {
		older, err := connection.cached.UIDSearch(ctx, "UID 1:"+strconv.FormatUint(uint64(minSinceUID-1), 10))
		if err != nil {
			return SyncPage{}, imapError(err)
		}
		if !distinctUIDs(older) {
			return SyncPage{}, NewError(TagProtocol, RetryNever, 0, nil)
		}
		for _, uid := range older {
			if uid < minSinceUID && uid > nextFloor {
				nextFloor = uid
			}
		}
	}
	return SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: selection.uidValidity, Changes: changes,
		NextCursor: request.Cursor, Remaining: 0, Floor: nextFloor, HasMore: false}, nil
}

// olderSearchRootsPerSearch is how many roots one UID SEARCH of a muted view names (three HEADER keys each, ORed).
const olderSearchRootsPerSearch = 16

// olderViewUIDs are the UIDs at or below floor that match search, ascending: one UID SEARCH from UID 1 (a view's mail
// is sparse, so no span is guessed), or one per olderSearchRootsPerSearch roots, their answers joined.
func olderViewUIDs(ctx context.Context, connection *syncPageConnection, floor uint32, search OlderSearch) ([]uint32, error) {
	found := map[uint32]struct{}{}
	for _, criteria := range olderViewSearches(floor, search) {
		answer, err := connection.cached.UIDSearch(ctx, criteria)
		if err != nil {
			return nil, imapError(err)
		}
		if !distinctUIDs(answer) {
			return nil, NewError(TagProtocol, RetryNever, 0, nil)
		}
		for _, uid := range answer {
			if uid <= floor {
				found[uid] = struct{}{}
			}
		}
	}
	uids := make([]uint32, 0, len(found))
	for uid := range found {
		uids = append(uids, uid)
	}
	slices.Sort(uids)
	return uids, nil
}

// olderViewSearches are the UID SEARCH criteria of search below floor: none when it names roots and none of them can
// be searched.
func olderViewSearches(floor uint32, search OlderSearch) []string {
	base := "UID 1:" + strconv.FormatUint(uint64(floor), 10)
	if search.Flagged {
		base += " FLAGGED"
	}
	if search.Unseen {
		base += " UNSEEN"
	}
	if len(search.HeaderRoots) == 0 {
		return []string{base}
	}
	var roots []string
	for _, root := range search.HeaderRoots {
		if searchableRoot(root) {
			roots = append(roots, root)
		}
	}
	var searches []string
	for start := 0; start < len(roots); start += olderSearchRootsPerSearch {
		var terms []string
		for _, root := range roots[start:min(start+olderSearchRootsPerSearch, len(roots))] {
			for _, field := range []string{"Message-ID", "In-Reply-To", "References"} {
				terms = append(terms, "HEADER "+field+` "`+root+`"`)
			}
		}
		// OR takes two keys: a OR b OR c… nests to the right.
		criteria := terms[len(terms)-1]
		for index := len(terms) - 2; index >= 0; index-- {
			criteria = "OR " + terms[index] + " " + criteria
		}
		searches = append(searches, base+" "+criteria)
	}
	return searches
}

// searchableRoot reports whether root can be named in an IMAP quoted string as it is: printable ASCII without a quote
// or a backslash, and not blank.
func searchableRoot(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	for index := 0; index < len(root); index++ {
		if c := root[index]; c < 0x20 || c > 0x7e || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

// olderSpanUIDs are the UIDs of a span below the request's floor, ascending: the page is the highest PageSize UIDs at
// or below the floor, and the UID below them is the next floor, so a span below the floor that holds more than a page
// names both, and a big mailbox's page doesn't answer every UID from 1. The span starts at twice a page at the
// mailbox's density (EXISTS over UIDNEXT) and widens fourfold while it holds no more than a page and doesn't reach UID
// 1 (an expunged or moved-out stretch).
func olderSpanUIDs(ctx context.Context, connection *syncPageConnection, request SyncRequest, selection mailboxSelection) ([]uint32, error) {
	span := olderSearchSpan(request.PageSize, selection)
	var below []uint32
	for {
		low := uint32(1)
		if span < request.Floor {
			low = request.Floor - span + 1
		}
		// "n:m" may name the highest UID when every UID is above m, so the answer is filtered.
		answer, err := connection.cached.UIDSearch(ctx, "UID "+strconv.FormatUint(uint64(low), 10)+":"+strconv.FormatUint(uint64(request.Floor), 10))
		if err != nil {
			return nil, imapError(err)
		}
		if !distinctUIDs(answer) {
			return nil, NewError(TagProtocol, RetryNever, 0, nil)
		}
		below = below[:0]
		for _, uid := range canonicalUIDs(answer) {
			if uid >= low && uid <= request.Floor {
				below = append(below, uid)
			}
		}
		if low == 1 || len(below) > int(request.PageSize) {
			break
		}
		span = uint32(min(uint64(span)*4, uint64(request.Floor)))
	}
	return below, nil
}

// olderSearchSpan is the first UID span an older page searches below the floor: twice a page and the UID below it at
// the mailbox's density (EXISTS messages over UIDNEXT UIDs), so a dense mailbox takes one search and a sparse one
// (mail moved out) seldom more than two.
func olderSearchSpan(pageSize uint16, selection mailboxSelection) uint32 {
	want := 2 * (uint64(pageSize) + 1)
	if selection.existsKnown && selection.exists > 0 && selection.uidNext > selection.exists {
		want = want * uint64(selection.uidNext) / uint64(selection.exists)
	}
	return uint32(min(want, math.MaxUint32))
}

// synchronizeBaseline reads one page of a first sync in ascending UID order.
// Its first page records the mailbox's HIGHESTMODSEQ, so the steady state
// that follows reads only the flag and label changes made since the first
// sync began, however long it took.
func (r *liveRuntime) synchronizeBaseline(ctx context.Context, connection *syncPageConnection, request SyncRequest, checkpoint cursorCheckpoint, selection mailboxSelection) (SyncPage, error) {
	// UIDSearch reads a SEARCH line of any length up to its UID bound: a big
	// mailbox's membership is one line far past the 64 KiB line limit.
	uids, err := connection.cached.UIDSearch(ctx, "ALL")
	if err != nil {
		return SyncPage{}, imapError(err)
	}
	if !distinctUIDs(uids) {
		return SyncPage{}, NewError(TagProtocol, RetryNever, 0, nil)
	}
	var floor uint32
	if request.Cursor == "" && request.Since != nil {
		sorted := canonicalUIDs(uids)
		if len(sorted) > 0 {
			matched, err := connection.cached.UIDSearch(ctx, "SINCE "+imapSearchDate(*request.Since))
			if err != nil {
				return SyncPage{}, imapError(err)
			}
			if !distinctUIDs(matched) {
				return SyncPage{}, NewError(TagProtocol, RetryNever, 0, nil)
			}
			matchedSorted := canonicalUIDs(matched)
			minSince := pickSinceCutoff(matchedSorted, sorted)
			if minSince == 0 {
				// Quiet folder: no message is on or after Since. Keep up to minQuietFolderBaseline newest
				// messages so folders like Sent or Archive don't appear empty until the user scrolls.
				keep := minQuietFolderBaseline
				if request.Newest > 0 && int(request.Newest) < keep {
					keep = int(request.Newest)
				}
				if len(sorted) > keep {
					floor = sorted[len(sorted)-keep-1]
					checkpoint.LastUID = floor
				}
			} else {
				for _, uid := range sorted {
					if uid < minSince {
						floor = uid
					} else {
						break
					}
				}
				checkpoint.LastUID = floor
			}
		}
	} else if request.Cursor == "" && request.Newest > 0 {
		// A device's first sync reads only the newest messages; the rest wait below the floor for a
		// historical sync (SyncRequest.Newest).
		sorted := canonicalUIDs(uids)
		if len(sorted) > int(request.Newest) {
			floor = sorted[len(sorted)-int(request.Newest)-1]
			checkpoint.LastUID = floor
		}
	}
	plan := planBaseline(checkpoint, uids, request.PageSize)
	if request.Cursor == "" {
		// A message this first sync reads and the server then expunges has a later modseq: the membership is
		// known through this one too.
		plan.Next.ModSeq, plan.Next.MemberModSeq = selection.highestModSeq, selection.highestModSeq
	}
	if !plan.HasMore {
		plan.Next.VerifiedAt = r.clockNow().Unix()
	}
	take := make([]uint32, 0, len(plan.Changes))
	for _, change := range plan.Changes {
		take = append(take, change.UID)
	}
	changes, err := r.fetchMessages(ctx, connection, request.Mailbox, take)
	if err != nil {
		return SyncPage{}, err
	}
	next, err := newCursorWithCheckpoint(r.s.config.Provider, request.Mailbox, selection.uidValidity, plan.Next)
	if err != nil {
		return SyncPage{}, err
	}
	return SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: selection.uidValidity, Changes: changes, NextCursor: next, HasMore: plan.HasMore, Remaining: uint32(plan.Remaining), Floor: floor}, nil
}

// fetchMessages reads the messages uids name in full, in that order: their
// metadata and headers in one batched FETCH and their display bodies in one
// FETCH per body layout, each message alone where the batch left it out.
// A message expunged since it was listed is left out; one whose own data
// cannot be kept is a ChangeSkipped.
func (r *liveRuntime) fetchMessages(ctx context.Context, connection *syncPageConnection, mailbox MailboxRef, uids []uint32) ([]ProviderMessageChange, error) {
	connection.prefetch = r.prefetchSyncPage(ctx, connection, uids)
	changes := make([]ProviderMessageChange, 0, len(uids))
	for _, uid := range uids {
		ref := ProviderMessageRef{Mailbox: mailbox, RawID: imapwire.CanonicalUID(uid)}
		message, err := r.fetchNormalizedMessage(ctx, connection, ref)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				// Expunged after UID SEARCH listed it: nothing to keep, and
				// the next membership check records the removal.
				continue
			}
			tag, skip := perMessageFailure(err)
			if !skip {
				return nil, err
			}
			changes = append(changes, ProviderMessageChange{Kind: ChangeSkipped, Ref: ref, SkipTag: tag})
			continue
		}
		r.rememberPartDescriptors(ref, message)
		changes = append(changes, ProviderMessageChange{Kind: ChangeUpsert, Ref: ref, Message: &message})
	}
	return changes, nil
}

// syncPageConnection is the one selected connection a sync page fetches on.
// Skipping an oversized body literal leaves its bytes unread, so that
// connection is discarded and the rest of the page continues on one fresh,
// reselected connection (checked against the page's UIDVALIDITY).
type syncPageConnection struct {
	r        *liveRuntime
	mailbox  string
	validity uint32
	cached   *imapwire.Client
	current  *imapwire.Client
	owned    []*imapwire.Client
	// prefetch holds the page's batched FETCH answers; nil fetches every
	// message on its own.
	prefetch *syncPagePrefetch
}

func (p *syncPageConnection) client(ctx context.Context) (*imapwire.Client, error) {
	if p.current != nil {
		return p.current, nil
	}
	credential, err := p.r.credential(ctx)
	if err != nil {
		return nil, err
	}
	c, err := p.r.openIMAP(ctx, credential)
	if err != nil {
		return nil, err
	}
	if !p.r.registerPartSession(c) {
		_ = c.Close()
		return nil, NewError(TagClosed, RetryNever, 0, nil)
	}
	p.owned = append(p.owned, c)
	lines, err := c.Command(ctx, "SELECT "+imapwire.Quote(p.mailbox))
	if err != nil {
		return nil, selectError(err)
	}
	if parseUIDValidity(lines) != p.validity {
		// The mailbox's UID namespace changed mid-page; the retried page
		// observes the new epoch.
		return nil, NewError(TagUnavailable, RetrySafe, 0, nil)
	}
	p.current = c
	return c, nil
}

// discard drops a connection whose stream position is no longer known.
func (p *syncPageConnection) discard(c *imapwire.Client) {
	if c == nil || c != p.current {
		return
	}
	p.current = nil
	if c == p.cached {
		p.r.dropIMAP(c)
		return
	}
	_ = c.Close()
}

func (p *syncPageConnection) release() {
	for _, c := range p.owned {
		p.r.releasePartSession(c)
	}
	p.owned = nil
}

func knownUIDs(values []string) ([]uint32, error) {
	if len(values) == 0 {
		return nil, nil
	}
	if !validKnownRawIDs(values) {
		return nil, ErrInvalid
	}
	result := make([]uint32, len(values))
	for index, value := range values {
		parsed, err := strconv.ParseUint(value, 10, 32)
		if err != nil {
			return nil, err
		}
		result[index] = uint32(parsed)
	}
	return result, nil
}

// fetchNormalizedMessage fetches one message on the page's selected
// connection. It deliberately requests BODYSTRUCTURE, headers, and selected
// display-body leaves separately. RFC822 would transfer every attachment during
// sync and violate the lazy FetchPart boundary.
//
// One message past a per-message bound (MIME depth, part or attachment count,
// BODYSTRUCTURE or header size, address or reference count) must not stop its
// mailbox: a real mailbox always holds some odd message, and a durable
// resource_limit block would hold the whole baseline. Such a message is
// fetched again as a minimal message, on a fresh connection because the first
// may have stopped mid-response: its identity, flags, labels and dates, the
// few header fields that fit, and a body marked omitted_oversized. A message
// whose minimal metadata itself cannot be read is skipped by the caller.
func (r *liveRuntime) fetchNormalizedMessage(ctx context.Context, connection *syncPageConnection, ref ProviderMessageRef) (NormalizedMessage, error) {
	message, err := r.fetchSyncMessage(ctx, connection, ref, false)
	if _, perMessage := perMessageFailure(err); !perMessage {
		return message, err
	}
	connection.discard(connection.current)
	message, err = r.fetchSyncMessage(ctx, connection, ref, true)
	if _, perMessage := perMessageFailure(err); perMessage {
		connection.discard(connection.current)
	}
	return message, err
}

// perMessageFailure reports whether err belongs to one message's own data (a
// bound it is past, or content the parser cannot read) rather than to the
// connection, the account or the server. Such a message is kept minimal or,
// failing that, skipped; it never stops the mailbox. Transport, credential
// and TLS failures are not per-message and keep their own retry policy.
func perMessageFailure(err error) (ErrorTag, bool) {
	var providerErr *ProviderError
	var stage mailboxStageError
	if err == nil || errors.As(err, &stage) || !errors.As(err, &providerErr) {
		return "", false
	}
	switch providerErr.Tag {
	case TagResourceLimit, TagProtocol:
		return providerErr.Tag, true
	}
	return "", false
}

// mailboxStageError marks a failure to connect to or select the mailbox
// while fetching one message: it says nothing about that message.
type mailboxStageError struct{ err error }

func (e mailboxStageError) Error() string { return e.err.Error() }
func (e mailboxStageError) Unwrap() error { return e.err }

// minimalSyncHeaderFields are the header fields a minimal message keeps. The
// reply headers give it its conversation key's root (conversation-key-v1,
// convkey-3), so a minimal reply joins its thread; the bound below holds them
// with the rest.
const minimalSyncHeaderFields = "DATE FROM SUBJECT MESSAGE-ID IN-REPLY-TO REFERENCES"

// maxMinimalSyncHeaderBytes bounds the header fields of a minimal message.
const maxMinimalSyncHeaderBytes = 64 << 10

func (r *liveRuntime) fetchSyncMessage(ctx context.Context, connection *syncPageConnection, ref ProviderMessageRef, minimal bool) (NormalizedMessage, error) {
	var envelope syncEnvelope
	prefetched := false
	if !minimal {
		envelope, prefetched = connection.prefetch.takeEnvelope(ref.RawID)
	}
	var c *imapwire.Client
	if !prefetched {
		var err error
		c, err = connection.client(ctx)
		if err != nil {
			return NormalizedMessage{}, mailboxStageError{err}
		}
		gmail := r.s.config.Provider == ProviderGmail && c.Capabilities().XGMExt1
		command, parse := syncMetadataCommand(ref.RawID, gmail), parseSyncEnvelope
		if minimal {
			command, parse = syncMinimalMetadataCommand(ref.RawID, gmail), parseSyncMinimalEnvelope
		}
		metadataLines, err := c.Command(ctx, command)
		if err != nil {
			return NormalizedMessage{}, imapError(err)
		}
		envelope, err = parse(metadataLines, r.s.config.Provider, ref.RawID)
		if err != nil {
			if errors.Is(err, errSyncMessageMissing) {
				return NormalizedMessage{}, NewError(TagNotFound, RetryNever, 0, nil)
			}
			if errors.Is(err, errSyncMIMEResource) {
				return NormalizedMessage{}, NewError(TagResourceLimit, RetryNever, 0, err)
			}
			return NormalizedMessage{}, NewError(TagProtocol, RetryNever, 0, nil)
		}
	}
	envelope.providerStableID, envelope.providerThreadID = syncMessageIdentities(envelope, ref.Mailbox, ref.RawID)
	var message NormalizedMessage
	var err error
	if minimal {
		message, err = fetchMinimalSyncHeader(ctx, connection, c, ref.RawID)
	} else {
		header, ok := connection.prefetch.takeHeader(ref.RawID)
		if !ok {
			if c == nil {
				if c, err = connection.client(ctx); err != nil {
					return NormalizedMessage{}, mailboxStageError{err}
				}
			}
			header, err = syncFetchLiteral(c, ctx, "UID FETCH "+ref.RawID+" (BODY.PEEK[HEADER])", int64(maxMIMEHeaderBytes))
			if err != nil {
				if errors.Is(err, imapwire.ErrResourceLimit) {
					connection.discard(c)
				}
				return NormalizedMessage{}, imapError(err)
			}
		}
		message, err = normalizeMIMEHeaders(bytes.NewReader(header))
		if err == nil {
			message.RawHeader = string(header)
		}
	}
	if err != nil {
		return NormalizedMessage{}, err
	}
	message.ReceivedAt = envelope.receivedAt
	message.Flags = envelope.flags
	message.Labels = envelope.labels
	message.ProviderStableID = envelope.providerStableID
	message.ProviderThreadID = envelope.providerThreadID
	message.Parts = envelope.parts
	message.CalendarParts = envelope.calendarParts
	message.partDescriptors = envelope.descriptors
	message.partTransferEncodings = envelope.transferEncodings
	if message.SentAt != nil {
		value := message.SentAt.UTC().Truncate(time.Second)
		message.SentAt = &value
	}
	if minimal {
		message.TextBody = BodyValue{State: BodyOmittedOversized}
		message.HTMLBody = BodyValue{State: BodyAbsent}
		return message, nil
	}
	if err := r.fetchDisplayBodies(ctx, connection, ref.RawID, envelope.displayLeaves, &message); err != nil {
		return NormalizedMessage{}, err
	}
	return message, nil
}

// fetchMinimalSyncHeader keeps the few header fields of a minimal message
// that fit their bound. Fields past a bound, or a header that cannot be
// parsed, are left empty rather than failing the message; a refused literal
// leaves unread bytes, so its connection is discarded.
func fetchMinimalSyncHeader(ctx context.Context, connection *syncPageConnection, c *imapwire.Client, rawID string) (NormalizedMessage, error) {
	empty := NormalizedMessage{TextBody: BodyValue{State: BodyAbsent}, HTMLBody: BodyValue{State: BodyAbsent}}
	header, err := syncFetchLiteral(c, ctx, "UID FETCH "+rawID+" (BODY.PEEK[HEADER.FIELDS ("+minimalSyncHeaderFields+")])", maxMinimalSyncHeaderBytes)
	if err != nil {
		if errors.Is(err, imapwire.ErrResourceLimit) {
			connection.discard(c)
			return empty, nil
		}
		return NormalizedMessage{}, imapError(err)
	}
	message, err := normalizeMIMEHeaders(bytes.NewReader(header))
	if err != nil {
		return empty, nil
	}
	return message, nil
}

// syncMessageIdentities returns a synced message's provider stable ID and
// thread ID: Gmail's X-GM-MSGID and X-GM-THRID from the envelope, or, for a
// provider without vendor IDs, one hash of the mailbox and UID for both, so
// every such message has its own provider thread ID. The thread a message
// joins is the store's rule (core/policy/threading, threading-v1); the
// device sync keeps only Gmail's X-GM-THRID (engine/device/sync.go).
func syncMessageIdentities(envelope syncEnvelope, mailbox MailboxRef, rawID string) (stable, thread string) {
	if envelope.providerStableID != "" {
		return envelope.providerStableID, envelope.providerThreadID
	}
	// IMAP providers do not expose a vendor-wide message identifier. The
	// UID is stable only within its mailbox and UIDVALIDITY/epoch, so hash
	// all three coordinates into the account-local projection identity.
	identity := genericProviderMessageIdentity(mailbox, rawID)
	return identity, identity
}

func genericProviderMessageIdentity(mailbox MailboxRef, rawID string) string {
	value := "plainpost.generic.imap.message.v1\x00" + hex.EncodeToString(mailbox.Logical[:]) + "\x00" + mailbox.Provider.ID + "\x00" + strconv.FormatUint(mailbox.Provider.Epoch, 10) + "\x00" + rawID
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func syncMetadataCommand(rawID string, gmailExtensionsNegotiated bool) string {
	fields := "UID FLAGS INTERNALDATE BODYSTRUCTURE"
	if gmailExtensionsNegotiated {
		fields += " X-GM-MSGID X-GM-THRID X-GM-LABELS"
	}
	return "UID FETCH " + rawID + " (" + fields + ")"
}

// syncMinimalMetadataCommand is syncMetadataCommand without BODYSTRUCTURE: the
// identity and metadata kept for a message whose structure is past a bound.
func syncMinimalMetadataCommand(rawID string, gmailExtensionsNegotiated bool) string {
	fields := "UID FLAGS INTERNALDATE"
	if gmailExtensionsNegotiated {
		fields += " X-GM-MSGID X-GM-THRID X-GM-LABELS"
	}
	return "UID FETCH " + rawID + " (" + fields + ")"
}

func syncFetchLiteral(client *imapwire.Client, ctx context.Context, command string, maximum int64) ([]byte, error) {
	stream, size, err := client.FetchLiteral(ctx, command, maximum)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	if size > uint64(maximum) {
		return nil, imapwire.ErrResourceLimit
	}
	value, err := io.ReadAll(stream)
	if err != nil {
		return nil, err
	}
	return value, nil
}

func (r *liveRuntime) fetchDisplayBodies(ctx context.Context, connection *syncPageConnection, rawID string, leaves []syncMIMELeaf, message *NormalizedMessage) error {
	for _, leaf := range leaves {
		if !leaf.fetchedForDisplay() {
			continue
		}
		payload, prefetched := connection.prefetch.takeBody(rawID, leaf.descriptor.Path)
		if !prefetched {
			client, err := connection.client(ctx)
			if err != nil {
				return err
			}
			payload, err = syncFetchLiteral(client, ctx, "UID FETCH "+rawID+" (BODY.PEEK["+leaf.descriptor.Path+"])", syncDisplayLiteralBytes)
			if err != nil {
				if errors.Is(err, imapwire.ErrResourceLimit) {
					// The oversized literal was never read; the next command
					// needs a connection whose stream position is known.
					connection.discard(client)
					mergeFetchedBody(message, leaf.descriptor.MIMEType, BodyValue{State: BodyOmittedOversized})
					continue
				}
				return imapError(err)
			}
		}
		decoded, err := NormalizeMIMEMessage(bytes.NewReader(syncMIMELeafSource(leaf, payload)))
		if err != nil {
			if errors.Is(err, ErrProtocol) {
				mergeFetchedBody(message, leaf.descriptor.MIMEType, BodyValue{State: BodyMalformed})
				continue
			}
			if errors.Is(err, ErrResourceLimit) {
				// The leaf was read whole, so only this body is dropped; the
				// message keeps its header and attachments.
				mergeFetchedBody(message, leaf.descriptor.MIMEType, BodyValue{State: BodyOmittedOversized})
				continue
			}
			return err
		}
		if leaf.descriptor.MIMEType == "text/plain" {
			mergeFetchedBody(message, leaf.descriptor.MIMEType, decoded.TextBody)
		} else {
			mergeFetchedBody(message, leaf.descriptor.MIMEType, decoded.HTMLBody)
		}
	}
	return nil
}

func mergeFetchedBody(message *NormalizedMessage, mediaType string, body BodyValue) {
	if mediaType == "text/plain" {
		message.TextBody = mergedBody(message.TextBody, body, mediaType)
		return
	}
	message.HTMLBody = mergedBody(message.HTMLBody, body, mediaType)
}

func syncMIMELeafSource(leaf syncMIMELeaf, payload []byte) []byte {
	parameters := make(map[string]string, len(leaf.parameters))
	for key, value := range leaf.parameters {
		parameters[key] = value
	}
	mediaType := mime.FormatMediaType(leaf.descriptor.MIMEType, parameters)
	if mediaType == "" {
		mediaType = leaf.descriptor.MIMEType
	}
	var result bytes.Buffer
	result.WriteString("Content-Type: ")
	result.WriteString(mediaType)
	result.WriteString("\r\nContent-Transfer-Encoding: ")
	result.WriteString(leaf.transferEncoding)
	result.WriteString("\r\n\r\n")
	result.Write(payload)
	return result.Bytes()
}

func syncStartUID(request SyncRequest, kind ProviderKind) uint32 {
	if request.Mode == SyncBaseline {
		return 1
	}
	_, last, err := ParseCursor(request.Cursor, kind, request.Mailbox)
	if err != nil || last == ^uint32(0) {
		return 1
	}
	return last + 1
}

// distinctUIDs reports whether a SEARCH answer names each UID once.
func distinctUIDs(uids []uint32) bool {
	sorted := append([]uint32(nil), uids...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	for index := 1; index < len(sorted); index++ {
		if sorted[index] == sorted[index-1] {
			return false
		}
	}
	return true
}

func (r *liveRuntime) FetchPart(ctx context.Context, request PartRequest) (FetchedPart, error) {
	if err := r.unavailable(ctx); err != nil {
		return nil, err
	}
	part, ok := r.partDescriptor(request.Ref, request.Path)
	descriptor := part.descriptor
	if r.s.config.PartsOnSyncConnection {
		return r.fetchPartOnSyncConnection(ctx, request, part, ok)
	}
	credential, err := r.credential(ctx)
	if err != nil {
		return nil, err
	}
	c, err := r.openIMAP(ctx, credential)
	if err != nil {
		return nil, err
	}
	if _, err := c.Command(ctx, "SELECT "+imapwire.Quote(request.Ref.Mailbox.Provider.ID)); err != nil {
		_ = c.Close()
		return nil, selectError(err)
	}
	if !ok {
		part, ok, err = r.fetchPartDescriptor(ctx, c, request)
		if err != nil {
			_ = c.Close()
			return nil, imapError(err)
		}
		if !ok {
			_ = c.Close()
			return nil, NewError(TagNotFound, RetryNever, 0, nil)
		}
		descriptor = part.descriptor
	}
	// The IMAP literal is transfer-encoded wire input. Keep it independently
	// bounded (partWireMaximum), but apply the frozen 50 MiB per-part limit after
	// strict MIME transfer decoding below.
	stream, _, err := c.FetchLiteral(ctx, "UID FETCH "+request.Ref.RawID+" (BODY.PEEK["+request.Path+"])", partWireMaximum(part))
	if err != nil {
		_ = c.Close()
		return nil, imapError(err)
	}
	maximum := uint64(maxPartBytes)
	if request.ExpectedSize != nil {
		if *request.ExpectedSize > maximum {
			_ = stream.Close()
			return nil, NewError(TagResourceLimit, RetryNever, 0, nil)
		}
	}
	if !r.registerPartSession(c) {
		_ = stream.Close()
		return nil, NewError(TagClosed, RetryNever, 0, nil)
	}
	owned := newReleaseOnceReader(stream, func() { r.releasePartSession(c) })
	var budget *lazyMIMEBudget
	if isAttachmentDescriptor(descriptor) {
		budget = r.partBudget(request.Ref)
	}
	return newDecodedFetchedPartWithBudget(owned, descriptor, maximum, request.ExpectedSize, part.transferEncoding, budget), nil
}

// fetchPartOnSyncConnection is FetchPart on the session's own IMAP connection (SessionConfig.PartsOnSyncConnection):
// the mailbox is selected again only when the connection has another one selected, the part's literal is read
// whole while the connection is held, and the returned part decodes it from memory under the same limits as a
// streamed one. Reading it whole is what lets the next command use the connection; the device engine reads every
// attachment whole anyway, as Swift's sync downloads each message whole.
func (r *liveRuntime) fetchPartOnSyncConnection(ctx context.Context, request PartRequest, part synchronizedPart, known bool) (FetchedPart, error) {
	maximum := uint64(maxPartBytes)
	if request.ExpectedSize != nil && *request.ExpectedSize > maximum {
		return nil, NewError(TagResourceLimit, RetryNever, 0, nil)
	}
	var wire []byte
	err := r.imap(ctx, func(c *imapwire.Client) error {
		mailbox := imapwire.Quote(request.Ref.Mailbox.Provider.ID)
		if selected := c.Selected(); selected != mailbox && !strings.HasPrefix(selected, mailbox+" ") {
			if _, err := c.Command(ctx, "SELECT "+mailbox); err != nil {
				return selectError(err)
			}
		}
		if !known {
			found, ok, err := r.fetchPartDescriptor(ctx, c, request)
			if err != nil {
				return err
			}
			if !ok {
				return NewError(TagNotFound, RetryNever, 0, nil)
			}
			part = found
		}
		stream, size, err := c.FetchLiteral(ctx, "UID FETCH "+request.Ref.RawID+" (BODY.PEEK["+request.Path+"])", partWireMaximum(part))
		if err != nil {
			return err
		}
		// One allocation of the announced size, which partWireMaximum bounds (PRV-6), instead of ReadAll's doubling.
		wire = make([]byte, size)
		_, err = io.ReadFull(stream, wire)
		if err == nil {
			// The literal's end: the rest of the response up to the tagged completion.
			var tail [1]byte
			if extra, endErr := stream.Read(tail[:]); extra != 0 || !errors.Is(endErr, io.EOF) {
				err = endErr
				if err == nil {
					err = NewError(TagProtocol, RetryNever, 0, nil)
				}
			}
		}
		if closeErr := stream.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			// The literal stopped part way: the socket is out of step with the server.
			r.dropIMAP(c)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	var budget *lazyMIMEBudget
	if isAttachmentDescriptor(part.descriptor) {
		budget = r.partBudget(request.Ref)
	}
	return newDecodedFetchedPartWithBudget(io.NopCloser(bytes.NewReader(wire)), part.descriptor, maximum, request.ExpectedSize, part.transferEncoding, budget), nil
}

// partWireMaximum bounds one part's IMAP literal, the transfer-encoded bytes (PRV-6): what a 50 MiB decoded part
// can take in its transfer encoding (base64 with CRLF every 76 characters, quoted-printable's =XX for every byte, the
// identity encodings as they are), and no more than twice the BODYSTRUCTURE size plus 64 KiB when the server gave one,
// slack for a server whose octet count is off. An unknown encoding fails to decode anyway; it gets the decoded bound.
func partWireMaximum(part synchronizedPart) int64 {
	const slack = 64 << 10
	var limit int64
	switch normalizedTransferEncoding(part.transferEncoding) {
	case "base64":
		encoded := int64(maxPartBytes+2) / 3 * 4
		limit = encoded + encoded/76*2 + slack
	case "quoted-printable":
		encoded := int64(maxPartBytes) * 3
		limit = encoded + encoded/75*3 + slack
	default:
		limit = maxPartBytes + slack
	}
	if declared := part.descriptor.DeclaredSize; declared > 0 && declared < uint64(limit) {
		if scaled := int64(declared)*2 + slack; scaled < limit {
			limit = scaled
		}
	}
	return limit
}

// fetchPartDescriptor rebuilds only the safe descriptor and transfer encoding
// needed by one lazy part after a provider session restart. Synchronize keeps
// this metadata in an ephemeral cache by design; a restart must therefore
// revalidate the requested path against the provider's authoritative
// BODYSTRUCTURE before opening any literal.
func (r *liveRuntime) fetchPartDescriptor(ctx context.Context, c *imapwire.Client, request PartRequest) (synchronizedPart, bool, error) {
	lines, err := c.Command(ctx, "UID FETCH "+request.Ref.RawID+" (BODYSTRUCTURE)")
	if err != nil {
		return synchronizedPart{}, false, err
	}
	for _, line := range lines {
		structure, found, parseErr := imapFetchValue(line, "BODYSTRUCTURE")
		if parseErr != nil {
			return synchronizedPart{}, false, parseErr
		}
		if !found {
			continue
		}
		_, _, descriptors, transferEncodings, parseErr := parseIMAPBodyStructure(structure)
		if parseErr != nil {
			return synchronizedPart{}, false, parseErr
		}
		for _, descriptor := range descriptors {
			if descriptor.Path == request.Path {
				return synchronizedPart{descriptor: descriptor, transferEncoding: transferEncodings[descriptor.Path]}, true, nil
			}
		}
		return synchronizedPart{}, false, nil
	}
	return synchronizedPart{}, false, nil
}

func (r *liveRuntime) registerPartSession(client *imapwire.Client) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	if r.partSessions == nil {
		r.partSessions = make(map[*imapwire.Client]struct{})
	}
	r.partSessions[client] = struct{}{}
	return true
}

func (r *liveRuntime) releasePartSession(client *imapwire.Client) {
	r.mu.Lock()
	if r.partSessions != nil {
		delete(r.partSessions, client)
	}
	r.mu.Unlock()
	_ = client.Close()
}

func (r *liveRuntime) rememberPartDescriptors(ref ProviderMessageRef, message NormalizedMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.partDescriptors == nil {
		r.partDescriptors = make(map[ProviderMessageRef]map[string]synchronizedPart)
	}
	if _, cached := r.partDescriptors[ref]; !cached {
		r.partDescriptorOrder = append(r.partDescriptorOrder, ref)
	}
	parts := make(map[string]synchronizedPart, len(message.partDescriptors))
	for _, descriptor := range message.partDescriptors {
		parts[descriptor.Path] = synchronizedPart{descriptor: descriptor, transferEncoding: message.partTransferEncoding(descriptor.Path)}
	}
	r.partDescriptors[ref] = parts
	r.partDescriptorsAt = r.nowLocked()
	for len(r.partDescriptorOrder) > partDescriptorCacheMessages {
		delete(r.partDescriptors, r.partDescriptorOrder[0])
		r.partDescriptorOrder = r.partDescriptorOrder[1:]
	}
	if cap(r.partDescriptorOrder) > 4*partDescriptorCacheMessages {
		r.partDescriptorOrder = append(make([]ProviderMessageRef, 0, 2*partDescriptorCacheMessages), r.partDescriptorOrder...)
	}
	// A successful new synchronization makes this message's decoded-byte
	// generation current. An uncommitted page has no external state mutation;
	// this is only the ephemeral budget a FetchPart in progress shares. A
	// message no part was read from has none until FetchPart makes one.
	if _, open := r.partBudgets[ref]; open {
		r.partBudgets[ref] = newLazyMIMEBudget(runtimeMIMEAggregateBytes)
	}
}

// releaseIdleDescriptors drops the descriptor cache of a session that has
// synced no message for partDescriptorIdleRelease (see there). Each wait
// asks, so an idle account lets go of it within a rotation of its folders.
func (r *liveRuntime) releaseIdleDescriptors() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.partDescriptors == nil || r.nowLocked().Sub(r.partDescriptorsAt) < partDescriptorIdleRelease {
		return
	}
	r.partDescriptors, r.partDescriptorOrder = nil, nil
}

func (r *liveRuntime) nowLocked() time.Time {
	if r.now == nil {
		return time.Now()
	}
	return r.now()
}

func (r *liveRuntime) partDescriptor(ref ProviderMessageRef, path string) (synchronizedPart, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	part, ok := r.partDescriptors[ref][path]
	return part, ok
}

func (r *liveRuntime) partBudget(ref ProviderMessageRef) *lazyMIMEBudget {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.partBudgets == nil {
		r.partBudgets = make(map[ProviderMessageRef]*lazyMIMEBudget)
	}
	budget := r.partBudgets[ref]
	if budget == nil {
		budget = newLazyMIMEBudget(runtimeMIMEAggregateBytes)
		r.partBudgets[ref] = budget
	}
	return budget
}

func (r *liveRuntime) Apply(ctx context.Context, operation Operation) (OperationOutcome, error) {
	if operation.Kind == OperationSubmit {
		return r.submit(ctx, *operation.Submit)
	}
	if operation.Kind == OperationAppend && operation.Append.Purpose == AppendSentCopy && r.s.config.Provider == ProviderGmail {
		// Gmail owns the Sent copy at SMTP acceptance. This IMAP operation is a
		// deliberate no-op, so it must not leak a submit-only Sent-copy state.
		return OperationOutcome{State: OutcomeApplied, Code: CodeApplied, SentCopy: SentCopyNotApplicable}, nil
	}
	if operation.Kind == OperationAppend {
		return r.applyAppend(ctx, *operation.Append)
	}
	if operation.Kind == OperationMove && operation.Move.Ref.Mailbox.Provider == operation.Move.Destination.Provider && !(r.s.config.Provider == ProviderGmail && operation.Move.Archive) {
		// The message is already in its destination: a re-sent archive of a message
		// an earlier batch archived, or a move to the folder it is in. A generic IMAP
		// server may refuse UID MOVE into the selected mailbox, which would report a
		// done message as failed, so this is applied without a provider command.
		// A Gmail archive still drops \Inbox: its source may be any label of the message.
		return OperationOutcome{State: OutcomeApplied, Code: CodeApplied, SentCopy: SentCopyNotApplicable}, nil
	}
	// A move's copy in its destination, from the server's COPYUID; empty when it named none.
	var movedRawID string
	// started: the move's or delete's own command was about to be written. Before that (the connection, the
	// SELECTs that check both folders) nothing can have changed at the provider.
	started := false
	apply := func() error {
		started = false
		return r.imap(ctx, func(c *imapwire.Client) error {
			if operation.Kind == OperationSetFlags && operation.SetFlags.ExpectedModSequence != nil && !c.Capabilities().Condstore {
				return errConditionalStoreUnsupported
			}
			return r.applyIMAP(ctx, c, operation, &movedRawID, &started)
		})
	}
	err := apply()
	if (retrySafeIMAPMutation(operation, err) || unsentIMAPMutation(err, started)) && r.canReopenIMAP() {
		// A Node restart can leave the cached provider socket unusable just as
		// the mutation lane is acquired. imap drops that socket, but the first
		// retry-safe desired-state operation must reopen the authenticated
		// session rather than surfacing a spurious provider outage. This retry is
		// restricted to operations whose exact state can safely be replayed;
		// moves, deletes, appends, and submits retain their reconciliation fence.
		err = apply()
	}
	if errors.Is(err, errConditionalStoreUnsupported) {
		return OperationOutcome{State: OutcomeRejected, Code: CodeUnsupported, SentCopy: SentCopyNotApplicable}, nil
	}
	outcome, err := imapMutationOutcome(operation.Kind, err)
	err = unsentRetry(err, started)
	if err == nil && outcome.State == OutcomeApplied {
		outcome.DestinationRawID = movedRawID
	}
	return outcome, err
}

// unsentRetry keeps a move or delete whose command was never written a safe retry. The connection failed before it:
// nothing to reconcile, the same operation may simply run again. Marked reconcile-first, as a lost reply is, it held
// the Node's mailbox for the five-minute reconciliation window and then ended conflicted, for a move that had never
// been sent: the usual result of a cached provider socket that died while idle (NS-2).
func unsentRetry(err error, started bool) error {
	if !unsentIMAPMutation(err, started) {
		return err
	}
	var providerErr *ProviderError
	errors.As(err, &providerErr)
	return NewError(TagUnavailable, RetrySafe, providerErr.RetryAfter, nil)
}

// unsentIMAPMutation: err is an unavailable provider (a failed connection, a dead socket) and the operation's own
// command had not been written yet.
func unsentIMAPMutation(err error, started bool) bool {
	var providerErr *ProviderError
	return !started && errors.As(err, &providerErr) && providerErr.Tag == TagUnavailable
}

// imapMutationOutcome is a UID-bearing IMAP mutation's outcome from its error: a definitive
// refusal or conflict is an outcome, a lost reply a retry error that keeps the kind's
// reconciliation fence.
func imapMutationOutcome(kind OperationKind, err error) (OperationOutcome, error) {
	var providerErr *ProviderError
	if errors.As(err, &providerErr) {
		switch providerErr.Tag {
		case TagUnsupported:
			return OperationOutcome{State: OutcomeRejected, Code: CodeUnsupported, SentCopy: SentCopyNotApplicable}, nil
		case TagConflict:
			// A matching IMAP MODIFIED/precondition conflict is a definitive
			// semantic outcome. The only retryable conflict is the private
			// UIDVALIDITY fence above: it proves no mutation command ran while
			// local provider generation has not yet rolled.
			if providerErr.Retry != RetrySafe {
				return OperationOutcome{State: OutcomeConflicted, Code: CodePreconditionFailed, SentCopy: SentCopyNotApplicable}, nil
			}
		}
	}
	if errors.Is(err, ErrConflict) && (providerErr == nil || providerErr.Retry != RetrySafe) {
		return OperationOutcome{State: OutcomeConflicted, Code: CodePreconditionFailed, SentCopy: SentCopyNotApplicable}, nil
	}
	if err != nil {
		return OperationOutcome{}, operationRetryError(kind, err)
	}
	return OperationOutcome{State: OutcomeApplied, Code: CodeApplied, SentCopy: SentCopyNotApplicable}, nil
}

func (r *liveRuntime) canReopenIMAP() bool {
	if r == nil || r.s == nil {
		return false
	}
	if r.s.config.Provider == ProviderGeneric && r.s.config.Generic == nil {
		return false
	}
	endpoint := r.imapEndpoint()
	return endpoint.Host != "" && endpoint.Port != 0 && (endpoint.Security == TransportImplicitTLS || endpoint.Security == TransportSTARTTLS || r.loopbackPlaintext(endpoint))
}

// loopbackPlaintext reports whether endpoint is plaintext this session may use: TransportOnThisMac to a loopback
// host, on a session that allows it (a device's Proton Mail Bridge).
func (r *liveRuntime) loopbackPlaintext(endpoint Endpoint) bool {
	return endpoint.Security == TransportOnThisMac && r.s.config.AllowLoopbackPlaintext && LoopbackHost(endpoint.Host)
}

func retrySafeIMAPMutation(operation Operation, err error) bool {
	if err == nil {
		return false
	}
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) || providerErr.Tag != TagUnavailable || providerErr.Retry != RetrySafe {
		return false
	}
	switch operation.Kind {
	case OperationSetFlags:
		// Conditional STORE replay with the same MODSEQ can report MODIFIED
		// after the first STORE committed. Leave that path behind the journal's
		// reconciliation boundary instead of turning an applied mutation into a
		// false conflict.
		return operation.SetFlags != nil && operation.SetFlags.ExpectedModSequence == nil
	case OperationSetLabels:
		return operation.SetLabels != nil
	default:
		return false
	}
}

// operationRetryError keeps a lost IMAP reply from being mistaken for a
// harmless retry. Exact desired-state updates can be safely replayed, but a
// move, delete, or append may already have committed and must be reconciled
// before another provider command is attempted.
func operationRetryError(kind OperationKind, err error) error {
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) || providerErr.Tag != TagUnavailable {
		return err
	}
	retry := RetrySafe
	switch kind {
	case OperationMove, OperationDelete, OperationAppend:
		retry = RetryReconcileFirst
	}
	return NewError(TagUnavailable, retry, providerErr.RetryAfter, nil)
}

func (r *liveRuntime) applyAppend(ctx context.Context, operation AppendOperation) (OperationOutcome, error) {
	var appended imapwire.AppendResult
	err := r.imap(ctx, func(c *imapwire.Client) error {
		if err := selectMutationMailbox(ctx, c, operation.Destination); err != nil {
			return err
		}
		var err error
		appended, err = c.AppendWithFlags(ctx, operation.Destination.Provider.ID, imapFlagAtoms(operation.Flags), operation.Message)
		return err
	})
	if err != nil {
		var providerErr *ProviderError
		if errors.As(err, &providerErr) && providerErr.Tag == TagConflict && providerErr.Retry == RetryNever {
			return OperationOutcome{State: OutcomeConflicted, Code: CodePreconditionFailed, SentCopy: SentCopyNotApplicable}, nil
		}
		return OperationOutcome{}, operationRetryError(OperationAppend, err)
	}
	outcome := OperationOutcome{State: OutcomeApplied, Code: CodeApplied, SentCopy: SentCopyNotApplicable}
	// The UID is a coordinate under the UIDVALIDITY the server names with it, which must be the one selected.
	if appended.UID != "" && appended.UIDValidity == strconv.FormatUint(uint64(operation.Destination.ExpectedUIDValidity), 10) {
		outcome.DestinationRawID = appended.UID
	}
	return outcome, nil
}

// requireUID answers TagNotFound when the selected mailbox has no message with uid. A silent UID STORE succeeds on a
// UID that is gone, so this is the only way to know the store reached a message.
func requireUID(ctx context.Context, c *imapwire.Client, uid string) error {
	lines, err := c.Command(ctx, "UID SEARCH UID "+uid)
	if err != nil {
		return err
	}
	for _, line := range lines {
		if !strings.HasPrefix(line, "* SEARCH") {
			continue
		}
		for _, field := range strings.Fields(strings.TrimPrefix(line, "* SEARCH")) {
			if field == uid {
				return nil
			}
		}
	}
	return NewError(TagNotFound, RetryNever, 0, nil)
}

// applyIMAP runs one operation on c. A move sets moved to its message's UID in the destination when the server
// named it (COPYUID).
// started is set just before a move's or delete's own command is written: a failure before it changed nothing at the
// provider. The other kinds leave it; their retries are safe either way (retrySafeIMAPMutation).
func (r *liveRuntime) applyIMAP(ctx context.Context, c *imapwire.Client, operation Operation, moved *string, started *bool) error {
	selectMailbox := func(ref MailboxRef) error {
		return selectMutationMailbox(ctx, c, ref)
	}
	switch operation.Kind {
	case OperationSetFlags:
		if err := selectMailbox(operation.SetFlags.Ref.Mailbox); err != nil {
			return err
		}
		if operation.SetFlags.ExpectedModSequence != nil && len(operation.SetFlags.Add) != 0 && len(operation.SetFlags.Remove) != 0 {
			return applyConditionalFlagReplacement(ctx, c, *operation.SetFlags)
		}
		condition := ""
		if operation.SetFlags.ExpectedModSequence != nil {
			condition = " (UNCHANGEDSINCE " + strconv.FormatUint(*operation.SetFlags.ExpectedModSequence, 10) + ")"
		}
		if len(operation.SetFlags.Add) > 0 {
			if _, err := c.Command(ctx, "UID STORE "+operation.SetFlags.Ref.RawID+condition+" +FLAGS.SILENT ("+imapFlags(operation.SetFlags.Add)+")"); err != nil {
				return err
			}
		}
		if len(operation.SetFlags.Remove) > 0 {
			if _, err := c.Command(ctx, "UID STORE "+operation.SetFlags.Ref.RawID+condition+" -FLAGS.SILENT ("+imapFlags(operation.SetFlags.Remove)+")"); err != nil {
				return err
			}
		}
		if operation.SetFlags.RequireExisting {
			return requireUID(ctx, c, operation.SetFlags.Ref.RawID)
		}
		return nil
	case OperationSetLabels:
		if err := selectMailbox(operation.SetLabels.Ref.Mailbox); err != nil {
			return err
		}
		if r.s.config.Provider == ProviderGeneric {
			add, err := genericLabelFlags(operation.SetLabels.Add)
			if err != nil {
				return err
			}
			remove, err := genericLabelFlags(operation.SetLabels.Remove)
			if err != nil {
				return err
			}
			if len(add) > 0 {
				if _, err := c.Command(ctx, "UID STORE "+operation.SetLabels.Ref.RawID+" +FLAGS.SILENT ("+imapFlags(add)+")"); err != nil {
					return err
				}
			}
			if len(remove) > 0 {
				_, err := c.Command(ctx, "UID STORE "+operation.SetLabels.Ref.RawID+" -FLAGS.SILENT ("+imapFlags(remove)+")")
				return err
			}
			return nil
		}
		if r.s.config.Provider != ProviderGmail || !c.Capabilities().XGMExt1 {
			return NewError(TagUnsupported, RetryNever, 0, nil)
		}
		if len(operation.SetLabels.Add) > 0 {
			if _, err := c.Command(ctx, "UID STORE "+operation.SetLabels.Ref.RawID+" +X-GM-LABELS.SILENT ("+imapLabels(operation.SetLabels.Add)+")"); err != nil {
				return err
			}
		}
		if len(operation.SetLabels.Remove) > 0 {
			_, err := c.Command(ctx, "UID STORE "+operation.SetLabels.Ref.RawID+" -X-GM-LABELS.SILENT ("+imapLabels(operation.SetLabels.Remove)+")")
			return err
		}
		return nil
	case OperationMove:
		if err := selectMailbox(operation.Move.Ref.Mailbox); err != nil {
			return err
		}
		// A move spans two UID namespaces. Validate its destination, then
		// reselect the source immediately before issuing the UID command.
		if err := selectMailbox(operation.Move.Destination); err != nil {
			return err
		}
		if err := selectMailbox(operation.Move.Ref.Mailbox); err != nil {
			return err
		}
		*started = true
		copied, err := r.moveUIDs(ctx, c, copiesUIDSet(operation.Move.Ref, operation.Move.Duplicates), operation.Move.Ref.Mailbox, operation.Move.Destination, operation.Move.Archive)
		if err == nil && moved != nil {
			*moved = copied.destinationOf(operation.Move.Ref.RawID, operation.Move.Destination.ExpectedUIDValidity)
		}
		return err
	case OperationDelete:
		if err := selectMailbox(operation.Delete.Ref.Mailbox); err != nil {
			return err
		}
		// Every copy of the message goes (MoveOperation.Duplicates).
		set := copiesUIDSet(operation.Delete.Ref, operation.Delete.Duplicates)
		*started = true
		if r.s.config.Provider == ProviderGmail {
			if !c.Capabilities().XGMExt1 {
				return NewError(TagUnsupported, RetryNever, 0, nil)
			}
			_, err := c.Command(ctx, "UID STORE "+set+" +X-GM-LABELS.SILENT (\\Trash)")
			return err
		}
		trash := r.trashMailbox()
		if trash == "" {
			return NewError(TagUnsupported, RetryNever, 0, nil)
		}
		if c.Capabilities().Move {
			_, err := c.Command(ctx, "UID MOVE "+set+" "+imapwire.Quote(trash))
			return err
		}
		if c.Capabilities().UIDPlus && c.Capabilities().UIDExpunge {
			if _, err := c.Command(ctx, "UID COPY "+set+" "+imapwire.Quote(trash)); err != nil {
				return err
			}
			if _, err := c.Command(ctx, "UID STORE "+set+" +FLAGS.SILENT (\\Deleted)"); err != nil {
				return err
			}
			_, err := c.Command(ctx, "UID EXPUNGE "+set)
			return err
		}
		return NewError(TagUnsupported, RetryNever, 0, nil)
	case OperationAppend:
		return NewError(TagUnsupported, RetryNever, 0, nil)
	}
	return NewError(TagUnsupported, RetryNever, 0, nil)
}

// moveUIDs moves set (one UID or a UID set) of the selected source to destination. A Gmail archive drops only the
// \Inbox label, which keeps the message's other labels: from INBOX by a move to All Mail (Gmail answers OK to
// dropping \Inbox while INBOX is selected but changes nothing, 2026-11-20), from any other mailbox by removing the
// label. Either way it then reads the set back to check the server let the message out of the Inbox.
func (r *liveRuntime) moveUIDs(ctx context.Context, c *imapwire.Client, set string, source, destination MailboxRef, archive bool) (copyUID, error) {
	gmailArchive := r.s.config.Provider == ProviderGmail && archive
	if gmailArchive && !c.Capabilities().XGMExt1 {
		return copyUID{}, NewError(TagUnsupported, RetryNever, 0, nil)
	}
	if gmailArchive && !strings.EqualFold(source.Provider.ID, "INBOX") {
		if _, err := c.Command(ctx, "UID STORE "+set+" -X-GM-LABELS.SILENT (\\Inbox)"); err != nil {
			return copyUID{}, err
		}
		return copyUID{}, verifyGmailArchived(ctx, c, set, false)
	}
	copied, err := moveUIDsTo(ctx, c, set, destination)
	if err != nil || !gmailArchive {
		return copied, err
	}
	return copied, verifyGmailArchived(ctx, c, set, true)
}

// verifyGmailArchived reads the archived UIDs back from the still-selected source: from INBOX none may be left, from
// another mailbox none may still carry \Inbox. A server that answered OK without archiving refuses the action
// instead of reporting it done.
// Unsolicited FETCH responses for other messages are ignored.
func verifyGmailArchived(ctx context.Context, c *imapwire.Client, set string, fromInbox bool) error {
	uids, ok := expandUIDSet(set)
	if !ok {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	archived := map[string]bool{}
	for _, uid := range uids {
		archived[strconv.FormatUint(uint64(uid), 10)] = true
	}
	lines, err := c.Command(ctx, "UID FETCH "+set+" (UID X-GM-LABELS)")
	if err != nil {
		return err
	}
	for _, line := range lines {
		attributes, isFetch, err := parseIMAPFetchResponse(line)
		if !isFetch {
			continue
		}
		if err != nil {
			return NewError(TagProtocol, RetryNever, 0, nil)
		}
		uid, present := attributes["UID"]
		if !present || uid.isList || uid.isNil || !archived[uid.scalar] {
			continue
		}
		if fromInbox {
			return NewError(TagUnsupported, RetryNever, 0, nil)
		}
		value, present := attributes["X-GM-LABELS"]
		if !present {
			return NewError(TagProtocol, RetryNever, 0, nil)
		}
		labels, err := parseIMAPLabels(value)
		if err != nil {
			return NewError(TagProtocol, RetryNever, 0, nil)
		}
		for _, label := range labels {
			if strings.EqualFold(label.ID, `\Inbox`) {
				return NewError(TagUnsupported, RetryNever, 0, nil)
			}
		}
	}
	return nil
}

// moveUIDsTo moves set of the selected mailbox to destination: a server with MOVE moves, and one with UIDPLUS and
// UID EXPUNGE copies, marks the originals \Deleted and expunges only those UIDs. It returns the COPYUID the move
// answered with: a MOVE's untagged (RFC 6851, on any untagged line), a COPY's on its tagged OK (RFC 4315), or
// either. None (a server without UIDPLUS codes) names nothing.
func moveUIDsTo(ctx context.Context, c *imapwire.Client, set string, destination MailboxRef) (copyUID, error) {
	if c.Capabilities().Move {
		lines, err := c.Command(ctx, "UID MOVE "+set+" "+imapwire.Quote(destination.Provider.ID))
		if err != nil {
			return copyUID{}, err
		}
		return parseCopyUID(lines), nil
	}
	if c.Capabilities().UIDPlus && c.Capabilities().UIDExpunge {
		lines, tagged, err := c.CommandTagged(ctx, "UID COPY "+set+" "+imapwire.Quote(destination.Provider.ID))
		if err != nil {
			return copyUID{}, err
		}
		copied := parseCopyUID(append(lines, tagged))
		if _, err := c.Command(ctx, "UID STORE "+set+" +FLAGS.SILENT (\\Deleted)"); err != nil {
			return copyUID{}, err
		}
		if _, err := c.Command(ctx, "UID EXPUNGE "+set); err != nil {
			return copyUID{}, err
		}
		return copied, nil
	}
	return copyUID{}, NewError(TagUnsupported, RetryNever, 0, nil)
}

// genericLabelFlags is the provider-neutral label vocabulary. Generic IMAP
// has no X-GM-LABELS extension, so the public FLAGGED label is represented by
// the standard IMAP \\Flagged system flag. Unknown labels fail closed rather
// than being emitted as provider-specific syntax.
func genericLabelFlags(labels []ProviderLabel) ([]MessageFlag, error) {
	result := make([]MessageFlag, 0, len(labels))
	for _, label := range labels {
		if label.ID != "FLAGGED" {
			return nil, NewError(TagUnsupported, RetryNever, 0, nil)
		}
		result = append(result, FlagFlagged)
	}
	return result, nil
}

// selectMutationMailbox binds a local active provider generation to the
// current remote UID namespace immediately before a UID mutation. A missing
// or changed UIDVALIDITY proves no mutating command was emitted, but local
// projection may not have rolled yet. Keep the signed child RetrySafe/pending
// until the repository's active local generation fence can terminalize it.
func selectMutationMailbox(ctx context.Context, client *imapwire.Client, mailbox MailboxRef) error {
	if mailbox.ExpectedUIDValidity == 0 {
		return NewError(TagConflict, RetrySafe, 0, nil)
	}
	lines, err := client.Command(ctx, "SELECT "+imapwire.Quote(mailbox.Provider.ID))
	if err != nil {
		return err
	}
	if parseUIDValidity(lines) != mailbox.ExpectedUIDValidity {
		return NewError(TagConflict, RetrySafe, 0, nil)
	}
	return nil
}

// applyConditionalFlagReplacement resolves a two-delta flags operation to one
// conditional STORE. Sending +FLAGS and -FLAGS under the same UNCHANGEDSINCE
// token can partially apply the caller's mutation before its own second
// command observes the changed mod-sequence.
func applyConditionalFlagReplacement(ctx context.Context, client *imapwire.Client, operation SetFlagsOperation) error {
	if operation.ExpectedModSequence == nil {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	lines, err := client.Command(ctx, "UID FETCH "+operation.Ref.RawID+" (FLAGS)")
	if err != nil {
		return err
	}
	current, err := parseCurrentIMAPFlags(lines)
	if err != nil {
		return NewError(TagProtocol, RetryNever, 0, nil)
	}
	desired := mergeFlagDeltas(current, operation.Add, operation.Remove)
	condition := " (UNCHANGEDSINCE " + strconv.FormatUint(*operation.ExpectedModSequence, 10) + ")"
	_, err = client.Command(ctx, "UID STORE "+operation.Ref.RawID+condition+" FLAGS.SILENT ("+imapFlags(desired)+")")
	return err
}

func parseCurrentIMAPFlags(lines []string) ([]MessageFlag, error) {
	for _, line := range lines {
		index := indexASCIIFold(line, "FLAGS ")
		if index < 0 {
			continue
		}
		value, _, err := parseIMAPBodyValue(strings.TrimSpace(line[index+len("FLAGS "):]), 0)
		if err != nil {
			return nil, err
		}
		return parseIMAPFlags(value)
	}
	return nil, errors.New("missing FETCH FLAGS")
}

func mergeFlagDeltas(current, add, remove []MessageFlag) []MessageFlag {
	result := make(map[MessageFlag]struct{}, len(current)+len(add))
	for _, flag := range current {
		result[flag] = struct{}{}
	}
	for _, flag := range add {
		result[flag] = struct{}{}
	}
	for _, flag := range remove {
		delete(result, flag)
	}
	merged := make([]MessageFlag, 0, len(result))
	for flag := range result {
		merged = append(merged, flag)
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i] < merged[j] })
	return merged
}

func (r *liveRuntime) WaitForChange(ctx context.Context, request ChangeRequest) (ChangeSignal, error) {
	if err := r.unavailable(ctx); err != nil {
		return ChangeSignal{}, err
	}
	r.releaseIdleDescriptors()
	// MaximumWait is an absolute operation budget, not merely the lease used
	// after poll pacing. Establish it before waiting for a poll slot so a busy
	// previous caller cannot extend this request past its semantic deadline.
	maximum := providerWaitLease(request.MaximumWait)
	wctx, cancel := context.WithTimeout(ctx, maximum)
	defer cancel()
	// A check between another folder's sync pages is answered by SELECT's
	// UIDNEXT in one round trip. An IDLE that short would only end by its
	// deadline, which drops the connection the next page needs.
	check := request.Check
	if !check && r.s.Capabilities().ChangeMode != ChangeIdle {
		if err := r.waitForPollSlot(wctx); err != nil {
			if ctx.Err() == nil && wctx.Err() != nil {
				return ChangeSignal{Mailbox: request.Mailbox, Kind: SignalPollDue}, nil
			}
			return ChangeSignal{}, err
		}
	}
	changed := false
	err := r.imap(wctx, func(c *imapwire.Client) error {
		selected, err := c.Command(wctx, "SELECT "+imapwire.Quote(request.Mailbox.Provider.ID))
		if err != nil {
			return selectError(err)
		}
		if r.uidNextAdvanced(request, parseUIDNext(selected)) {
			changed = true
			return nil
		}
		if check {
			return nil
		}
		if c.Capabilities().Idle {
			changed, err = r.idleUntilChangeOrDeadline(wctx, c)
			return err
		}
		_, err = c.Command(wctx, "STATUS "+imapwire.Quote(request.Mailbox.Provider.ID)+" (UIDNEXT MESSAGES)")
		if err == nil {
			r.recordPoll()
		}
		return err
	})
	if err != nil && !isContextUnavailable(err) {
		return ChangeSignal{}, err
	}
	if ctx.Err() != nil {
		return ChangeSignal{}, NewError(TagUnavailable, RetryNever, 0, ctx.Err())
	}
	if changed {
		return ChangeSignal{Mailbox: request.Mailbox, Kind: SignalProviderChange}, nil
	}
	return ChangeSignal{Mailbox: request.Mailbox, Kind: SignalPollDue}, nil
}

// uidNextAdvanced reports whether mail arrived since this mailbox was last
// watched. One IDLE per account rotates over the account's folders, so new
// mail can land while another folder holds the IDLE; IDLE itself reports only
// mail that arrives during it. The first observation compares with the
// cursor's last UID; later ones with the previous observation, so a UIDNEXT
// past expunged messages is reported once, never in a loop.
func (r *liveRuntime) uidNextAdvanced(request ChangeRequest, next uint32) bool {
	if next == 0 || r.s == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.uidNext == nil {
		r.uidNext = map[mail.ProviderMailbox]uint32{}
	}
	previous, seen := r.uidNext[request.Mailbox.Provider]
	r.uidNext[request.Mailbox.Provider] = next
	if seen {
		return next != previous
	}
	_, last, err := ParseCursor(request.Cursor, r.s.config.Provider, request.Mailbox)
	return err == nil && last != ^uint32(0) && next > last+1
}

// parseUIDNext reads the "* OK [UIDNEXT n]" response code of a SELECT.
func parseUIDNext(lines []string) uint32 {
	for _, line := range lines {
		index := indexASCIIFold(line, "[UIDNEXT ")
		if !strings.HasPrefix(line, "* ") || index < 0 {
			continue
		}
		value, _, found := strings.Cut(line[index+len("[UIDNEXT "):], "]")
		if !found {
			continue
		}
		if parsed, err := strconv.ParseUint(strings.TrimSpace(value), 10, 32); err == nil && parsed > 0 {
			return uint32(parsed)
		}
	}
	return 0
}

// idleUntilChangeOrDeadline renews a healthy negotiated IDLE lease before the
// provider's 25-minute maximum. A renewal timeout is expected while the
// request's absolute MaximumWait remains live; a caller cancellation or
// transport failure is not silently converted into another lease.
func (r *liveRuntime) idleUntilChangeOrDeadline(ctx context.Context, client *imapwire.Client) (bool, error) {
	for leases := 0; ; leases++ {
		lease := runtimeIDLERenewal
		if deadline, ok := ctx.Deadline(); ok {
			if remaining := time.Until(deadline); remaining < lease {
				lease = remaining
			}
		}
		if lease <= 0 {
			if leases == 0 {
				return false, imapwire.ErrUnavailable
			}
			// A lease already ended with a clean DONE and the wait's own
			// deadline is now due. time.Until and the context's timer are
			// separate clocks reads, so ctx.Done() may close a moment after
			// the deadline passes; wait for it instead of reporting the
			// reached deadline as an unavailable connection.
			<-ctx.Done()
			return false, nil
		}
		leaseCtx, cancel := context.WithTimeout(ctx, lease)
		changed, err := client.IdleUntilChange(leaseCtx)
		leaseExpired := leaseCtx.Err() != nil
		cancel()
		if err == nil {
			return changed, nil
		}
		if errors.Is(err, imapwire.ErrIdleEnded) {
			if ctx.Err() == nil {
				continue
			}
			// The wait reached its deadline (or was cancelled) and DONE
			// completed: keep the authenticated connection for the next
			// command instead of logging in again.
			return false, nil
		}
		if leaseExpired && ctx.Err() == nil {
			continue
		}
		return false, err
	}
}

func (r *liveRuntime) waitForPollSlot(ctx context.Context) error {
	interval := r.pollInterval
	if interval <= 0 {
		interval = runtimePollMinimum
	}
	now := r.clockNow()
	r.mu.Lock()
	last := r.lastPoll
	r.mu.Unlock()
	if last.IsZero() || !now.Before(last.Add(interval)) {
		return nil
	}
	timer := time.NewTimer(last.Add(interval).Sub(now))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return NewError(TagUnavailable, RetryNever, 0, ctx.Err())
	case <-timer.C:
		return nil
	}
}

func (r *liveRuntime) recordPoll() {
	now := r.clockNow()
	r.mu.Lock()
	r.lastPoll = now
	r.mu.Unlock()
}

func (r *liveRuntime) clockNow() time.Time {
	r.mu.Lock()
	now := r.now
	r.mu.Unlock()
	if now == nil {
		return time.Now()
	}
	return now()
}

func providerWaitLease(requested time.Duration) time.Duration {
	if requested > maxWait {
		return maxWait
	}
	return requested
}

func (r *liveRuntime) submit(ctx context.Context, submission SubmitOperation) (OperationOutcome, error) {
	endpoint := r.smtpEndpoint()
	if endpoint.Security != TransportSTARTTLS && endpoint.Security != TransportImplicitTLS {
		return OperationOutcome{}, NewError(TagUnsupported, RetryNever, 0, nil)
	}
	oversized := false
	if r.s.config.usesMicrosoftOAuth() {
		result, handled, tooLarge, err := r.submitMicrosoftGraph(ctx, submission)
		if err != nil {
			return OperationOutcome{}, err
		}
		if handled {
			r.s.mu.Lock()
			policy := r.s.capabilities.SentPolicy
			r.s.mu.Unlock()
			// Exchange files a Graph send in Sent Items itself (SentProviderManaged).
			outcome, _, err := SMTPSubmissionOutcome(r.s.config.Provider, policy, result, nil)
			return outcome, err
		}
		oversized = tooLarge
	}
	credential, err := r.credential(ctx)
	if err != nil {
		return OperationOutcome{}, err
	}
	result, smtpCapabilities, err := r.submitSMTP(ctx, endpoint, credential, submission)
	if errors.Is(err, smtpwire.ErrAuthentication) && r.s.config.usesOAuthBearer() {
		// SMTP rejected a still-unexpired token generation. Persist its rotation
		// before opening one fresh authenticated connection, and never retry the
		// resulting generation a second time during this submission.
		updated, refreshErr := r.s.refreshOAuthFrom(ctx, credential, r.s.oauthHTTPClient(), r.clockNow)
		if refreshErr != nil {
			return OperationOutcome{}, refreshErr
		}
		result, smtpCapabilities, err = r.submitSMTP(ctx, endpoint, updated.AccessToken, submission)
	}
	if errors.Is(err, smtpwire.ErrClientAuthDisabled) {
		// Exchange has SMTP AUTH off for this mailbox: nothing was sent, and a
		// new sign-in does not change that. Graph was no option for this
		// message: too large for it, or no Graph send permission (which a new
		// sign-in may grant, so that case asks for one).
		if oversized {
			return OperationOutcome{}, NewError(TagPermission, RetryNever, 0, nil).withDetail(DetailSMTPAuthDisabled)
		}
		return OperationOutcome{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	if err == nil {
		r.s.mu.Lock()
		r.s.capabilities.SMTPUTF8 = smtpCapabilities.SMTPUTF8
		r.s.mu.Unlock()
	}
	r.s.mu.Lock()
	policy := r.s.capabilities.SentPolicy
	r.s.mu.Unlock()
	outcome, appendSent, err := SMTPSubmissionOutcome(r.s.config.Provider, policy, result, err)
	if err != nil {
		return OperationOutcome{}, err
	}
	if appendSent {
		// SMTP accepted the message: it is sent whatever happens next. The Sent copy is
		// best effort under its own window, not what is left of the submission's: a large
		// message's DATA may have used nearly all of that, and a Sent copy cut short must
		// never turn an accepted send into a possibly-sent one (appendUniqueSent reports
		// any failure as a Sent-copy state, never an error). Shutdown still stops it: a
		// closed session fails its commands.
		sentCtx, cancel := sentCopyContext(ctx, len(submission.Message))
		defer cancel()
		return r.appendUniqueSent(sentCtx, submission)
	}
	return outcome, nil
}

// sentCopyContext keeps ctx's values but not its deadline or cancellation, bounded by
// SentCopyWindow instead.
func sentCopyContext(ctx context.Context, messageBytes int) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), SentCopyWindow(messageBytes))
}

// SentCopyWindow bounds the Sent copy after an accepted submission (appendUniqueSent):
// two minutes for the mailbox list and the Message-ID searches, and one APPEND window for
// the message. A copy that needs longer is reported as unknown.
func SentCopyWindow(messageBytes int) time.Duration {
	return 2*time.Minute + imapwire.AppendWindow(messageBytes)
}

// AppendCallWindow is the longest one APPEND of messageBytes (a draft filed in Drafts) may
// take on the provider session: a token refresh, a fresh authenticated connection, the
// mailbox SELECT and the APPEND window.
func AppendCallWindow(messageBytes int) time.Duration {
	return gmailRefreshTimeout + imapwire.ConnectWindow + imapwire.CommandWindow + imapwire.AppendWindow(messageBytes)
}

// SubmitCallWindow is the longest one submission of messageBytes may take: a token
// refresh, two SMTP connections (Gmail retries a refused token once with a fresh one), the
// DATA window and the Sent copy's window.
func SubmitCallWindow(messageBytes int) time.Duration {
	return gmailRefreshTimeout + 2*smtpwire.ConnectWindow + smtpwire.DataWindow(messageBytes) + SentCopyWindow(messageBytes)
}

func (r *liveRuntime) submitSMTP(ctx context.Context, endpoint Endpoint, credential string, submission SubmitOperation) (smtpwire.Result, smtpwire.Capabilities, error) {
	return smtpwire.SubmitWithCapabilities(ctx, smtpwire.Endpoint{Host: endpoint.Host, Port: endpoint.Port}, r.s.config.SMTPUsername, credential, r.s.config.usesOAuthBearer(), submission.EnvelopeFrom, submission.EnvelopeRecipients(), submission.Message, smtpwire.Options{DialContext: runtimeDialContext, TLSConfig: providerTLSConfig, OnConnection: r.ownSMTP, Security: nodeSMTPSecurity(endpoint.Security)})
}

func (r *liveRuntime) ownSMTP(conn net.Conn) func() {
	r.mu.Lock()
	if r.closed {
		_ = conn.Close()
	} else {
		r.smtpSession = conn
	}
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		if r.smtpSession == conn {
			r.smtpSession = nil
		}
		r.mu.Unlock()
	}
}

func (r *liveRuntime) imap(ctx context.Context, call func(*imapwire.Client) error) error {
	if err := r.unavailable(ctx); err != nil {
		return err
	}
	r.mu.Lock()
	current := r.imapSession
	r.mu.Unlock()
	if current != nil {
		if err := call(current); err != nil {
			// A resource limit stops reading mid-response; the socket is out of
			// step with the server, so it is not reused for the next command.
			if isContextUnavailable(err) || errors.Is(err, imapwire.ErrResourceLimit) {
				r.dropIMAP(current)
			}
			return imapError(err)
		}
		return nil
	}
	credential, err := r.credential(ctx)
	if err != nil {
		return err
	}
	c, err := r.openIMAP(ctx, credential)
	if err != nil {
		return err
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = c.Close()
		return NewError(TagClosed, RetryNever, 0, nil)
	}
	if r.imapSession == nil {
		r.imapSession = c
		current = c
	} else {
		current = r.imapSession
		_ = c.Close()
	}
	r.mu.Unlock()
	if err := call(current); err != nil {
		// A resource limit stops reading mid-response; the socket is out of
		// step with the server, so it is not reused for the next command.
		if isContextUnavailable(err) || errors.Is(err, imapwire.ErrResourceLimit) {
			r.dropIMAP(current)
		}
		return imapError(err)
	}
	return nil
}

func (r *liveRuntime) dropIMAP(client *imapwire.Client) {
	r.mu.Lock()
	if r.imapSession == client {
		r.imapSession = nil
	}
	r.mu.Unlock()
	_ = client.Close()
}

func (r *liveRuntime) openIMAP(ctx context.Context, credential string) (*imapwire.Client, error) {
	endpoint := r.imapEndpoint()
	plaintext := r.loopbackPlaintext(endpoint)
	if endpoint.Security != TransportImplicitTLS && endpoint.Security != TransportSTARTTLS && !plaintext {
		return nil, NewError(TagUnsupported, RetryNever, 0, nil)
	}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := runtimeDialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &meteredConn{Conn: conn, read: &r.s.downloaded}, nil
	}
	var client *imapwire.Client
	var err error
	if plaintext {
		client, err = r.openPlaintextIMAP(ctx, endpoint, credential, dial)
	} else {
		client, err = imapwire.DialAndAuthenticate(ctx, imapwire.Endpoint{Host: endpoint.Host, Port: endpoint.Port}, r.s.config.IMAPUsername, credential, r.s.config.usesOAuthBearer(), imapwire.Options{DialContext: dial, TLSConfig: providerTLSConfig, StartTLS: endpoint.Security == TransportSTARTTLS})
	}
	if err != nil {
		return nil, imapError(err)
	}
	wireCaps := client.Capabilities()
	if wireCaps.QResync && !r.qresyncEnableRefused() {
		// With QRESYNC a steady sync is told which messages were expunged, where it otherwise compares the
		// whole membership (NS-P3). ENABLE is only taken before a mailbox is selected, so it is sent here.
		if _, err := client.EnableQResync(ctx); err != nil {
			// Not asked again on this session, whatever went wrong: a server that hangs up on ENABLE would
			// otherwise never be signed in to.
			r.refuseQResyncEnable()
			var tagged *imapwire.TaggedFailure
			if !errors.As(err, &tagged) {
				_ = client.Close()
				return nil, imapError(err)
			}
		}
	}
	r.s.mu.Lock()
	negotiated := r.s.capabilities
	if wireCaps.Idle {
		negotiated.ChangeMode = ChangeIdle
	} else {
		negotiated.ChangeMode = ChangePoll
	}
	if wireCaps.Move {
		negotiated.MoveMode = MoveNative
	} else if wireCaps.UIDPlus && wireCaps.UIDExpunge {
		negotiated.MoveMode = MoveCopyUIDExpunge
	} else {
		negotiated.MoveMode = MoveUnsupported
	}
	negotiated.ConditionalStore = wireCaps.Condstore
	if wireCaps.UIDPlus {
		negotiated.AppendMode = AppendWithUID
	} else {
		negotiated.AppendMode = AppendWithoutUID
	}
	if r.s.config.Provider == ProviderGmail {
		if wireCaps.XGMExt1 {
			negotiated.LabelMode = LabelGmailLabels
			negotiated.DeleteMode = DeleteGmailTrash
			negotiated.MoveMode = MoveNative
		} else {
			negotiated.LabelMode = LabelFolderMembership
			negotiated.DeleteMode = DeleteUnsupported
		}
	}
	r.s.capabilities = negotiated
	r.s.mu.Unlock()
	return client, nil
}

// openPlaintextIMAP signs in without TLS to a server on this machine: the host is loopback (loopbackPlaintext) and
// so must the connected peer be, as SMTP's onThisMac and account verification require.
func (r *liveRuntime) openPlaintextIMAP(ctx context.Context, endpoint Endpoint, credential string, dial func(context.Context, string, string) (net.Conn, error)) (*imapwire.Client, error) {
	connectCtx, cancel := context.WithTimeout(ctx, imapwire.ConnectWindow)
	defer cancel()
	connection, err := dial(connectCtx, "tcp", net.JoinHostPort(endpoint.Host, strconv.Itoa(int(endpoint.Port))))
	if err != nil {
		return nil, &netfailure.Error{Kind: netfailure.Of(err), Unavailable: imapwire.ErrUnavailable}
	}
	if !loopbackPeer(connection) {
		_ = connection.Close()
		return nil, imapwire.ErrTLS
	}
	client, err := imapwire.Authenticate(ctx, connection, r.s.config.IMAPUsername, credential, r.s.config.usesOAuthBearer())
	if err != nil {
		_ = connection.Close()
		return nil, err
	}
	return client, nil
}

// loopbackPeer reports whether conn (unwrapped from the download meter) reaches a loopback address.
func loopbackPeer(conn net.Conn) bool {
	if metered, ok := conn.(*meteredConn); ok {
		conn = metered.Conn
	}
	address, ok := conn.RemoteAddr().(*net.TCPAddr)
	return ok && address.IP.IsLoopback()
}

func (r *liveRuntime) condstoreSelectRefused() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.condstoreRefused
}

func (r *liveRuntime) refuseCondstoreSelect() {
	r.mu.Lock()
	r.condstoreRefused = true
	r.mu.Unlock()
}

func (r *liveRuntime) qresyncEnableRefused() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.qresyncRefused
}

func (r *liveRuntime) refuseQResyncEnable() {
	r.mu.Lock()
	r.qresyncRefused = true
	r.mu.Unlock()
}

func (r *liveRuntime) credential(ctx context.Context) (string, error) {
	r.s.mu.RLock()
	oauth := r.s.oauth
	secret := append([]byte(nil), r.s.secret...)
	r.s.mu.RUnlock()
	if oauth != nil {
		if oauth.ExpiresAt.After(time.Now().Add(time.Minute)) {
			return oauth.AccessToken, nil
		}
		updated, err := r.s.refreshOAuthFrom(ctx, oauth.AccessToken, r.s.oauthHTTPClient(), r.clockNow)
		if err != nil {
			return "", err
		}
		return updated.AccessToken, nil
	}
	value := string(secret)
	wipe(secret)
	return value, nil
}
func (r *liveRuntime) imapEndpoint() Endpoint {
	return profileFor(r.s.config).IMAP
}
func (r *liveRuntime) smtpEndpoint() Endpoint {
	return profileFor(r.s.config).SMTP
}
func (r *liveRuntime) trashMailbox() string {
	if r.s.config.Generic != nil {
		return r.s.config.Generic.Overrides.TrashID
	}
	return ""
}
