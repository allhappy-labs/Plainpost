// Package calendarical preserves iCalendar resources while projecting bounded windows.
package calendarical

import (
	"bytes"
	"errors"
	ical "github.com/emersion/go-ical"
	"sort"
	"strings"
	"unicode/utf8"
)

type Document struct {
	Raw      []byte
	Calendar *ical.Calendar
}

// Decode validates resource limits before allowing the library to allocate a tree.
func Decode(raw []byte) (doc Document, err error) {
	if len(raw) == 0 || len(raw) > 2<<20 {
		return Document{}, errors.New("calendar_payload_limit")
	}
	if err := validateContentLimits(raw); err != nil {
		return Document{}, err
	}
	// The pinned decoder panics on some malformed parameter endings.
	defer func() {
		if recover() != nil {
			doc = Document{}
			err = errors.New("invalid_calendar")
		}
	}()
	c, err := ical.NewDecoder(bytes.NewReader(raw)).Decode()
	if err != nil {
		return Document{}, errors.New("invalid_calendar")
	}
	walk(c.Component, func(c *ical.Component) {
		for name, props := range c.Props {
			for i := range props {
				for key, values := range props[i].Params {
					for j := range values {
						values[j] = decodeParameter(values[j])
					}
					props[i].Params[key] = values
				}
			}
			c.Props[name] = props
		}
	})
	return Document{Raw: bytes.Clone(raw), Calendar: c}, nil
}

func validateContentLimits(raw []byte) error {
	var line []byte
	stack := []string{}
	count := 0
	finished := false
	check := func() error {
		if len(line) > 64<<10 {
			return errors.New("calendar_line_limit")
		}
		s := string(line)
		if s == "" {
			return nil
		}
		upper := strings.ToUpper(s)
		// go-ical accepts parameters on component delimiters. Reject those
		// forms here so every delimiter it sees is counted by this preflight.
		if strings.HasPrefix(upper, "BEGIN;") || strings.HasPrefix(upper, "END;") {
			return errors.New("invalid_calendar")
		}
		if strings.HasPrefix(upper, "BEGIN:") {
			if finished {
				return errors.New("invalid_calendar")
			}
			stack = append(stack, upper[6:])
			count++
			if len(stack) > 64 {
				return errors.New("calendar_depth_limit")
			}
			if count > 2000 {
				return errors.New("calendar_component_limit")
			}
		} else if strings.HasPrefix(upper, "END:") {
			if len(stack) == 0 || stack[len(stack)-1] != upper[4:] {
				return errors.New("invalid_calendar")
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				finished = true
			}
		} else if len(stack) == 0 {
			return errors.New("invalid_calendar")
		}
		return nil
	}
	for _, physical := range bytes.Split(raw, []byte{'\n'}) {
		physical = bytes.TrimSuffix(physical, []byte{'\r'})
		if len(physical) > 0 && (physical[0] == ' ' || physical[0] == '\t') {
			line = append(line, physical[1:]...)
		} else {
			if err := check(); err != nil {
				return err
			}
			line = append(line[:0], physical...)
		}
		if len(line) > 64<<10 {
			return errors.New("calendar_line_limit")
		}
	}
	if err := check(); err != nil {
		return err
	}
	if len(stack) != 0 || !finished {
		return errors.New("invalid_calendar")
	}
	return nil
}

func walk(c *ical.Component, fn func(*ical.Component)) {
	if c == nil {
		return
	}
	fn(c)
	for _, child := range c.Children {
		walk(child, fn)
	}
}
func decodeParameter(s string) string {
	return strings.NewReplacer("^^", "^", "^n", "\n", "^N", "\n", "^'", "\"").Replace(s)
}
func encodeParameter(s string) string {
	return strings.NewReplacer("^", "^^", "\n", "^n", "\"", "^'").Replace(s)
}
func cloneComponent(c *ical.Component) *ical.Component {
	out := ical.NewComponent(c.Name)
	for name, props := range c.Props {
		for _, p := range props {
			q := p
			q.Params = make(ical.Params)
			for k, v := range p.Params {
				q.Params[k] = append([]string(nil), v...)
			}
			out.Props[name] = append(out.Props[name], q)
		}
	}
	for _, child := range c.Children {
		out.Children = append(out.Children, cloneComponent(child))
	}
	return out
}

// Encode writes a calendar with the preserving encoder below; mail bodies use it
// so they match the stored object's encoding.
func Encode(c *ical.Calendar) ([]byte, error) { return encode(c) }

// The library encoder rejects unknown nested components. Serialize its preserved
// tree directly so vendor components round-trip, folding at UTF-8 boundaries.
func encode(c *ical.Calendar) ([]byte, error) {
	var b bytes.Buffer
	line := func(value string) error {
		if len(value) > 64<<10 {
			return errors.New("calendar_line_limit")
		}
		if strings.ContainsAny(value, "\r\n") {
			return errors.New("invalid_calendar")
		}
		width := 75
		for len(value) > width {
			cut := width
			for cut > 0 && !utf8.RuneStart(value[cut]) {
				cut--
			}
			if cut == 0 {
				return errors.New("invalid_calendar")
			}
			b.WriteString(value[:cut])
			b.WriteString("\r\n ")
			value = value[cut:]
			width = 74
		}
		b.WriteString(value)
		b.WriteString("\r\n")
		return nil
	}
	var component func(*ical.Component) error
	component = func(c *ical.Component) error {
		if err := line("BEGIN:" + c.Name); err != nil {
			return err
		}
		names := make([]string, 0, len(c.Props))
		for name := range c.Props {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			for _, p := range c.Props[name] {
				var text strings.Builder
				text.WriteString(p.Name)
				keys := make([]string, 0, len(p.Params))
				for key := range p.Params {
					keys = append(keys, key)
				}
				sort.Strings(keys)
				for _, key := range keys {
					text.WriteString(";" + key + "=")
					for i, v := range p.Params[key] {
						if i > 0 {
							text.WriteByte(',')
						}
						v = encodeParameter(v)
						if strings.ContainsAny(v, ";:,") {
							v = "\"" + v + "\""
						}
						text.WriteString(v)
					}
				}
				text.WriteByte(':')
				text.WriteString(p.Value)
				if err := line(text.String()); err != nil {
					return err
				}
			}
		}
		for _, child := range c.Children {
			if err := component(child); err != nil {
				return err
			}
		}
		return line("END:" + c.Name)
	}
	if err := component(c.Component); err != nil {
		return nil, err
	}
	if _, err := Decode(b.Bytes()); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func UID(doc Document) string {
	if doc.Calendar == nil {
		return ""
	}
	for _, e := range doc.Calendar.Events() {
		if e.Props.Get("RECURRENCE-ID") == nil {
			return textProp(e.Component, "UID")
		}
	}
	return ""
}
func Values(doc Document, name string) []string {
	var out []string
	if doc.Calendar != nil {
		walk(doc.Calendar.Component, func(c *ical.Component) {
			for _, p := range c.Props.Values(name) {
				v, err := p.Text()
				if err != nil {
					v = p.Value
				}
				out = append(out, v)
			}
		})
	}
	return out
}
func textProp(c *ical.Component, name string) string {
	p := c.Props.Get(name)
	if p == nil {
		return ""
	}
	v, err := p.Text()
	if err != nil {
		return p.Value
	}
	return v
}
func rawProp(c *ical.Component, name string) string {
	if p := c.Props.Get(name); p != nil {
		return p.Value
	}
	return ""
}
