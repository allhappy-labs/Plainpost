package ffi

import (
	"encoding/json"
	"math"
	"strconv"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// The search page's response, written by hand (P5-S2c). encoding/json re-validates the output of every
// MarshalJSON it meets, and the generated types nest them (the result's variant, its fixed kind, each hit's
// variant and kind), so a 50-hit page was scanned about four times: half of a page's ABI cost. These writers
// produce exactly json.Marshal's bytes (the tests compare them on the vectors' pages and on hostile strings), so
// nothing on the wire changes.

// encodeSearchResponse is encodeResponse for an ok SearchResult.
func encodeSearchResponse(result *api.SearchResult) []byte {
	b := make([]byte, 0, 1024+768*len(result.Hits))
	b = append(b, `{"ok":true,"result":{"kind":"SearchResult","parsedQuery":`...)
	b = appendMarshal(b, result.ParsedQuery)
	b = append(b, `,"mode":`...)
	b = appendJSONString(b, string(result.Mode))
	b = append(b, `,"scope":`...)
	b = appendMarshal(b, result.Scope)
	b = append(b, `,"hits":`...)
	if result.Hits == nil {
		b = append(b, "null"...)
	} else {
		b = append(b, '[')
		for i, hit := range result.Hits {
			if i > 0 {
				b = append(b, ',')
			}
			switch {
			case hit.MessageSearchHit != nil:
				b = appendMessageSearchHit(b, hit.MessageSearchHit)
			case hit.ConversationSearchHit != nil:
				b = appendConversationSearchHit(b, hit.ConversationSearchHit)
			default:
				b = appendMarshal(b, hit)
			}
		}
		b = append(b, ']')
	}
	if result.NextCursor != nil {
		b = append(b, `,"nextCursor":`...)
		b = appendJSONString(b, *result.NextCursor)
	}
	b = append(b, `,"indexRevision":`...)
	b = appendJSONString(b, result.IndexRevision)
	return append(b, "}}"...)
}

func appendMessageSearchHit(b []byte, h *api.MessageSearchHit) []byte {
	b = append(b, `{"kind":"message","stableID":`...)
	b = appendJSONString(b, h.StableID)
	b = append(b, `,"messageID":`...)
	b = appendJSONString(b, h.MessageID)
	b = append(b, `,"threadID":`...)
	b = appendJSONString(b, h.ThreadID)
	b = append(b, `,"accountID":`...)
	b = appendJSONString(b, h.AccountID)
	b = append(b, `,"sender":`...)
	b = appendJSONString(b, h.Sender)
	if h.SenderDisplayName != nil {
		b = append(b, `,"senderDisplayName":`...)
		b = appendJSONString(b, *h.SenderDisplayName)
	}
	b = append(b, `,"recipients":`...)
	b = appendStrings(b, h.Recipients)
	b = append(b, `,"subject":`...)
	b = appendJSONString(b, h.Subject)
	if h.SentAt != nil {
		b = append(b, `,"sentAt":`...)
		b = appendJSONFloat(b, *h.SentAt)
	}
	b = append(b, `,"snippet":`...)
	b = appendSnippet(b, h.Snippet)
	if h.SubjectSnippet != nil {
		b = append(b, `,"subjectSnippet":`...)
		b = appendSnippet(b, *h.SubjectSnippet)
	}
	b = append(b, `,"isUnread":`...)
	b = strconv.AppendBool(b, h.IsUnread)
	b = append(b, `,"isFlagged":`...)
	b = strconv.AppendBool(b, h.IsFlagged)
	b = append(b, `,"isDelegated":`...)
	b = strconv.AppendBool(b, h.IsDelegated)
	b = append(b, `,"mailboxIDs":`...)
	b = appendStrings(b, h.MailboxIDs)
	b = append(b, `,"hasAttachments":`...)
	b = strconv.AppendBool(b, h.HasAttachments)
	b = append(b, `,"hasDocuments":`...)
	b = strconv.AppendBool(b, h.HasDocuments)
	return append(b, '}')
}

func appendConversationSearchHit(b []byte, h *api.ConversationSearchHit) []byte {
	b = append(b, `{"kind":"conversation","stableID":`...)
	b = appendJSONString(b, h.StableID)
	b = append(b, `,"threadID":`...)
	b = appendJSONString(b, h.ThreadID)
	b = append(b, `,"accountID":`...)
	b = appendJSONString(b, h.AccountID)
	b = append(b, `,"bestMatchingMessageID":`...)
	b = appendJSONString(b, h.BestMatchingMessageID)
	b = append(b, `,"subject":`...)
	b = appendJSONString(b, h.Subject)
	b = append(b, `,"participants":`...)
	b = appendStrings(b, h.Participants)
	if h.LatestActivity != nil {
		b = append(b, `,"latestActivity":`...)
		b = appendJSONFloat(b, *h.LatestActivity)
	}
	b = append(b, `,"snippet":`...)
	b = appendSnippet(b, h.Snippet)
	if h.SubjectSnippet != nil {
		b = append(b, `,"subjectSnippet":`...)
		b = appendSnippet(b, *h.SubjectSnippet)
	}
	b = append(b, `,"matchingMessageCount":`...)
	b = strconv.AppendInt(b, h.MatchingMessageCount, 10)
	b = append(b, `,"totalMessageCount":`...)
	b = strconv.AppendInt(b, h.TotalMessageCount, 10)
	b = append(b, `,"receivedMessageCount":`...)
	b = strconv.AppendInt(b, h.ReceivedMessageCount, 10)
	b = append(b, `,"unreadMessageCount":`...)
	b = strconv.AppendInt(b, h.UnreadMessageCount, 10)
	b = append(b, `,"hasAttachments":`...)
	b = strconv.AppendBool(b, h.HasAttachments)
	b = append(b, `,"hasDocuments":`...)
	b = strconv.AppendBool(b, h.HasDocuments)
	if h.BestMatchSender != nil {
		b = append(b, `,"bestMatchSender":`...)
		b = appendJSONString(b, *h.BestMatchSender)
	}
	if h.BestMatchSenderDisplayName != nil {
		b = append(b, `,"bestMatchSenderDisplayName":`...)
		b = appendJSONString(b, *h.BestMatchSenderDisplayName)
	}
	return append(b, '}')
}

func appendSnippet(b []byte, s api.SearchSnippet) []byte {
	b = append(b, `{"text":`...)
	b = appendJSONString(b, s.Text)
	b = append(b, `,"highlights":`...)
	if s.Highlights == nil {
		return append(b, "null}"...)
	}
	b = append(b, '[')
	for i, r := range s.Highlights {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, `{"location":`...)
		b = strconv.AppendInt(b, r.Location, 10)
		b = append(b, `,"length":`...)
		b = strconv.AppendInt(b, r.Length, 10)
		b = append(b, '}')
	}
	return append(b, "]}"...)
}

