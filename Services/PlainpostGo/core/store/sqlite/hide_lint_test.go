package sqlite

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The static half of the purge's read guard (account_hide.go): every statement in this package that reads a mail
// table carries a hide term (liveRow, visible, visibleMessage), or its function is on hideLintUnfiltered with the
// number of such statements it may hold. A new read fails here until it filters or is listed, and a listed function
// that stops reading unfiltered fails too, so the list stays exact.
//
// A statement is a string expression as written: a literal, or literals, constants and calls joined with +. A
// constant resolves to its text; a hide-term call, or a variable, field or function some assignment or return in
// the package gives a term (hideLintHiddenLocals, hideLintHiddenFields), to the marker; anything else to nothing. A
// plan probe (planProbe) shows no row and passes. Writes
// (INSERT, UPDATE, DELETE, schema) are not reads, nor is a fragment that only filters or computes on its statement's
// row (hideLintFilter): the statement that holds it hides the row. A fragment's statement is composed where the
// static read can't follow it; TestReadsHidePurgingAccounts runs the reads and checks the statements as they run.

// hideLintUnfiltered: function (file:func, a closure counts as its function; a package-level var or const as
// file:name) → how many statements in it read a mail table with no hide term, each for a reason below.
var hideLintUnfiltered = map[string]int{
	// A clause, join or CTE of a statement whose other part carries the term, put together where this read can't
	// follow (a slice of predicates, a builder's parameter): TestReadsHidePurgingAccounts checks them as they run.
	"query_conversation_open.go:columns": 1, "query_mailbox.go:membershipSource": 1, "query_rows.go:messagesQuery": 2,
	"query_rows.go:notificationPage": 1, "query_split_walk.go:conversationsOf": 2,
	"query_split_walk.go:splitRowKeysWalked": 2, "search_compile.go:compileSearch": 2,
	"search_run.go:searchRevision": 1, "search_suggest.go:peopleSuggestions": 1,
	// The purge itself, and account deletion's facts about the account it deletes: they read its rows.
	"account_purge.go:planPurgeSurgeries": 1, "account_purge.go:purgeAccountFinish": 1,
	"account_purge.go:purgeCandidates": 3, "device_accounts.go:retainedThreadDetachment": 1,
	"query_outbox.go:AccountDeletionFacts": 3,
	// Maintenance and diagnostics: the search index's check and repair, the outbox's query plans.
	"maintenance.go:CheckSearchIndex": 1, "query_outbox.go:OutboxQueryPlans": 1, "preview_backfill.go:fillHTMLPreviewBatch": 2,
	"search_repair.go:RepairSearchBatch": 1, "search_repair.go:ScheduleSearchBackfill": 1,
	// The device engine's and the mirror's bookkeeping of the account they sync (UIDs, windows, keys): a purging
	// account's engine is stopping, and a key it keeps must stay unique.
	"node_journal_direct.go:QueuedCopies": 1, "node_mirror_reads.go:NodeMirrorHasUnlinkedMessage": 1,
	"node_mirror_reads.go:NodeMirrorWindow": 2, "node_mirror_reads.go:NodeMirrorListedCount": 1,
	"node_mirror_paging.go:NodeMirrorNewestSentAt": 1, "node_mirror_paging.go:NodeMirrorProviderPath": 1,
	"node_mirror_reads.go:VerifyStableMessageKey": 1,
	"sync_write.go:MailboxMessageCount":           1, "sync_write.go:MembershipUIDs": 1,
	"sync_write.go:PruneUnlistedMailboxes": 1, "sync_write.go:RecordMailboxGeneration": 1,
	"threading.go:SetProviderThreadIDs": 1, "threading.go:ThreadBackfillUIDs": 1,
	// Inside a write: a write keeps its keys unique and its rows consistent over every row, hidden or not.
	"attachment_downloads.go:StoreAttachmentPayload":                   1,
	"changes.go:touchedByMessages,touchedByDrafts,touchedByOperations": 2, "device_accounts.go:recordDesiredSeen": 1,
	"device_actions.go:allocateLocalMailboxUID": 1, "device_actions.go:alreadyReflected": 2,
	"device_actions.go:ApplyConfirmedAction": 4, "device_actions.go:CompleteRuleMove": 1,
	"device_actions.go:moveConfirmedMembership": 4, "device_actions.go:PersistDesiredSeen": 1,
	"device_actions.go:releaseRuleHoldsIfMovedToInbox": 1, "device_actions.go:SetUserLabelFenced": 1,
	"device_ai.go:applyClassification": 1, "device_ai.go:SetAILabels": 1, "device_labels.go:applyLabelOp": 1,
	"device_labels.go:ApplyLabelOpsFenced": 1, "device_labels.go:ApplyRuleRunOps": 1,
	"device_labels.go:recordRuleActionsTx": 2, "device_outbox.go:RecordSent": 1, "device_outbox.go:writeSentCopy": 2,
	"device_outbox.go:recordSentMembership": 2, "device_outbox.go:BindSentCopy": 1,
	"direct_follow_up.go:followUpAnswered": 1, "direct_follow_up.go:followUpFacts": 1,
	"direct_holds.go:loadDirectHolds": 1, "direct_snooze.go:bindDirectSnooze": 1,
	"direct_snooze.go:conversationMessagesSQL": 1, "direct_snooze.go:conversationRefs": 1,
	"direct_snooze.go:EndDirectSnooze": 1, "direct_snooze.go:markNewestUnread": 1,
	"direct_snooze.go:newestStoredRef": 1, "direct_snooze.go:replyWakes": 1, "direct_snooze.go:returnFacts": 1,
	"message_copy_state.go:decidingCopyFlagsSQL": 1, "node_confirmed_ops.go:moveConfirmedMembershipLocally": 4,
	"node_confirmed_ops.go:recordConfirmedChange": 1, "device_actions.go:replacePlaceholderCopy": 1,
	"node_mirror_bulk.go:nodeBulkRowsStillInMailbox": 1, "node_mirror_commit.go:completeMirrorHydration": 1, "node_mirror_commit.go:commitMirroredMessage": 1,
	"node_mirror_commit.go:removeUnownedMirrorMemberships": 1, "node_mirror_commit.go:requireMirrorOwnedKeys": 1,
	"node_mirror_incoming.go:writeIncomingMessage": 1, "node_mirror_unread.go:mirrorLocalFolderUnreadCounts": 1,
	"node_queued.go:queuedMembershipRows": 1, "node_queued.go:takeQueuedChange": 1,
	"node_sources.go:carryDirectWorkToNode": 1, "orphans.go:carriedOrphanProof": 1,
	"query_thread_drafts.go:adoptServerDraft": 1, "rule_runs.go:inInboxTx": 1, "search_projection.go:currentSearchMetadata": 1,
	"search_projection.go:searchIndexable": 1, "search_projection.go:writeSearchDocumentOver": 2,
	"sync_write.go:adoptMovedPlaceholders": 2, "sync_write.go:appendLog": 2, "sync_write.go:applyStatesRefreshing": 2,
	"sync_write.go:CommitSyncPage": 1, "sync_write.go:hasInboxMembership": 1, "sync_write.go:liveInboxMember": 1,
	"sync_write.go:membershipMessageIDs": 1, "sync_write.go:removeUID": 1, "sync_write.go:sentCopyHolds": 1, "sync_write.go:saveCursorAndProgress": 1,
	"threading.go:accountChangedSince": 1, "threading.go:anyProviderRows": 1, "threading.go:children": 1,
	"threading.go:contending": 1, "threading.go:members": 1, "threading.go:mergeThreadRow": 1, "threading.go:parent": 1,
	"threading.go:parentChain": 1, "threading.go:planRegroup": 1, "threading.go:reconcileReplyDrafts": 1,
	"threading.go:row": 1, "threading.go:storedRow": 1,
}

