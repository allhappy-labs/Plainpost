package compose

import (
	"strconv"
	"strings"
)

// DraftRevisionHeader names a draft's server copy's revision (conversation-state design §3.5, Protocol/draft-sync-v1):
// a Direct save appends its copy with this header, and the next save checks the copies' values before it replaces
// one. Only a Drafts copy carries it: a sent message, a Node save and a draft-render-v1 render never do.
const DraftRevisionHeader = "X-Plainpost-Draft-Revision"

// WithDraftRevision is m with `X-Plainpost-Draft-Revision: <revision>` after its Message-ID line (at the end of the
// headers when it has none). The body and the envelope are unchanged.
func WithDraftRevision(m Message, revision int64) Message {
	line := DraftRevisionHeader + ": " + strconv.FormatInt(revision, 10)
	lines := strings.Split(m.Headers, "\r\n")
	at := len(lines)
	for i, existing := range lines {
		if strings.HasPrefix(strings.ToLower(existing), "message-id:") {
			at = i + 1
			break
		}
	}
	lines = append(lines[:at], append([]string{line}, lines[at:]...)...)
	m.Headers = strings.Join(lines, "\r\n")
	return m
}