func appendStrings(b []byte, values []string) []byte {
	if values == nil {
		return append(b, "null"...)
	}
	b = append(b, '[')
	for i, v := range values {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendJSONString(b, v)
	}
	return append(b, ']')
}

// appendMarshal is json.Marshal for the page's small members (the parsed query, the scope); they can't fail.
func appendMarshal(b []byte, v any) []byte {
	out, err := json.Marshal(v)
	if err != nil {
		panic(err) // a plain value of the generated types; dispatch's recover answers it as a panic
	}
	return append(b, out...)
}

const hexDigits = "0123456789abcdef"

// appendJSONString is encoding/json's string: HTML-safe (<, > and & escaped), U+2028 and U+2029 escaped. A string
// with invalid UTF-8 is json.Marshal's own: Go releases differ on it (1.26.0 writes the \ufffd escape, 1.26.10 the
// character), and such text is rare enough not to need speed.
func appendJSONString(b []byte, s string) []byte {
	if !utf8.ValidString(s) {
		return appendMarshal(b, s)
	}
	b = append(b, '"')
	start := 0
	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' && c != '<' && c != '>' && c != '&' {
				i++
				continue
			}
			b = append(b, s[start:i]...)
			switch c {
			case '"', '\\':
				b = append(b, '\\', c)
			case '\b':
				b = append(b, '\\', 'b')
			case '\f':
				b = append(b, '\\', 'f')
			case '\n':
				b = append(b, '\\', 'n')
			case '\r':
				b = append(b, '\\', 'r')
			case '\t':
				b = append(b, '\\', 't')
			default:
				b = append(b, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == 0x2028 || r == 0x2029 { // LINE SEPARATOR, PARAGRAPH SEPARATOR
			b = append(b, s[start:i]...)
			b = append(b, '\\', 'u', '2', '0', '2', hexDigits[r&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	b = append(b, s[start:]...)
	return append(b, '"')
}

// searchPageEncodable reports whether every float on the page is finite: json.Marshal refuses NaN and the
// infinities, so such a page (none in practice) takes json.Marshal's path and its failure.
func searchPageEncodable(result *api.SearchResult) bool {
	finite := func(f *float64) bool { return f == nil || !(math.IsNaN(*f) || math.IsInf(*f, 0)) }
	for _, hit := range result.Hits {
		if m := hit.MessageSearchHit; m != nil && !finite(m.SentAt) {
			return false
		}
		if c := hit.ConversationSearchHit; c != nil && !finite(c.LatestActivity) {
			return false
		}
	}
	return true
}

// appendJSONFloat is encoding/json's float64 for a finite f (ES6 number formatting).
func appendJSONFloat(b []byte, f float64) []byte {
	abs := math.Abs(f)
	format := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		format = 'e'
	}
	b = strconv.AppendFloat(b, f, format, -1, 64)
	if format == 'e' {
		// clean up e-09 to e-9
		n := len(b)
		if n >= 4 && b[n-4] == 'e' && b[n-3] == '-' && b[n-2] == '0' {
			b[n-2] = b[n-1]
			b = b[:n-1]
		}
	}
	return b
}

// callResultEvent is json.Marshal of the CallResult event for response, with the response written by
// encodeResponse (a search page by hand) and inserted rather than re-validated.
func callResultEvent(seq int64, callID uint64, response api.ResponseEnvelope) []byte {
	return callResultEventBody(seq, callID, encodeResponse(response))
}

// callResultEventBody is callResultEvent around a response already encoded (encodeResponse's bytes).
func callResultEventBody(seq int64, callID uint64, body []byte) []byte {
	b := make([]byte, 0, len(body)+80)
	b = append(b, `{"seq":`...)
	b = strconv.AppendInt(b, seq, 10)
	b = append(b, `,"event":{"kind":"CallResult","callID":`...)
	b = strconv.AppendInt(b, int64(callID), 10)
	b = append(b, `,"response":`...)
	b = append(b, body...)
	return append(b, "}}"...)
}
