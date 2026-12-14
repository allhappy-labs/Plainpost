#!/usr/bin/env bash
# Seeded Mac e2e against the Go mail fixture (and the seeded calendar core): 56 checks. See README.md.
#   e2e-seeded.sh [--build] [worktree] [derived data]
# Launches via Scripts/run-mac-seeded-mail-fixture.sh (--no-build unless --build), drives the app with
# AX presses/sets, checks each step in the core's file (read-only) and the fixture's /state, screenshots
# each step to $S/seeded-<step>.png, prints PASS/FAIL per step, then stops only what it started.
# Exit status: 0 when every check passed, 1 otherwise.
#   worktree      repo to drive (default: the repo this script lives in)
#   derived data  Xcode derived data of the seeded Debug app (default: the runner's own,
#                 $worktree/.build/compatible/mac-app-seeded)
#   E2E_SCRATCH   scratch dir for the AX tools, screenshots and the fixture work dir (default: a new mktemp dir;
#                 pass the same dir again to reuse the compiled tools)
set -uo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
build_flag=--no-build
if [[ "${1:-}" == "--build" ]]; then build_flag=; shift; fi
WT="${1:-$(cd "$here/../.." && pwd)}"
DD="${2:-${PLAINPOST_SEEDED_DERIVED_DATA:-$WT/.build/compatible/mac-app-seeded}}"
S="${E2E_SCRATCH:-$(mktemp -d "${TMPDIR:-/tmp}/plainpost-e2e-seeded.XXXXXX")}"
mkdir -p "$S/tools"; S="$(cd "$S" && pwd)"; export S
echo "scratch $S"
for t in axdump axpress axscroll axset winid; do
    [[ -x $S/tools/$t && $S/tools/$t -nt $here/tools/$t.swift ]] || swiftc -O "$here/tools/$t.swift" -o "$S/tools/$t" || { echo "swiftc failed for $t"; exit 1; }
done
out=$(cd "$WT" && PLAINPOST_SEEDED_DERIVED_DATA="$DD" TMPDIR=$S/ Scripts/run-mac-seeded-mail-fixture.sh $build_flag) || { echo "$out"; exit 1; }
echo "$out"
W=$(echo "$out" | sed -n 's/^  work dir \([^ ]*\) .*/\1/p')
source "$W/fixture.env"; source "$here/lib.sh"
trap '(cd "$WT" && Scripts/run-mac-seeded-mail-fixture.sh --stop "$W")' EXIT
pass=0; fail=0
check() { local name=$1; shift; if "$@"; then echo "PASS $name"; pass=$((pass+1)); else echo "FAIL $name"; fail=$((fail+1)); fi; }
waitfor() { local n=$1; shift; for _ in $(seq 1 "$n"); do "$@" && return 0; sleep 1; done; return 1; }
# ge <value function> <n>: re-reads the value each call.
ge() { [ "$($1)" -ge "$2" ]; }
fixture_messages() { count ''; }
smtp() { fxjson 'd["smtpDataCount"]'; }
sent() { fxjson 'd["sentCount"]'; }
count() { core "select count(*) from messages where account_id='seeded-fixture' $1"; }
row() { msg | grep "^$1|"; }
fxjson() { fx state | python3 -c "import json,sys;d=json.load(sys.stdin);print($1)"; }

