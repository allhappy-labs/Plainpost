package provider

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"

	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
)

// A sync page used to cost three or four FETCH round trips per message: its
// metadata, its header and each display body. Gmail takes a second or more to
// answer any command, so a 100-message page took minutes and a real mailbox
// days. A page now asks for every message's metadata and header in one FETCH
// and for the display bodies in one FETCH per body layout, so a page costs a
// handful of round trips however many messages it carries.
//
// The batch is only a prefetch. A message it did not answer cleanly (no
// response, a response that does not parse, a literal past its bound, a
// BODYSTRUCTURE carrying a literal, or a failed batch) is fetched on its own
// exactly as before, so every per-message bound and fallback is unchanged.

const (
	// syncDisplayLiteralBytes bounds one display body's encoded literal.
	syncDisplayLiteralBytes = 2*maxTextBytes + 4096
	// syncPrefetchHeaderTotal bounds all bytes of one page's metadata and
	// header FETCH, including headers read past for being oversized.
	syncPrefetchHeaderTotal = 32 << 20
	// syncPrefetchBodyBudget bounds the declared body bytes one body FETCH
	// asks for; the answer may run past declared sizes by its bound below.
	syncPrefetchBodyBudget = 8 << 20
	syncPrefetchBodyTotal  = 2*syncPrefetchBodyBudget + syncDisplayLiteralBytes
)

// syncPrefetchMinimum is the fewest messages a page batches; tests raise it
// to compare a batched page with the per-message one.
var syncPrefetchMinimum = 2

// syncPagePrefetch is what one page's batched FETCH commands returned, by raw
// UID. Entries are taken as they are used, so none is applied twice.
type syncPagePrefetch struct {
	envelopes map[string]syncEnvelope
	headers   map[string][]byte
	bodies    map[string]map[string][]byte
}

func (p *syncPagePrefetch) takeEnvelope(rawID string) (syncEnvelope, bool) {
	if p == nil {
		return syncEnvelope{}, false
	}
	envelope, ok := p.envelopes[rawID]
	delete(p.envelopes, rawID)
	return envelope, ok
}

func (p *syncPagePrefetch) takeHeader(rawID string) ([]byte, bool) {
	if p == nil {
		return nil, false
	}
	header, ok := p.headers[rawID]
	delete(p.headers, rawID)
	return header, ok
}

func (p *syncPagePrefetch) takeBody(rawID, path string) ([]byte, bool) {
	if p == nil {
		return nil, false
	}
	payload, ok := p.bodies[rawID][path]
	delete(p.bodies[rawID], path)
	return payload, ok
}

// prefetchSyncPage batches the page's FETCH commands on its selected
// connection. It never fails the page: any problem leaves the affected
// messages to the per-message path, on a fresh connection when the stream
// position became unknown.
func (r *liveRuntime) prefetchSyncPage(ctx context.Context, connection *syncPageConnection, uids []uint32) *syncPagePrefetch {
	if len(uids) < syncPrefetchMinimum {
		return nil
	}
	c, err := connection.client(ctx)
	if err != nil {
		return nil
	}
	prefetch := &syncPagePrefetch{envelopes: map[string]syncEnvelope{}, headers: map[string][]byte{}, bodies: map[string]map[string][]byte{}}
	wanted := make(map[string]struct{}, len(uids))
	for _, uid := range uids {
		wanted[imapwire.CanonicalUID(uid)] = struct{}{}
	}
	gmail := r.s.config.Provider == ProviderGmail && c.Capabilities().XGMExt1
	fields := "UID FLAGS INTERNALDATE BODYSTRUCTURE"
	if gmail {
		fields += " X-GM-MSGID X-GM-THRID X-GM-LABELS"
	}
	responses, err := c.FetchResponses(ctx, "UID FETCH "+imapwire.UIDSet(uids)+" ("+fields+" BODY.PEEK[HEADER])", maxMIMEHeaderBytes, syncPrefetchHeaderTotal)
	if err != nil {
		abandonSyncPrefetch(connection, c, err)
		return nil
	}
	merged := map[string]map[string]imapBodyValue{}
	spoiled := map[string]bool{}
	for _, response := range responses {
		attributes, isFetch, err := parseIMAPFetchResponse(response.Line)
		if !isFetch || err != nil {
			continue
		}
		uid, ok := attributes["UID"]
		if !ok || uid.isList || uid.isNil {
			continue
		}
		rawID := uid.scalar
		if _, ok := wanted[rawID]; !ok {
			continue
		}
		if header, ok := attributes["BODY[HEADER]"]; ok {
			index, isLiteral := literalPlaceholderIndex(header, response.Literals)
			if !isLiteral || len(response.Literals) != 1 {
				// Another literal (one inside BODYSTRUCTURE) would be read
				// as text here; the message is fetched on its own instead.
				spoiled[rawID] = true
				continue
			}
			if _, present := prefetch.headers[rawID]; !present && response.Literals[index] != nil {
				prefetch.headers[rawID] = response.Literals[index]
			}
			delete(attributes, "BODY[HEADER]")
		} else if len(response.Literals) != 0 {
			spoiled[rawID] = true
			continue
		}
		if previous := merged[rawID]; previous != nil {
			for name, value := range attributes {
				if _, present := previous[name]; !present {
					previous[name] = value
				}
			}
			continue
		}
		merged[rawID] = attributes
	}
	for rawID, attributes := range merged {
		if spoiled[rawID] {
			delete(prefetch.headers, rawID)
			continue
		}
		envelope, err := syncEnvelopeFromAttributes(attributes, r.s.config.Provider, true)
		if err != nil {
			delete(prefetch.headers, rawID)
			continue
		}
		prefetch.envelopes[rawID] = envelope
	}
	r.prefetchSyncBodies(ctx, connection, c, prefetch)
	return prefetch
}

