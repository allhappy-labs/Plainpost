package mirror

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
)

// Client is the mirror's reads of the Node's mail over one session (a port of NodeSyncClient's mail routes,
// NodeSyncClient+MailMode.swift and NodeSyncMailUnreadCounts.swift, with execute's retry and error mapping). Reads
// retry once on a transport failure or an unavailable Node (maximumAttempts 2); an unreachable Node fails at once;
// a held delta read is never retried on its own.
type Client struct {
	session nodeclient.Session
	// features is the feature list of the last capability read (nil: none yet). A delta read asks for calendar
	// flags or a held wait only once a read this client already made listed mail_deltas_calendar.v1 or
	// mail_deltas_wait.v1, so no pass costs an extra request and no request is retried without a member a Node
	// refused: capability checks replace the old retry-without-field fallbacks (the version handshake).
	features atomic.Pointer[[]string]
	// onFeatures, when set, is told each capability read's feature list (the core keeps it for FeatureAvailability
	// and the scheduling router, core-account-registry design §3).
	onFeatures atomic.Pointer[func([]string)]
}

// OnFeatures sets the hook each capability read this client makes reports its feature list to (nil: none). It runs
// on the reading goroutine and must not block for long.
func (c *Client) OnFeatures(hook func(features []string)) {
	if hook == nil {
		c.onFeatures.Store(nil)
		return
	}
	c.onFeatures.Store(&hook)
}

// maximumAttempts is NodeSyncClient's default.
const maximumAttempts = 2

// maximumAttachmentBytes is NodeSyncClient.maximumAttachmentBytes (the lane's 50 MiB transfer cap).
const maximumAttachmentBytes = 50 << 20

// NewClient reads through session.
func NewClient(session nodeclient.Session) *Client { return &Client{session: session} }

// Session is the client's session.
func (c *Client) Session() nodeclient.Session { return c.session }

// ErrorKind is NodeSyncClientError's case.
type ErrorKind string

const (
	ErrorConflict               ErrorKind = "conflict"
	ErrorInvalidResponse        ErrorKind = "invalidResponse"
	ErrorNotFound               ErrorKind = "notFound"
	ErrorProblem                ErrorKind = "problem"
	ErrorTransport              ErrorKind = "transport"
	ErrorTransportAfterDispatch ErrorKind = "transportAfterDispatch"
	ErrorCancelledAfterDispatch ErrorKind = "cancelledAfterDispatch"
	// ErrorUpdateRequired: an answer from a Node above this core's protocol level failed to decode (version-skew-v1):
	// Update Plainpost, never an invalid response, unavailable or a fall back to Direct.
	ErrorUpdateRequired ErrorKind = "updateRequired"
)

// Problem categories (node-sync's problem vocabulary).
const (
	ProblemConflict       = "conflict"
	ProblemStaleCursor    = "stale_cursor"
	ProblemUnauthorized   = "unauthorized"
	ProblemInvalidRequest = "invalid_request"
	ProblemUnavailable    = "unavailable"
	ProblemUnknown        = "unknown"
)

// ClientError is a failed read: NodeSyncClientError. Category and Reason are a problem's; Cause is the lane's
// error, when there was one.
type ClientError struct {
	Kind     ErrorKind
	Category string
	Reason   string
	Cause    error
	// Status is the HTTP status of an answer that carried no problem document (invalidResponse); 0 otherwise.
	Status int
}

func (e *ClientError) Error() string {
	text := "nodeSyncClient." + string(e.Kind)
	if e.Kind == ErrorProblem {
		text = "nodeSyncClient.problem." + e.Category
		if e.Reason != "" {
			text += "." + e.Reason
		}
	}
	if e.Cause != nil {
		text += ": " + e.Cause.Error()
	}
	return text
}

func (e *ClientError) Unwrap() error { return e.Cause }

