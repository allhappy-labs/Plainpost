package caldav

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

const discoveryProperties = `<d:resourcetype/><d:displayname/><d:current-user-principal/><d:current-user-privilege-set/><d:supported-report-set/><c:calendar-home-set/><c:calendar-user-address-set/><c:schedule-inbox-URL/><c:schedule-outbox-URL/><c:calendar-timezone/><a:calendar-color xmlns:a="http://apple.com/ns/ical/"/>`

func (c *Client) properties(ctx context.Context, u *url.URL, depth string) (multistatus, reply, error) {
	body := []byte(`<d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop>` + discoveryProperties + `</d:prop></d:propfind>`)
	rep, err := c.request(ctx, "PROPFIND", u, body, http.Header{"Depth": {depth}})
	if err != nil {
		return multistatus{}, reply{}, err
	}
	if rep.status != 207 {
		return multistatus{}, reply{}, errors.New("caldav_expected_207")
	}
	result, err := decodeMulti(ctx, rep.body, true)
	if err != nil {
		return multistatus{}, reply{}, err
	}
	for _, r := range result.responses {
		if r.status != 0 && (r.status < 200 || r.status >= 300) {
			return multistatus{}, reply{}, errors.New("caldav_discovery_partial_error")
		}
	}
	if len(result.responses) == 0 && depth == "0" {
		return multistatus{}, reply{}, errors.New("caldav_missing_discovery_resource")
	}
	if depth == "0" {
		if len(result.responses) != 1 {
			return multistatus{}, reply{}, errors.New("caldav_ambiguous_discovery_resource")
		}
		target, e := c.resolve(rep.url, result.responses[0].href)
		if e != nil || strings.TrimRight(target.Path, "/") != strings.TrimRight(rep.url.Path, "/") {
			return multistatus{}, reply{}, errors.New("caldav_wrong_discovery_resource")
		}
	}
	return result, rep, nil
}
func hrefs(n *xmlNode, space, local string) []string {
	p := n.child(space, local)
	if p == nil {
		return nil
	}
	var values []string
	for _, ch := range p.children {
		if ch.name.Space == davNS && ch.name.Local == "href" {
			values = append(values, strings.TrimSpace(ch.text))
		}
	}
	return values
}
func firstHref(n *xmlNode, space, local string) string {
	h := hrefs(n, space, local)
	if len(h) > 0 {
		return h[0]
	}
	return ""
}

// unreadable reports a calendar whose reported privileges exclude reading its
// events (for example read-free-busy only). Unreported privileges are readable.
func unreadable(p *xmlNode) bool {
	pr := p.child(davNS, "current-user-privilege-set")
	if pr == nil || len(pr.children) == 0 {
		return false
	}
	return !pr.has(davNS, "read") && !pr.has(davNS, "all")
}

func writable(p *xmlNode) bool {
	pr := p.child(davNS, "current-user-privilege-set")
	return pr.has(davNS, "write") || pr.has(davNS, "all") || pr.has(davNS, "write-content")
}