var (
	hideLintMailTable = regexp.MustCompile(`(?i)\b(?:FROM|JOIN)\s+(messages|threads|mailbox_messages|mail_search_fts|mail_search_documents|incoming_message_attachments|message_bodies)\b`)
	hideLintWrite     = regexp.MustCompile(`(?i)^\s*(?:INSERT|UPDATE|DELETE|REPLACE|CREATE|DROP|ALTER|PRAGMA)\b`)
	// A fragment that filters or computes on its statement's row (a correlated EXISTS, a scalar subquery, a CASE or
	// COALESCE over it, a further AND or OR, a predicate on its columns, a join of its thread) reads no rows of its own
	// to show: its statement hides them.
	hideLintFilter = regexp.MustCompile(`(?i)^[\s(]*(?:NOT\s+)?(?:EXISTS\b|COALESCE\b|CASE\b|AND\b|OR\b|\+?[a-z_]+\.[a-z_]+\b|(?:LEFT\s+|CROSS\s+|INNER\s+)?JOIN\s+[a-z_]+\s+[a-z_]+\s+ON\s+[a-z_]+\.id\s*=\s*[a-z_]+\.(?:thread_id|message_id)\s*$|\(\s*SELECT\b|SELECT\s+(?:1|COUNT\(\*\)|MAX\(|MIN\()[^;]*\bWHERE\b[^;]*=\s*[a-z_]+\.(?:id|message_id)\b)`)
)

const hideLintHideCall = "⟨" + hideTermMarker + "⟩"