// Name is the error as the vectors name it: nodeSyncClient.<kind> or nodeSyncClient.problem.<category>[.<reason>].
func (e *ClientError) Name() string {
	if e.Kind == ErrorProblem {
		name := "nodeSyncClient.problem." + e.Category
		if e.Reason != "" {
			name += "." + e.Reason
		}
		return name
	}
	return "nodeSyncClient." + string(e.Kind)
}

func clientError(kind ErrorKind) *ClientError { return &ClientError{Kind: kind} }

func problemError(category, reason string) *ClientError {
	return &ClientError{Kind: ErrorProblem, Category: category, Reason: reason}
}

// IsKind reports whether err is a ClientError of kind.
func IsKind(err error, kind ErrorKind) bool {
	var e *ClientError
	return errors.As(err, &e) && e.Kind == kind
}

// IsProblem reports whether err is a problem of category.
func IsProblem(err error, category string) bool {
	var e *ClientError
	return errors.As(err, &e) && e.Kind == ErrorProblem && e.Category == category
}

func (e *ClientError) retryable() bool {
	return e.Kind == ErrorTransport || (e.Kind == ErrorProblem && e.Category == ProblemUnavailable)
}

// execute is NodeSyncClient.execute: one request with the read retry.
func (c *Client) execute(ctx context.Context, request nodeclient.Request, retryable bool) (nodeclient.Response, error) {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nodeclient.Response{}, err
		}
		response, err := c.session.Send(ctx, request)
		if err == nil {
			if response.Status >= 200 && response.Status <= 299 {
				return response, nil
			}
			failure := mapResponse(response)
			if retryable && attempt+1 < maximumAttempts && failure.retryable() {
				continue
			}
			return nodeclient.Response{}, failure
		}
		mapped, retry := c.mapLaneError(ctx, err, request, retryable && attempt+1 < maximumAttempts)
		if retry {
			continue
		}
		return nodeclient.Response{}, mapped
	}
}

// mapLaneError is execute's catch list over the lane's errors; retry says to ask once more.
func (c *Client) mapLaneError(ctx context.Context, err error, request nodeclient.Request, mayRetry bool) (error, bool) {
	switch {
	case ctx.Err() != nil:
		return ctx.Err(), false
	case errors.Is(err, nodeclient.ErrRequestYielded):
		return &ClientError{Kind: ErrorCancelledAfterDispatch, Cause: err}, false
	case errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch):
		// A read whose connection dropped after it was sent is asked once more: the lane replays its sequence.
		if mayRetry && request.Method == "GET" || mayRetry && isReadPath(request.Path) {
			return nil, true
		}
		return &ClientError{Kind: ErrorTransportAfterDispatch, Cause: err}, false
	case errors.Is(err, nodeclient.ErrAuthenticationRejected):
		return &ClientError{Kind: ErrorProblem, Category: ProblemUnauthorized, Cause: err}, false
	case errors.Is(err, nodeclient.ErrNodeUnreachable):
		// Asking again at once can't reach it either; the caller's own back-off retries (Swift NodeSyncClient
		// :386, :525). mirror-pass-v1's capture sender failed with a plain error instead: its harness says so.
		return &ClientError{Kind: ErrorTransport, Cause: err}, false
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err, false
	}
	if mayRetry {
		return nil, true
	}
	return &ClientError{Kind: ErrorTransport, Cause: err}, false
}

// isReadPath is NodeSessionError.isRead's POST reads: the mail reads the mirror makes.
func isReadPath(path string) bool {
	switch path {
	case "/v1/mail/deltas", "/v1/mail/snapshot", "/v1/mail/mailbox-page", "/v1/mail/view-page", "/v1/mail/mirror/coordinates", "/v1/snapshot", "/v1/deltas", "/v1/search":
		return true
	}
	return false
}

