package sqlite

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
)

func TestTextLeafStemsOnlyUnquotedWordsAnywhereOrInTheSubject(t *testing.T) {
	cases := []struct {
		leaf textLeaf
		want string
	}{
		{textLeaf{value: "orders", prefix: true}, `"order"*`},
		{textLeaf{value: "orders", prefix: true, field: searchquery.FieldSubject}, `subject : "order"*`},
		{textLeaf{value: "orders", prefix: true, field: searchquery.FieldFrom}, `sender : "orders"*`},
		{textLeaf{value: "orders", prefix: true, field: searchquery.FieldFilename}, `filenames : "orders"*`},
		{textLeaf{value: "coffee orders"}, `"coffee orders"`},
	}
	for _, c := range cases {
		if got := c.leaf.ftsExpression(); got != c.want {
			t.Errorf("%+v = %s, want %s", c.leaf, got, c.want)
		}
	}
}

func TestProximityQueryNeedsTwoPlainLeaves(t *testing.T) {
	plain := func(v string) textLeaf { return textLeaf{value: v, prefix: true} }
	if got := proximityQuery([]textLeaf{plain("coffee")}); got != "" {
		t.Errorf("one leaf = %q", got)
	}
	if got := proximityQuery([]textLeaf{plain("coffee"), {value: "shop", prefix: true, field: searchquery.FieldFrom}}); got != "" {
		t.Errorf("one plain leaf = %q", got)
	}
	if got := proximityQuery([]textLeaf{plain("orders"), plain("order")}); got != "" {
		t.Errorf("one word twice = %q", got)
	}
	got := proximityQuery([]textLeaf{plain("coffee"), plain("orders"), {value: "corner shop"}})
	if want := `NEAR("coffee"* "order"* "corner shop", 4)`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A word the tokenizer drops (punctuation alone) is an empty phrase inside the proximity query; the search still
// answers, in both modes, as it did before proximity.
func TestSearchProximityToleratesWordsWithoutTokens(t *testing.T) {
	f := newSearchFixture(t)
	f.insert(doc("m-1").with(func(d *searchDoc) { d.subject, d.body = "Coffee shop", "coffee shop order" }))
	for _, query := range []string{"coffee @@", "@@ coffee", `coffee "!!"`, "coffee … shop", "coffee shop 🙂"} {
		for _, mode := range []SearchMode{SearchMessages, SearchConversations} {
			request := f.request(query, 10, nil)
			request.Mode = mode
			if _, err := f.reader.Search(context.Background(), request); err != nil {
				t.Errorf("%q (%s): %v", query, mode, err)
			}
		}
	}
}
