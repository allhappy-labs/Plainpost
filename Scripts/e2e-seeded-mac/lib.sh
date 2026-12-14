# Helpers for the seeded mail-fixture e2e: source after fixture.env.
# Needs S (scratch dir with tools/ and the screenshots), set and exported by e2e-seeded.sh.
T=$S/tools
C="file:$PLAINPOST_SEEDED_CORE_PATH?mode=ro"
A="file:$PLAINPOST_SEEDED_STORE_PATH?mode=ro"
P=$PLAINPOST_SEEDED_APP_PID
press() { $T/axpress $P "$@"; }
shot() { screencapture -x -o -l "$($T/winid $P | head -1 | cut -d' ' -f1)" "$S/seeded-$1.png"; echo "$S/seeded-$1.png"; }
core() { sqlite3 "$C" "$1"; }
fx() { curl -s "http://127.0.0.1:$PLAINPOST_MAIL_FIXTURE_CONTROL/$1"; }
state() { fx state | python3 -c '
import json,sys; d=json.load(sys.stdin)
print({k:v for k,v in d.items() if k!="mailboxes"})
for m,l in sorted(d["mailboxes"].items()): print(" ", m, [(x["subject"], x["flags"]) for x in l])'; }
msg() { core "select m.subject, m.is_seen, m.is_flagged, mm.mailbox_path from messages m left join mailbox_messages mm on mm.message_id=m.id where m.account_id='seeded-fixture' order by m.subject"; }