// mapResponse is NodeSyncClient.map(_:): a non-2xx answer as its error. The problem is read forward-compatibly
// (mailmode.ReadProblemV1): an unknown category is mapped by status code, an unknown reason reads as "unknown".
func mapResponse(response nodeclient.Response) *ClientError {
	if response.Status == 404 {
		return clientError(ErrorNotFound)
	}
	if problem, err := mailmode.ReadProblemV1(response.Body); err == nil {
		category, reason := string(problem.Category), string(problem.Reason)
		switch category {
		case ProblemConflict:
			if reason != "" {
				return problemError(ProblemConflict, reason)
			}
			return clientError(ErrorConflict)
		case ProblemStaleCursor, ProblemUnauthorized, ProblemInvalidRequest, ProblemUnavailable:
			return problemError(category, reason)
		default:
			switch byStatus := mapStatus(response.Status); {
			case byStatus.Kind == ErrorInvalidResponse:
				return problemError(ProblemUnknown, reason)
			case byStatus.Kind == ErrorProblem:
				return problemError(byStatus.Category, reason)
			default:
				return byStatus
			}
		}
	}
	if response.Status >= 500 {
		return problemError(ProblemUnavailable, "")
	}
	return &ClientError{Kind: ErrorInvalidResponse, Status: response.Status}
}

// mapStatus is NodeSyncClient.map(statusCode:).
func mapStatus(status int) *ClientError {
	switch {
	case status == 404:
		return clientError(ErrorNotFound)
	case status == 401 || status == 403:
		return problemError(ProblemUnauthorized, "")
	case status == 409:
		return clientError(ErrorConflict)
	case status >= 500:
		return problemError(ProblemUnavailable, "")
	}
	return &ClientError{Kind: ErrorInvalidResponse, Status: status}
}

func invalidResponse(err error) error { return &ClientError{Kind: ErrorInvalidResponse, Cause: err} }

// decodeFailure is a 2xx answer this client couldn't decode: Update Plainpost when the answer's Node is above this
// core's protocol level (Plainpost-Node), else an invalid response.
func decodeFailure(response nodeclient.Response, err error) error {
	if nodeclient.NodeAhead(response.Header) {
		return &ClientError{Kind: ErrorUpdateRequired, Cause: err}
	}
	return invalidResponse(err)
}

// IsUpdateRequired reports whether err asks for a newer app: the Node's client_update_required, or an answer from a
// Node above this core's level that failed to decode.
func IsUpdateRequired(err error) bool {
	var e *ClientError
	return errors.As(err, &e) && (e.Kind == ErrorUpdateRequired || e.Kind == ErrorProblem && e.Reason == string(mailmode.ReasonClientUpdateRequired))
}

// MailAccounts is GET /v1/mail/accounts. Like Swift's mailAccounts(), it raises each listed mailbox's authority epoch
// on the session, so mutations can be signed for any listed account.
func (c *Client) MailAccounts(ctx context.Context) (mailmode.MailAccountsResult, error) {
	response, err := c.execute(ctx, nodeclient.Request{Method: "GET", Path: "/v1/mail/accounts"}, true)
	if err != nil {
		return mailmode.MailAccountsResult{}, err
	}
	result, err := mailmode.ReadMailAccountsResultV1(response.Body)
	if err != nil {
		return mailmode.MailAccountsResult{}, decodeFailure(response, err)
	}
	for _, account := range result.Accounts {
		for _, assignment := range account.Assignments {
			if assignment.LogicalMailboxID == nil || assignment.AuthorityEpoch == "" {
				continue
			}
			epoch, err := strconv.ParseUint(assignment.AuthorityEpoch, 10, 64)
			if err != nil || epoch == 0 {
				return mailmode.MailAccountsResult{}, invalidResponse(fmt.Errorf("authority epoch %q", assignment.AuthorityEpoch))
			}
			c.session.SetAuthorityEpoch(*assignment.LogicalMailboxID, epoch)
		}
	}
	return result, nil
}

