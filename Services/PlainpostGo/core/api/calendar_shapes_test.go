package api

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"
)

// P7-a1, plan decision 3: core-api-v1 has no cross-file $ref, so the calendar's node-calendar-v1 shapes are copied
// into core-api.schema.json's $defs (calendarWire* and a few results). This test fails when a copy drifts from
// node-calendar-v1: its types, required members, bounds, enums and nullability must be the original's, read by the
// rules the copies' $comment states (calendarWireIdentifier):
//
//   - a union without a kind discriminator (oneOf/anyOf of plain shapes) is the join of its branches: a member of
//     any branch, required only where every branch requires it, enums merged, the widest bounds;
//   - a member that may be null, or a string enum that may be "", is optional (absent is null or "");
//   - a message's own "kind" const and an object's cross-member oneOf/not constraints aren't part of the shape;
//   - pattern, format, $comment, title and description are annotations.

const (
	coreAPISchemaPath  = "../../../../Protocol/core-api-v1/core-api.schema.json"
	nodeCalendarSchema = "../../../../Protocol/node-calendar-v1/node-calendar.schema.json"
)

// calendarShapeCopies pairs each copy (a JSON pointer into core-api.schema.json) with its original (into
// node-calendar.schema.json). Every core $def named calendarWire* must be here.
var calendarShapeCopies = [][2]string{
	{"#/$defs/calendarWireIdentifier", "#/$defs/identifier"},
	{"#/$defs/calendarWireCounter", "#/$defs/counter"},
	{"#/$defs/calendarWireTimestamp", "#/$defs/timestamp"},
	{"#/$defs/calendarWireTimeZone", "#/$defs/timezone"},
	{"#/$defs/calendarWireTimeKind", "#/$defs/calendarTime/properties/kind"},
	{"#/$defs/calendarWireTime", "#/$defs/calendarTime"},
	{"#/$defs/calendarWireEventTime", "#/$defs/eventTime"},
	{"#/$defs/calendarWireEditTime", "#/$defs/editTime"},
	{"#/$defs/calendarWireWindow", "#/$defs/window"},
	{"#/$defs/calendarWireProvider", "#/$defs/nativeConnection/properties/kind"},
	{"#/$defs/calendarWireDelivery", "#/$defs/nativeConnection/properties/delivery"},
	{"#/$defs/calendarWireDelivery", "#/$defs/receipt/properties/owner"},
	{"#/$defs/calendarWireStepState", "#/$defs/receipt/properties/calendar"},
	{"#/$defs/calendarWireStepState", "#/$defs/connectionResult/properties/state"},
	{"#/$defs/calendarWireResponse", "#/$defs/command/properties/response"},
	{"#/$defs/calendarWireRepeat", "#/$defs/create/properties/repeat"},
	{"#/$defs/calendarWireConference", "#/$defs/create/properties/conference"},
	{"#/$defs/calendarWireEvent", "#/$defs/nativeEvent"},
	{"#/$defs/calendarWireCollection", "#/$defs/nativeCollection"},
	{"#/$defs/calendarWireConnection", "#/$defs/nativeConnection"},
	{"#/$defs/calendarWireInvitationState", "#/$defs/nativeInvitation/properties/state"},
	{"#/$defs/calendarWireInvitation", "#/$defs/nativeInvitation"},
	{"#/$defs/calendarWireReceipt", "#/$defs/receipt"},
	{"#/$defs/calendarWireCreate", "#/$defs/create"},
	{"#/$defs/calendarWireEdit", "#/$defs/edit"},
	{"#/$defs/calendarWireCommandScope", "#/$defs/command/properties/scope"},
	{"#/$defs/calendarWireCommand", "#/$defs/command"},
	{"#/$defs/calendarWireGoogleConfiguration", "#/$defs/googleConfiguration"},
	{"#/$defs/calendarWireCalDAVConfiguration", "#/$defs/caldavConfiguration"},
	{"#/$defs/calendarWireConfiguration", "#/$defs/configuration"},
	{"#/$defs/calendarWireConnectionCommand", "#/$defs/connectionCommand"},
	{"#/$defs/calendarWireGoogleAvailability", "#/$defs/googleAvailability"},
	{"#/$defs/calendarWireProblemCategory", "#/$defs/problem/properties/category"},
	{"#/$defs/calendarWireProblemCode", "#/$defs/problem/properties/code"},
	{"#/$defs/calendarWireProblem", "#/$defs/problem"},
	// Results that are node-calendar-v1 messages without their kind.
	{"#/$defs/calendarCapabilitiesResult", "#/$defs/capabilities"},
	{"#/$defs/calendarConnectionResult", "#/$defs/connectionResult"},
	{"#/$defs/calendarConnectionCodeValue", "#/$defs/connectionResult/properties/code"},
	// Request members that carry a wire request's member.
	{"#/$defs/calendarWindow/properties/window", "#/$defs/windowRequest/properties/window"},
	{"#/$defs/calendarRefresh/properties/window", "#/$defs/windowRequest/properties/window"},
	{"#/$defs/calendarInvitations/properties/messageIDs", "#/$defs/invitationReadRequest/properties/messageIDs"},
	{"#/$defs/calendarReceipts/properties/operationIDs", "#/$defs/operationReadRequest/properties/operationIDs"},
	{"#/$defs/calendarReceiptsResult/properties/receipts/items", "#/$defs/operationReadResult/properties/receipts/items"},
	{"#/$defs/calendarReceiptsResult/properties/unknownOperationIDs/items", "#/$defs/operationReadResult/properties/unknownOperationIDs/items"},
	{"#/$defs/calendarInvitationsResult/properties/invitations/items", "#/$defs/invitationReadResult/properties/invitations/items"},
	{"#/$defs/calendarEventResult/properties/event", "#/$defs/eventResult/properties/event"},
	{"#/$defs/calendarCommandResult/properties/receipt", "#/$defs/commandResult/properties/receipt"},
	{"#/$defs/calendarCommand/properties/command", "#/$defs/commandRequest/properties/command"},
	{"#/$defs/calendarConfigureNode/properties/command", "#/$defs/connectionRequest/properties/command"},
	{"#/$defs/calendarConfigureCalDAV/properties/caldav", "#/$defs/caldavConfiguration"},
	{"#/$defs/calendarAccountConnections/properties/connections/items", "#/$defs/connectionsResult/properties/connections/items"},
	{"#/$defs/calendarAccountState/properties/coverage", "#/$defs/windowResult/properties/coverage"},
	{"#/$defs/calendarAccountState/properties/refreshedAt", "#/$defs/windowResult/properties/refreshedAt"},
	{"#/$defs/calendarWindowEvent/properties/color", "#/$defs/nativeCollection/properties/color"},
	{"#/$defs/calendarDisconnect/properties/operationID", "#/$defs/disconnectRequest/properties/operationID"},
	{"#/$defs/calendarDisconnect/properties/connectionID", "#/$defs/disconnectRequest/properties/connectionID"},
	{"#/$defs/calendarDisconnect/properties/expectedGeneration", "#/$defs/disconnectRequest/properties/expectedGeneration"},
	{"#/$defs/coreError/properties/calendarProblem", "#/$defs/problem"},
}

