package mirror

import (
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Decision 20's gate (P6-m): the mirror commits a page per transaction with one rethread step, so a long chain
// linked only by In-Reply-To mirrors in one pass with a rethread count linear in the chain, and one message the store
// refuses doesn't hold up the rest of its page.

// addChain puts a chain c0 <- c1 <- … <- c(n-1) on the Node, each naming only its parent, c(n-1) the newest.
func addChain(h *harness, n int) {
	for i := 0; i < n; i++ {
		rfc := fmt.Sprintf("<c%d@x>", i)
		spec := nodetest.MessageSpec{ID: fmt.Sprintf("c%04d", i), RFCMessageID: &rfc,
			Memberships: []nodetest.Membership{{Path: "INBOX", UIDValidity: 7, UID: uint32(i + 1)}},
			ReceivedAt:  nodetest.Epoch.Add(time.Duration(i) * time.Second), Subject: "Chain"}
		if i > 0 {
			spec.InReplyTo = fmt.Sprintf("<c%d@x>", i-1)
		}
		h.node.AddMessage(spec)
	}
}

func (h *harness) count(query string, args ...any) int64 {
	h.t.Helper()
	rows := h.rows(query, args...)
	return rows[0]["n"].(int64)
}

func TestAThousandMessageInReplyToChainMirrorsInOnePassWithALinearRethreadCount(t *testing.T) {
	const n = 1000
	h := newHarness(t, []string{"node"})
	addChain(h, n)
	m := New(Config{Store: h.db, NodeID: h.nodeID, Client: NewClient(h.session), PageSize: 200, Clock: h.clock})
	result, err := m.Pass(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Committed != n || !result.Complete || result.HasMore || result.IdentityMismatches != 0 {
		t.Fatalf("pass %+v", result)
	}
	if threads := h.count(`SELECT COUNT(DISTINCT thread_id) AS n FROM messages`); threads != 1 {
		t.Fatalf("%d threads, want the chain's one", threads)
	}
	// Pages come newest first: page k (k = 0…4) moves the 200·k rows the earlier pages stored, once each, when
	// its older messages reach the root. 200·(0+1+2+3+4) = 2000 = 2n, against n²/2 for a commit per message.
	moves := h.count(`SELECT COUNT(*) AS n FROM core_changes WHERE kind = ?`, store.ChangeRethreaded)
	pages := int64(n / 200)
	if want := int64(200) * pages * (pages - 1) / 2; moves != want {
		t.Fatalf("%d rethreaded changes, want %d (each stored row moves once per page)", moves, want)
	}
	if moves > 2*n {
		t.Fatalf("%d rethreaded changes for a chain of %d: not linear", moves, n)
	}
}

func TestOneMessageTheStoreRefusesDoesNotBlockItsPage(t *testing.T) {
	h := newHarness(t, []string{"node"})
	for i := 1; i <= 3; i++ {
		h.node.AddMessage(nodetest.MessageSpec{ID: fmt.Sprintf("m%d", i),
			Memberships: []nodetest.Membership{{Path: "INBOX", UIDValidity: 7, UID: uint32(i)}}})
	}
	// m2's key changes hands between the mirror's check and its commit (Swift's comment: "a key changed hands
	// since it was verified"): another local message takes INBOX 7/2 inside the page's transaction.
	h.exec(`CREATE TRIGGER take_key BEFORE INSERT ON node_mirror_message_links WHEN NEW.node_message_id = 'm1'
		BEGIN
			INSERT INTO messages (id, thread_id, from_email, subject, preview, smart_category, account_id, rfc_message_id)
			VALUES ('local-other', 'thread-other', 'x@example.test', 'Other', '', 'personal', 'acc-0', '<other@example.test>');
			INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
			VALUES ('acc-0', 'INBOX', 7, 2, 'local-other');
		END`)
	m := New(Config{Store: h.db, NodeID: h.nodeID, Client: NewClient(h.session), Clock: h.clock})
	result, err := m.Pass(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Committed != 2 || result.IdentityMismatches != 1 {
		t.Fatalf("pass %+v, want 2 committed and 1 left for a later pass", result)
	}
	for _, id := range []string{"m1", "m3"} {
		if h.count(`SELECT COUNT(*) AS n FROM node_mirror_message_links WHERE node_message_id = ?`, id) != 1 {
			t.Fatalf("%s not mirrored", id)
		}
	}
	if h.count(`SELECT COUNT(*) AS n FROM node_mirror_message_links WHERE node_message_id = 'm2'`) != 0 {
		t.Fatal("m2 was linked over another message's key")
	}
	if owner := h.rows(`SELECT message_id FROM mailbox_messages WHERE mailbox_path = 'INBOX' AND uid = 2`)[0]["message_id"]; owner != "local-other" {
		t.Fatalf("INBOX 7/2 now %v", owner)
	}
}

// BenchmarkMirror is N1 on Linux (information only; decision 17: the Mac's run counts): an initial mirror of
// PLAINPOST_N1_MESSAGES (default 1000) messages from the fake Node, and an incremental pass of 50 deltas.
func BenchmarkMirror(b *testing.B) {
	n := 1000
	if value := os.Getenv("PLAINPOST_N1_MESSAGES"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed <= 0 {
			b.Fatalf("PLAINPOST_N1_MESSAGES=%q", value)
		}
		n = parsed
	}
	b.Run(fmt.Sprintf("initial-%d", n), func(b *testing.B) {
		for range b.N {
			b.StopTimer()
			h := newHarness(b, []string{"node"})
			for i := 0; i < n; i++ {
				h.node.AddMessage(nodetest.MessageSpec{ID: fmt.Sprintf("m%06d", i),
					Memberships: []nodetest.Membership{{Path: "INBOX", UIDValidity: 7, UID: uint32(i + 1)}},
					ReceivedAt:  nodetest.Epoch.Add(time.Duration(i) * time.Second)})
			}
			m := New(Config{Store: h.db, NodeID: h.nodeID, Client: NewClient(h.session), PageSize: 200, Clock: h.clock,
				Limits: Limits{MaximumPagesPerPass: 1 << 20, CoordinateBatch: 200, AttachmentBytes: 50 << 20,
					AggregateAttachmentBytes: 100 << 20, AttachmentCount: 256, AuditRetryDelay: time.Hour}})
			b.StartTimer()
			result, err := m.Pass(h.ctx)
			b.StopTimer()
			if err != nil || result.Committed != n {
				b.Fatalf("pass %+v %v", result, err)
			}
		}
	})
	b.Run("incremental-50", func(b *testing.B) {
		h := newHarness(b, []string{"node"})
		m := New(Config{Store: h.db, NodeID: h.nodeID, Client: NewClient(h.session), Clock: h.clock})
		if _, err := m.Pass(h.ctx); err != nil {
			b.Fatal(err)
		}
		next := 0
		b.ResetTimer()
		for range b.N {
			b.StopTimer()
			for i := 0; i < 50; i++ {
				h.node.AddMessage(nodetest.MessageSpec{ID: fmt.Sprintf("d%07d", next),
					Memberships: []nodetest.Membership{{Path: "INBOX", UIDValidity: 7, UID: uint32(next + 1)}}})
				next++
			}
			b.StartTimer()
			if result, err := m.Pass(h.ctx); err != nil || result.Committed != 50 {
				b.Fatalf("pass %+v %v", result, err)
			}
		}
	})
}

// A record the store refuses for its identity is counted and left out; any other refusal (an invalid payload, an op
// it couldn't decode) stops the pass, as Swift's commit(_:) lets it throw.
func TestARefusedRecordStopsThePassUnlessItsIdentityChangedHands(t *testing.T) {
	var t0 tally
	if err := t0.refusedOp(sqlite.Refuse(sqlite.RefusalMessageIdentityMismatch, "key")); err != nil {
		t.Fatalf("identity mismatch: %v", err)
	}
	for _, refusal := range []error{sqlite.Refuse(sqlite.RefusalInvalidMirrorPayload, "memberships"), &sqlite.InvalidOpError{Message: "hydration x"}} {
		if err := t0.refusedOp(refusal); err != refusal {
			t.Fatalf("refusal %v returned %v, want it to stop the pass", refusal, err)
		}
	}
	if t0.identityMismatches != 1 {
		t.Fatalf("tally %+v, want 1 identity mismatch", t0)
	}
}