// MailMessage is GET /v1/mail/messages/{logical}/{id}: one message, only when it belongs to logical (another
// account's answers notFound, as an unknown one).
func (c *Client) MailMessage(ctx context.Context, id string, logical string) (mailmode.Message, error) {
	path, err := mailmode.MailMessagePath(logical, id)
	if err != nil {
		return mailmode.Message{}, invalidResponse(err)
	}
	response, err := c.execute(ctx, nodeclient.Request{Method: "GET", Path: path}, true)
	if err != nil {
		return mailmode.Message{}, err
	}
	result, err := mailmode.DecodeMessageResultV1(response.Body)
	if err != nil {
		return mailmode.Message{}, decodeFailure(response, err)
	}
	return result.Message, nil
}

// ErrAttachmentOverLimit is the cause of MailAttachment's invalidResponse when the attachment is larger than the
// limit it was read with (its answer states more, or sends more without stating a size).
var ErrAttachmentOverLimit = errors.New("mirror: attachment larger than its limit")

// MailAttachment streams GET /v1/mail/attachments/{logical}/{id} into dst, at most limit bytes; it returns the
// bytes written and the size the answer declared (-1 when none).
func (c *Client) MailAttachment(ctx context.Context, id string, logical string, dst io.Writer, limit int64) (int64, int64, error) {
	path, err := mailmode.MailAttachmentPath(logical, id)
	if err != nil {
		return 0, -1, invalidResponse(err)
	}
	if limit <= 0 || limit > maximumAttachmentBytes {
		limit = maximumAttachmentBytes
	}
	for attempt := 0; ; attempt++ {
		capped := &cappedWriter{dst: dst, left: limit}
		head, err := c.session.Stream(ctx, nodeclient.Request{Method: "GET", Path: path}, capped)
		if err == nil {
			if head.Status < 200 || head.Status > 299 {
				failure := mapStatus(head.Status)
				if attempt+1 < maximumAttempts && failure.retryable() && capped.written == 0 {
					continue
				}
				return 0, -1, failure
			}
			declared := int64(-1)
			if text := head.Header.Get("Content-Length"); text != "" {
				if value, parseErr := strconv.ParseInt(text, 10, 64); parseErr == nil {
					declared = value
				}
			}
			if capped.over && (declared < 0 || declared > limit) {
				return capped.written, declared, invalidResponse(ErrAttachmentOverLimit)
			}
			if capped.over || (declared >= 0 && capped.written != declared) {
				return capped.written, declared, invalidResponse(errors.New("attachment size"))
			}
			return capped.written, declared, nil
		}
		if capped.over {
			return capped.written, -1, invalidResponse(ErrAttachmentOverLimit)
		}
		mapped, retry := c.mapLaneError(ctx, err, nodeclient.Request{Method: "GET", Path: path}, attempt+1 < maximumAttempts && capped.written == 0)
		if retry {
			continue
		}
		return capped.written, -1, mapped
	}
}

type cappedWriter struct {
	dst     io.Writer
	left    int64
	written int64
	over    bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.left {
		w.over = true
		return 0, errors.New("mirror: attachment over its limit")
	}
	n, err := w.dst.Write(p)
	w.left -= int64(n)
	w.written += int64(n)
	return n, err
}

// MirrorCoordinates is POST /v1/mail/mirror/coordinates.
func (c *Client) MirrorCoordinates(ctx context.Context, ids []string) (mailmode.MirrorCoordinatesResult, error) {
	body, err := mailmode.EncodeMirrorCoordinatesRequestV1(mailmode.MirrorCoordinatesRequest{MessageIDs: ids})
	if err != nil {
		return mailmode.MirrorCoordinatesResult{}, invalidResponse(err)
	}
	response, err := c.execute(ctx, nodeclient.Request{Method: "POST", Path: "/v1/mail/mirror/coordinates", Body: body}, true)
	if err != nil {
		return mailmode.MirrorCoordinatesResult{}, err
	}
	result, err := mailmode.DecodeMirrorCoordinatesResultV1(response.Body)
	if err != nil {
		return mailmode.MirrorCoordinatesResult{}, decodeFailure(response, err)
	}
	return result, nil
}