func TestCalendarShapesMatchNodeCalendar(t *testing.T) {
	core, wire := loadShapeSchema(t, coreAPISchemaPath), loadShapeSchema(t, nodeCalendarSchema)
	covered := map[string]bool{}
	for _, pair := range calendarShapeCopies {
		covered[pair[0]] = true
		copied, err := core.shape(pair[0])
		if err != nil {
			t.Errorf("%s: %v", pair[0], err)
			continue
		}
		original, err := wire.shape(pair[1])
		if err != nil {
			t.Errorf("%s: %v", pair[1], err)
			continue
		}
		if diff := copied.diff(original, ""); diff != "" {
			t.Errorf("%s differs from node-calendar-v1's %s: %s", pair[0], pair[1], diff)
		}
	}
	for name := range core.defs {
		if strings.HasPrefix(name, "calendarWire") && !covered["#/$defs/"+name] {
			t.Errorf("core-api's %s is a node-calendar-v1 copy (calendarWire*) that calendarShapeCopies doesn't pin", name)
		}
	}
}

// TestCalendarShapeComparisonCatchesDrift: the comparison fails on each kind of drift the plan names (a type, a
// required member, a bound, an enum, nullability), so a passing TestCalendarShapesMatchNodeCalendar means something.
func TestCalendarShapeComparisonCatchesDrift(t *testing.T) {
	drifts := map[string]func(defs map[string]any){
		"a bound": func(defs map[string]any) {
			defs["calendarWireEvent"].(map[string]any)["properties"].(map[string]any)["title"].(map[string]any)["maxLength"] = 1024.0
		},
		"a type": func(defs map[string]any) {
			defs["calendarWireEvent"].(map[string]any)["properties"].(map[string]any)["recurring"] = map[string]any{"type": "string"}
		},
		"a required member": func(defs map[string]any) {
			e := defs["calendarWireEvent"].(map[string]any)
			e["required"] = slices.DeleteFunc(slices.Clone(e["required"].([]any)), func(v any) bool { return v == "notes" })
		},
		"an enum": func(defs map[string]any) {
			defs["calendarWireStepState"].(map[string]any)["enum"] = []any{"pending", "confirmed"}
		},
		"nullability": func(defs map[string]any) {
			i := defs["calendarWireInvitation"].(map[string]any)
			i["required"] = append(slices.Clone(i["required"].([]any)), "meetingURL")
		},
		"a missing member": func(defs map[string]any) {
			delete(defs["calendarWireCommand"].(map[string]any)["properties"].(map[string]any), "targetCalendarID")
		},
	}
	wire := loadShapeSchema(t, nodeCalendarSchema)
	for name, drift := range drifts {
		t.Run(name, func(t *testing.T) {
			core := loadShapeSchema(t, coreAPISchemaPath)
			drift(core.defs)
			failed := false
			for _, pair := range calendarShapeCopies {
				copied, err1 := core.shape(pair[0])
				original, err2 := wire.shape(pair[1])
				if err1 != nil || err2 != nil || copied.diff(original, "") != "" {
					failed = true
				}
			}
			if !failed {
				t.Fatalf("drift in %s went unnoticed", name)
			}
		})
	}
}

