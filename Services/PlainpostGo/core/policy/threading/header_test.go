package threading

import (
	"fmt"
	"testing"
)

// The header rule (decision 10) on its own: the store's incremental upkeep is checked against it in
// core/engine/device (every threading-v1 arrival order) and core/store/sqlite (merges, cycles, the pass).

func formula(m Message) string {
	return ThreadID("acc", m.MessageID, m.InReplyTo, m.References, m.Subject, m.Sender)
}

func msg(key, id, inReplyTo string, references ...string) Message {
	return Message{Key: key, MessageID: id, InReplyTo: inReplyTo, References: references, Subject: "Plans", Sender: "a@example.com"}
}

func TestParentLink(t *testing.T) {
	for _, c := range []struct {
		inReplyTo  string
		references []string
		want       string
	}{
		{"", nil, ""},
		{"<p>", nil, "<p>"},
		{"<p>", []string{"<a>", "<q>"}, "<p>"},
		{"", []string{"<a>", "<q>"}, "<q>"},
	} {
		if got := ParentLink(c.inReplyTo, c.references); got != c.want {
			t.Errorf("ParentLink(%q, %v) = %q, want %q", c.inReplyTo, c.references, got, c.want)
		}
	}
}

func TestWellFormedThreadsKeepTheFormulasIDs(t *testing.T) {
	set := []Message{
		msg("a", "<a>", ""),
		msg("b", "<b>", "<a>", "<a>"),
		msg("c", "<c>", "<b>", "<a>", "<b>"),
		// The root isn't stored: every member still names it first.
		msg("y", "<y>", "<x>", "<x>"),
		msg("z", "<z>", "<y>", "<x>", "<y>"),
		// No IDs at all: the sender and subject fallback.
		{Key: "n", Subject: "Re: Invoice", Sender: "B@example.com"},
	}
	ids := HeaderThreadIDs("acc", set)
	for _, m := range set {
		if ids[m.Key] != formula(m) {
			t.Errorf("%s: %s, want the formula's %s", m.Key, ids[m.Key], formula(m))
		}
	}
}

func TestAReplyNamingOnlyItsParentJoinsTheParentsThread(t *testing.T) {
	set := []Message{
		msg("a", "<a>", ""),
		msg("b", "<b>", "<a>", "<a>"),
		msg("c", "<c>", "<b>"), // In-Reply-To only: the formula alone gives thr(<b>)
		msg("d", "<d>", "", "<c>"),
	}
	ids := HeaderThreadIDs("acc", set)
	want := formula(set[0])
	for _, m := range set {
		if ids[m.Key] != want {
			t.Errorf("%s: %s, want %s", m.Key, ids[m.Key], want)
		}
	}
	if formula(set[2]) == want {
		t.Fatal("the case doesn't exercise a joined broken chain")
	}
}

func TestACycleTopsAtItsSmallestMessageID(t *testing.T) {
	set := []Message{
		msg("k1", "<m2>", "<m1>"),
		msg("k2", "<m1>", "<m3>"),
		msg("k3", "<m3>", "<m2>"),
		msg("tail", "<t>", "<m2>"),
		msg("self", "<s>", "<s>"),
	}
	ids := HeaderThreadIDs("acc", set)
	want := formula(set[1]) // <m1> is the smallest member
	for _, key := range []string{"k1", "k2", "k3", "tail"} {
		if ids[key] != want {
			t.Errorf("%s: %s, want %s", key, ids[key], want)
		}
	}
	if ids["self"] != formula(set[4]) {
		t.Errorf("a message naming itself is its own top: %s", ids["self"])
	}
}

func TestASharedMessageIDResolvesToTheLowestKey(t *testing.T) {
	// Two rows carry <p>: the lower key is the parent, whatever its own parent is.
	set := []Message{
		msg("root", "<r>", ""),
		msg("p2", "<p>", ""),
		msg("p1", "<p>", "<r>", "<r>"),
		msg("child", "<c>", "<p>"),
	}
	ids := HeaderThreadIDs("acc", set)
	if want := formula(set[0]); ids["child"] != want {
		t.Errorf("child: %s, want the lowest key's thread %s", ids["child"], want)
	}
}

func TestTheIDsDependOnTheSetNotItsOrder(t *testing.T) {
	set := []Message{
		msg("a", "<a>", ""),
		msg("b", "<b>", "<a>", "<a>"),
		msg("c", "<c>", "<b>"),
		msg("k1", "<m2>", "<m1>"),
		msg("k2", "<m1>", "<m2>"),
		msg("x", "<x>", "<m1>"),
	}
	want := HeaderThreadIDs("acc", set)
	permute(len(set), func(order []int) {
		shuffled := make([]Message, len(set))
		for i, index := range order {
			shuffled[i] = set[index]
		}
		got := HeaderThreadIDs("acc", shuffled)
		for key, id := range want {
			if got[key] != id {
				t.Fatalf("order %v: %s is %s, want %s", order, key, got[key], id)
			}
		}
	})
}

// permute calls visit with every permutation of 0..<n (Heap's algorithm).
func permute(n int, visit func([]int)) {
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	var generate func(k int)
	generate = func(k int) {
		if k <= 1 {
			visit(append([]int(nil), order...))
			return
		}
		for i := 0; i < k; i++ {
			generate(k - 1)
			if k%2 == 0 {
				order[i], order[k-1] = order[k-1], order[i]
			} else {
				order[0], order[k-1] = order[k-1], order[0]
			}
		}
	}
	generate(n)
}

func ExampleHeaderThreadIDs() {
	ids := HeaderThreadIDs("acc", []Message{
		{Key: "a", MessageID: "<a@x>"},
		{Key: "b", MessageID: "<b@x>", InReplyTo: "<a@x>", References: []string{"<a@x>"}},
		{Key: "c", MessageID: "<c@x>", InReplyTo: "<b@x>"},
	})
	fmt.Println(ids["a"] == ids["b"], ids["b"] == ids["c"])
	// Output: true true
}