// MailSnapshot is POST /v1/mail/snapshot: one account's snapshot page.
func (c *Client) MailSnapshot(ctx context.Context, request mailmode.AccountSnapshotRequest) (mailmode.SnapshotPage, error) {
	body, err := mailmode.EncodeAccountSnapshotRequestV1(request)
	if err != nil {
		return mailmode.SnapshotPage{}, invalidResponse(err)
	}
	response, err := c.execute(ctx, nodeclient.Request{Method: "POST", Path: "/v1/mail/snapshot", Body: body}, true)
	if err != nil {
		return mailmode.SnapshotPage{}, err
	}
	page, err := mailmode.DecodeSnapshotPageV1(response.Body)
	if err != nil {
		return mailmode.SnapshotPage{}, decodeFailure(response, err)
	}
	return page, nil
}

// MailboxPage is POST /v1/mail/mailbox-page: one provider mailbox's page, newest received first, below the request's
// edge or after its cursor (Protocol/node-sync-v1/mail-mode.md, "Mailbox pages"). Ask only a Node that lists
// mail_mailbox_pages.v1 (SupportsMailboxPages); an older one answers 404 (ErrorNotFound).
func (c *Client) MailboxPage(ctx context.Context, request mailmode.MailboxPageRequest) (mailmode.SnapshotPage, error) {
	body, err := mailmode.EncodeMailboxPageRequestV1(request)
	if err != nil {
		return mailmode.SnapshotPage{}, invalidResponse(err)
	}
	response, err := c.execute(ctx, nodeclient.Request{Method: "POST", Path: "/v1/mail/mailbox-page", Body: body}, true)
	if err != nil {
		return mailmode.SnapshotPage{}, err
	}
	page, err := mailmode.DecodeSnapshotPageV1(response.Body)
	if err != nil {
		return mailmode.SnapshotPage{}, decodeFailure(response, err)
	}
	return page, nil
}

// ViewPage is POST /v1/mail/view-page: one provider account's messages matching a view's filter, newest received
// first, below the request's edge or after its cursor (Protocol/node-sync-v1/mail-mode.md, "View pages"). Ask only a
// Node that lists mail_view_pages.v1 (SupportsViewPages); an older one answers 404 (ErrorNotFound).
func (c *Client) ViewPage(ctx context.Context, request mailmode.ViewPageRequest) (mailmode.SnapshotPage, error) {
	body, err := mailmode.EncodeViewPageRequestV1(request)
	if err != nil {
		return mailmode.SnapshotPage{}, invalidResponse(err)
	}
	response, err := c.execute(ctx, nodeclient.Request{Method: "POST", Path: "/v1/mail/view-page", Body: body}, true)
	if err != nil {
		return mailmode.SnapshotPage{}, err
	}
	page, err := mailmode.DecodeSnapshotPageV1(response.Body)
	if err != nil {
		return mailmode.SnapshotPage{}, decodeFailure(response, err)
	}
	return page, nil
}

// MailDeltas is POST /v1/mail/deltas: every account's changes after cursor.
func (c *Client) MailDeltas(ctx context.Context, after string, limit int) (mailmode.MailDeltaPage, error) {
	if limit < 1 || limit > int(mailmode.MaxPageSize) {
		return mailmode.MailDeltaPage{}, clientError(ErrorInvalidResponse)
	}
	body, err := mailmode.EncodeDeltaRequestV1(mailmode.DeltaRequest{After: after, Limit: uint16(limit), CalendarFlags: c.CalendarFlags()})
	if err != nil {
		return mailmode.MailDeltaPage{}, invalidResponse(err)
	}
	response, err := c.execute(ctx, nodeclient.Request{Method: "POST", Path: "/v1/mail/deltas", Body: body}, true)
	if err != nil {
		return mailmode.MailDeltaPage{}, err
	}
	// A change of a kind this core does not know is left out and the page's cursor still moves (issue #22).
	page, _, err := mailmode.ReadMailDeltaPageV1(response.Body)
	if err != nil {
		return mailmode.MailDeltaPage{}, decodeFailure(response, err)
	}
	return page, nil
}