# 1 sync: the first SyncNow imports the fixture's seed message.
check sync waitfor 20 ge fixture_messages 1
for s in "IDLE probe one" "Archive me" "Delete me" "Junk me"; do fx "deliver?subject=${s// /%20}" >/dev/null; done
# 2 IDLE: delivered mail arrives without a refresh, and queues new-mail events.
check idle-new-mail waitfor 20 ge fixture_messages 5
new_mail_events() { sqlite3 "$A" "select count(*) from mac_new_mail_events where account_id='seeded-fixture'"; }
check idle-events waitfor 20 ge new_mail_events 4
press "mailboxes.folder.seeded-fixture|INBOX" >/dev/null; sleep 1; shot 02-idle-new-mail >/dev/null
# 3 open → read (local + \Seen on the server).
press "Alice, Availability" 1 >/dev/null; sleep 2; shot 03-open >/dev/null
check open-read waitfor 10 bash -c "sqlite3 '$C' \"select is_seen from messages where subject='Availability'\" | grep -qx 1"
check open-server-seen waitfor 10 bash -c "curl -s http://127.0.0.1:$PLAINPOST_MAIL_FIXTURE_CONTROL/state | grep -q 'Seen'"
# 4 flag.
press conversation.action.star >/dev/null; sleep 2; shot 04-flag >/dev/null
check flag waitfor 10 bash -c "sqlite3 '$C' \"select is_flagged from messages where subject='Availability'\" | grep -qx 1"
check flag-server waitfor 10 bash -c "curl -s http://127.0.0.1:$PLAINPOST_MAIL_FIXTURE_CONTROL/state | grep -q 'Flagged'"
# 5 unread.
press conversation.action.markUnread >/dev/null; sleep 2; shot 05-unread >/dev/null
check unread waitfor 10 bash -c "sqlite3 '$C' \"select is_seen from messages where subject='Availability'\" | grep -qx 0"
# 6 archive (Done; the Direct archive runs after the Undo window).
press mailbox.reader.back-to-list >/dev/null 2>&1; sleep 1
press "Sender, Archive me" 1 >/dev/null; sleep 1.5; press conversation.action.done >/dev/null; sleep 1; shot 06-archive >/dev/null
check archive waitfor 20 bash -c "sqlite3 '$C' \"select mm.mailbox_path from messages m join mailbox_messages mm on mm.message_id=m.id where m.subject='Archive me'\" | grep -qx Archive"
check archive-server test "$(fxjson 'd["archivedCount"]')" -ge 1
# 7 delete + Undo (inside the window: nothing reaches the server), then delete for real.
press mailbox.reader.back-to-list >/dev/null 2>&1; sleep 1
press "Sender, Delete me" 1 >/dev/null; sleep 1.5
press conversation.action.trash >/dev/null; sleep 0.8; shot 07-delete >/dev/null
press Undo >/dev/null; sleep 2; shot 08-delete-undo >/dev/null
check delete-undo bash -c "test \"\$(curl -s http://127.0.0.1:$PLAINPOST_MAIL_FIXTURE_CONTROL/state | python3 -c 'import json,sys;print(json.load(sys.stdin)[\"trashCount\"])')\" = 0"
sleep 8
check delete-undo-kept bash -c "sqlite3 '$C' \"select mm.mailbox_path from messages m join mailbox_messages mm on mm.message_id=m.id where m.subject='Delete me'\" | grep -qx INBOX"
press conversation.action.trash >/dev/null; sleep 1
check delete waitfor 20 bash -c "sqlite3 '$C' \"select mm.mailbox_path from messages m join mailbox_messages mm on mm.message_id=m.id where m.subject='Delete me'\" | grep -qx Trash"
check delete-server test "$(fxjson 'd["trashCount"]')" -ge 1
shot 09-delete-committed >/dev/null
# 8 Junk (Mark as Spam).
press mailbox.reader.back-to-list >/dev/null 2>&1; sleep 1
press "Sender, Junk me" 1 >/dev/null; sleep 1.5
press conversation.action.more >/dev/null; sleep 0.7; press mailbox.reader.spam >/dev/null; sleep 1
check junk waitfor 20 bash -c "sqlite3 '$C' \"select mm.mailbox_path from messages m join mailbox_messages mm on mm.message_id=m.id where m.subject='Junk me'\" | grep -qx Junk"
check junk-server test "$(fxjson 'd["junkCount"]')" -ge 1
shot 10-junk >/dev/null
# 9 draft autosave (inline reply), 10 send + Sent copy.
press mailbox.reader.back-to-list >/dev/null 2>&1; sleep 1
press "Alice, Availability" 1 >/dev/null; sleep 1.5; press conversation.reply-pill >/dev/null; sleep 1.5
$T/axset $P compose.body 0 "Tuesday at 10 works for me. See you then." >/dev/null
check draft-autosave waitfor 15 bash -c "sqlite3 '$C' \"select count(*) from drafts where owner_account_id='seeded-fixture' and json_extract(payload_json,'\$.bodyPlain') like 'Tuesday at 10%'\" | grep -qx 1"
shot 11-draft-autosave >/dev/null
press compose.send >/dev/null; sleep 1; shot 12-send-undo-window >/dev/null
check send-smtp waitfor 30 ge smtp 1
check send-sent-copy waitfor 10 ge sent 1
check send-core-sent waitfor 10 bash -c "sqlite3 '$C' \"select count(*) from messages m join mailbox_messages mm on mm.message_id=m.id where m.account_id='seeded-fixture' and mm.mailbox_path='Sent'\" | grep -qv '^0$'"
# The Sent copy is the one message that went out: once in Sent, the folder only (no "Sent" label).
check send-copy-once waitfor 10 bash -c "[ \"\$(sqlite3 '$C' \"select count(distinct m.id) from messages m join mailbox_messages mm on mm.message_id=m.id where m.account_id='seeded-fixture' and mm.mailbox_path='Sent' and m.rfc_message_id like '%@plainpost.local>'\")\" = 1 ]"
check send-copy-no-label bash -c "sqlite3 '$C' \"select count(*) from message_label_assignments a join messages m on m.id=a.message_id where m.account_id='seeded-fixture' and m.rfc_message_id like '%@plainpost.local>'\" | grep -qx 0"
check send-draft-gone bash -c "sqlite3 '$C' \"select count(*) from drafts where owner_account_id='seeded-fixture' and json_extract(payload_json,'\$.bodyPlain') like 'Tuesday at 10%'\" | grep -qx 0"
shot 13-sent >/dev/null
# 11 approval: Send the fixture request, Decline the other.
press shell.rail.approvals >/dev/null; sleep 1.5
press "=Alice, Re: Availability" 0 >/dev/null; sleep 1; shot 14-approvals >/dev/null
press approvals.send >/dev/null
check approve-delivered waitfor 30 ge smtp 2
check approve-state waitfor 10 bash -c "sqlite3 '$C' \"select json_extract(payload_json,'\$.status') from send_requests where id='srq_drf_seeded_fixture_agent'\" | grep -qx sent"
shot 15-approved >/dev/null
press "=Alice, Re: Availability (alternative)" 0 >/dev/null; sleep 1; press approvals.decline >/dev/null; sleep 1; shot 16-decline-confirm >/dev/null; press "=Decline" -1 >/dev/null; sleep 2
check deny-state waitfor 10 bash -c "sqlite3 '$C' \"select json_extract(payload_json,'\$.status') from send_requests where id='srq_drf_seeded_fixture_agent_decline'\" | grep -qx denied"
check deny-not-sent test "$(fxjson 'd["smtpDataCount"]')" -eq 2
shot 17-declined >/dev/null
# 12 search through the app's reader core (P5-S2a): a common term over two pages, from:, a phrase, suggestions, and
# typing on while a search runs (the newer query wins; the older one is cancelled in the core).
for i in $(seq -w 1 55); do fx "deliver?subject=Ledger%20entry%20$i" >/dev/null; done
ledger_messages() { count "and subject like 'Ledger entry %'"; }
check search-corpus waitfor 60 ge ledger_messages 55
press "Search Mail" >/dev/null; sleep 1.5
# The field takes an accessibility value set as typing (`MailSearchTextField`).
search_for() { $T/axset $P "=Search emails" 0 "$1" >/dev/null; }
# Suggestions show while the field has focus: bring the app forward and type the query (the field's text is selected).
type_query() {
    $T/axset $P "=Search emails" 0 "" >/dev/null
    osascript -e 'on run {query}' -e 'tell application id "com.marynavdovenko.Plainpost.debug-seeded" to activate' \
        -e 'delay 0.5' -e 'tell application "System Events"' -e 'keystroke "a" using command down' \
        -e 'keystroke query' -e 'end tell' -e 'end run' "$1" >/dev/null
}
ax() { $T/axdump $P 40; }
result_count() { ax | sed -n 's/.*id=search\.result-count v=\(.*\) n=[0-9]*$/\1/p' | head -1; }
count_is() { [ "$(result_count)" = "$1" ]; }
has_row() { ax | grep "id=search\.result\." | grep -q "$1"; }
search_for ledger
check search-common waitfor 20 count_is "50+ conversations"
shot 18-search-common >/dev/null
$T/axscroll $P 1 search.results >/dev/null; sleep 1; $T/axscroll $P 1 search.results >/dev/null
check search-page-2 waitfor 20 count_is "55 conversations"
shot 19-search-page-2 >/dev/null
search_for "from:alice"
only_alice() { count_is "1 conversation" && has_row Availability; }
check search-from waitfor 20 only_alice
search_for '"IDLE probe"'
only_probe() { count_is "1 conversation" && has_row "IDLE probe one"; }
check search-phrase waitfor 20 only_probe
shot 20-search-phrase >/dev/null
type_query "from:ali"
suggests_alice() { ax | grep "id=search\.suggestion\." | grep -qi alice; }
check search-suggestions waitfor 20 suggests_alice
shot 21-search-suggestions >/dev/null
search_for ledger; search_for "from:alice"
only_alice_no_ledger() { only_alice && ! has_row "Ledger entry"; }
check search-typing-cancels waitfor 20 only_alice_no_ledger
sleep 2
check search-typing-settled only_alice_no_ledger
shot 22-search-typing >/dev/null
# 13 split tabs (P5-T2a): the unified Inbox's tabs and their lists come from the core (SplitCounts and
# MailboxPage{list: split}, with the app DB's definitions as the request's context). Important, All (the plain
# Inbox), then the three default splits; Important lists the personal mail (the ledger) and not the notifications,
# Notifications the reverse, and All both. A tab's rows are matched by subject against the core's file.
press shell.rail.mail >/dev/null; sleep 1; press "mailboxes.row.inbox" >/dev/null; sleep 2
tabs_shown() { $T/axdump $P 40 | grep -c 'id=mail.listHeader.tab\.'; }
check split-tabs waitfor 10 ge tabs_shown 5
subjects() { core "select distinct m.subject from messages m join mailbox_messages mm on mm.message_id = m.id where mm.mailbox_path='INBOX' and m.is_deleted = 0 and m.smart_category in ($1)"; }
# shows <tab> <categories> <min>: the tab is the mail list and at least <min> of those categories' subjects show.
shows() {
    press "mail.listHeader.tab.$1" >/dev/null; sleep 1.5
    local d n=0; d=$($T/axdump $P 40); grep -q 'id=mail.listHeader ' <<<"$d" || return 1
    while IFS= read -r subject; do [[ -n $subject ]] && grep -qF "$subject" <<<"$d" && n=$((n+1)); done < <(subjects "$2")
    [ "$n" -ge "$3" ]
}
hides() { ! shows "$@" 1; }
personal="'personal'"; notifications="'notification','security','system'"
check split-important waitfor 10 shows 0 "$personal" 3
check split-important-not-notifications hides 0 "$notifications"
check split-all waitfor 10 shows 1 "$personal" 3
check split-all-notifications shows 1 "$notifications" 1
check split-notifications waitfor 10 shows 2 "$notifications" 1
check split-notifications-not-personal hides 2 "$personal"
shot 23-split >/dev/null
press "mail.listHeader.tab.0" >/dev/null
# 14 lists (P5-r2): Starred and Done come from the core's MailboxPage (flagged, done); each lists the mail the
# core's file says belongs there (the flagged message, the archived one), matched by subject.
# The drawer is collapsed (unpinned) after the split tabs: open it from the list header when its row isn't shown.
listed() {
    $T/axdump $P 40 | grep -q "id=mailboxes.row.$1" || { press mail.listHeader.drawer >/dev/null; sleep 1; }
    press "mailboxes.row.$1" >/dev/null; sleep 1.5; $T/axdump $P 40 > "$S/list-$1.txt"; grep -qF "$2" "$S/list-$1.txt"
}
flagged=$(core "select subject from messages where account_id='seeded-fixture' and is_flagged=1 and is_deleted=0 order by subject limit 1")
check list-starred waitfor 10 listed starred "${flagged:-no flagged mail}"
check list-done waitfor 10 listed done "Archive me"
shot 24-lists >/dev/null
# 15 mute (P5-T2b): the reader's "…" › Mute. The core makes the rule (MakeMuteRule) and keeps it (its definitions,
# P6-u3: `core_mail_rules`); the conversation is Done; the Muted view lists it through the core's RuleIndex, and Unmute
# deletes the rule and brings it back to the Inbox. Then Mute sender, listed under Muted senders, and its Unmute.
rules_named() { core "select count(*) from core_mail_rules r, json_each(r.record_json, '\$.conditions') c where json_extract(r.record_json, '\$.name') = '$1' and json_extract(c.value, '\$.field') = '$2'"; }
rule_count_is() { [ "$(rules_named "$1" "$2")" = "$3" ]; }
path_of() { core "select mm.mailbox_path from messages m join mailbox_messages mm on mm.message_id = m.id where m.subject = '$1'"; }
in_path() { path_of "$1" | grep -qx "$2"; }
shows_text() { $T/axdump $P 40 | grep -qF "$1"; }
# The mailbox drawer floats over a narrow window and is closed: ☰ shows it before a mailbox row is pressed.
open_mailbox() { shows_text "id=mailboxes.row.$1" || { press mail.listHeader.drawer >/dev/null; sleep 1; }; press "mailboxes.row.$1" >/dev/null; sleep 2; }
# reader_menu <item> <check…>: "…" › <item>, again (up to 3 times) while <check> doesn't hold: a press while the
# menu is still opening is lost on a busy machine.
reader_menu() {
    local item=$1; shift
    for _ in 1 2 3; do
        press conversation.action.more >/dev/null; sleep 1; press "$item" >/dev/null; sleep 1
        waitfor 5 "$@" && return 0
    done
    return 1
}
muted="Ledger entry 07"
open_mailbox inbox; press "mail.listHeader.tab.0" >/dev/null; sleep 1.5
press "Sender, $muted" 1 >/dev/null; sleep 1.5
reader_menu mailbox.reader.mute rule_count_is "Muted: $muted" thread 1; shot 24-mute >/dev/null
check mute-rule waitfor 10 rule_count_is "Muted: $muted" thread 1
check mute-done waitfor 20 in_path "$muted" Archive
press mailbox.reader.back-to-list >/dev/null 2>&1; sleep 1
open_mailbox muted
check muted-view waitfor 10 shows_text "$muted"
shot 25-muted-view >/dev/null
press "Sender, $muted" 1 >/dev/null; sleep 1.5
reader_menu mailbox.reader.mute rule_count_is "Muted: $muted" thread 0
check unmute-rule waitfor 10 rule_count_is "Muted: $muted" thread 0
check unmute-inbox waitfor 20 in_path "$muted" INBOX
press mailbox.reader.back-to-list >/dev/null 2>&1; sleep 1
open_mailbox inbox; press "mail.listHeader.tab.0" >/dev/null; sleep 1.5
press "Alice, Availability" 1 >/dev/null; sleep 1.5
sender_rules() { core "select count(*) from core_mail_rules r, json_each(r.record_json, '\$.conditions') c where json_extract(r.record_json, '\$.name') like 'Muted: %' and json_extract(c.value, '\$.field') = 'from'"; }
sender_rule_count_is() { [ "$(sender_rules)" = "$1" ]; }
reader_menu mailbox.reader.mute-sender sender_rule_count_is 1
check mute-sender-rule waitfor 10 sender_rule_count_is 1
press mailbox.reader.back-to-list >/dev/null 2>&1; sleep 1
open_mailbox muted
check muted-sender-listed waitfor 10 shows_text "muted.sender.unmute"
shot 26-muted-sender >/dev/null
press muted.sender.unmute >/dev/null; sleep 1
check unmute-sender waitfor 10 sender_rule_count_is 0
open_mailbox inbox
# 16 calendar (P7-seed): the seeded core's calendar (`DebugSeedCalendar`, a fake Node behind the Node route): the
# week opens on this week's events, Next shows next week's, an event's popover opens with its meeting link, and a
# new event is saved (its toast says created once the follow confirmed it).
# ax_has reads the whole dump first: `axdump | grep -q` under pipefail fails when grep stops early.
ax_has() { local d; d=$($T/axdump $P 40); grep -qF "$1" <<<"$d"; }
press shell.rail.calendar >/dev/null; sleep 2
# The week, whichever view an earlier run left chosen (W).
osascript -e 'tell application id "com.marynavdovenko.Plainpost.debug-seeded" to activate' -e 'delay 0.3' \
    -e 'tell application "System Events" to keystroke "w"' >/dev/null; sleep 1.5