func TestEveryMailReadHidesPurgingAccounts(t *testing.T) {
	findings := hideLintFindings(t, ".")
	counts := map[string]int{}
	for _, f := range findings {
		counts[f.function]++
	}
	var failures []string
	for _, f := range findings {
		if counts[f.function] != hideLintUnfiltered[f.function] {
			failures = append(failures, f.position+" ("+f.function+"): "+f.statement)
		}
	}
	for function, n := range hideLintUnfiltered {
		if counts[function] != n {
			failures = append(failures, function+": listed with "+strconv.Itoa(n)+" unfiltered reads, has "+strconv.Itoa(counts[function]))
		}
	}
	sort.Strings(failures)
	if len(failures) > 0 {
		t.Errorf("reads of a mail table without a hide term (account_hide.go: liveRow, visible, visibleMessage), "+
			"or a stale hideLintUnfiltered entry:\n%s", strings.Join(failures, "\n"))
	}
}

type hideLintFinding struct {
	function, position, statement string
}

func hideLintFindings(t *testing.T, dir string) []hideLintFinding {
	t.Helper()
	fset := token.NewFileSet()
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		source, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, path, source, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	consts := hideLintConsts(files)
	fields := hideLintHiddenFields(files, consts)
	var findings []hideLintFinding
	for _, file := range files {
		name := filepath.Base(fset.Position(file.Pos()).Filename)
		if name == "account_hide.go" {
			continue // the terms themselves
		}
		for _, decl := range file.Decls {
			owner := name + ":"
			switch d := decl.(type) {
			case *ast.FuncDecl:
				owner += d.Name.Name
			case *ast.GenDecl:
				if d.Tok == token.IMPORT {
					continue
				}
				var names []string
				for _, spec := range d.Specs {
					if v, ok := spec.(*ast.ValueSpec); ok {
						for _, n := range v.Names {
							names = append(names, n.Name)
						}
					}
				}
				owner += strings.Join(names, ",")
			}
			hidden, parts := hideLintHiddenLocals(decl, consts, fields)
			hideLintWalk(decl, nil, func(e ast.Expr) {
				if parts[e.Pos()] {
					return // a step of a clause that carries the term
				}
				text := hideLintText(e, consts, hidden, fields)
				if hideLintWrite.MatchString(text) || hideLintFilter.MatchString(text) || !hideLintMailTable.MatchString(text) ||
					strings.Contains(text, hideLintHideCall) || strings.Contains(text, hideTermMarker) || strings.Contains(text, planProbe) {
					return
				}
				findings = append(findings, hideLintFinding{function: owner, position: fset.Position(e.Pos()).String(),
					statement: strings.Join(strings.Fields(text), " ")})
			})
		}
	}
	return findings
}

// hideLintWalk calls visit on each maximal string expression under node: one that isn't an operand of a +.
func hideLintWalk(node ast.Node, parent ast.Node, visit func(ast.Expr)) {
	ast.Inspect(node, func(n ast.Node) bool {
		switch e := n.(type) {
		case *ast.BinaryExpr:
			if e.Op == token.ADD && hideLintStringy(e) {
				visit(e)
				// Calls inside the operands (a helper building a fragment) are walked on their own.
				for _, operand := range hideLintOperands(e) {
					if _, ok := operand.(*ast.BasicLit); !ok {
						hideLintWalk(operand, e, visit)
					}
				}
				return false
			}
		case *ast.BasicLit:
			if e.Kind == token.STRING {
				visit(e)
			}
		}
		return true
	})
}

func hideLintOperands(e ast.Expr) []ast.Expr {
	if b, ok := e.(*ast.BinaryExpr); ok && b.Op == token.ADD {
		return append(hideLintOperands(b.X), hideLintOperands(b.Y)...)
	}
	if p, ok := e.(*ast.ParenExpr); ok {
		return hideLintOperands(p.X)
	}
	return []ast.Expr{e}
}

func hideLintStringy(e *ast.BinaryExpr) bool {
	for _, operand := range hideLintOperands(e) {
		if lit, ok := operand.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			return true
		}
	}
	return false
}

var hideLintHideFuncs = map[string]bool{"liveRow": true, "visible": true, "visibleMessage": true}

func hideLintText(e ast.Expr, consts map[string]ast.Expr, hidden, fields map[string]bool) string {
	var b strings.Builder
	var write func(ast.Expr, int)
	write = func(e ast.Expr, depth int) {
		switch x := e.(type) {
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				if s, err := strconv.Unquote(x.Value); err == nil {
					b.WriteString(s)
				}
			}
		case *ast.BinaryExpr:
			if x.Op == token.ADD {
				write(x.X, depth)
				write(x.Y, depth)
			}
		case *ast.ParenExpr:
			write(x.X, depth)
		case *ast.Ident:
			if value, ok := consts[x.Name]; ok && depth < 8 {
				write(value, depth+1)
			} else if hidden[x.Name] || fields[x.Name] {
				b.WriteString(hideLintHideCall)
			} else {
				b.WriteString(" ⟨?⟩ ")
			}
		case *ast.SelectorExpr:
			if fields[x.Sel.Name] {
				b.WriteString(hideLintHideCall)
			} else {
				b.WriteString(" ⟨?⟩ ")
			}
		case *ast.CallExpr:
			name := ""
			switch fn := x.Fun.(type) {
			case *ast.Ident:
				name = fn.Name
			case *ast.SelectorExpr:
				name = fn.Sel.Name
			}
			if hideLintHideFuncs[name] || fields["func:"+name] {
				b.WriteString(hideLintHideCall)
			} else {
				b.WriteString(" ⟨?⟩ ")
			}
		default:
			b.WriteString(" ⟨?⟩ ")
		}
	}
	write(e, 0)
	return b.String()
}