// MailDeltasWaiting is MailDeltas held by the Node while the page is empty, for up to waitMilliseconds (clamped to
// the Node's maximum; 0, an empty cursor or a Node whose capability read didn't list mail_deltas_wait.v1 read at
// once). The held read yields the lane to any other request (ErrRequestYielded → cancelledAfterDispatch) and is
// never retried on its own, nor without its wait: a refusal is the caller's.
func (c *Client) MailDeltasWaiting(ctx context.Context, after string, limit int, waitMilliseconds int) (mailmode.MailDeltaPage, error) {
	if limit < 1 || limit > int(mailmode.MaxPageSize) {
		return mailmode.MailDeltaPage{}, clientError(ErrorInvalidResponse)
	}
	wait := min(max(waitMilliseconds, 0), mailmode.MaxDeltaWaitMilliseconds)
	if wait == 0 || after == "" || !c.listed(mailmode.MailDeltasWaitCapability) {
		return c.MailDeltas(ctx, after, limit)
	}
	body, err := mailmode.EncodeDeltaRequestV1(mailmode.DeltaRequest{After: after, Limit: uint16(limit), WaitMilliseconds: uint32(wait)})
	if err != nil {
		return mailmode.MailDeltaPage{}, invalidResponse(err)
	}
	response, err := c.execute(ctx, nodeclient.Request{Method: "POST", Path: "/v1/mail/deltas", Body: body,
		LongPoll: millis(wait)}, false)
	if err != nil {
		return mailmode.MailDeltaPage{}, err
	}
	// A change of a kind this core does not know is left out and the page's cursor still moves (issue #22).
	page, _, err := mailmode.ReadMailDeltaPageV1(response.Body)
	if err != nil {
		// A held read the Node answered 200 with a page this client can't read: the read fails and long-polling
		// stays on.
		return mailmode.MailDeltaPage{}, decodeFailure(response, err)
	}
	return page, nil
}

// WaitRefused reports whether this client's Node doesn't hold delta reads: no capability read of this client listed
// mail_deltas_wait.v1, so MailDeltasWaiting read at once.
func (c *Client) WaitRefused() bool { return !c.listed(mailmode.MailDeltasWaitCapability) }

// listed is whether this client's last capability read listed feature (none yet: not listed).
func (c *Client) listed(feature string) bool {
	features := c.features.Load()
	return features != nil && slices.Contains(*features, feature)
}

// Capabilities is GET /v1/capabilities.
func (c *Client) Capabilities(ctx context.Context) (mailmode.NodeCapabilities, error) {
	response, err := c.execute(ctx, nodeclient.Request{Method: "GET", Path: "/v1/capabilities"}, true)
	if err != nil {
		return mailmode.NodeCapabilities{}, err
	}
	value, err := mailmode.ReadNodeCapabilitiesV1(response.Body)
	if err != nil {
		return mailmode.NodeCapabilities{}, decodeFailure(response, err)
	}
	features := append([]string(nil), value.Features...)
	c.features.Store(&features)
	if hook := c.onFeatures.Load(); hook != nil {
		(*hook)(append([]string(nil), features...))
	}
	return value, nil
}

// inheritFeatures takes previous's capability read when this client has made no read of its own (a client the
// mirror's loop hands over for the same Node).
func (c *Client) inheritFeatures(previous *Client) {
	if previous == nil || previous == c {
		return
	}
	if features := previous.features.Load(); features != nil {
		c.features.CompareAndSwap(nil, features)
	}
}

