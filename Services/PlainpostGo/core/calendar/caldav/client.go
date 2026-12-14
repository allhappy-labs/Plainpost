package caldav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	calendar "github.com/allhappy-labs/plainpost/services/core/calendar"
)

const maxXMLBytes = 8 << 20
const davNS = "DAV:"
const calNS = "urn:ietf:params:xml:ns:caldav"

type Client struct {
	endpoint *url.URL
	// approved are the origins the person approved beyond the endpoint's (setup's
	// approvedRedirectOrigins), parsed.
	approved           []*url.URL
	username, password string
	http               *http.Client
	mu                 sync.Mutex
	scheduling         map[string][]string
	inventories        map[string]inventory
}

// NewClient accepts an HTTP client whose transport owns outbound address policy.
// A nil client uses the public-network-only production transport. The client is
// copied; origin checks and a bounded timeout also apply to injected transports.
func NewClient(endpoint *url.URL, username, password string, client *http.Client) (*Client, error) {
	return NewClientWithOrigins(endpoint, username, password, client, nil)
}

// NewClientWithOrigins is NewClient that also follows hrefs and redirects to the approved
// origins (ParseApprovedOrigin each): a server whose calendar home lives on another host.
// Requests there go through the same checked dialer and address policy, and carry the same
// Basic credentials, which never go anywhere else.
func NewClientWithOrigins(endpoint *url.URL, username, password string, client *http.Client, approved []string) (*Client, error) {
	if err := ValidateEndpoint(endpoint); err != nil {
		return nil, err
	}
	if err := ValidApprovedOrigins(approved); err != nil {
		return nil, err
	}
	origins := make([]*url.URL, 0, len(approved))
	for _, raw := range approved {
		origin, _ := ParseApprovedOrigin(raw)
		origins = append(origins, origin)
	}
	if strings.Contains(username, ":") {
		return nil, errors.New("invalid_caldav_username")
	}
	if client == nil {
		var err error
		client, err = NewHTTPClient(endpoint, nil)
		if err != nil {
			return nil, err
		}
	}
	hc := *client
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if hc.Timeout <= 0 || hc.Timeout > 30*time.Second {
		hc.Timeout = 30 * time.Second
	}
	origin := *endpoint
	c := &Client{endpoint: &origin, approved: origins, username: username, password: password, http: &hc, scheduling: make(map[string][]string), inventories: make(map[string]inventory)}
	if t, ok := hc.Transport.(*originTransport); ok {
		// The production transport admits only its endpoint's origin; this client's
		// origins share its checked dialer.
		hc.Transport = &originTransport{origin: t.origin, transport: t.transport, allow: c.allows}
	}
	return c, nil
}

var ErrConflict = calendar.ErrConflict
var ErrNotFound = calendar.ErrNotFound
var ErrSchedulingUnavailable = calendar.ErrSchedulingUnavailable

// BackoffError is a retry directive for the coordinator. Requests, especially
// scheduling writes, are never automatically replayed after a server response.
type BackoffError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *BackoffError) Error() string             { return fmt.Sprintf("caldav_backoff_%d", e.Status) }
func (e *BackoffError) RetryDelay() time.Duration { return e.RetryAfter }

type statusError struct {
	code int
	body []byte
}

func (e *statusError) Error() string { return fmt.Sprintf("caldav_http_%d", e.code) }

func (c *Client) resolve(base *url.URL, href string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(href))
	if err != nil || href == "" {
		return nil, errors.New("invalid_caldav_href")
	}
	u = base.ResolveReference(u)
	if !c.allows(u) {
		return nil, denied(u)
	}
	return u, nil
}

type reply struct {
	body   []byte
	header http.Header
	url    *url.URL
	status int
}

