package mailmode

import (
	"slices"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The view-page request (node-sync.view-page-request.v1, POST /v1/mail/view-page): one provider account's messages
// that match a filter (flagged, unseen in one mailbox, or of some threads), newest received first, below a device's
// edge or after a continuation (Protocol/node-sync-v1/mail-mode.md, "View pages"; the scroll-past-window design,
// "Device views page too"). The Node's internal/node/clientapi holds the same codec; both read
// Protocol/node-sync-v1/fixtures/view-page-request-v1.json.

const viewPageRequestKind = "node-sync.view-page-request.v1"

// MailViewPagesCapability: POST /v1/mail/view-page pages a provider account's messages matching a view's filter.
const MailViewPagesCapability = "mail_view_pages.v1"

// ViewFilterKind names a view page's filter.
type ViewFilterKind string

const (
	// ViewFilterFlagged: a message with an active membership flagged (the Starred list).
	ViewFilterFlagged ViewFilterKind = "flagged"
	// ViewFilterUnseen: a message with an active membership in MailboxPath that is neither seen nor deleted (a list's
	// Unread only).
	ViewFilterUnseen ViewFilterKind = "unseen"
	// ViewFilterThread: a message whose Message-ID, In-Reply-To or a References entry, normalized, is one of Roots
	// (the Muted list).
	ViewFilterThread ViewFilterKind = "thread"
)

// ViewFilter is a view page's filter. MailboxPath is set exactly for unseen, Roots exactly for thread: sorted
// ascending, unique, each a Message-ID trimmed, without enclosing angle brackets and lowercased
// (triage.NormalizedMessageID), at most MaxViewFilterRoots.
type ViewFilter struct {
	Kind        ViewFilterKind
	MailboxPath string
	Roots       []string
}

// MaxViewFilterRoots is the most roots one thread filter names.
const MaxViewFilterRoots = nodesyncv1.MailModeViewPageFilterRootsMaxItems

// ViewPageRequest pages the messages of one provider account that match Filter. Before starts the first page strictly
// below that position (as MailboxPageRequest's); After continues from a page's NextCursor. At most one of them is set;
// neither is the newest page.
type ViewPageRequest struct {
	After            string
	Before           *MailboxPageBoundary
	Filter           ViewFilter
	Limit            uint16
	LogicalMailboxID identity.LogicalMailboxID
}

type viewFilterWire struct {
	Kind        string   `json:"kind"`
	MailboxPath string   `json:"mailboxPath,omitempty"`
	Roots       []string `json:"roots,omitempty"`
}

type viewPageRequestWire struct {
	After            string                   `json:"after,omitempty"`
	Before           *mailboxPageBoundaryWire `json:"before,omitempty"`
	Filter           viewFilterWire           `json:"filter"`
	Kind             string                   `json:"kind"`
	Limit            uint16                   `json:"limit"`
	LogicalMailboxID string                   `json:"logicalMailboxID"`
}

func DecodeViewPageRequestV1(raw []byte) (ViewPageRequest, error) {
	var w viewPageRequestWire
	if err := decodeMailModeFamily(raw, viewPageRequestKind, &w); err != nil || w.Kind != viewPageRequestKind {
		return ViewPageRequest{}, invalid("view page request")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return ViewPageRequest{}, err
	}
	v := ViewPageRequest{After: w.After, Limit: w.Limit, LogicalMailboxID: logical,
		Filter: ViewFilter{Kind: ViewFilterKind(w.Filter.Kind), MailboxPath: w.Filter.MailboxPath, Roots: w.Filter.Roots}}
	if w.Before != nil {
		v.Before = &MailboxPageBoundary{MessageID: w.Before.MessageID, ReceivedAt: w.Before.ReceivedAt}
	}
	return v, v.validate()
}

func EncodeViewPageRequestV1(v ViewPageRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	w := viewPageRequestWire{After: v.After, Kind: viewPageRequestKind, Limit: v.Limit, LogicalMailboxID: logical,
		Filter: viewFilterWire{Kind: string(v.Filter.Kind), MailboxPath: v.Filter.MailboxPath, Roots: v.Filter.Roots}}
	if v.Before != nil {
		w.Before = &mailboxPageBoundaryWire{MessageID: v.Before.MessageID, ReceivedAt: v.Before.ReceivedAt}
	}
	return encodeMailModeFamily(viewPageRequestKind, w)
}

func (v ViewPageRequest) validate() error {
	if v.LogicalMailboxID == (identity.LogicalMailboxID{}) || v.Limit == 0 || v.Limit > MaxPageSize || !validCursor(v.After) {
		return invalid("view page request")
	}
	if v.Before != nil && (v.After != "" || !validIdentifier(v.Before.MessageID) || !validTimestamp(v.Before.ReceivedAt)) {
		return invalid("view page request boundary")
	}
	return v.Filter.validate()
}

func (f ViewFilter) validate() error {
	switch f.Kind {
	case ViewFilterFlagged:
		if f.MailboxPath != "" || f.Roots != nil {
			return invalid("view page filter")
		}
	case ViewFilterUnseen:
		if !validIdentifierBound(f.MailboxPath, maxMailboxPathBytes) || f.Roots != nil {
			return invalid("view page filter")
		}
	case ViewFilterThread:
		if f.MailboxPath != "" || len(f.Roots) < nodesyncv1.MailModeViewPageFilterRootsMinItems || len(f.Roots) > MaxViewFilterRoots {
			return invalid("view page filter")
		}
		for index, root := range f.Roots {
			if !validMessageReference(root) || index > 0 && f.Roots[index-1] >= root || NormalizedViewRoot(root) != root {
				return invalid("view page filter roots")
			}
		}
	default:
		return invalid("view page filter kind")
	}
	return nil
}

// NormalizedViewRoot is a Message-ID as a thread filter names it: trimmed of ASCII spaces and tabs, without every
// enclosing pair of angle brackets, ASCII lowercased. The Node compares a message's Message-ID, In-Reply-To and
// References entries so; the core's roots (triage.NormalizedMessageID) lowercase by Unicode, so a root with a
// non-ASCII letter matches only mail spelling it in lowercase already.
func NormalizedViewRoot(value string) string {
	id := trimViewRoot(value)
	for len(id) >= 2 && id[0] == '<' && id[len(id)-1] == '>' {
		id = trimViewRoot(id[1 : len(id)-1])
	}
	out := []byte(id)
	for index, character := range out {
		if character >= 'A' && character <= 'Z' {
			out[index] = character + ('a' - 'A')
		}
	}
	return string(out)
}

func trimViewRoot(value string) string {
	start, end := 0, len(value)
	for start < end && (value[start] == ' ' || value[start] == '\t') {
		start++
	}
	for end > start && (value[end-1] == ' ' || value[end-1] == '\t') {
		end--
	}
	return value[start:end]
}

// ViewFilterRoots are roots as a thread filter names them: each NormalizedViewRoot, the blank and too long ones
// left out, sorted and unique.
func ViewFilterRoots(roots []string) []string {
	out := make([]string, 0, len(roots))
	for _, root := range roots {
		if normalized := NormalizedViewRoot(root); validMessageReference(normalized) {
			out = append(out, normalized)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
