package nodetest

import (
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// FeatureMailMailboxPages is the capability of POST /v1/mail/mailbox-page (clientapi.MailMailboxPagesCapability).
const FeatureMailMailboxPages = "mail_mailbox_pages.v1"

// mailboxPageRequestWire is clientapi/mail_mailbox_page_codec.go's.
type mailboxPageRequestWire struct {
	After            string                   `json:"after,omitempty"`
	Before           *mailboxPageBoundaryWire `json:"before,omitempty"`
	Kind             string                   `json:"kind"`
	Limit            uint16                   `json:"limit"`
	LogicalMailboxID string                   `json:"logicalMailboxID"`
	MailboxPath      string                   `json:"mailboxPath"`
}

type mailboxPageBoundaryWire struct {
	MessageID  string `json:"messageID"`
	ReceivedAt string `json:"receivedAt"`
}

// SetMailboxPages lists mail_mailbox_pages.v1 and serves POST /v1/mail/mailbox-page; off (the default) is a Node
// without the route, which answers 404.
func (n *Node) SetMailboxPages(value bool) {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	n.mail.mailboxPages = value
}

// MailboxPageCalls is how many mailbox-page reads the Node has answered.
func (n *Node) MailboxPageCalls() int {
	n.mail.mu.Lock()
	defer n.mail.mu.Unlock()
	return n.mail.mailboxPageCalls
}

// serveMailboxPage pages one provider mailbox like the Node (Protocol/node-sync-v1/mail-mode.md, "Mailbox pages"):
// the account's messages with a membership at that path, newest received first then by ID, strictly below before
// or after the cursor. The cursor binds the account, the path, the limit and the folder's UIDVALIDITY (its epoch);
// a listed account is the principal's, any other is unauthorized. Unlike the Node it has no byte budget, and it
// matches the path exactly (the Node takes INBOX in any case), so tests see the spelling the core asks for.
func (n *Node) serveMailboxPage(writer http.ResponseWriter, body []byte) {
	s := &n.mail
	s.mu.Lock()
	serves := s.mailboxPages
	s.mu.Unlock()
	if !serves {
		writeStatus(writer, http.StatusNotFound, nil, nil)
		return
	}
	var w mailboxPageRequestWire
	if !readJSON(writer, body, &w) {
		return
	}
	logical, err := identity.ParseLogicalMailboxID(w.LogicalMailboxID)
	if err != nil || w.Kind != "node-sync.mailbox-page-request.v1" || w.Limit == 0 || w.Limit > 200 || w.MailboxPath == "" || w.After != "" && w.Before != nil {
		writeProblem(writer, ProblemInvalidRequest, "")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mailboxPageCalls++
	listed := false
	for _, candidate := range s.listed {
		listed = listed || candidate == logical
	}
	if !listed {
		writeProblem(writer, ProblemUnauthorized, "")
		return
	}
	var validity uint32
	var folder []*storedMessage
	for _, stored := range s.messages {
		if stored.logical != logical {
			continue
		}
		for _, membership := range stored.memberships {
			if membership.Path == w.MailboxPath {
				validity = membership.UIDValidity
				folder = append(folder, stored)
				break
			}
		}
	}
	binding := strings.Join([]string{identity.EncodeLogicalMailboxID(logical), w.MailboxPath, strconv.Itoa(int(w.Limit)), strconv.FormatUint(uint64(validity), 10)}, "|")
	var boundary *mailboxPageBoundaryWire
	if w.Before != nil {
		boundary = w.Before
	}
	if w.After != "" {
		rest, ok := strings.CutPrefix(w.After, "page|"+binding+"|")
		parts := strings.SplitN(rest, "|", 2)
		if !ok || len(parts) != 2 {
			writeProblem(writer, ProblemStaleCursor, "")
			return
		}
		boundary = &mailboxPageBoundaryWire{ReceivedAt: parts[0], MessageID: parts[1]}
	}
	sort.Slice(folder, func(i, j int) bool {
		if folder[i].message.ReceivedAt != folder[j].message.ReceivedAt {
			return folder[i].message.ReceivedAt > folder[j].message.ReceivedAt
		}
		return folder[i].message.ID < folder[j].message.ID
	})
	var below []*storedMessage
	for _, stored := range folder {
		at, id := stored.message.ReceivedAt, stored.message.ID
		if boundary == nil || at < boundary.ReceivedAt || at == boundary.ReceivedAt && id > boundary.MessageID {
			below = append(below, stored)
		}
	}
	page := below[:min(len(below), int(w.Limit))]
	messages := make([]Message, len(page))
	for index, stored := range page {
		messages[index] = pageMessage(stored)
		s.served = append(s.served, stored.message.ID)
	}
	next := ""
	if len(page) < len(below) {
		last := page[len(page)-1].message
		next = "page|" + binding + "|" + last.ReceivedAt + "|" + last.ID
	}
	writeJSON(writer, canonicalJSON(snapshotPageWire{Kind: "node-sync.snapshot-page.v1", Messages: messages, NextCursor: next, Revision: strconv.Itoa(s.sequence + 1)}))
}