type shapeSchema struct {
	root map[string]any
	defs map[string]any
}

func loadShapeSchema(t *testing.T, path string) shapeSchema {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	return shapeSchema{root: root, defs: root["$defs"].(map[string]any)}
}

// pointer resolves a JSON pointer ("#/$defs/a/properties/b").
func (s shapeSchema) pointer(ref string) (map[string]any, error) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, fmt.Errorf("not a local pointer: %s", ref)
	}
	var node any = s.root
	for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
		object, ok := node.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: %s isn't an object", ref, part)
		}
		if node, ok = object[part]; !ok {
			return nil, fmt.Errorf("%s: no %s", ref, part)
		}
	}
	object, ok := node.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s isn't a schema", ref)
	}
	return object, nil
}

// shape is a schema's structure, normalized by the rules above.
type shape struct {
	Type     string
	Enum     []string // a string enum, sorted; nil when any string
	Min, Max *float64 // minLength/maxLength, minimum/maximum or minItems/maxItems
	Unique   bool
	Items    *shape
	Props    map[string]*shape
	Required map[string]bool
	// nullable / emptyable mark a member that may be null or "" (an optional member here); cleared by normalize.
	nullable, emptyable bool
}

func (s shapeSchema) shape(ref string) (*shape, error) {
	node, err := s.pointer(ref)
	if err != nil {
		return nil, err
	}
	out, err := s.canon(node, 0)
	if err != nil {
		return nil, err
	}
	out.nullable, out.emptyable = false, false
	out.normalize()
	return out, nil
}