// CalendarFlags is whether delta reads ask the Node to mark calendar mail: a capability read this client made
// listed mail_deltas_calendar.v1. It never reads the capabilities itself.
func (c *Client) CalendarFlags() bool { return c.listed(mailmode.MailDeltasCalendarCapability) }

// hasFeature is whether the Node lists feature; a Node without the route (404) has none.
func (c *Client) hasFeature(ctx context.Context, feature string) (bool, error) {
	value, err := c.Capabilities(ctx)
	if IsKind(err, ErrorNotFound) {
		c.features.Store(&[]string{})
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, listed := range value.Features {
		if listed == feature {
			return true, nil
		}
	}
	return false, nil
}

// SupportsMailDeltasWait is whether the Node holds delta reads (its capability list names mail_deltas_wait.v1).
func (c *Client) SupportsMailDeltasWait(ctx context.Context) (bool, error) {
	return c.hasFeature(ctx, mailmode.MailDeltasWaitCapability)
}

// SupportsMailUnreadCounts is whether the Node reports unread counts.
func (c *Client) SupportsMailUnreadCounts(ctx context.Context) (bool, error) {
	return c.hasFeature(ctx, mailmode.MailUnreadCountsCapability)
}

// SupportsMailboxPages is whether the Node pages one provider mailbox (POST /v1/mail/mailbox-page).
func (c *Client) SupportsMailboxPages(ctx context.Context) (bool, error) {
	return c.hasFeature(ctx, mailmode.MailMailboxPagesCapability)
}

// pagesMailboxes is SupportsMailboxPages without a capability read when this client's last one (or the one the
// mirror's loop handed over) listed the route; a Node that didn't is asked again, as it may have been upgraded.
func (c *Client) pagesMailboxes(ctx context.Context) (bool, error) {
	if c.listed(mailmode.MailMailboxPagesCapability) {
		return true, nil
	}
	return c.SupportsMailboxPages(ctx)
}

// SupportsViewPages is whether the Node pages a view of a provider account (POST /v1/mail/view-page).
func (c *Client) SupportsViewPages(ctx context.Context) (bool, error) {
	return c.hasFeature(ctx, mailmode.MailViewPagesCapability)
}

// pagesViews is SupportsViewPages without a capability read when this client's last one (or the one the mirror's loop
// handed over) listed the route; a Node that didn't is asked again, as it may have been upgraded.
func (c *Client) pagesViews(ctx context.Context) (bool, error) {
	if c.listed(mailmode.MailViewPagesCapability) {
		return true, nil
	}
	return c.SupportsViewPages(ctx)
}

// MailUnreadCounts is GET /v1/mail/unread-counts, or, from a Node whose last capability list named
// mail_unread_conversations.v1, GET /v1/mail/unread-counts/conversations: each inbox with its unread conversations
// (the scroll-past-window design, decision 5). A Node that no longer serves that route is read the plain way.
func (c *Client) MailUnreadCounts(ctx context.Context) (mailmode.MailUnreadCounts, error) {
	path := "/v1/mail/unread-counts"
	if c.listed(mailmode.MailUnreadConversationsCapability) {
		path = "/v1/mail/unread-counts/conversations"
	}
	response, err := c.execute(ctx, nodeclient.Request{Method: "GET", Path: path}, true)
	if IsKind(err, ErrorNotFound) && path != "/v1/mail/unread-counts" {
		response, err = c.execute(ctx, nodeclient.Request{Method: "GET", Path: "/v1/mail/unread-counts"}, true)
	}
	if err != nil {
		return mailmode.MailUnreadCounts{}, err
	}
	value, err := mailmode.DecodeMailUnreadCountsV1(response.Body)
	if err != nil {
		return mailmode.MailUnreadCounts{}, decodeFailure(response, err)
	}
	return value, nil
}

func millis(ms int) time.Duration { return time.Duration(ms) * time.Millisecond }
