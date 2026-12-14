package nodetest

import (
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// FeatureMailViewPages is the capability of POST /v1/mail/view-page (mailmode.MailViewPagesCapability).
const FeatureMailViewPages = mailmode.MailViewPagesCapability

// SetViewPages lists mail_view_pages.v1 and serves POST /v1/mail/view-page; off (the default) is a Node without the
// route, which answers 404.
func (n *Node) SetViewPages(value bool) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.viewPages = value
}

// ViewPageCalls is how many view-page reads the Node has answered.
func (n *Node) ViewPageCalls() int {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	return n.mail.viewPageCalls
}

// serveViewPage pages one provider account's messages that match a view's filter like the Node
// (Protocol/node-sync-v1/mail-mode.md, "View pages"): flagged (a membership flagged), unseen (a membership at the
// filter's path neither seen nor deleted) or thread (a Message-ID, In-Reply-To or References entry, normalized, among
// the roots), newest received first then by ID, strictly below before or after the cursor. The cursor binds the
// account, the filter and the limit; a listed account is the principal's, any other is unauthorized. Unlike the Node
// it has no byte budget, and it matches the path exactly.
func (n *Node) serveViewPage(writer http.ResponseWriter, body []byte) {
	s := &n.mail
	s.mu.Lock()
	serves := s.viewPages
	s.mu.Unlock()
	if !serves {
		writeStatus(writer, http.StatusNotFound, nil, nil)
		return
	}
	request, err := mailmode.DecodeViewPageRequestV1(body)
	if err != nil {
		writeProblem(writer, ProblemInvalidRequest, "")
		return
	}
	logical := request.LogicalMailboxID
	s.mu.Lock()
	defer s.mu.Unlock()
	s.viewPageCalls++
	if !slices.Contains(s.listed, logical) {
		writeProblem(writer, ProblemUnauthorized, "")
		return
	}
	filter := request.Filter
	matches := func(stored *storedMessage) bool {
		switch filter.Kind {
		case mailmode.ViewFilterFlagged:
			return slices.ContainsFunc(stored.memberships, func(m Membership) bool { return slices.Contains(m.Flags, "flagged") })
		case mailmode.ViewFilterUnseen:
			return slices.ContainsFunc(stored.memberships, func(m Membership) bool {
				return m.Path == filter.MailboxPath && !slices.Contains(m.Flags, "seen") && !slices.Contains(m.Flags, "deleted")
			})
		case mailmode.ViewFilterThread:
			var ids []string
			if stored.rfcMessageID != nil {
				ids = append(ids, *stored.rfcMessageID)
			}
			ids = append(append(ids, stored.message.InReplyTo...), stored.message.References...)
			return slices.ContainsFunc(ids, func(id string) bool {
				_, found := slices.BinarySearch(filter.Roots, mailmode.NormalizedViewRoot(id))
				return found
			})
		}
		return false
	}
	var view []*storedMessage
	for _, stored := range s.messages {
		if stored.logical == logical && matches(stored) {
			view = append(view, stored)
		}
	}
	binding := strings.Join([]string{identity.EncodeLogicalMailboxID(logical), string(filter.Kind), filter.MailboxPath,
		strings.Join(filter.Roots, ","), strconv.Itoa(int(request.Limit))}, "|")
	var boundary *mailboxPageBoundaryWire
	if request.Before != nil {
		boundary = &mailboxPageBoundaryWire{ReceivedAt: request.Before.ReceivedAt, MessageID: request.Before.MessageID}
	}
	if request.After != "" {
		rest, ok := strings.CutPrefix(request.After, "view|"+binding+"|")
		parts := strings.SplitN(rest, "|", 2)
		if !ok || len(parts) != 2 {
			writeProblem(writer, ProblemStaleCursor, "")
			return
		}
		boundary = &mailboxPageBoundaryWire{ReceivedAt: parts[0], MessageID: parts[1]}
	}
	sort.Slice(view, func(i, j int) bool {
		if view[i].message.ReceivedAt != view[j].message.ReceivedAt {
			return view[i].message.ReceivedAt > view[j].message.ReceivedAt
		}
		return view[i].message.ID < view[j].message.ID
	})
	var below []*storedMessage
	for _, stored := range view {
		at, id := stored.message.ReceivedAt, stored.message.ID
		if boundary == nil || at < boundary.ReceivedAt || at == boundary.ReceivedAt && id > boundary.MessageID {
			below = append(below, stored)
		}
	}
	page := below[:min(len(below), int(request.Limit))]
	messages := make([]Message, len(page))
	for index, stored := range page {
		messages[index] = pageMessage(stored)
		s.served = append(s.served, stored.message.ID)
	}
	next := ""
	if len(page) < len(below) {
		last := page[len(page)-1].message
		next = "view|" + binding + "|" + last.ReceivedAt + "|" + last.ID
	}
	writeJSON(writer, canonicalJSON(snapshotPageWire{Kind: "node-sync.snapshot-page.v1", Messages: messages, NextCursor: next, Revision: strconv.Itoa(s.sequence + 1)}))
}
