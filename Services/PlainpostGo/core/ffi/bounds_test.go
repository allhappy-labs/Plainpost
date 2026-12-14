package ffi

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// TestStoreRequestBounds walks the schema of every phase 4 store and mail request (P4-c, P4-d2, P4-d3, P4-e2), and
// of every kind registered with registerBounds (P5-r0a): from a
// request built from the schema with every member present and in range (which must pass), each bounded member is
// pushed one past each bound it has (maxLength, minLength, maximum, minimum, maxItems, minItems), and the core must
// refuse it before dispatch (spec A2: invalid_request). A new bounded member the validator misses fails here.
func TestStoreRequestBounds(t *testing.T) {
	raw, err := os.ReadFile("../../../../Protocol/core-api-v1/core-api.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs map[string]map[string]any `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	w := boundsWalker{defs: schema.Defs}
	kinds := []string{
		"syncNow", "historicalSync", "runFor", "debugStartIMAPFixture", "debugTrustCertificate",
		"mailboxAction", "setMessageLabel", "saveDraft", "deleteDraft", "renderDraft", "sendDraft", "deliverApprovedSend", "denySend", "cancelSendRequest", "claimRoutedSend", "settleRoutedSend",
		"setClassification", "setAILabels", "markAutoDone",
		"mailLabelWrite", "recordRuleActions", "mailRuleRunWrite",
		"requestSend", "syncDraftToServer",
		"applyMirrorBatch", "journalIntent", "queuedChange",
	}
	for _, registered := range boundsChecks { // P5-r0a: the kinds bounds_<domain>.go registers
		kinds = append(kinds, registered.kind)
	}
	checked := 0
	for _, kind := range kinds {
		def := w.defs[kind]
		base := w.instance(def)
		if err := validateJSON(base); err != nil {
			t.Fatalf("%s: the in-range request is refused: %v", kind, err)
		}
		for _, bound := range w.bounds(def, nil) {
			mutated := deepCopy(base)
			if !bound.apply(&w, mutated) {
				t.Errorf("%s %s: the generated request lacks the member", kind, bound)
				continue
			}
			checked++
			if err := validateJSON(mutated); err == nil {
				t.Errorf("%s %s: accepted out of range", kind, bound)
			}
		}
	}
	if checked < 100 {
		t.Fatalf("only %d bounds checked", checked)
	}
	t.Logf("%d bounds checked over %d requests", checked, len(kinds))
}

func validateJSON(request any) error {
	data, err := json.Marshal(map[string]any{"request": request})
	if err != nil {
		return err
	}
	var envelope api.RequestEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return validateRequest(envelope)
}

type boundsWalker struct{ defs map[string]map[string]any }

func (w *boundsWalker) resolve(node map[string]any) map[string]any {
	for {
		ref, ok := node["$ref"].(string)
		if !ok {
			return node
		}
		if !strings.HasPrefix(ref, "#/$defs/") {
			// Another family's type (agent-actions slice 5: PerformAction.action is mail-actions-v1's): its bounds are
			// that family's, checked where it is decoded (actionpolicy.Validate), so the walk takes a valid instance.
			return map[string]any{externalRef: ref}
		}
		node = w.defs[strings.TrimPrefix(ref, "#/$defs/")]
	}
}

// externalRef marks a resolved cross-family $ref; externalInstances are a valid value of each one the schema names.
const externalRef = "x-external-ref"

var externalInstances = map[string]any{
	"../mail-actions-v1/mail-actions.schema.json#/$defs/action": map[string]any{"kind": "mail.archive", "messageIDs": []any{"m1"}},
}

func num(node map[string]any, key string) (float64, bool) {
	v, ok := node[key].(float64)
	return v, ok
}

// instance is a value of node with every member present, each in range.
func (w *boundsWalker) instance(node map[string]any) any {
	node = w.resolve(node)
	if ref, ok := node[externalRef].(string); ok {
		instance, known := externalInstances[ref]
		if !known {
			panic("no instance of " + ref)
		}
		return instance
	}
	if c, ok := node["const"]; ok {
		return c
	}
	if e, ok := node["enum"].([]any); ok {
		return e[0]
	}
	if variants, ok := node["oneOf"].([]any); ok {
		return w.instance(variants[0].(map[string]any))
	}
	typ, _ := node["type"].(string)
	if types, ok := node["type"].([]any); ok {
		typ = types[0].(string)
	}
	switch typ {
	case "object", "":
		out := map[string]any{}
		properties, _ := node["properties"].(map[string]any)
		for name, p := range properties {
			out[name] = w.instance(p.(map[string]any))
		}
		return out
	case "string":
		n := 1
		if m, ok := num(node, "minLength"); ok && int(m) > n {
			n = int(m)
		}
		if m, ok := num(node, "maxLength"); ok && int(m) < n {
			n = int(m)
		}
		return strings.Repeat("a", n)
	case "integer":
		v := 1.0
		if m, ok := num(node, "minimum"); ok && m > v {
			v = m
		}
		if m, ok := num(node, "maximum"); ok && m < v {
			v = m
		}
		return v
	case "number":
		return 1.0
	case "boolean":
		return false
	case "array":
		items := w.resolve(node["items"].(map[string]any))
		if variants, ok := items["oneOf"].([]any); ok {
			// One element of each variant, so every variant's members are reachable.
			out := []any{}
			for _, v := range variants {
				out = append(out, w.instance(v.(map[string]any)))
			}
			return out
		}
		return []any{w.instance(items)}
	}
	panic("unhandled schema type " + typ)
}

type step struct {
	property string
	item     bool
	variant  string // the item's fixed kind, for a union element
}

type bound struct {
	path    []step
	keyword string
	limit   float64
}

func (b bound) String() string {
	var parts []string
	for _, s := range b.path {
		switch {
		case s.item && s.variant != "":
			parts = append(parts, "[]|"+s.variant)
		case s.item:
			parts = append(parts, "[]")
		default:
			parts = append(parts, "."+s.property)
		}
	}
	return fmt.Sprintf("%s %s %v", strings.Join(parts, ""), b.keyword, b.limit)
}

func (w *boundsWalker) bounds(node map[string]any, path []step) []bound {
	node = w.resolve(node)
	var out []bound
	here := func(keyword string) {
		if v, ok := num(node, keyword); ok {
			out = append(out, bound{path: append([]step(nil), path...), keyword: keyword, limit: v})
		}
	}
	for _, k := range []string{"maxLength", "minLength", "maximum", "minimum", "maxItems", "minItems"} {
		here(k)
	}
	if minLength, _ := num(node, "minLength"); minLength == 0 {
		out = removeKeyword(out, len(path), "minLength")
	}
	properties, _ := node["properties"].(map[string]any)
	for name, p := range properties {
		out = append(out, w.bounds(p.(map[string]any), append(path, step{property: name}))...)
	}
	if items, ok := node["items"].(map[string]any); ok {
		items = w.resolve(items)
		if variants, ok := items["oneOf"].([]any); ok {
			for _, v := range variants {
				vd := w.resolve(v.(map[string]any))
				kind := vd["properties"].(map[string]any)["kind"].(map[string]any)["const"].(string)
				out = append(out, w.bounds(vd, append(path, step{item: true, variant: kind}))...)
			}
		} else {
			out = append(out, w.bounds(items, append(path, step{item: true}))...)
		}
	}
	return out
}

func removeKeyword(bounds []bound, depth int, keyword string) []bound {
	out := bounds[:0]
	for _, b := range bounds {
		if !(len(b.path) == depth && b.keyword == keyword) {
			out = append(out, b)
		}
	}
	return out
}

// apply pushes the member one past its bound in value; false when value lacks the member.
func (b bound) apply(w *boundsWalker, value any) bool {
	parent := value
	for i, s := range b.path[:len(b.path)-0] {
		last := i == len(b.path)-1
		if s.item {
			list, ok := parent.([]any)
			if !ok || len(list) == 0 {
				return false
			}
			index := 0
			if s.variant != "" {
				index = -1
				for j, e := range list {
					if m, ok := e.(map[string]any); ok && m["kind"] == s.variant {
						index = j
					}
				}
				if index < 0 {
					return false
				}
			}
			if last {
				list[index] = b.push(list[index])
				return true
			}
			parent = list[index]
			continue
		}
		object, ok := parent.(map[string]any)
		if !ok {
			return false
		}
		member, ok := object[s.property]
		if !ok {
			return false
		}
		if last {
			object[s.property] = b.push(member)
			return true
		}
		parent = member
	}
	// The bound is on the request itself (none are).
	return false
}

func (b bound) push(member any) any {
	switch b.keyword {
	case "maxLength":
		return strings.Repeat("a", int(b.limit)+1)
	case "minLength":
		return strings.Repeat("a", int(b.limit)-1)
	case "maximum":
		return b.limit + 1
	case "minimum":
		if b.limit <= -math.MaxInt64 {
			return member
		}
		return b.limit - 1
	case "maxItems":
		list := member.([]any)
		out := make([]any, int(b.limit)+1)
		for i := range out {
			out[i] = deepCopy(list[0])
		}
		return out
	case "minItems":
		return make([]any, int(b.limit)-1)
	}
	panic(b.keyword)
}

func deepCopy(value any) any {
	data, _ := json.Marshal(value)
	var out any
	_ = json.Unmarshal(data, &out)
	return out
}
