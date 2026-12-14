package caldav

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strings"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/google/uuid"
)

const maxEnumeration = 100000

type checkpoint struct {
	Version    int    `json:"v"`
	Scope      string `json:"s"`
	Mode       string `json:"m"`
	Token      string `json:"t,omitempty"`
	Generation string `json:"g"`
}
type inventory struct {
	checkpoint string
	etags      map[string]string
}

func scope(u *url.URL) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(u.String()))) }
func decodeCheckpoint(raw string, u *url.URL) (checkpoint, error) {
	if raw == "" {
		return checkpoint{Version: 1, Scope: scope(u), Generation: uuid.NewString()}, nil
	}
	if len(raw) > 128<<10 {
		return checkpoint{}, errors.New("caldav_checkpoint_limit")
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return checkpoint{}, errors.New("caldav_invalid_checkpoint")
	}
	var cp checkpoint
	if json.Unmarshal(data, &cp) != nil || cp.Version != 1 || cp.Scope != scope(u) || cp.Generation == "" || (cp.Mode != "sync" && cp.Mode != "etag") {
		return checkpoint{}, errors.New("caldav_invalid_checkpoint")
	}
	return cp, nil
}
func encodeCheckpoint(cp checkpoint) (string, error) {
	data, err := json.Marshal(cp)
	if err != nil || len(data) > 96<<10 {
		return "", errors.New("caldav_checkpoint_limit")
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}
func (c *Client) collectionURL(col calendar.Collection) (*url.URL, error) {
	return c.resolve(c.endpoint, col.ProviderID)
}
func (c *Client) resourceURL(collection *url.URL, href string) (*url.URL, error) {
	base := *collection
	base.Path = strings.TrimRight(base.Path, "/") + "/"
	base.RawPath = ""
	u, err := c.resolve(&base, href)
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimRight(collection.Path, "/") + "/"
	if !strings.HasPrefix(u.Path, prefix) || strings.Contains(u.Path, "/../") || strings.Contains(u.Path, "/./") || u.Path == prefix {
		return nil, errors.New("caldav_resource_outside_collection")
	}
	return u, nil
}

func (c *Client) Fetch(ctx context.Context, col calendar.Collection, previous string) (calendar.Batch, error) {
	u, err := c.collectionURL(col)
	if err != nil {
		return calendar.Batch{}, err
	}
	cp, err := decodeCheckpoint(previous, u)
	if err != nil {
		return calendar.Batch{}, err
	}
	if col.SyncCollection {
		return c.fetchSync(ctx, col, u, cp, previous)
	}
	return c.fetchETags(ctx, col, u, cp, previous)
}
func (c *Client) report(ctx context.Context, u *url.URL, body string) (multistatus, reply, error) {
	depth := "1"
	if strings.Contains(body, "<d:sync-collection ") {
		depth = "0"
	}
	rep, err := c.request(ctx, "REPORT", u, []byte(body), http.Header{"Depth": {depth}})
	if err != nil {
		return multistatus{}, reply{}, err
	}
	if rep.status != 207 {
		return multistatus{}, reply{}, errors.New("caldav_expected_207")
	}
	multi, err := decodeMulti(ctx, rep.body, false)
	return multi, rep, err
}
func (c *Client) fetchSync(ctx context.Context, col calendar.Collection, u *url.URL, cp checkpoint, previous string) (calendar.Batch, error) {
	token := cp.Token
	reset := previous == "" || cp.Mode != "sync"
	if reset {
		token = ""
	}
	freshRetry := false
restart:
	rows := map[string]davResponse{}
	seenTokens := map[string]bool{}
	for page := 0; page < 128; page++ {
		body := `<d:sync-collection xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:sync-token>` + escaped(token) + `</d:sync-token><d:sync-level>1</d:sync-level><d:prop><d:getetag/></d:prop><d:limit><d:nresults>10000</d:nresults></d:limit></d:sync-collection>`
		m, rep, err := c.report(ctx, u, body)
		if err != nil {
			var se *statusError
			if errors.As(err, &se) && se.code == 403 && !freshRetry && token != "" {
				root, e := parseXML(ctx, se.body)
				if e == nil && root.has(davNS, "valid-sync-token") {
					freshRetry = true
					reset = true
					token = ""
					cp.Generation = uuid.NewString()
					goto restart
				}
			}
			if errors.As(err, &se) && (se.code == 405 || se.code == 501) {
				return c.fetchETags(ctx, col, u, cp, previous)
			}
			return calendar.Batch{}, err
		}
		truncated := false
		for _, r := range m.responses {
			resolved, e := c.resolve(rep.url, r.href)
			if e != nil {
				return calendar.Batch{}, e
			}
			if r.status == 507 {
				if strings.TrimRight(resolved.Path, "/") != strings.TrimRight(rep.url.Path, "/") {
					return calendar.Batch{}, errors.New("caldav_invalid_sync_limit")
				}
				if strings.TrimRight(resolved.Path, "/") != strings.TrimRight(u.Path, "/") {
					if _, e := c.resourceURL(u, resolved.String()); e != nil {
						return calendar.Batch{}, e
					}
				}
				truncated = true
				continue
			}
			target, e := c.resourceURL(u, resolved.String())
			if e != nil {
				return calendar.Batch{}, e
			}
			r.href = target.String()
			if r.status != 0 && r.status != 200 && r.status != 404 && r.status != 410 {
				return calendar.Batch{}, errors.New("caldav_partial_sync_error")
			}
			if r.status != 404 && r.status != 410 && r.props.value(davNS, "getetag") == "" {
				return calendar.Batch{}, errors.New("caldav_missing_etag")
			}
			rows[r.href] = r
			if len(rows) > maxEnumeration {
				return calendar.Batch{}, errors.New("caldav_enumeration_limit")
			}
		}
		if m.token == "" {
			return calendar.Batch{}, errors.New("caldav_missing_sync_token")
		}
		if truncated {
			if m.token == token || seenTokens[m.token] {
				return calendar.Batch{}, errors.New("caldav_sync_token_cycle")
			}
			seenTokens[m.token] = true
			token = m.token
			continue
		}
		changed := []string{}
		etags := map[string]string{}
		deleted := []calendar.Resource{}
		for href, r := range rows {
			if r.status == 404 || r.status == 410 {
				if !reset {
					deleted = append(deleted, calendar.Resource{Connection: col.Connection, Calendar: col.ID, Kind: "caldav", ProviderID: href, Deleted: true})
				}
			} else {
				changed = append(changed, href)
				etags[href] = r.props.value(davNS, "getetag")
			}
		}
		resources, e := c.multiget(ctx, col, u, changed, etags)
		if e != nil {
			return calendar.Batch{}, e
		}
		resources = append(resources, deleted...)
		sort.Slice(resources, func(i, j int) bool { return resources[i].ProviderID < resources[j].ProviderID })
		cp.Mode = "sync"
		cp.Token = m.token
		checkpoint, e := encodeCheckpoint(cp)
		if e != nil {
			return calendar.Batch{}, e
		}
		return calendar.Batch{Resources: resources, Checkpoint: checkpoint, Complete: true, Reset: reset}, nil
	}
	return calendar.Batch{}, errors.New("caldav_page_limit")
}

func (c *Client) fetchETags(ctx context.Context, col calendar.Collection, u *url.URL, cp checkpoint, previous string) (calendar.Batch, error) {
	// ETag inventories are a bounded optimization, never a persisted authority.
	// A restarted/evicted client returns a complete fresh snapshot with Reset.
	c.mu.Lock()
	prior, ok := c.inventories[u.String()]
	c.mu.Unlock()
	reset := !ok || prior.checkpoint != previous || previous == "" || cp.Mode != "etag"
	current := map[string]string{}
	next := u
	seen := map[string]bool{}
	body := `<c:calendar-query xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop><d:getetag/></d:prop><c:filter><c:comp-filter name="VCALENDAR"/></c:filter></c:calendar-query>`
	for page := 0; ; page++ {
		if page >= 128 || seen[next.String()] {
			return calendar.Batch{}, errors.New("caldav_page_limit")
		}
		seen[next.String()] = true
		m, rep, err := c.report(ctx, next, body)
		if err != nil {
			return calendar.Batch{}, err
		}
		for _, r := range m.responses {
			if r.status != 0 && r.status != 200 {
				return calendar.Batch{}, errors.New("caldav_partial_listing_error")
			}
			resolved, e := c.resolve(rep.url, r.href)
			if e != nil {
				return calendar.Batch{}, e
			}
			href, e := c.resourceURL(u, resolved.String())
			if e != nil {
				return calendar.Batch{}, e
			}
			etag := r.props.value(davNS, "getetag")
			if etag == "" {
				return calendar.Batch{}, errors.New("caldav_missing_etag")
			}
			if _, exists := current[href.String()]; exists {
				return calendar.Batch{}, errors.New("caldav_duplicate_resource")
			}
			current[href.String()] = etag
			if len(current) > maxEnumeration {
				return calendar.Batch{}, errors.New("caldav_enumeration_limit")
			}
		}
		href, err := nextLink(strings.Join(rep.header.Values("Link"), ","))
		if err != nil {
			return calendar.Batch{}, err
		}
		if href == "" {
			break
		}
		next, err = c.resolve(rep.url, href)
		if err != nil {
			return calendar.Batch{}, err
		}
	}
	changed := []string{}
	for href, etag := range current {
		if reset || prior.etags[href] != etag {
			changed = append(changed, href)
		}
	}
	resources, err := c.multiget(ctx, col, u, changed, current)
	if err != nil {
		return calendar.Batch{}, err
	}
	// A concurrent resource change is included with its fetched ETag. A failed
	// multiget or missing member discards the entire enumeration and checkpoint.
	for _, r := range resources {
		current[r.ProviderID] = r.Revision
	}
	if !reset {
		for href := range prior.etags {
			if _, exists := current[href]; !exists {
				resources = append(resources, calendar.Resource{Connection: col.Connection, Calendar: col.ID, Kind: "caldav", ProviderID: href, Deleted: true})
			}
		}
	}
	cp.Mode = "etag"
	cp.Token = ""
	cp.Generation = uuid.NewString()
	checkpoint, err := encodeCheckpoint(cp)
	if err != nil {
		return calendar.Batch{}, err
	}
	c.mu.Lock()
	// Keep at most 100,000 entries across at most 64 collections. Eviction only
	// causes a fresh snapshot; it can never fabricate a deletion.
	count := len(current)
	for key, inv := range c.inventories {
		if key != u.String() {
			count += len(inv.etags)
		}
	}
	if count > maxEnumeration || len(c.inventories) >= 64 {
		c.inventories = make(map[string]inventory)
	}
	c.inventories[u.String()] = inventory{checkpoint: checkpoint, etags: current}
	c.mu.Unlock()
	sort.Slice(resources, func(i, j int) bool { return resources[i].ProviderID < resources[j].ProviderID })
	return calendar.Batch{Resources: resources, Checkpoint: checkpoint, Complete: true, Reset: reset}, nil
}
func nextLink(header string) (string, error) {
	var next string
	// Commas inside URI references or quoted parameters do not divide links.
	parts := []string{}
	start := 0
	angle, quoted, escape := false, false, false
	for i, ch := range header {
		if escape {
			escape = false
			continue
		}
		if quoted && ch == '\\' {
			escape = true
			continue
		}
		if !angle && ch == '"' {
			quoted = !quoted
			continue
		}
		if quoted {
			continue
		}
		switch ch {
		case '<':
			if angle {
				return "", errors.New("caldav_invalid_pagination")
			}
			angle = true
		case '>':
			if !angle {
				return "", errors.New("caldav_invalid_pagination")
			}
			angle = false
		case ',':
			if !angle {
				parts = append(parts, header[start:i])
				start = i + 1
			}
		}
	}
	if angle || quoted || escape {
		return "", errors.New("caldav_invalid_pagination")
	}
	parts = append(parts, header[start:])
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		end := strings.IndexByte(part, '>')
		if !strings.HasPrefix(part, "<") || end < 2 {
			return "", errors.New("caldav_invalid_pagination")
		}
		_, params, err := mime.ParseMediaType("link" + part[end+1:])
		if err != nil {
			return "", errors.New("caldav_invalid_pagination")
		}
		for _, relation := range strings.Fields(params["rel"]) {
			if relation == "next" {
				if next != "" {
					return "", errors.New("caldav_invalid_pagination")
				}
				next = part[1:end]
			}
		}
	}
	return next, nil
}