check calendar-open waitfor 20 ax_has "id=calendar.event.standup"
shot 27-calendar >/dev/null
next_week() { ax_has "id=calendar.event.weekly-" && ! ax_has "id=calendar.event.standup"; }
press calendar.next >/dev/null; sleep 1.5
check calendar-week-switch waitfor 15 next_week
shot 28-calendar-next-week >/dev/null
press calendar.today >/dev/null; sleep 1.5
waitfor 15 ax_has "id=calendar.event.standup" >/dev/null
press calendar.event.review >/dev/null; sleep 1.5
check calendar-event-popover waitfor 10 ax_has "id=calendar.popover.join"
shot 29-calendar-popover >/dev/null
osascript -e 'tell application id "com.marynavdovenko.Plainpost.debug-seeded" to activate' -e 'delay 0.3' \
    -e 'tell application "System Events" to key code 53' >/dev/null; sleep 1
press calendar.newEvent >/dev/null; sleep 2
$T/axset $P calendar.create.title 0 "Seeded calendar check" >/dev/null; sleep 0.5
press calendar.create.save >/dev/null
check calendar-create-toast waitfor 30 ax_has "Event created"
shot 30-calendar-created >/dev/null
press shell.rail.mail >/dev/null; sleep 1
echo "passed=$pass failed=$fail"
state
[[ $fail -eq 0 ]]
