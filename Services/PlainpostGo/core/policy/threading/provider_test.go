package threading

import (
	"reflect"
	"testing"
)

// The provider rule (decision 10, P5-h1b) on its own; the store's upkeep is checked against it in core/store/sqlite
// (random histories) and core/engine/device (every threading-v1 arrival order, the Gmail transcript).

func gmail(key, id, inReplyTo, thread string, sent float64, references ...string) Message {
	m := msg(key, id, inReplyTo, references...)
	m.ProviderThreadID, m.Sent = thread, sent
	return m
}

func TestWithoutProviderThreadsTheRuleIsTheHeaderRule(t *testing.T) {
	set := []Message{
		msg("a", "<a>", ""),
		msg("b", "<b>", "<a>", "<a>"),
		msg("c", "<c>", "<b>"),
		{Key: "n", Subject: "Invoice", Sender: "b@example.com"},
	}
	threads, headers := Assign("acc", set)
	if want := HeaderThreadIDs("acc", set); !reflect.DeepEqual(threads, want) || !reflect.DeepEqual(headers, want) {
		t.Fatalf("threads %v, headers %v, want the header rule's %v", threads, headers, want)
	}
}

func TestAProviderThreadTakesItsEarliestMembersHeaderID(t *testing.T) {
	set := []Message{
		gmail("late", "<late>", "", "7", 300),
		gmail("early", "<early>", "", "7", 100), // no header links them: Gmail joined them
		gmail("tie-b", "<tb>", "", "8", 50),
		gmail("tie-a", "<ta>", "", "8", 50), // same date: the smaller key is earlier
	}
	threads := ThreadIDs("acc", set)
	if threads["late"] != formula(set[1]) || threads["early"] != formula(set[1]) {
		t.Errorf("thread 7: %v, want the earliest member's %s", threads, formula(set[1]))
	}
	if threads["tie-a"] != formula(set[3]) || threads["tie-b"] != formula(set[3]) {
		t.Errorf("thread 8: %v, want tie-a's %s", threads, formula(set[3]))
	}
}

func TestASplitKeepsTheHeaderIDWithTheAnchor(t *testing.T) {
	// b replies to a by its headers, but Gmail put it in a thread of its own: a's thread holds the anchor (a).
	set := []Message{
		gmail("a", "<a>", "", "1", 100),
		gmail("b", "<b>", "<a>", "2", 200, "<a>"),
		gmail("c", "<c>", "<b>", "2", 300, "<a>", "<b>"),
	}
	threads := ThreadIDs("acc", set)
	want := map[string]string{"a": formula(set[0]), "b": SplitThreadID("acc", "2"), "c": SplitThreadID("acc", "2")}
	if !reflect.DeepEqual(threads, want) {
		t.Fatalf("threads %v, want %v", threads, want)
	}
	// The anchor wins even when it isn't the earliest of the contenders.
	set[0].Sent = 900
	if threads := ThreadIDs("acc", set); threads["a"] != formula(set[0]) || threads["b"] != SplitThreadID("acc", "2") {
		t.Fatalf("a later anchor: %v", threads)
	}
}

func TestWithoutTheAnchorTheEarliestThreadKeepsTheHeaderID(t *testing.T) {
	// Two replies to a root that isn't stored, which Gmail keeps apart: both header IDs are the root's.
	set := []Message{
		gmail("x", "<x>", "<root>", "1", 200, "<root>"),
		gmail("y", "<y>", "<root>", "2", 100, "<root>"),
	}
	threads := ThreadIDs("acc", set)
	if threads["y"] != formula(set[1]) || threads["x"] != SplitThreadID("acc", "1") {
		t.Fatalf("threads %v: y, the earliest, keeps %s", threads, formula(set[1]))
	}
	// A root without a provider thread (the backfill hasn't reached it) anchors neither.
	set = append(set, msg("root", "<root>", ""))
	threads = ThreadIDs("acc", set)
	if threads["root"] != formula(set[2]) || threads["y"] != formula(set[2]) || threads["x"] != SplitThreadID("acc", "1") {
		t.Fatalf("threads %v", threads)
	}
}