func number(node map[string]any, key string) *float64 {
	if v, ok := node[key].(float64); ok {
		return &v
	}
	return nil
}

func (s shapeSchema) canon(node map[string]any, depth int) (*shape, error) {
	if depth > 32 {
		return nil, fmt.Errorf("schema nests too deep")
	}
	if ref, ok := node["$ref"].(string); ok {
		target, err := s.pointer(ref)
		if err != nil {
			return nil, err
		}
		return s.canon(target, depth+1)
	}
	_, hasType := node["type"]
	_, hasProps := node["properties"]
	if !hasType && !hasProps {
		for _, key := range []string{"oneOf", "anyOf"} {
			branches, ok := node[key].([]any)
			if !ok {
				continue
			}
			var joined *shape
			for _, branch := range branches {
				b, err := s.canon(branch.(map[string]any), depth+1)
				if err != nil {
					return nil, err
				}
				if joined, err = join(joined, b); err != nil {
					return nil, err
				}
			}
			return joined, nil
		}
	}
	if value, ok := node["const"]; ok {
		switch v := value.(type) {
		case string:
			if v == "" {
				zero := 0.0
				return &shape{Type: "string", Min: &zero, Max: &zero}, nil
			}
			return &shape{Type: "string", Enum: []string{v}}, nil
		case bool:
			return &shape{Type: "boolean"}, nil
		}
		return nil, fmt.Errorf("unsupported const %v", value)
	}
	if values, ok := node["enum"].([]any); ok {
		out := &shape{Type: "string"}
		for _, v := range values {
			text, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("a non-string enum value %v", v)
			}
			if text == "" {
				out.emptyable = true
				continue
			}
			out.Enum = append(out.Enum, text)
		}
		slices.Sort(out.Enum)
		return out, nil
	}
	typ, nullable := "", false
	switch t := node["type"].(type) {
	case string:
		typ = t
	case []any:
		for _, v := range t {
			if v == "null" {
				nullable = true
			} else {
				typ = v.(string)
			}
		}
	default:
		if hasProps {
			typ = "object"
		}
	}
	out := &shape{Type: typ, nullable: nullable}
	switch typ {
	case "null":
	case "string":
		out.Min, out.Max = number(node, "minLength"), number(node, "maxLength")
	case "integer", "number":
		out.Min, out.Max = number(node, "minimum"), number(node, "maximum")
	case "boolean":
	case "array":
		out.Min, out.Max = number(node, "minItems"), number(node, "maxItems")
		out.Unique, _ = node["uniqueItems"].(bool)
		items, ok := node["items"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("an array without one items schema")
		}
		item, err := s.canon(items, depth+1)
		if err != nil {
			return nil, err
		}
		out.Items = item
	case "object":
		out.Props, out.Required = map[string]*shape{}, map[string]bool{}
		properties, _ := node["properties"].(map[string]any)
		for name, p := range properties {
			member := p.(map[string]any)
			if value, isConst := member["const"].(string); isConst && name == "kind" && isMessageKind(value) {
				continue // the message's own discriminator
			}
			child, err := s.canon(member, depth+1)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			out.Props[name] = child
		}
		required, _ := node["required"].([]any)
		for _, r := range required {
			if _, ok := out.Props[r.(string)]; ok {
				out.Required[r.(string)] = true
			}
		}
	default:
		return nil, fmt.Errorf("unsupported schema %v", node)
	}
	return out, nil
}

// isMessageKind reports a message's discriminator: node-calendar-v1's "node-calendar.…" kinds and core-api's
// PascalCase request and result kinds (not a data member such as a floating time's kind "date_time").
func isMessageKind(value string) bool {
	return strings.HasPrefix(value, "node-calendar.") || value != "" && unicode.IsUpper([]rune(value)[0])
}