func (c *Client) request(ctx context.Context, method string, u *url.URL, body []byte, headers http.Header) (reply, error) {
	if !c.allows(u) {
		return reply{}, denied(u)
	}
	ctx, cancel := context.WithTimeout(ctx, c.http.Timeout)
	defer cancel()
	for redirects := 0; redirects < 10; redirects++ {
		req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
		if err != nil {
			return reply{}, errors.New("invalid_caldav_request")
		}
		req.Header = headers.Clone()
		if req.Header == nil {
			req.Header = make(http.Header)
		}
		req.SetBasicAuth(c.username, c.password)
		if len(body) > 0 && req.Header.Get("Content-Type") == "" {
			req.Header.Set("Content-Type", "application/xml; charset=utf-8")
		}
		resp, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return reply{}, ctx.Err()
			}
			if errors.Is(err, ErrAddressDenied) {
				return reply{}, ErrAddressDenied
			}
			return reply{}, errors.New("caldav_transport_failed")
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxXMLBytes+1))
		resp.Body.Close()
		if readErr != nil {
			if ctx.Err() != nil {
				return reply{}, ctx.Err()
			}
			return reply{}, errors.New("caldav_read_failed")
		}
		if len(data) > maxXMLBytes {
			return reply{}, errors.New("caldav_response_too_large")
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			if method == "PUT" || method == "POST" {
				return reply{}, errors.New("caldav_write_redirect_denied")
			}
			next, e := c.resolve(u, resp.Header.Get("Location"))
			if e != nil {
				return reply{}, e
			}
			u = next
			continue
		}
		if resp.StatusCode == 429 || resp.StatusCode == 503 {
			delay := time.Minute
			if n, e := strconv.Atoi(resp.Header.Get("Retry-After")); e == nil && n >= 0 {
				if n > 86400 {
					n = 86400
				}
				delay = time.Duration(n) * time.Second
			} else if when, e := http.ParseTime(resp.Header.Get("Retry-After")); e == nil {
				delay = time.Until(when)
				if delay < 0 {
					delay = 0
				}
				if delay > 24*time.Hour {
					delay = 24 * time.Hour
				}
			}
			return reply{}, &BackoffError{Status: resp.StatusCode, RetryAfter: delay}
		}
		if resp.StatusCode == 412 {
			return reply{}, ErrConflict
		}
		if resp.StatusCode == 404 {
			return reply{}, ErrNotFound
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return reply{}, &statusError{code: resp.StatusCode, body: data}
		}
		return reply{body: data, header: resp.Header, url: u, status: resp.StatusCode}, nil
	}
	return reply{}, errors.New("caldav_redirect_limit")
}

// xmlNode is deliberately small: encoding/xml performs no external entity
// resolution. Token-level bounds apply before allocating the decoded tree.
type xmlNode struct {
	name     xml.Name
	text     string
	children []*xmlNode
}

// maxXMLText bounds one element's text: a calendar-data resource is at most
// 2 MiB (calendarical.Decode), plus room for surrounding whitespace.
const maxXMLText = 2<<20 + 64<<10

// xmlContextEvery is how many tokens parseXML reads between context checks.
const xmlContextEvery = 4096

func (n *xmlNode) child(space, local string) *xmlNode {
	if n == nil {
		return nil
	}
	for _, ch := range n.children {
		if ch.name.Space == space && ch.name.Local == local {
			return ch
		}
	}
	return nil
}
func (n *xmlNode) value(space, local string) string {
	ch := n.child(space, local)
	if ch == nil {
		return ""
	}
	return strings.TrimSpace(ch.text)
}
func (n *xmlNode) has(space, local string) bool {
	if n == nil {
		return false
	}
	if n.name.Space == space && n.name.Local == local {
		return true
	}
	for _, ch := range n.children {
		if ch.has(space, local) {
			return true
		}
	}
	return false
}

