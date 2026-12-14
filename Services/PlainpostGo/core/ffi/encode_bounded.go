package ffi

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// The reply bound, held while the reply is written (issue #7). encodeResponse builds a MessagesResult whole, and
// each generated MarshalJSON layer (the result's variant, its fixed kind, the envelope) copies and re-validates it:
// a 20 MB read allocated about 400 MB before the bound refused it, and an iPhone's 501 MB one aborted the process.
// The results whose size grows with the mail read (a list of message summaries, with their bodies) are written here
// a message at a time instead, and the writing stops at the first message that passes the bound. Every other
// response is small or has its own page bound, and is checked once encoded.

// encodeBoundedResponse is encodeResponse's bytes and true when they're at most limit; false, and no bytes, once
// they would pass it. A MessagesResult, ThreadDetailResult or ConversationOpenResult never costs much more than limit to refuse: what was
// written stops growing at limit, and its own copy (boundedWriter.bytes) is made only for a reply that fits.
func encodeBoundedResponse(response api.ResponseEnvelope, limit int) ([]byte, bool) {
	if response.Ok && response.Error == nil && response.Result != nil {
		var w *boundedWriter
		switch r := response.Result; {
		case r.MessagesResult != nil:
			w = &boundedWriter{limit: limit}
			w.write(`{"ok":true,"result":{"kind":"MessagesResult","messages":`)
			writeItems(w, r.MessagesResult.Messages)
			if next := r.MessagesResult.Next; next != nil { // client-runtime C1's cursor
				encoded, err := json.Marshal(*next)
				w.failed = w.failed || err != nil
				w.write(`,"next":` + string(encoded))
			}
			w.member("bodyRefs", len(r.MessagesResult.BodyRefs) > 0, r.MessagesResult.BodyRefs) // issue 91
			w.write(`}}`)
		case r.ThreadDetailResult != nil:
			w = &boundedWriter{limit: limit}
			w.write(`{"ok":true,"result":{"kind":"ThreadDetailResult","messages":`)
			writeItems(w, r.ThreadDetailResult.Messages)
			w.write(`,"drafts":`)
			writeItems(w, r.ThreadDetailResult.Drafts)
			w.write(`}}`)
		case r.ConversationOpenResult != nil: // client-runtime C2: its messages carry their inline bodies
			o := r.ConversationOpenResult
			w = &boundedWriter{limit: limit}
			w.write(`{"ok":true,"result":{"kind":"ConversationOpenResult"`)
			w.member("accountID", o.AccountID != nil, o.AccountID)
			w.member("sourceGeneration", o.SourceGeneration != nil, o.SourceGeneration)
			w.member("thread", o.Thread != nil, o.Thread)
			w.member("anchor", o.Anchor != nil, o.Anchor)
			w.member("keySet", o.KeySet != nil, o.KeySet)
			w.write(`,"messages":`)
			writeItems(w, o.Messages)
			w.write(`,"drafts":`)
			writeItems(w, o.Drafts)
			w.write(`}}`)
		}
		switch {
		case w == nil:
		case w.failed:
			// An item json.Marshal refuses (a NaN): encodeResponse answers its internal failure, as before.
		case w.over:
			return nil, false
		default:
			return w.bytes(), true
		}
	}
	body := encodeResponse(response)
	return body, len(body) <= limit
}

// boundedWriter collects a reply's pieces while their total is at most limit. Past it, it drops them and takes no
// more (over), so a reply over the bound holds at most limit bytes of pieces, and never a copy of them.
type boundedWriter struct {
	pieces       [][]byte
	size, limit  int
	over, failed bool
}

// errOverBound ends a json.Encoder's write once the reply has passed the bound.
var errOverBound = errors.New("the reply is over the bound")

func (w *boundedWriter) write(s string) { w.add([]byte(s)) }

// member writes `,"name":value` when present (an omitempty member, in the generated encoding's order).
func (w *boundedWriter) member(name string, present bool, value any) {
	if !present {
		return
	}
	encoded, err := json.Marshal(value)
	w.failed = w.failed || err != nil
	w.write(`,"` + name + `":` + string(encoded))
}

// Write takes one item's encoding from writeItems' json.Encoder, without the newline the encoder ends each value
// with, and copies it: the encoder reuses its buffer (pooled across calls, so an item costs one copy of its bytes,
// not json.Marshal's growing buffer and its copy too).
func (w *boundedWriter) Write(p []byte) (int, error) {
	item := bytes.TrimSuffix(p, []byte("\n"))
	if w.over || w.failed || w.size+len(item) > w.limit {
		w.add(item) // over: nothing is kept
		return 0, errOverBound
	}
	w.add(bytes.Clone(item))
	return len(p), nil
}

func (w *boundedWriter) add(b []byte) {
	if w.over || w.failed {
		return
	}
	if w.size += len(b); w.size > w.limit {
		w.over, w.pieces = true, nil
		return
	}
	w.pieces = append(w.pieces, b)
}

// bytes joins the pieces into one buffer of exactly their size.
func (w *boundedWriter) bytes() []byte {
	out := make([]byte, 0, w.size)
	for _, piece := range w.pieces {
		out = append(out, piece...)
	}
	return out
}

// writeItems writes items as json.Marshal writes the slice inside the response (null when nil), one item at a time
// through a json.Encoder into w, stopping at the first that passes the bound. Each item's own encoding (json.Marshal's
// bytes, with HTML escaping, plus the newline Write drops) is what the response's encoding holds for it:
// encoding/json compacts a nested MarshalJSON's output with the same escaping, which changes nothing in such bytes.
func writeItems[T any](w *boundedWriter, items []T) {
	if items == nil {
		w.write("null")
		return
	}
	w.write("[")
	encoder := json.NewEncoder(w)
	for i := range items {
		if w.over || w.failed {
			return
		}
		if i > 0 {
			w.write(",")
		}
		if err := encoder.Encode(items[i]); err != nil {
			w.failed = !w.over // over: errOverBound; anything else is json.Marshal's refusal (a NaN)
			return
		}
	}
	w.write("]")
}