func TestAReplyJoinsRowsWithoutAProviderThread(t *testing.T) {
	// a and b wait for the backfill; c, Gmail's thread 5, replies to b: it joins them, and so does d, which has no
	// provider thread and replies to c.
	set := []Message{
		msg("a", "<a>", ""),
		msg("b", "<b>", "<a>", "<a>"),
		gmail("c", "<c>", "<b>", "5", 300, "<a>", "<b>"),
		msg("d", "<d>", "<c>"),
	}
	threads := ThreadIDs("acc", set)
	for _, key := range []string{"a", "b", "c", "d"} {
		if threads[key] != formula(set[0]) {
			t.Errorf("%s: %s, want a's %s", key, threads[key], formula(set[0]))
		}
	}
}

func TestAMessageWithoutAProviderThreadFollowsTheNearestOneUpItsChain(t *testing.T) {
	// Gmail joined a and b, which no header links; s, a sent copy before its Sent sync, replies to b: it goes with b.
	set := []Message{
		gmail("a", "<a>", "", "1", 100),
		gmail("b", "<b>", "", "1", 200),
		msg("s", "<s>", "<b>", "<b>"),
		msg("t", "<t>", "<s>", "<b>", "<s>"),
	}
	threads := ThreadIDs("acc", set)
	if threads["s"] != formula(set[0]) || threads["t"] != formula(set[0]) {
		t.Fatalf("threads %v: s and t follow b into %s", threads, formula(set[0]))
	}
	// Under a split thread, it follows the gm: ID.
	set = []Message{
		gmail("a", "<a>", "", "1", 100),
		gmail("b", "<b>", "<a>", "2", 200, "<a>"),
		msg("s", "<s>", "<b>", "<a>", "<b>"),
	}
	if threads := ThreadIDs("acc", set); threads["s"] != SplitThreadID("acc", "2") {
		t.Fatalf("threads %v: s follows b's split thread", threads)
	}
}

func TestACycleWithProviderThreads(t *testing.T) {
	// a and b name each other; the cycle's top is the smaller Message-ID, <a>.
	set := []Message{
		gmail("a", "<a>", "<b>", "1", 100),
		gmail("b", "<b>", "<a>", "2", 200),
		msg("c", "<c>", "<b>"),
	}
	threads, headers := Assign("acc", set)
	top := formula(set[0])
	if headers["a"] != top || headers["b"] != top || headers["c"] != top {
		t.Fatalf("headers %v, want the cycle top's %s", headers, top)
	}
	if threads["a"] != top || threads["b"] != SplitThreadID("acc", "2") || threads["c"] != SplitThreadID("acc", "2") {
		t.Fatalf("threads %v", threads)
	}
}

func TestResolve(t *testing.T) {
	a := Contender{Thread: "1", Earliest: Message{Key: "m1", Sent: 200}}
	b := Contender{Thread: "2", Earliest: Message{Key: "m2", Sent: 100}}
	if got := Resolve("acc", "thr_x", []Contender{a, b}); got["2"] != "thr_x" || got["1"] != SplitThreadID("acc", "1") {
		t.Errorf("by date: %v", got)
	}
	a.HoldsAnchor = true
	if got := Resolve("acc", "thr_x", []Contender{b, a}); got["1"] != "thr_x" || got["2"] != SplitThreadID("acc", "2") {
		t.Errorf("the anchor: %v", got)
	}
	if got := Resolve("acc", "thr_x", nil); len(got) != 0 {
		t.Errorf("no contender: %v", got)
	}
	if SplitThreadID("acc", "1") == SplitThreadID("acc2", "1") || SplitThreadID("acc", "1") == SplitThreadID("acc", "2") {
		t.Error("the gm: ID ignores the account or the thread")
	}
}