// prefetchSyncBodies fetches the display bodies of every prefetched message
// that shares one body layout (the same display part paths) in one FETCH,
// split so no command asks for more than syncPrefetchBodyBudget declared bytes.
func (r *liveRuntime) prefetchSyncBodies(ctx context.Context, connection *syncPageConnection, c *imapwire.Client, prefetch *syncPagePrefetch) {
	type member struct {
		uid  uint32
		size uint64
	}
	groups := map[string][]member{}
	for rawID, envelope := range prefetch.envelopes {
		if _, ok := prefetch.headers[rawID]; !ok {
			continue
		}
		uid, err := strconv.ParseUint(rawID, 10, 32)
		if err != nil {
			continue
		}
		var paths []string
		var size uint64
		for _, leaf := range envelope.displayLeaves {
			if !leaf.fetchedForDisplay() || leaf.descriptor.DeclaredSize > syncDisplayLiteralBytes {
				continue
			}
			paths = append(paths, leaf.descriptor.Path)
			size += leaf.descriptor.DeclaredSize
		}
		if len(paths) == 0 {
			continue
		}
		sort.Strings(paths)
		layout := strings.Join(paths, " ")
		groups[layout] = append(groups[layout], member{uid: uint32(uid), size: size})
	}
	layouts := make([]string, 0, len(groups))
	for layout := range groups {
		layouts = append(layouts, layout)
	}
	sort.Strings(layouts)
	for _, layout := range layouts {
		members := groups[layout]
		sort.Slice(members, func(left, right int) bool { return members[left].uid < members[right].uid })
		paths := strings.Fields(layout)
		var sections strings.Builder
		for index, path := range paths {
			if index > 0 {
				sections.WriteByte(' ')
			}
			sections.WriteString("BODY.PEEK[" + path + "]")
		}
		for start := 0; start < len(members); {
			end := start
			var declared uint64
			for end < len(members) && (end == start || declared+members[end].size <= syncPrefetchBodyBudget) {
				declared += members[end].size
				end++
			}
			uids := make([]uint32, 0, end-start)
			for _, entry := range members[start:end] {
				uids = append(uids, entry.uid)
			}
			start = end
			responses, err := c.FetchResponses(ctx, "UID FETCH "+imapwire.UIDSet(uids)+" ("+sections.String()+")", syncDisplayLiteralBytes, syncPrefetchBodyTotal)
			if err != nil {
				abandonSyncPrefetch(connection, c, err)
				return
			}
			for _, response := range responses {
				attributes, isFetch, err := parseIMAPFetchResponse(response.Line)
				if !isFetch || err != nil {
					continue
				}
				uid, ok := attributes["UID"]
				if !ok || uid.isList || uid.isNil {
					continue
				}
				if _, ok := prefetch.envelopes[uid.scalar]; !ok {
					continue
				}
				for _, path := range paths {
					value, ok := attributes["BODY["+path+"]"]
					if !ok {
						continue
					}
					index, isLiteral := literalPlaceholderIndex(value, response.Literals)
					if !isLiteral || response.Literals[index] == nil {
						continue
					}
					if prefetch.bodies[uid.scalar] == nil {
						prefetch.bodies[uid.scalar] = map[string][]byte{}
					}
					if _, present := prefetch.bodies[uid.scalar][path]; !present {
						prefetch.bodies[uid.scalar][path] = response.Literals[index]
					}
				}
			}
		}
	}
}

// literalPlaceholderIndex reports which of a response's literals value names.
func literalPlaceholderIndex(value imapBodyValue, literals [][]byte) (int, bool) {
	if value.isList || value.isNil || !strings.HasPrefix(value.scalar, "{#") || !strings.HasSuffix(value.scalar, "}") {
		return 0, false
	}
	index, err := strconv.Atoi(value.scalar[2 : len(value.scalar)-1])
	if err != nil || index < 0 || index >= len(literals) || imapwire.LiteralPlaceholder(index) != value.scalar {
		return 0, false
	}
	return index, true
}

// abandonSyncPrefetch drops a connection whose stream position a failed
// batch left unknown. A tagged NO or BAD was read to its end, so the
// connection stays usable.
func abandonSyncPrefetch(connection *syncPageConnection, c *imapwire.Client, err error) {
	var tagged *imapwire.TaggedFailure
	if !errors.As(err, &tagged) {
		connection.discard(c)
	}
}
