#!/usr/bin/env python3
"""P7-x2's body check (phase 7 plan, P7-x2 row): every declaration cut from
internal/node/clientapi into core/calendar/{admission,delivery,setup,assembly,window}
is compared with its base-revision body after the move's identifier renames
(leading doc comments ignored: exported names get new first words), the bounded
setup codes keep their values, every test that left clientapi is found in a core
package with the same name and body, and the Node's remaining test files only
lose lines. Code that was re-shaped rather than moved (the runtime's closures,
pagination's wire half, the setup digest's key handling) is not listed; the
unchanged Node tests cover it. Run from the repository root:
Scripts/check-p7-x2-carve.py <base-rev>."""
import re, subprocess, sys, difflib

import re, sys
def decls(src):
    """Yield (kind, name, text) for each top-level decl."""
    lines = src.split('\n'); i = 0; out = []
    while i < len(lines):
        j = i
        while j < len(lines) and lines[j].startswith('//'): j += 1
        if j < len(lines) and re.match(r'^(func|type|var|const)\b', lines[j]):
            l = lines[j]
            m = re.match(r'^func (?:\([^)]*\) )?(\w+)', l) or re.match(r'^(?:type|var|const) (\w+)', l)
            name = m.group(1) if m else l
            k = j
            if l.rstrip().endswith('{') or l.rstrip().endswith('('):
                closer = '}' if l.rstrip().endswith('{') else ')'
                while not lines[k] == closer: k += 1
            out.append((l.split()[0], name, '\n'.join(lines[i:k+1])))
            i = k + 1
        else:
            i = j + 1 if j == i else j
    return out
def get(path, name):
    for k, n, t in decls(open(path).read()):
        if n == name: return t
    raise KeyError(name)

BASE = sys.argv[1] if len(sys.argv) > 1 else 'origin/main'
CA = 'Services/PlainpostGo/internal/node/clientapi/'
CORE = 'Services/PlainpostGo/core/calendar/'
def show(path): return subprocess.run(['git', 'show', f'{BASE}:{path}'], capture_output=True, text=True, check=True).stdout
def work(path): return open(path).read()
def find(src, name, recv=None):
    hits = [t for k, n, t in decls(src) if n == name and (recv is None or recv in t.split('\n')[[i for i, l in enumerate(t.split('\n')) if not l.startswith('//')][0]])]
    assert len(hits) == 1, (name, recv, len(hits)); return hits[0]
def strip(t): return '\n'.join(l for l in t.split('\n') if not l.startswith('//') or False).lstrip('\n')
def body(t):
    lines = t.split('\n'); i = 0
    while lines[i].startswith('//'): i += 1
    return '\n'.join(lines[i:])
REN = [('CalendarMailDelivery', 'Mail'), ('prepareCalendarReply', 'PrepareReply'), ('prepareCalendarUpdate', 'PrepareUpdate'),
       ('inspectCalendarResponse', 'InspectResponse'), ('reconcileCalendarResponse', 'ReconcileResponse'), ('prepareCalendarInvite', 'PrepareInvite'),
       ('prepareCalendarCreate', 'PrepareCreate'), ('inspectCalendarCreate', 'InspectCreate'), ('calendarCreateWindow', 'CreateWindow'),
       ('reconcileCalendarCreate', 'ReconcileCreate'), ('prepareCalendarEdit', 'PrepareEdit'), ('inspectCalendarEdit', 'InspectEdit'),
       ('calendarEditInstant', 'EditInstant'), ('calendarWindowZone', 'WindowZone'), ('calendarMeetDeadline', 'MeetDeadline'),
       ('meetProviders', 'Providers'), ('calendarMeets', 'Meets'), ('forgetCalendarMeet', 'Forget'), ('CalendarRuntime', 'MeetCache'),
       ('calendarSetupFailureCode', 'FailureCode'), ('calendarSetupFailureCause', 'FailureCause'),
       ('fittedCalendarConferenceURL', 'FittedConferenceURL'), ('truncateCalendarText', 'TruncateText'), ('calendarCollectionZone', 'CollectionZone')]
def norm(t, extra=()):
    for a, b in list(REN) + list(extra): t = re.sub(r'(?<![.\w])' + a + r'\b', b, t)
    t = re.sub(r'\b(admission|delivery)\.', '', t)  # package qualifiers inside the core
    t = t.replace('.meetProviders', '.Providers')  # MeetCache's field
    return t
