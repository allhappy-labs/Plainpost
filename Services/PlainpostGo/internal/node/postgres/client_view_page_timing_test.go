package postgres

// Measuring harness for the view pages (the scroll-past-window design, "Device views page too"): each filter's page
// statement on one 30,000-message account, beside the mailbox page's for scale. Opt in with
//
//	PLAINPOST_VIEW_PAGE_TIMING=1 TEST_POSTGRES_URL=... go test \
//	  -tags 'libsqlite3 sqlite_omit_load_extension' -run TestViewPageTiming -v ./internal/node/postgres/
//
// PLAINPOST_VIEW_PAGE_TIMING_ROUNDS (default 20) sets the timed runs per statement. Each prints one VIEW_PAGE_TIMING
// line with the median and p95 of the statement's execution time (EXPLAIN ANALYZE), and its plan's first lines (all
// of it with PLAINPOST_VIEW_PAGE_TIMING_PLANS=1).

import (
	"context"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

var viewPageTimingExecution = regexp.MustCompile(`Execution Time: ([0-9.]+) ms`)

func TestViewPageTiming(t *testing.T) {
	if os.Getenv("PLAINPOST_VIEW_PAGE_TIMING") != "1" {
		t.Skip("set PLAINPOST_VIEW_PAGE_TIMING=1 to measure")
	}
	rounds := calendarTimingInt("PLAINPOST_VIEW_PAGE_TIMING_ROUNDS", 20)
	repository, logical := liveRepository(t)
	ctx := context.Background()
	// 30,000 messages an hour apart: 27,000 in INBOX, 2,900 in Archive, 100 in Small. 2% flagged, 5% unread. Every
	// message has a Message-ID, and each answers the one before it in its chain of 30 (In-Reply-To, and References to
	// the chain's first and the one before), as the provider wrote them: <Chain-c.Msg-n@Example.Test>.
	for _, mailbox := range []string{"INBOX", "Archive", "Small"} {
		if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, mailbox, 1); err != nil {
			t.Fatal(err)
		}
	}
	seed, err := repository.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = seed.Rollback(ctx) }()
	if _, err := seed.Exec(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO node_threads(account_id,id) SELECT $1, 'bulk-t'||n FROM generate_series(1,30000) AS n`,
		`INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document,rfc_message_id,in_reply_to,message_references)
			SELECT $1, 'bulk-'||n, 'bulk-t'||n, timestamptz '2026-12-01 12:00:00+00'-n*interval '1 hour', to_tsvector('simple',''),
				'<Chain-'||(n/30)||'.Msg-'||n||'@Example.Test>',
				CASE WHEN n%30=0 THEN '[]'::jsonb ELSE jsonb_build_array('<Chain-'||(n/30)||'.Msg-'||(n-1)||'@Example.Test>') END,
				CASE WHEN n%30=0 THEN '[]'::jsonb ELSE jsonb_build_array('<Chain-'||(n/30)||'.Msg-'||(n/30*30)||'@Example.Test>', '<Chain-'||(n/30)||'.Msg-'||(n-1)||'@Example.Test>') END
			FROM generate_series(1,30000) AS n`,
		`INSERT INTO node_memberships(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,message_id,flags)
			SELECT $1, $2, CASE WHEN n%300=0 THEN 'Small' WHEN n%10=0 THEN 'Archive' ELSE 'INBOX' END, 1, 'r'||n, 'bulk-'||n,
				CASE WHEN n%50=0 THEN '["flagged","seen"]'::jsonb WHEN n%20=7 THEN '[]'::jsonb ELSE '["seen"]'::jsonb END
			FROM generate_series(1,30000) AS n`,
	} {
		args := []any{liveAccount.String()}
		if strings.Contains(statement, "node_memberships") {
			args = append(args, logical.Bytes())
		}
		if _, err := seed.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := seed.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"node_messages", "node_memberships"} {
		if _, err := repository.pool.Exec(ctx, "ANALYZE "+table); err != nil {
			t.Fatal(err)
		}
	}
	account, box := liveAccount.String(), logical.Bytes()
	paths, epochs := []string{"Archive", "INBOX", "Small"}, []uint64{1, 1, 1}
	deep := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).Add(-25000 * time.Hour)
	manyRoots := make([]string, 0, 256)
	for index := range 256 {
		manyRoots = append(manyRoots, "absent-"+strconv.Itoa(1000+index)+"@example.test")
	}
	type timed struct {
		name string
		sql  string
		args []any
	}
	for _, statement := range []timed{
		{"mailbox page INBOX first", clientProjectionMailboxPageFirstSQL, []any{account, box, "INBOX", uint64(1), 51}},
		{"mailbox page Small first", clientProjectionMailboxPageFirstSQL, []any{account, box, "Small", uint64(1), 51}},
		{"flagged first", clientProjectionViewFlaggedSQL.first, []any{account, box, paths, epochs, 51}},
		{"flagged deep (below 25,000)", clientProjectionViewFlaggedSQL.before, []any{account, box, paths, epochs, 51, deep, "bulk-25000"}},
		{"unseen INBOX first", clientProjectionViewUnseenSQL.first, []any{account, box, []string{"INBOX"}, []uint64{1}, 51}},
		{"unseen INBOX deep (below 25,000)", clientProjectionViewUnseenSQL.before, []any{account, box, []string{"INBOX"}, []uint64{1}, 51, deep, "bulk-25000"}},
		{"thread recent chain (30 messages)", clientProjectionViewThreadSQL.first, []any{account, box, paths, epochs, 51, []string{"chain-1.msg-30@example.test"}, viewRootKeys([]string{"chain-1.msg-30@example.test"})}},
		{"thread old chain (30 messages near 29,000)", clientProjectionViewThreadSQL.first, []any{account, box, paths, epochs, 51, []string{"chain-966.msg-28980@example.test"}, viewRootKeys([]string{"chain-966.msg-28980@example.test"})}},
		{"thread no match, 1 root (whole account)", clientProjectionViewThreadSQL.first, []any{account, box, paths, epochs, 51, []string{"absent@example.test"}, viewRootKeys([]string{"absent@example.test"})}},
		{"thread no match, 256 roots (whole account)", clientProjectionViewThreadSQL.first, []any{account, box, paths, epochs, 51, manyRoots, viewRootKeys(manyRoots)}},
	} {
		var executions []float64
		var plan []string
		rows := 0
		for range rounds {
			lines := viewPageTimingExplain(t, repository, statement.sql, statement.args...)
			match := viewPageTimingExecution.FindStringSubmatch(strings.Join(lines, "\n"))
			if match == nil {
				t.Fatalf("%s: no execution time in\n%s", statement.name, strings.Join(lines, "\n"))
			}
			value, _ := strconv.ParseFloat(match[1], 64)
			executions = append(executions, value)
			plan = lines
		}
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM ("+statement.sql+") AS page", statement.args...).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		sort.Float64s(executions)
		t.Logf("VIEW_PAGE_TIMING %s: %d rows, median %.2f ms, p95 %.2f ms\n  %s", statement.name, rows, executions[len(executions)/2], executions[len(executions)*95/100], strings.Join(plan[:viewPageTimingPlanLines(len(plan))], "\n  "))
	}
}

// viewPageTimingPlanLines is how much of a plan to print: its first lines, or all with PLAINPOST_VIEW_PAGE_TIMING_PLANS=1.
func viewPageTimingPlanLines(lines int) int {
	if os.Getenv("PLAINPOST_VIEW_PAGE_TIMING_PLANS") == "1" {
		return lines
	}
	return min(lines, 4)
}

func viewPageTimingExplain(t *testing.T, repository *Repository, statement string, args ...any) []string {
	t.Helper()
	ctx := context.Background()
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// As ClientProjectionViewPage reads a thread page.
	if statement == clientProjectionViewThreadSQL.first {
		if _, err := tx.Exec(ctx, "SET LOCAL jit = off"); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+statement, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	return plan
}
