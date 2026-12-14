package clientapi

import "github.com/allhappy-labs/plainpost/services/protocol/identity"

// The mailbox-page request (node-sync.mailbox-page-request.v1, POST /v1/mail/mailbox-page): one provider mailbox's
// mail, newest received first, below a device's edge or after a continuation. The core's
// core/nodeclient/wire/mailmode holds the same codec; both read Protocol/node-sync-v1/fixtures/mailbox-page-request-v1.json.

const mailboxPageRequestKind = "node-sync.mailbox-page-request.v1"

// MailboxPageBoundary is a position in a mailbox page's order (receivedAt newest first, then message ID): the
// receivedAt of a served message (RFC 3339 UTC, to the second) and its message ID.
type MailboxPageBoundary struct {
	MessageID  string
	ReceivedAt string
}

// MailboxPageRequest pages the messages of one provider mailbox (MailboxPath, as mirror coordinates and unread
// counts name it) of one provider account. Before starts the first page strictly below that position; After
// continues from a page's NextCursor. At most one of them is set; neither is the mailbox's newest page.
type MailboxPageRequest struct {
	After            string
	Before           *MailboxPageBoundary
	Limit            uint16
	LogicalMailboxID identity.LogicalMailboxID
	MailboxPath      string
}

type mailboxPageBoundaryWire struct {
	MessageID  string `json:"messageID"`
	ReceivedAt string `json:"receivedAt"`
}

type mailboxPageRequestWire struct {
	After            string                   `json:"after,omitempty"`
	Before           *mailboxPageBoundaryWire `json:"before,omitempty"`
	Kind             string                   `json:"kind"`
	Limit            uint16                   `json:"limit"`
	LogicalMailboxID string                   `json:"logicalMailboxID"`
	MailboxPath      string                   `json:"mailboxPath"`
}

func DecodeMailboxPageRequestV1(raw []byte) (MailboxPageRequest, error) {
	var w mailboxPageRequestWire
	if err := decodeMailModeFamily(raw, mailboxPageRequestKind, &w); err != nil || w.Kind != mailboxPageRequestKind {
		return MailboxPageRequest{}, invalid("mailbox page request")
	}
	logical, err := DecodeLogicalMailboxIDV1(w.LogicalMailboxID)
	if err != nil {
		return MailboxPageRequest{}, err
	}
	v := MailboxPageRequest{After: w.After, Limit: w.Limit, LogicalMailboxID: logical, MailboxPath: w.MailboxPath}
	if w.Before != nil {
		v.Before = &MailboxPageBoundary{MessageID: w.Before.MessageID, ReceivedAt: w.Before.ReceivedAt}
	}
	return v, v.validate()
}

func EncodeMailboxPageRequestV1(v MailboxPageRequest) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	logical, err := encodeLogicalMailboxIDV1(v.LogicalMailboxID)
	if err != nil {
		return nil, err
	}
	w := mailboxPageRequestWire{After: v.After, Kind: mailboxPageRequestKind, Limit: v.Limit, LogicalMailboxID: logical, MailboxPath: v.MailboxPath}
	if v.Before != nil {
		w.Before = &mailboxPageBoundaryWire{MessageID: v.Before.MessageID, ReceivedAt: v.Before.ReceivedAt}
	}
	return encodeMailModeFamily(mailboxPageRequestKind, w)
}

func (v MailboxPageRequest) validate() error {
	if v.LogicalMailboxID == (identity.LogicalMailboxID{}) || !validIdentifierBound(v.MailboxPath, maxMailboxPathBytes) || v.Limit == 0 || v.Limit > MaxPageSize || !validCursor(v.After) {
		return invalid("mailbox page request")
	}
	if v.Before != nil && (v.After != "" || !validIdentifier(v.Before.MessageID) || !validTimestamp(v.Before.ReceivedAt)) {
		return invalid("mailbox page request boundary")
	}
	return nil
}