# (origin file, origin name, receiver hint, new file, new name)
PROD = [
 ('calendar_create', 'calendarCreateWindow', None, 'admission/create.go', 'CreateWindow'),
 ('calendar_create', 'prepareCalendarCreate', None, 'admission/create.go', 'PrepareCreate'),
 ('calendar_create', 'calendarCreatedEventID', None, 'admission/create.go', 'calendarCreatedEventID'),
 ('calendar_create', 'projectCalendarCreate', None, 'admission/create.go', 'projectCalendarCreate'),
 ('calendar_create', 'inspectCalendarCreate', None, 'admission/create.go', 'InspectCreate'),
 ('calendar_create', 'reconcileCalendarCreate', None, 'admission/create.go', 'ReconcileCreate'),
 ('calendar_create', 'calendarMeets', None, 'admission/meet.go', 'Meets'),
 ('calendar_create', 'calendarMeetFor', None, 'admission/meet.go', 'calendarMeetFor'),
 ('calendar_create', 'forgetCalendarMeet', None, 'admission/meet.go', 'Forget'),
 ('calendar_create', 'calendarMeetKey', None, 'admission/meet.go', 'calendarMeetKey'),
 ('calendar_create', 'calendarMeetEntry', None, 'admission/meet.go', 'calendarMeetEntry'),
 ('calendar_edit', 'inspectCalendarEdit', None, 'admission/edit.go', 'InspectEdit'),
 ('calendar_edit', 'inspectProviderEdit', None, 'admission/edit.go', 'inspectProviderEdit'),
 ('calendar_edit', 'prepareCalendarEdit', None, 'admission/edit.go', 'PrepareEdit'),
 ('calendar_edit', 'calendarWindowZone', None, 'admission/edit.go', 'WindowZone'),
 ('calendar_edit', 'calendarEditInstant', None, 'admission/edit.go', 'EditInstant'),
 ('calendar_mail_delivery', 'CalendarMailDelivery', None, 'delivery/mail.go', 'Mail'),
 ('calendar_mail_delivery', 'Submit', None, 'delivery/mail.go', 'Submit'),
 ('calendar_mail_delivery', 'calendarMIME', None, 'delivery/mail.go', 'calendarMIME'),
 ('calendar_mail_delivery', 'foldedAddressList', None, 'delivery/mail.go', 'foldedAddressList'),
 ('calendar_mail_delivery', 'prepareCalendarReply', None, 'delivery/mail.go', 'PrepareReply'),
 ('calendar_mail_delivery', 'prepareCalendarUpdate', None, 'delivery/mail.go', 'PrepareUpdate'),
 ('calendar_mail_delivery', 'calendarRequestBody', None, 'delivery/mail.go', 'calendarRequestBody'),
 ('calendar_mail_delivery', 'inspectCalendarResponse', None, 'delivery/mail.go', 'InspectResponse'),
 ('calendar_mail_delivery', 'reconcileCalendarResponse', None, 'delivery/mail.go', 'ReconcileResponse'),
 ('calendar_create_invite', 'prepareCalendarInvite', None, 'delivery/invite.go', 'PrepareInvite'),
 ('calendar_create_invite', 'calendarInviteSubject', None, 'delivery/invite.go', 'calendarInviteSubject'),
 ('calendar_create_invite', 'foldedSubject', None, 'delivery/invite.go', 'foldedSubject'),
 ('calendar_setup', 'calendarSetupFailureCode', None, 'setup/failure.go', 'FailureCode'),
 ('calendar_setup', 'calendarSetupFailureCause', None, 'setup/failure.go', 'FailureCause'),
 ('calendar_setup', 'setupRowGeneration', None, 'setup/setup.go', 'RowGeneration'),
 ('calendar_setup', 'encodeCalendarStoredCredential', None, 'setup/setup.go', 'EncodeStoredCredential'),
 ('calendar_setup', 'CalendarPreparedSetup', None, 'setup/setup.go', 'Prepared'),
 ('calendar_setup', 'calendarStoredCredential', None, 'setup/setup.go', 'StoredCredential'),
 ('calendar_runtime', 'truncateCalendarText', None, 'window/window.go', 'TruncateText'),
 ('calendar_runtime', 'fittedCalendarConferenceURL', None, 'window/window.go', 'FittedConferenceURL'),
 ('calendar_runtime', 'calendarCollectionZone', None, 'window/window.go', 'CollectionZone'),
 ('calendar_providers', 'newCalendarProjector', None, 'assembly/assembly.go', 'NewProjector'),
]
EXTRA = {'Prepared': [('CalendarPreparedSetup', 'Prepared')], 'StoredCredential': [('calendarStoredCredential', 'StoredCredential')],
         'EncodeStoredCredential': [('encodeCalendarStoredCredential', 'EncodeStoredCredential'), ('calendarStoredCredential', 'StoredCredential')],
         'RowGeneration': [('setupRowGeneration', 'RowGeneration')], 'NewProjector': [('newCalendarProjector', 'NewProjector')],
         'CollectionZone': [(r'calendarSchemaPattern\(`\^\[A-Za-z0-9_\+/-\]\+\$`, value\)', 'zoneNamePattern(value)')]}