// parseXML builds the tree. Text is appended to a per-element buffer, not by
// string concatenation: a body split into a million CharData tokens (text
// between comments) cost minutes of quadratic copying.
func parseXML(ctx context.Context, data []byte) (*xmlNode, error) {
	if len(data) > maxXMLBytes {
		return nil, errors.New("caldav_xml_size_limit")
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	var root *xmlNode
	stack := []*xmlNode{}
	texts := [][]byte{}
	resources := 0
	for tokens := 1; ; tokens++ {
		if tokens%xmlContextEvery == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errors.New("caldav_invalid_xml")
		}
		switch v := tok.(type) {
		case xml.StartElement:
			if len(stack) >= 64 {
				return nil, errors.New("caldav_xml_depth_limit")
			}
			if v.Name.Space == davNS && v.Name.Local == "response" {
				resources++
				if resources > 10000 {
					return nil, errors.New("caldav_resource_limit")
				}
			}
			n := &xmlNode{name: v.Name}
			if len(stack) == 0 {
				if root != nil {
					return nil, errors.New("caldav_multiple_xml_roots")
				}
				root = n
			} else {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, n)
			}
			stack = append(stack, n)
			texts = append(texts, nil)
		case xml.EndElement:
			if len(stack) == 0 {
				return nil, errors.New("caldav_invalid_xml")
			}
			stack[len(stack)-1].text = string(texts[len(texts)-1])
			stack = stack[:len(stack)-1]
			texts = texts[:len(texts)-1]
		case xml.CharData:
			if len(stack) > 0 {
				text := &texts[len(texts)-1]
				if len(*text)+len(v) > maxXMLText {
					return nil, errors.New("caldav_xml_text_limit")
				}
				*text = append(*text, v...)
			} else if len(bytes.TrimSpace(v)) != 0 {
				return nil, errors.New("caldav_invalid_xml")
			}
		case xml.Directive:
			return nil, errors.New("caldav_xml_directive_denied")
		}
	}
	if root == nil || len(stack) != 0 {
		return nil, errors.New("caldav_invalid_xml")
	}
	return root, nil
}

type davResponse struct {
	href      string
	props     *xmlNode
	status    int
	truncated bool
}
type multistatus struct {
	responses []davResponse
	token     string
	next      string
}

func parseStatus(raw string) int {
	f := strings.Fields(raw)
	if len(f) < 2 || !strings.HasPrefix(f[0], "HTTP/") {
		return 0
	}
	n, _ := strconv.Atoi(f[1])
	return n
}
func decodeMulti(ctx context.Context, data []byte, optionalMissing bool) (multistatus, error) {
	root, err := parseXML(ctx, data)
	if err != nil {
		return multistatus{}, err
	}
	if root.name != (xml.Name{Space: davNS, Local: "multistatus"}) {
		return multistatus{}, errors.New("caldav_expected_multistatus")
	}
	result := multistatus{token: root.value(davNS, "sync-token")}
	for _, n := range root.children {
		if n.name != (xml.Name{Space: davNS, Local: "response"}) {
			continue
		}
		r := davResponse{href: n.value(davNS, "href"), props: &xmlNode{}}
		if r.href == "" {
			return multistatus{}, errors.New("caldav_missing_href")
		}
		if status := n.value(davNS, "status"); status != "" {
			r.status = parseStatus(status)
			if r.status == 0 {
				return multistatus{}, errors.New("caldav_invalid_status")
			}
		}
		for _, ps := range n.children {
			if ps.name != (xml.Name{Space: davNS, Local: "propstat"}) {
				continue
			}
			code := parseStatus(ps.value(davNS, "status"))
			p := ps.child(davNS, "prop")
			if code >= 200 && code < 300 && p != nil {
				r.props.children = append(r.props.children, p.children...)
			} else if !(optionalMissing && code == 404) {
				return multistatus{}, errors.New("caldav_partial_property_error")
			}
		}
		r.truncated = n.has(davNS, "number-of-matches-within-limits")
		if r.status == 0 && len(r.props.children) == 0 {
			return multistatus{}, errors.New("caldav_empty_property_response")
		}
		result.responses = append(result.responses, r)
	}
	return result, nil
}
func escaped(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