// join is the shape of "a or b".
func join(a, b *shape) (*shape, error) {
	switch {
	case a == nil:
		return b, nil
	case a.Type == "null":
		c := *b
		c.nullable = true
		return &c, nil
	case b.Type == "null":
		c := *a
		c.nullable = true
		return &c, nil
	case a.Type != b.Type:
		return nil, fmt.Errorf("a union of %s and %s", a.Type, b.Type)
	}
	out := &shape{Type: a.Type, nullable: a.nullable || b.nullable, emptyable: a.emptyable || b.emptyable, Unique: a.Unique && b.Unique}
	if a.Enum != nil && b.Enum != nil {
		out.Enum = slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(a.Enum), b.Enum...))))
	}
	out.Min = widest(a.Min, b.Min, func(x, y float64) bool { return x < y })
	out.Max = widest(a.Max, b.Max, func(x, y float64) bool { return x > y })
	if out.Type == "string" && out.Min != nil && *out.Min == 0 {
		out.Min = nil
	}
	if a.Items != nil || b.Items != nil {
		if a.Items == nil || b.Items == nil {
			return nil, fmt.Errorf("an array union without items")
		}
		items, err := join(a.Items, b.Items)
		if err != nil {
			return nil, err
		}
		out.Items = items
	}
	if a.Type == "object" {
		out.Props, out.Required = map[string]*shape{}, map[string]bool{}
		for name, p := range a.Props {
			out.Props[name] = p
		}
		for name, p := range b.Props {
			joined, err := join(out.Props[name], p)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			out.Props[name] = joined
		}
		for name := range out.Props {
			if a.Required[name] && b.Required[name] {
				out.Required[name] = true
			}
		}
	}
	return out, nil
}

// widest is the looser of two bounds; absent (unbounded) wins.
func widest(a, b *float64, looser func(x, y float64) bool) *float64 {
	if a == nil || b == nil {
		return nil
	}
	if looser(*a, *b) {
		return a
	}
	return b
}

// normalize applies "may be null or \"\" is optional" to every object, and drops a string's minLength 0.
func (s *shape) normalize() {
	if s.Type == "string" && s.Min != nil && *s.Min == 0 {
		s.Min = nil
	}
	if s.Items != nil {
		s.Items.normalize()
	}
	for name, p := range s.Props {
		if p.nullable || p.emptyable {
			delete(s.Required, name)
			p.nullable, p.emptyable = false, false
		}
		p.normalize()
	}
}

func (a *shape) diff(b *shape, path string) string {
	at := func(what string, x, y any) string {
		return fmt.Sprintf("%s: %s %v ≠ %v", cmpOr(path, "(root)"), what, x, y)
	}
	switch {
	case a.Type != b.Type:
		return at("type", a.Type, b.Type)
	case !slices.Equal(a.Enum, b.Enum):
		return at("enum", a.Enum, b.Enum)
	case !sameBound(a.Min, b.Min):
		return at("lower bound", deref(a.Min), deref(b.Min))
	case !sameBound(a.Max, b.Max):
		return at("upper bound", deref(a.Max), deref(b.Max))
	case a.Unique != b.Unique:
		return at("uniqueItems", a.Unique, b.Unique)
	case (a.Items == nil) != (b.Items == nil):
		return at("items", a.Items != nil, b.Items != nil)
	case a.Items != nil:
		if d := a.Items.diff(b.Items, path+"[]"); d != "" {
			return d
		}
	}
	if !reflect.DeepEqual(slices.Sorted(maps.Keys(a.Props)), slices.Sorted(maps.Keys(b.Props))) {
		return at("members", slices.Sorted(maps.Keys(a.Props)), slices.Sorted(maps.Keys(b.Props)))
	}
	if !reflect.DeepEqual(slices.Sorted(maps.Keys(a.Required)), slices.Sorted(maps.Keys(b.Required))) {
		return at("required", slices.Sorted(maps.Keys(a.Required)), slices.Sorted(maps.Keys(b.Required)))
	}
	for _, name := range slices.Sorted(maps.Keys(a.Props)) {
		if d := a.Props[name].diff(b.Props[name], path+"."+name); d != "" {
			return d
		}
	}
	return ""
}

func sameBound(a, b *float64) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func deref(v *float64) any {
	if v == nil {
		return "none"
	}
	return *v
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
