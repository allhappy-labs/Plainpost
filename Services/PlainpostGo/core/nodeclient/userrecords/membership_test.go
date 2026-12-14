//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package userrecords

import (
	"slices"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// User records per membership (#76; team-foundations design §4.4 as built): one device, two memberships, two fake
// Nodes. The personal membership's Node carries the records of no Node-backed account and of its own accounts; the
// team's carries only its accounts'. Nothing crosses either way.

const (
	personalNode = "30000000-0000-4000-8000-000000000003"
	teamNode     = "50000000-0000-4000-8000-000000000005"
)

func personalTarget(t Transport) Target {
	return Target{NodeID: personalNode, Transport: t, Personal: true, Audience: AudiencePersonal}
}

func teamTarget(t Transport) Target {
	return Target{NodeID: teamNode, Transport: t, Audience: AudienceTeam}
}

// scopedRule is ruleRecord as rule id, scoped to account ("" : every account).
func scopedRule(t *testing.T, id, account string) rules.Rule {
	t.Helper()
	rule := mustRule(t, ruleRecord)
	rule.ID = id
	if account != "" {
		rule.Scope = rules.Scope{Type: "account", AccountID: account}
	}
	return rule
}

func encodedRule(t *testing.T, rule rules.Rule) []byte {
	t.Helper()
	record, err := rules.EncodeRecord(rule)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// membershipDevice has a team mailbox (acc-team, on the team Node), a personal Node mailbox (acc-own) and a Direct
// account (acc-direct).
func membershipDevice(t *testing.T) device {
	t.Helper()
	d := openDevice(t)
	d.exec(t, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
        VALUES ('acc-team', 'node_backed', 'node', '`+teamNode+`', '`+strings.Repeat("T", 43)+`', 'team@x.test', 1, 0),
               ('acc-own', 'node_backed', 'node', '`+personalNode+`', '`+strings.Repeat("P", 43)+`', 'me@x.test', 1, 0)`)
	d.exec(t, `INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('acc-direct', 'direct', 1, 0)`)
	return d
}

func ruleIDs(d device, t *testing.T) []string {
	t.Helper()
	var out []string
	for _, r := range d.defs(t).MailRules {
		out = append(out, r.ID)
	}
	slices.Sort(out)
	return out
}

func serverRuleIDs(s *fakeServer) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.records {
		if r.Kind == rules.RecordKind && !r.Deleted {
			out = append(out, r.RecordID)
		}
	}
	slices.Sort(out)
	return out
}

func serverHas(s *fakeServer, kind string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.records {
		if r.Kind == kind {
			return true
		}
	}
	return false
}

func TestAPersonalRecordNeverReachesTheTeamNodeAndATeamRecordNeverReachesThePersonalOne(t *testing.T) {
	personal, team := newFakeServer(), newFakeServer()
	d := membershipDevice(t)
	split := mustSplit(t, splitRecord)
	everyAccount, teamRule := scopedRule(t, "rule_all", ""), scopedRule(t, "rule_team", "acc-team")
	ownRule, directRule := scopedRule(t, "rule_own", "acc-own"), scopedRule(t, "rule_direct", "acc-direct")
	d.write(t, sqlite.DefinitionOp{PutRule: &everyAccount}, sqlite.DefinitionOp{PutRule: &teamRule},
		sqlite.DefinitionOp{PutRule: &ownRule}, sqlite.DefinitionOp{PutRule: &directRule}, sqlite.DefinitionOp{PutSplit: &split},
		sqlite.DefinitionOp{SetOverride: &sqlite.StoredOverride{Address: "anna@x.com", Target: triage.ImportantID, UpdatedAt: 1}})

	// The team Node first: it gets the team mailbox's rule, nothing else.
	if report := d.engine.Sync(ctx, teamTarget(team)); report.Failed || len(report.FailedKinds) > 0 {
		t.Fatalf("team %+v", report)
	}
	if got := serverRuleIDs(team); !slices.Equal(got, []string{"rule_team"}) {
		t.Fatalf("the team Node has rules %v", got)
	}
	if serverHas(team, triage.SplitRecordKind) || serverHas(team, triage.OverrideRecordKind) {
		t.Fatal("a personal split or override reached the team Node")
	}
	if report := d.engine.Sync(ctx, personalTarget(personal)); report.Failed || len(report.FailedKinds) > 0 {
		t.Fatalf("personal %+v", report)
	}
	if got := serverRuleIDs(personal); !slices.Equal(got, []string{"rule_all", "rule_direct", "rule_own"}) {
		t.Fatalf("the personal Node has rules %v", got)
	}
	if !serverHas(personal, triage.SplitRecordKind) || !serverHas(personal, triage.OverrideRecordKind) {
		t.Fatal("the personal Node lacks the split or the override")
	}
	for _, n := range []sqlite.UserRecordNode{{ID: personalNode, Personal: true}, {ID: teamNode}} {
		for _, kind := range []string{rules.RecordKind, triage.SplitRecordKind, triage.OverrideRecordKind} {
			if pending, _ := d.db.UserRecordPendingChanges(ctx, n, kind); len(pending) != 0 {
				t.Fatalf("%s still waits for %s: %+v", kind, n.ID, pending)
			}
		}
	}

	// Each Node's copies of the other membership's records (another device's mistake, an older build) never apply
	// here, and so never travel on: a split and an every-account rule on the team Node, a team mailbox's rule on the
	// personal one.
	strayRule, strayTeamRule := scopedRule(t, "rule_stray", ""), scopedRule(t, "rule_stray_team", "acc-team")
	strayRule.Name, strayTeamRule.Name = "stray", "stray team"
	strayRecord, _ := triage.EncodeSplitRecord(mustSplit(t, strings.Replace(splitRecord, `"newsletters"`, `"stray"`, 1)).Split, 1)
	for _, put := range []struct {
		server   *fakeServer
		kind, id string
		payload  []byte
	}{
		{team, rules.RecordKind, "rule_stray", encodedRule(t, strayRule)},
		{team, triage.SplitRecordKind, "stray", strayRecord},
		{personal, rules.RecordKind, "rule_stray_team", encodedRule(t, strayTeamRule)},
	} {
		if _, err := put.server.putAsOther(ctx, put.kind, put.id, "op-"+put.id, put.payload); err != nil {
			t.Fatal(err)
		}
	}
	// And each Node's own records from another device apply: the team mailbox's from the team Node.
	theirs := scopedRule(t, "rule_team_theirs", "acc-team")
	if _, err := team.putAsOther(ctx, rules.RecordKind, theirs.ID, "op-theirs", encodedRule(t, theirs)); err != nil {
		t.Fatal(err)
	}
	d.engine.RequestSync()
	d.engine.Sync(ctx, teamTarget(team))
	d.engine.Sync(ctx, personalTarget(personal))
	if got := ruleIDs(d, t); !slices.Equal(got, []string{"rule_all", "rule_direct", "rule_own", "rule_team", "rule_team_theirs"}) {
		t.Fatalf("rules here %v", got)
	}
	if slices.ContainsFunc(d.defs(t).InboxSplits, func(s sqlite.StoredSplit) bool { return s.Split.ID == "stray" }) {
		t.Fatal("the team Node's split applied")
	}
	if got := serverRuleIDs(personal); slices.Contains(got, "rule_team_theirs") || slices.Contains(got, "rule_stray") {
		t.Fatalf("a team Node's record reached the personal Node: %v", got)
	}
	if got := serverRuleIDs(team); slices.Contains(got, "rule_all") || slices.Contains(got, "rule_stray_team") {
		t.Fatalf("a personal record reached the team Node: %v", got)
	}

	// Edits and deletes go back to the record's own Node only.
	headPersonal, headTeam := personal.Head(), team.Head()
	theirs.Name = "edited here"
	d.write(t, sqlite.DefinitionOp{PutRule: &theirs}, sqlite.DefinitionOp{DeleteRule: "rule_team"},
		sqlite.DefinitionOp{DeleteRule: "rule_direct"})
	d.engine.Sync(ctx, personalTarget(personal))
	d.engine.Sync(ctx, teamTarget(team))
	if got := serverRuleIDs(team); !slices.Equal(got, []string{"rule_stray", "rule_team_theirs"}) {
		t.Fatalf("the team Node has rules %v", got)
	}
	if r, _ := team.record(rules.RecordKind, "rule_team_theirs"); !strings.Contains(string(r.Payload), "edited here") {
		t.Fatalf("the team Node has %s", r.Payload)
	}
	if r, ok := team.record(rules.RecordKind, "rule_direct"); ok {
		t.Fatalf("the Direct account's tombstone went to the team Node: %+v", r)
	}
	if _, ok := personal.record(rules.RecordKind, "rule_team"); ok {
		t.Fatal("the team rule's tombstone went to the personal Node")
	}
	if r, _ := personal.record(rules.RecordKind, "rule_direct"); !r.Deleted {
		t.Fatalf("the personal Node's rule_direct %+v", r)
	}
	if personal.Head() != headPersonal+1 || team.Head() != headTeam+2 {
		t.Fatalf("heads %d→%d, %d→%d: one write for the personal Node, two for the team's", headPersonal, personal.Head(), headTeam, team.Head())
	}
}

func TestAHostRecordGoesToItsAccountsMembershipAndStaysWhereItCameFrom(t *testing.T) {
	personal, team := newFakeServer(), newFakeServer()
	d := membershipDevice(t)
	const kind = "signature.v1"
	if _, err := d.db.SetUserRecordKinds(ctx, []sqlite.UserRecordKindSetting{{Kind: kind, Active: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := team.putAsOther(ctx, kind, "from-team", "op-from-team", payload("team")); err != nil {
		t.Fatal(err)
	}
	if _, err := personal.putAsOther(ctx, kind, "from-personal", "op-from-personal", payload("personal")); err != nil {
		t.Fatal(err)
	}
	// Both first uploads are asked; the host answers with nothing of its own.
	for range 2 {
		d.engine.RequestSync()
		d.engine.Sync(ctx, teamTarget(team))
		d.engine.Sync(ctx, personalTarget(personal))
		entries, _, err := d.db.HostUserRecordEntries(ctx, nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) > 0 {
			if _, err := d.db.AckHostUserRecordEntries(ctx, kind, entries[len(entries)-1].Seq); err != nil {
				t.Fatal(err)
			}
		}
	}
	// What the host heard, by Node.
	if err := d.db.PutHostUserRecordChange(ctx, kind, "team-sig", "op-team-sig", payload("t"), "acc-team"); err != nil {
		t.Fatal(err)
	}
	if err := d.db.PutHostUserRecordChange(ctx, kind, "own-sig", "op-own-sig", payload("o"), "acc-own"); err != nil {
		t.Fatal(err)
	}
	if err := d.db.PutHostUserRecordChange(ctx, kind, "plain", "op-plain", payload("p"), ""); err != nil {
		t.Fatal(err)
	}
	// An edit of the team Node's record without an account stays with the team Node; the personal Node's with it.
	if err := d.db.PutHostUserRecordChange(ctx, kind, "from-team", "op-edit-team", payload("team edited"), ""); err != nil {
		t.Fatal(err)
	}
	if err := d.db.PutHostUserRecordChange(ctx, kind, "from-personal", "op-edit-personal", payload("personal edited"), ""); err != nil {
		t.Fatal(err)
	}
	d.engine.RequestSync()
	d.engine.Sync(ctx, teamTarget(team))
	d.engine.Sync(ctx, personalTarget(personal))
	ids := func(s *fakeServer) []string {
		s.mu.Lock()
		defer s.mu.Unlock()
		var out []string
		for _, r := range s.records {
			if r.Kind == kind {
				out = append(out, r.RecordID+"="+string(r.Payload))
			}
		}
		slices.Sort(out)
		return out
	}
	if got := ids(team); !slices.Equal(got, []string{`from-team={"v":"team edited"}`, `team-sig={"v":"t"}`}) {
		t.Fatalf("the team Node has %v", got)
	}
	if got := ids(personal); !slices.Equal(got, []string{`from-personal={"v":"personal edited"}`, `own-sig={"v":"o"}`, `plain={"v":"p"}`}) {
		t.Fatalf("the personal Node has %v", got)
	}

	// A record of the same ID the other membership's Node then sends never reaches the host: it is the first's.
	if _, err := personal.putAsOther(ctx, kind, "from-team", "op-collide", payload("collide")); err != nil {
		t.Fatal(err)
	}
	d.engine.RequestSync()
	d.engine.Sync(ctx, personalTarget(personal))
	entries, _, _ := d.db.HostUserRecordEntries(ctx, nil, 100)
	for _, e := range entries {
		if e.Entry == sqlite.UserRecordEntryRecord && e.RecordID == "from-team" && e.NodeID == personalNode {
			t.Fatalf("the personal Node's copy of the team record reached the host: %+v", e)
		}
	}
	// Each entry names its Node.
	for _, e := range entries {
		if e.Entry == sqlite.UserRecordEntryAcknowledged && e.NodeID != teamNode && e.NodeID != personalNode {
			t.Fatalf("an acknowledgement without its Node: %+v", e)
		}
	}
}

func TestReleasingTheTeamMembershipTakesOnlyItsRecordsOffThisDevice(t *testing.T) {
	personal, team := newFakeServer(), newFakeServer()
	d := membershipDevice(t)
	const kind = "signature.v1"
	if _, err := d.db.SetUserRecordKinds(ctx, []sqlite.UserRecordKindSetting{{Kind: kind, Active: true}}); err != nil {
		t.Fatal(err)
	}
	everyAccount, teamRule, ownRule := scopedRule(t, "rule_all", ""), scopedRule(t, "rule_team", "acc-team"), scopedRule(t, "rule_own", "acc-own")
	d.write(t, sqlite.DefinitionOp{PutRule: &everyAccount}, sqlite.DefinitionOp{PutRule: &teamRule}, sqlite.DefinitionOp{PutRule: &ownRule})
	if _, err := team.putAsOther(ctx, kind, "team-sig", "op-team-sig", payload("t")); err != nil {
		t.Fatal(err)
	}
	if _, err := personal.putAsOther(ctx, kind, "own-sig", "op-own-sig", payload("o")); err != nil {
		t.Fatal(err)
	}
	d.engine.Sync(ctx, teamTarget(team))
	d.engine.Sync(ctx, personalTarget(personal))
	// A change still waiting for the team Node goes with it.
	teamRule.Name = "unsent"
	d.write(t, sqlite.DefinitionOp{PutRule: &teamRule})
	entries, _, _ := d.db.HostUserRecordEntries(ctx, nil, 100)
	if _, err := d.db.AckHostUserRecordEntries(ctx, kind, entries[len(entries)-1].Seq); err != nil {
		t.Fatal(err)
	}

	if err := d.engine.Forget(ctx, teamNode, func(team bool) error {
		if !team {
			t.Fatal("the team Node's release read as a personal membership's")
		}
		_, err := d.db.ReleaseUserRecordsOfNode(ctx, teamNode, team)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := ruleIDs(d, t); !slices.Equal(got, []string{"rule_all", "rule_own"}) {
		t.Fatalf("rules here after the release %v", got)
	}
	if pending, _ := d.db.UserRecordPendingChanges(ctx, sqlite.UserRecordNode{ID: teamNode}, rules.RecordKind); len(pending) != 0 {
		t.Fatalf("the team Node's change still waits: %+v", pending)
	}
	after, _, _ := d.db.HostUserRecordEntries(ctx, nil, 100)
	if len(after) != 1 || after[0].RecordID != "team-sig" || !after[0].Deleted || after[0].NodeID != teamNode {
		t.Fatalf("the host hears %+v", after)
	}
	if nodes, _ := d.engine.Nodes(ctx); !slices.Equal(nodes, []string{personalNode}) {
		t.Fatalf("the sync knows %v", nodes)
	}
	// Nothing went to any Node, and the personal Node's side is untouched.
	head := personal.Head()
	d.engine.RequestSync()
	if report := d.engine.Sync(ctx, personalTarget(personal)); report.Pushed != 0 || personal.Head() != head || report.Pulled != 0 {
		t.Fatalf("after the release %+v, head %d → %d", report, head, personal.Head())
	}
}

// A pass whose Node was chosen before its release (the wake loop's list of memberships, a rerun queued behind a
// running pass) doesn't run after it: it would start the released Node over as a first connection and pull its
// records back onto this device. A call made after the release does.
func TestAPassChosenBeforeItsNodesReleaseDoesNotRunAfterIt(t *testing.T) {
	team := newFakeServer()
	d := membershipDevice(t)
	const kind = "signature.v1"
	if _, err := d.db.SetUserRecordKinds(ctx, []sqlite.UserRecordKindSetting{{Kind: kind, Active: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := team.putAsOther(ctx, kind, "team-sig", "op-team-sig", payload("t")); err != nil {
		t.Fatal(err)
	}
	d.engine.Sync(ctx, teamTarget(team))
	entries, _, _ := d.db.HostUserRecordEntries(ctx, nil, 100)
	if _, err := d.db.AckHostUserRecordEntries(ctx, kind, entries[len(entries)-1].Seq); err != nil {
		t.Fatal(err)
	}
	chosen := teamTarget(team)
	chosen.Since = d.engine.Epoch()
	if err := d.engine.Forget(ctx, teamNode, func(team bool) error {
		_, err := d.db.ReleaseUserRecordsOfNode(ctx, teamNode, team)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	pulls := team.pullCount()
	if report := d.engine.SyncIfDue(ctx, chosen); report.Pulled != 0 || report.Failed {
		t.Fatalf("SyncIfDue after the release %+v", report)
	}
	if report := d.engine.Sync(ctx, chosen); report.Pulled != 0 || report.Failed {
		t.Fatalf("Sync after the release %+v", report)
	}
	if team.pullCount() != pulls {
		t.Fatal("a pass chosen before the release asked the released Node")
	}
	if nodes, _ := d.engine.Nodes(ctx); slices.Contains(nodes, teamNode) {
		t.Fatalf("the released Node is back in the sync: %v", nodes)
	}
	after, _, _ := d.db.HostUserRecordEntries(ctx, nil, 100)
	if len(after) != 1 || after[0].RecordID != "team-sig" || !after[0].Deleted {
		t.Fatalf("the host hears %+v", after)
	}
	// Joining the Node again is a new call: it runs, as a first connection.
	if report := d.engine.Sync(ctx, teamTarget(team)); report.Pulled == 0 {
		t.Fatalf("a call after the release %+v", report)
	}
	if nodes, _ := d.engine.Nodes(ctx); !slices.Contains(nodes, teamNode) {
		t.Fatalf("the sync knows %v", nodes)
	}
}

// A Node the sync never ran a pass against can't be known as a team's: its release keeps its accounts' records here
// (fail safe) instead of taking them off the device.
func TestReleasingANodeTheSyncNeverSawKeepsItsRecords(t *testing.T) {
	personal := newFakeServer()
	d := membershipDevice(t)
	teamRule, ownRule := scopedRule(t, "rule_team", "acc-team"), scopedRule(t, "rule_own", "acc-own")
	d.write(t, sqlite.DefinitionOp{PutRule: &teamRule}, sqlite.DefinitionOp{PutRule: &ownRule})
	d.engine.Sync(ctx, personalTarget(personal))
	if nodes, _ := d.engine.Nodes(ctx); slices.Contains(nodes, teamNode) {
		t.Fatalf("the sync already knows the team Node: %v", nodes)
	}
	if err := d.engine.Forget(ctx, teamNode, func(team bool) error {
		if team {
			t.Fatal("a Node the sync never saw read as a team's")
		}
		_, err := d.db.ReleaseUserRecordsOfNode(ctx, teamNode, team)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := ruleIDs(d, t); !slices.Equal(got, []string{"rule_own", "rule_team"}) {
		t.Fatalf("rules here after the release %v", got)
	}
	if nodes, _ := d.engine.Nodes(ctx); !slices.Equal(nodes, []string{personalNode}) {
		t.Fatalf("the sync knows %v", nodes)
	}
}

func TestReleasingAPersonalMembershipKeepsThePersonsRecords(t *testing.T) {
	old, next := newFakeServer(), newFakeServer()
	d := membershipDevice(t)
	everyAccount, ownRule := scopedRule(t, "rule_all", ""), scopedRule(t, "rule_own", "acc-own")
	d.write(t, sqlite.DefinitionOp{PutRule: &everyAccount}, sqlite.DefinitionOp{PutRule: &ownRule})
	d.engine.Sync(ctx, personalTarget(old))
	everyAccount.Name = "unsent"
	d.write(t, sqlite.DefinitionOp{PutRule: &everyAccount})
	if err := d.engine.Forget(ctx, personalNode, func(team bool) error {
		if team {
			t.Fatal("the personal Node's release read as a team's")
		}
		_, err := d.db.ReleaseUserRecordsOfNode(ctx, personalNode, team)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := ruleIDs(d, t); !slices.Equal(got, []string{"rule_all", "rule_own"}) {
		t.Fatalf("rules here %v", got)
	}
	// The next personal membership's Node gets them, the waiting edit included.
	next2 := "60000000-0000-4000-8000-000000000006"
	d.exec(t, `UPDATE account_mail_sources SET node_id = '`+next2+`' WHERE account_id = 'acc-own'`)
	d.engine.Sync(ctx, Target{NodeID: next2, Transport: next, Personal: true, Audience: AudiencePersonal})
	if got := serverRuleIDs(next); !slices.Equal(got, []string{"rule_all", "rule_own"}) {
		t.Fatalf("the next personal Node has %v", got)
	}
	if r, _ := next.record(rules.RecordKind, "rule_all"); !strings.Contains(string(r.Payload), "unsent") {
		t.Fatalf("the waiting edit didn't go: %s", r.Payload)
	}
}

func TestAStateFromBeforeMembershipsStartsEveryNodeOver(t *testing.T) {
	server := newFakeServer()
	d := openDevice(t)
	rule := scopedRule(t, "rule_all", "")
	if _, err := server.putAsOther(ctx, rules.RecordKind, rule.ID, "op-r", encodedRule(t, rule)); err != nil {
		t.Fatal(err)
	}
	// A carried-over file: Node rows without their Node (TestForgettingTheUnscopedNodeState checks they go), and
	// progress past everything.
	d.exec(t, `INSERT INTO core_user_record_remote (kind, record_id, revision, deleted) VALUES ('mail_rule.v1', 'rule_old', 9, 0)`)
	if err := d.db.SaveUserRecordSyncState(ctx, []byte(`{"lastNode":"`+personalNode+`","nodes":{"`+personalNode+`":{"cursor":1,"uploaded":["mail_rule.v1"]}}}`)); err != nil {
		t.Fatal(err)
	}
	d.engine.Sync(ctx, personalTarget(server))
	if server.pullsFromStart() != 1 {
		t.Fatalf("pulls from 0: %d", server.pullsFromStart())
	}
	if got := ruleIDs(d, t); !slices.Equal(got, []string{"rule_all"}) {
		t.Fatalf("rules %v", got)
	}
}