same = diff = 0
print(f'== production declarations ({BASE} clientapi -> core/calendar)')
for of, on, recv, nf, nn in PROD:
    old = body(find(show(CA + of + '.go'), on))
    new = body(find(work(CORE + nf), nn))
    o = norm(old, EXTRA.get(nn, ())); n = norm(new)
    if nn == 'CollectionZone': o = o.replace('calendarSchemaPattern(`^[A-Za-z0-9_+/-]+$`, value)', 'zoneNamePattern(value)')
    if o == n: same += 1; print(f'IDENTICAL  {of}.go:{on} -> {nf}:{nn}')
    else:
        diff += 1; print(f'DIFFERS    {of}.go:{on} -> {nf}:{nn}')
        sys.stdout.writelines('    ' + l + '\n' for l in difflib.unified_diff(o.split('\n'), n.split('\n'), 'before', 'after', lineterm='', n=0))
# consts: bounded codes
oc = show(CA + 'calendar_setup.go'); nc = work(CORE + 'setup/failure.go')
for m in re.finditer(r'^\t(calendar\w+Code) = ("[^"]+")', oc, re.M):
    name = {'calendarLimitCode': 'LimitCode', 'calendarMetadataLimitCode': 'MetadataLimitCode'}.get(m.group(1), m.group(1))
    ok = re.search(r'^\t' + name + r' = ' + re.escape(m.group(2)), nc, re.M)
    print(('IDENTICAL  ' if ok else 'DIFFERS    ') + f'const {m.group(1)} = {m.group(2)} -> setup.{name}'); same += bool(ok); diff += not ok
mf = {'delivery': work(CORE + 'delivery/moved_from_clientapi_test.go'), 'admission': work(CORE + 'admission/moved_from_clientapi_test.go')}
print(f'== moved tests')
TREN = [('prepareCalendarCreate', 'PrepareCreate'), ('inspectCalendarCreate', 'InspectCreate'), ('calendarCreateWindow', 'CreateWindow'), ('prepareCalendarEdit', 'PrepareEdit'), ('inspectCalendarEdit', 'InspectEdit'), ('meetProviders', 'Providers')]
def tests(src): return {n for k, n, t in decls(src) if k == 'func' and n.startswith('Test')}
listing = lambda rev, d: subprocess.run(['git', 'ls-tree', '--name-only', rev, d], capture_output=True, text=True, check=True).stdout.split()
moved_tests = []
for path in listing(BASE, CA):
    if not path.endswith('_test.go'): continue
    before = tests(show(path))
    try: after = tests(work(path))
    except FileNotFoundError: after = set()
    for name in sorted(before - after):
        pkg = [p for p in mf if name in tests(mf[p])]
        if len(pkg) != 1: diff += 1; print(f'LOST       {path.rsplit("/", 1)[1]}:{name} (in no core package)'); continue
        moved_tests.append((name, path.rsplit('/', 1)[1], pkg[0]))
for name, f, pkg in moved_tests:
    old = norm(body(find(show(CA + f), name)), TREN)
    for a, b in (('.calendarMeets(', '.Meets('), ('.forgetCalendarMeet(', '.Forget(')): old = old.replace(a, b)
    new = norm(body(find(mf[pkg], name)))
    old = old.replace('&MeetCache{Providers:', '&MeetCache{Providers:')
    if old == new: same += 1; print(f'IDENTICAL  {f}:{name} -> {pkg}')
    else:
        diff += 1; print(f'DIFFERS    {f}:{name} -> {pkg}')
        sys.stdout.writelines('    ' + l + '\n' for l in difflib.unified_diff(old.split('\n'), new.split('\n'), 'before', 'after', lineterm='', n=0))
# The Node's remaining calendar tests: existing files only lose lines (moved tests, unused imports).
print('== Node test files (only deletions allowed)')
numstat = subprocess.run(['git', 'diff', '--numstat', BASE, '--', CA + '*_test.go'], capture_output=True, text=True, check=True).stdout.split('\n')
for row in filter(None, numstat):
    added, deleted, path = row.split('\t')
    existed = subprocess.run(['git', 'cat-file', '-e', f'{BASE}:{path}'], capture_output=True).returncode == 0
    if existed and added != '0': diff += 1; print(f'CHANGED    {path}: +{added} -{deleted}')
    else: print(f'{"OK" if existed else "NEW":10} {path}: +{added} -{deleted}')
# The one expected difference: the moved adapter test has no clientapi principal helper.
EXPECTED = 1
print(f'== {same} identical, {diff} differ (expected {EXPECTED}: TestCalendarMailAdapterUsesMappedProviderApply builds its account without the clientapi principal helper)')
sys.exit(0 if diff == EXPECTED else 1)