func (c *Client) Collections(ctx context.Context) ([]calendar.Collection, error) {
	start := c.endpoint
	if start.Path == "" || start.Path == "/" {
		var err error
		start, err = c.resolve(start, "/.well-known/caldav")
		if err != nil {
			return nil, err
		}
	}
	info, rep, err := c.properties(ctx, start, "0")
	if errors.Is(err, ErrNotFound) && start.Path == "/.well-known/caldav" {
		info, rep, err = c.properties(ctx, c.endpoint, "0")
	}
	if err != nil {
		return nil, err
	}
	var principal *xmlNode
	principalURL := rep.url
	root := info.responses[0].props
	direct := root.child(davNS, "resourcetype").has(calNS, "calendar")
	principalHref := firstHref(root, davNS, "current-user-principal")
	if principalHref != "" {
		u, e := c.resolve(rep.url, principalHref)
		if e != nil {
			return nil, e
		}
		p, pr, e := c.properties(ctx, u, "0")
		if e != nil {
			return nil, e
		}
		principal = p.responses[0].props
		principalURL = pr.url
	} else {
		principal = root
	}
	var rows []davResponse
	rowBase := rep.url
	if direct {
		rows = info.responses
	} else {
		homes := hrefs(principal, calNS, "calendar-home-set")
		if len(homes) == 0 {
			return nil, errors.New("caldav_calendar_home_missing")
		}
		// Resolve each home independently because hrefs may be relative to it.
		for _, h := range homes {
			u, e := c.resolve(principalURL, h)
			if e != nil {
				return nil, e
			}
			seenPages := map[string]bool{}
			for page := 0; ; page++ {
				if page >= 128 || seenPages[u.String()] {
					return nil, errors.New("caldav_discovery_page_limit")
				}
				seenPages[u.String()] = true
				list, lr, e := c.properties(ctx, u, "1")
				if e != nil {
					return nil, e
				}
				for _, row := range list.responses {
					target, e := c.resolve(lr.url, row.href)
					if e != nil {
						return nil, e
					}
					row.href = target.String()
					rows = append(rows, row)
					if len(rows) > maxEnumeration {
						return nil, errors.New("caldav_enumeration_limit")
					}
				}
				next, e := nextLink(strings.Join(lr.header.Values("Link"), ","))
				if e != nil {
					return nil, e
				}
				if next == "" {
					break
				}
				u, e = c.resolve(lr.url, next)
				if e != nil {
					return nil, e
				}
			}
		}
	}
	addresses, scheduling, err := c.schedulingCapability(ctx, principalURL, principal, rep.header.Get("DAV"))
	if err != nil {
		return nil, err
	}
	cols := []calendar.Collection{}
	seen := map[string]bool{}
	schedules := map[string][]string{}
	for _, row := range rows {
		resourceType := row.props.child(davNS, "resourcetype")
		if resourceType == nil {
			return nil, errors.New("caldav_missing_resource_type")
		}
		if !resourceType.has(calNS, "calendar") {
			continue
		}
		u, e := c.resolve(rowBase, row.href)
		if e != nil {
			return nil, e
		}
		if seen[u.String()] {
			return nil, errors.New("caldav_duplicate_collection")
		}
		seen[u.String()] = true
		col := calendar.Collection{ProviderID: u.String(), Name: row.props.value(davNS, "displayname"), Color: row.props.value("http://apple.com/ns/ical/", "calendar-color"), Timezone: row.props.value(calNS, "calendar-timezone"), Writable: writable(row.props), SyncCollection: row.props.child(davNS, "supported-report-set").has(davNS, "sync-collection"), Unreadable: unreadable(row.props)}
		col.Scheduling = scheduling && col.Writable
		if col.Scheduling {
			schedules[col.ProviderID] = append([]string(nil), addresses...)
		}
		cols = append(cols, col)
	}
	c.mu.Lock()
	c.scheduling = schedules
	c.mu.Unlock()
	return cols, nil
}

func (c *Client) schedulingCapability(ctx context.Context, base *url.URL, p *xmlNode, dav string) ([]string, bool, error) {
	var addresses []string
	for _, a := range hrefs(p, calNS, "calendar-user-address-set") {
		u, e := url.Parse(a)
		if e != nil {
			return nil, false, errors.New("caldav_invalid_calendar_address")
		}
		// Calendar address sets may also contain principal URIs (servers such as
		// sabre/dav and Radicale emit path-absolute hrefs) and other URI schemes.
		// They are valid identities, but this RSVP adapter uses mailto only.
		if !u.IsAbs() || u.Scheme != "mailto" {
			continue
		}
		if u.Opaque == "" || u.RawQuery != "" || u.Fragment != "" {
			return nil, false, errors.New("caldav_invalid_calendar_address")
		}
		addresses = append(addresses, a)
	}
	inbox := firstHref(p, calNS, "schedule-inbox-URL")
	outbox := firstHref(p, calNS, "schedule-outbox-URL")
	if inbox == "" || outbox == "" || len(addresses) == 0 {
		return addresses, false, nil
	}
	in, e := c.resolve(base, inbox)
	if e != nil {
		return nil, false, e
	}
	out, e := c.resolve(base, outbox)
	if e != nil {
		return nil, false, e
	}
	if !advertisesScheduling(dav) {
		rep, err := c.request(ctx, "OPTIONS", base, nil, nil)
		if err != nil {
			return addresses, false, err
		}
		dav = rep.header.Get("DAV")
	}
	if !advertisesScheduling(dav) {
		return addresses, false, nil
	}
	im, _, err := c.properties(ctx, in, "0")
	if err != nil {
		return addresses, false, err
	}
	om, _, err := c.properties(ctx, out, "0")
	if err != nil {
		return addresses, false, err
	}
	ip, op := im.responses[0].props, om.responses[0].props
	privilege := op.child(davNS, "current-user-privilege-set")
	allowed := privilege.has(calNS, "schedule-send-reply") || privilege.has(calNS, "schedule-send") || privilege.has(davNS, "all")
	return addresses, ip.child(davNS, "resourcetype").has(calNS, "schedule-inbox") && op.child(davNS, "resourcetype").has(calNS, "schedule-outbox") && allowed, nil
}
func advertisesScheduling(dav string) bool {
	for _, token := range strings.Split(dav, ",") {
		if strings.TrimSpace(token) == "calendar-auto-schedule" {
			return true
		}
	}
	return false
}