// hideLintHiddenLocals are the variables of decl that some assignment in it gives a hide term (a clause built up
// in steps: where := liveRow("m"); where += ...), so a statement using them carries it; parts are the positions of
// the values assigned to them, each a step of such a clause.
func hideLintHiddenLocals(decl ast.Decl, consts map[string]ast.Expr, fields map[string]bool) (map[string]bool, map[token.Pos]bool) {
	hidden := map[string]bool{}
	for changed := true; changed; {
		changed = false
		ast.Inspect(decl, func(n ast.Node) bool {
			var names, values []ast.Expr
			switch s := n.(type) {
			case *ast.AssignStmt:
				names, values = s.Lhs, s.Rhs
			case *ast.ValueSpec:
				for _, name := range s.Names {
					names = append(names, name)
				}
				values = s.Values
			default:
				return true
			}
			for i, name := range names {
				id, ok := name.(*ast.Ident)
				if !ok || hidden[id.Name] || i >= len(values) {
					continue
				}
				if strings.Contains(hideLintText(values[i], consts, hidden, fields), hideLintHideCall) {
					hidden[id.Name], changed = true, true
				}
			}
			return true
		})
	}
	parts := map[token.Pos]bool{}
	ast.Inspect(decl, func(n ast.Node) bool {
		if s, ok := n.(*ast.AssignStmt); ok {
			for i, name := range s.Lhs {
				if id, ok := name.(*ast.Ident); ok && hidden[id.Name] && i < len(s.Rhs) {
					parts[s.Rhs[i].Pos()] = true
				}
			}
		}
		return true
	})
	return hidden, parts
}

// hideLintHiddenFields are the package-level variables set to a hide term, the struct fields some composite literal
// in the package sets to one (a clause a statement builder keeps, as splitInbox.where), and ("func:" and the name)
// the functions and methods that return one: a statement reading or calling any of them carries it.
func hideLintHiddenFields(files []*ast.File, consts map[string]ast.Expr) map[string]bool {
	fields := map[string]bool{}
	for _, file := range files {
		// A package-level variable set to a clause with the term (a const no more, as it calls the helper).
		for _, decl := range file.Decls {
			if d, ok := decl.(*ast.GenDecl); ok && d.Tok == token.VAR {
				for _, spec := range d.Specs {
					v := spec.(*ast.ValueSpec)
					for i, name := range v.Names {
						if i < len(v.Values) && strings.Contains(hideLintText(v.Values[i], consts, nil, nil), hideLintHideCall) {
							fields[name.Name] = true
						}
					}
				}
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if kv, ok := n.(*ast.KeyValueExpr); ok {
				if key, ok := kv.Key.(*ast.Ident); ok && strings.Contains(hideLintText(kv.Value, consts, nil, nil), hideLintHideCall) {
					fields[key.Name] = true
				}
			}
			return true
		})
	}
	// A function (or method) whose result carries the term: a clause builder.
	for changed := true; changed; {
		changed = false
		for _, file := range files {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil || fields["func:"+fn.Name.Name] {
					continue
				}
				hidden, _ := hideLintHiddenLocals(fn, consts, fields)
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if r, ok := n.(*ast.ReturnStmt); ok && !fields["func:"+fn.Name.Name] {
						for _, result := range r.Results {
							if strings.Contains(hideLintText(result, consts, hidden, fields), hideLintHideCall) {
								fields["func:"+fn.Name.Name], changed = true, true
							}
						}
					}
					return true
				})
			}
		}
	}
	return fields
}

// hideLintConsts are the package's string constants (package level and in functions) by name.
func hideLintConsts(files []*ast.File) map[string]ast.Expr {
	consts := map[string]ast.Expr{}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			d, ok := n.(*ast.GenDecl)
			if !ok || d.Tok != token.CONST {
				return true
			}
			for _, spec := range d.Specs {
				v := spec.(*ast.ValueSpec)
				for i, name := range v.Names {
					if i < len(v.Values) {
						consts[name.Name] = v.Values[i]
					}
				}
			}
			return true
		})
	}
	return consts
}