// multigetBatch is how many resources one calendar-multiget asks for.
const multigetBatch = 100

// tooLarge reports a reply over the response or element-text bound, which a
// smaller multiget may fit.
func tooLarge(err error) bool {
	return err != nil && (err.Error() == "caldav_response_too_large" || err.Error() == "caldav_xml_text_limit")
}

// multiget fetches hrefs in batches of multigetBatch. A batch whose reply is
// too large is halved and retried, down to one resource; a resource too large
// on its own comes back with its listed ETag and no data, so projection skips
// it as unprojectable (a projection issue) and the collection still finishes
// syncing instead of failing at the same batch on every refresh. etags are the
// listing's ETags by href.
func (c *Client) multiget(ctx context.Context, col calendar.Collection, u *url.URL, hrefs []string, etags map[string]string) ([]calendar.Resource, error) {
	sort.Strings(hrefs)
	result := []calendar.Resource{}
	var fetch func(batch []string) error
	fetch = func(batch []string) error {
		resources, err := c.multigetOnce(ctx, col, u, batch)
		if tooLarge(err) {
			if len(batch) == 1 {
				etag := etags[batch[0]]
				if etag == "" {
					return err
				}
				result = append(result, calendar.Resource{Connection: col.Connection, Calendar: col.ID, Kind: "caldav", ProviderID: batch[0], Revision: etag})
				return nil
			}
			half := len(batch) / 2
			if err := fetch(batch[:half]); err != nil {
				return err
			}
			return fetch(batch[half:])
		}
		if err != nil {
			return err
		}
		result = append(result, resources...)
		return nil
	}
	for start := 0; start < len(hrefs); start += multigetBatch {
		if err := fetch(hrefs[start:min(start+multigetBatch, len(hrefs))]); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (c *Client) multigetOnce(ctx context.Context, col calendar.Collection, u *url.URL, hrefs []string) ([]calendar.Resource, error) {
	result := []calendar.Resource{}
	wanted := map[string]bool{}
	var body strings.Builder
	body.WriteString(`<c:calendar-multiget xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop><d:getetag/><c:calendar-data/><c:schedule-tag/></d:prop>`)
	for _, h := range hrefs {
		wanted[h] = true
		body.WriteString("<d:href>" + escaped(h) + "</d:href>")
	}
	body.WriteString(`</c:calendar-multiget>`)
	rep, err := c.request(ctx, "REPORT", u, []byte(body.String()), http.Header{"Depth": {"1"}})
	if err != nil {
		return nil, err
	}
	if rep.status != 207 {
		return nil, errors.New("caldav_expected_207")
	}
	// schedule-tag is optional on basic servers; required content is checked below.
	m, err := decodeMulti(ctx, rep.body, true)
	if err != nil {
		return nil, err
	}
	for _, r := range m.responses {
		resolved, e := c.resolve(rep.url, r.href)
		if e != nil {
			return nil, e
		}
		target, e := c.resourceURL(u, resolved.String())
		if e != nil {
			return nil, e
		}
		key := target.String()
		if !wanted[key] {
			return nil, errors.New("caldav_unexpected_multiget_resource")
		}
		delete(wanted, key)
		if r.status != 0 && r.status != 200 {
			return nil, errors.New("caldav_partial_multiget_error")
		}
		etag := r.props.value(davNS, "getetag")
		data := r.props.child(calNS, "calendar-data")
		if etag == "" || data == nil || strings.TrimSpace(data.text) == "" {
			return nil, errors.New("caldav_incomplete_multiget")
		}
		result = append(result, calendar.Resource{Connection: col.Connection, Calendar: col.ID, Kind: "caldav", ProviderID: key, Revision: etag, ScheduleTag: r.props.value(calNS, "schedule-tag"), Data: []byte(data.text)})
	}
	if len(wanted) != 0 {
		return nil, errors.New("caldav_missing_multiget_resource")
	}
	return result, nil
}

func (c *Client) Get(ctx context.Context, col calendar.Collection, href string) (calendar.Resource, error) {
	u, err := c.collectionURL(col)
	if err != nil {
		return calendar.Resource{}, err
	}
	target, err := c.resourceURL(u, href)
	if err != nil {
		return calendar.Resource{}, err
	}
	rep, err := c.request(ctx, "GET", target, nil, nil)
	if err != nil {
		return calendar.Resource{}, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		// A body cut short by the caller's cancel or deadline is that, not an incomplete resource (P7-e1; the
		// TestTimeoutWhileReadingBodyAndLargeBackoff flake).
		return calendar.Resource{}, ctxErr
	}
	if rep.header.Get("ETag") == "" || len(rep.body) == 0 {
		return calendar.Resource{}, errors.New("caldav_incomplete_resource")
	}
	return calendar.Resource{Connection: col.Connection, Calendar: col.ID, Kind: "caldav", ProviderID: target.String(), Revision: rep.header.Get("ETag"), ScheduleTag: rep.header.Get("Schedule-Tag"), Data: rep.body}, nil
}
