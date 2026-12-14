"""search-results-v1 cases: SQLiteMailSearchService over a corpus written through the store and its projection writer,
and Ask Mail's lexical retrieval (rankedMailSearch, searchMessages). Swift capture, Spec E, E-5; plan P5-v3.

Every case is self-contained: the accounts, mailboxes and messages it stores (each message exactly as the store keeps
it), then the steps it runs. Helpers below fill the defaults in, so the fixture always carries every member and no
reader applies a default of its own.
"""

NOW = "2026-11-07T10:00:00Z"   # a Saturday; 11:00 in Berlin
TZ = "Europe/Berlin"
DAY = "2026-11-01T09:00:00Z"   # the default sent time: a week before NOW


# --- corpus builders ---------------------------------------------------------------------------------------------

def account(id, email):
    return {"id": id, "email": email}


def mailbox(id, account_id, name, path=None, special=None):
    return {"id": id, "accountID": account_id, "name": name, "path": path or name, "specialUse": special}


A1 = account("a1", "me@example.com")
A2 = account("a2", "other@example.com")

A1_BOXES = [
    mailbox("mb-inbox", "a1", "Inbox", "INBOX", "\\Inbox"),
    mailbox("mb-archive", "a1", "Archive"),
    mailbox("mb-sent", "a1", "Sent", "Sent", "\\Sent"),
    mailbox("mb-trash", "a1", "Trash", "Trash", "\\Trash"),
]
A2_BOXES = [
    mailbox("mb2-inbox", "a2", "Inbox", "INBOX", "\\Inbox"),
    mailbox("mb2-trash", "a2", "Trash", "Trash", "\\Trash"),
]

_uids = {}


def member(path, flags=""):
    return (path, flags)


def msg(id, subject="", body="", *, account="a1", thread=None, sender="alex@example.com", name="Alex",
        preview=None, html=None, labels=(), seen=True, deleted=False, sent=DAY, to=None, cc=(), bcc=(),
        attachments=(), identifiers=(), category="personal", boxes=("INBOX",)):
    """One stored message. `thread` defaults to "thread-<id>"; pass "" for a message with no thread. `preview`
    defaults to the body (the store's model takes the preview as the body when the body is empty). `boxes` are its
    memberships, the first being its own mailbox path; an entry is a path or (path, IMAP flags)."""
    memberships = []
    for box in boxes:
        path, flags = (box, "") if isinstance(box, str) else box
        key = (account, path)
        _uids[key] = _uids.get(key, 0) + 1
        memberships.append({"mailboxPath": path, "uid": _uids[key], "flags": flags})
    return {
        "id": id,
        "accountID": account,
        "threadID": (f"thread-{id}" if thread is None else (thread or None)),
        "from": sender,
        "fromDisplayName": name,
        "subject": subject,
        "preview": body if preview is None else preview,
        "body": body,
        "bodyHTML": html,
        "labels": list(labels),
        "isSeen": seen,
        "isDeleted": deleted,
        "sentAt": sent,
        "to": list(to if to is not None else ([A1["email"]] if account == "a1" else [A2["email"]])),
        "cc": list(cc),
        "bcc": list(bcc),
        "attachments": [a if isinstance(a, dict) else {"filename": a, "mimeType": None} for a in attachments],
        "identifiers": list(identifiers),
        "smartCategory": category,
        "memberships": memberships,
    }


def at(day, hour=9, minute=0):
    """2026-11-<day> at hour:minute UTC (day may be a full "YYYY-MM-DD")."""
    date = day if isinstance(day, str) and "-" in day else f"2026-11-{int(day):02d}"
    return f"{date}T{hour:02d}:{minute:02d}:00Z"


# --- step builders -----------------------------------------------------------------------------------------------

def scope(accounts=(), mailboxes=()):
    return {"accountIDs": list(accounts), "mailboxIDs": list(mailboxes)}


def search(query, mode="messages", limit=50, accounts=(), mailboxes=(), cursor="none"):
    """cursor: "none" (a first page), "previous" (the nextCursor of the latest search step) or {"text": "..."}."""
    return {"search": {"query": query, "scope": scope(accounts, mailboxes), "mode": mode, "limit": limit,
                       "cursor": cursor}}


def page(query, **kw):
    return search(query, cursor="previous", **kw)


def suggest(query, active=None, recent=(), accounts=(), mailboxes=()):
    return {"suggestions": {"query": query, "scope": scope(accounts, mailboxes), "recentQueries": list(recent),
                            "activeRange": None if active is None else {"start": active[0], "length": active[1]}}}


INDEX_STATE = {"indexState": {}}


def advance(seconds):
    return {"advanceClock": {"seconds": seconds}}


def commit(message):
    return {"commit": message}


def set_state(account_id, state):
    return {"setIndexState": {"accountID": account_id, "state": state}}


def hold(message_id, kind, account_id="a1"):
    """Holds a stored message out of the Inbox list: an unreleased skipInbox or moveToJunk rule hold, or a live
    directSnooze on this device."""
    return {"holdFromInbox": {"messageID": message_id, "accountID": account_id, "hold": kind}}


# --- cases -------------------------------------------------------------------------------------------------------

search_cases = []


def c(id, doc, messages, *steps, accounts=None, mailboxes=None, now=NOW, tz=TZ, nonce=None, selected=None):
    """A case over `messages` (and the a1/a2 accounts and mailboxes their memberships need)."""
    if accounts is None:
        accounts = [A1] + ([A2] if any(m["accountID"] == "a2" for m in messages) else [])
    if mailboxes is None:
        mailboxes = A1_BOXES + (A2_BOXES if any(a["id"] == "a2" for a in accounts) else [])
    search_cases.append({"id": id, "doc": doc, "input": {
        "now": now, "timeZone": tz, "snippetMarkerNonce": nonce, "selectedAccountID": selected,
        "accounts": accounts, "mailboxes": mailboxes, "messages": messages, "steps": list(steps),
    }})


# Text matching
c("term-is-a-prefix", "A bare term matches words it begins.",
  [msg("m-project", "Project kickoff"), msg("m-other", "Lunch plans")], search("proj"))
c("term-matches-body", "A bare term searches the body too.",
  [msg("m-body", "Notes", "The invoice is attached"), msg("m-other", "Notes", "Nothing here")], search("invoice"))
c("term-without-match", "No document matches: no hits, no next page.",
  [msg("m-1", "Project kickoff")], search("zebra"))
c("terms-are-anded", "Two terms must both match, in any columns.",
  [msg("m-both", "Budget review", sender="alex@example.com"), msg("m-one", "Budget review", sender="sam@example.com", name="Sam")],
  search("budget alex"))
c("or-of-terms", "OR matches either term.",
  [msg("m-alpha", "Alpha notes"), msg("m-beta", "Beta notes"), msg("m-gamma", "Gamma notes")], search("alpha OR beta"))
c("minus-negates-a-term", "A minus excludes documents with the term.",
  [msg("m-alpha", "Project alpha"), msg("m-beta", "Project beta")], search("project -beta"))
c("not-group", "NOT before a group excludes either term.",
  [msg("m-alpha", "Project alpha"), msg("m-beta", "Project beta"), msg("m-plain", "Project plain")],
  search("project NOT (alpha OR beta)"))
c("phrase-needs-adjacent-words", "A quoted phrase matches only adjacent words, in order.",
  [msg("m-phrase", "Project Alpha"), msg("m-separated", "Project Beta Alpha"), msg("m-reversed", "Alpha Project")],
  search('"project alpha"'))
c("phrase-is-not-a-prefix", "A quoted word is matched whole, not as a prefix.",
  [msg("m-project", "Project"), msg("m-proj", "Proj meeting")], search('"proj"'))
c("matching-ignores-case", "Terms match whatever case the mail uses.",
  [msg("m-upper", "QUARTERLY REPORT"), msg("m-lower", "quarterly report")], search("Quarterly"))
c("matching-ignores-diacritics", "The tokenizer removes diacritics on both sides.",
  [msg("m-cafe", "Café meeting"), msg("m-plain", "Cafe meeting"), msg("m-other", "Office")], search("cafe"))
c("decomposed-query-matches-composed-mail", "A decomposed query term matches composed text in the mail.",
  [msg("m-cafe", "Café meeting"), msg("m-other", "Office")], search("café"))
c("non-ascii-term", "Non-ASCII words are ordinary terms.",
  [msg("m-de", "Grüße aus Berlin"), msg("m-en", "Greetings")], search("grüße"))
c("hyphenated-word-matches-its-parts", "A hyphenated term is a phrase of its parts.",
  [msg("m-coop", "Co-op meeting"), msg("m-co", "Co meeting"), msg("m-op", "Op meeting")], search("co-op"))
c("injection-like-phrase-is-text", "SQL-looking text inside a phrase is searched as text.",
  [msg("m-match", "OR 1=1 --"), msg("m-other", "Unrelated")], search('subject:" OR 1=1 --"'))
c("labels-are-searchable", "A bare term matches a message's labels.",
  [msg("m-label", "Order", labels=["Receipts"]), msg("m-other", "Order")], search("receipts"))
c("identifiers-are-searchable", "A bare term matches the message's identifiers (Message-ID and the like).",
  [msg("m-id", "Hello", identifiers=["<abc123@mail.example.com>"]), msg("m-other", "Hello")], search("abc123"))
c("mailbox-names-are-searchable", "A bare term matches the names of the mailboxes holding the message.",
  [msg("m-archived", "Hello", boxes=("Archive",)), msg("m-inbox", "Hello")], search("archive"))
c("filenames-are-searchable", "A bare term matches attachment filenames.",
  [msg("m-file", "Figures", attachments=["forecast.xlsx"]), msg("m-other", "Figures")], search("forecast"))
c("html-only-body-is-searchable", "A message with only an HTML body is searched by its rendered text, not its markup.",
  [msg("m-html", "Weekly digest", "", preview="", html="<div><p>Your <b>invoice</b> for October is ready.</p></div>"),
   msg("m-other", "Weekly digest", "Nothing")],
  search("invoice"), search("div"))
c("plain-body-wins-over-html", "When the plain body is there, the HTML isn't searched.",
  [msg("m-both", "Both parts", "Plain words only", html="<p>Rendered htmlonlyterm</p>")],
  search("plain"), search("htmlonlyterm"))
c("deleted-mail-never-matches", "A message marked deleted is never a hit.",
  [msg("m-live", "Project"), msg("m-deleted", "Project", deleted=True)], search("project"))

# Fields
FIELDS_MAIL = [
    msg("m-fields", "Quarterly forecast", "The project alpha forecast is ready", sender="alex@example.com",
        name="Alex Rivera", preview="Review the attached figures", to=["bob@example.com"], cc=["finance@example.com"],
        bcc=["legal@example.com"], attachments=[{"filename": "forecast.pdf", "mimeType": "application/pdf"}],
        seen=False, labels=["Delegated"], boxes=(("INBOX", "\\Flagged"),), sent=at(15)),
    msg("m-other", "Other", "Something else", account="a2", sender="sam@example.com", name="Sam", to=["dana@example.com"],
        sent=at(3)),
]
c("text-fields", "Each text field matches its own column: from (address and name), to, cc, bcc, participants (any of "
  "them), subject, filename and its alias attachment, mailbox.", FIELDS_MAIL,
  *[search(q) for q in ["from:alex", "from:rivera", "to:bob", "cc:finance", "bcc:legal", "participants:legal",
                        "participants:bob", "subject:quarter", "filename:fore", "attachment:forecast", "mailbox:inbox",
                        "subject:project"]])
c("structured-fields", "has:, is: and in: read the projection's flags: is:flagged a \\Flagged membership, is:delegated "
  "the Delegated label.", FIELDS_MAIL,
  *[search(q) for q in ["has:attachment", "has:document", "with:attachments", "is:unread", "is:read", "is:flagged",
                        "is:delegated", "in:inbox", "in:sent"]])
c("fields-in-an-account-scope", "A field query keeps to the scoped account.", FIELDS_MAIL,
  search("is:read", accounts=["a2"]), search("from:alex", accounts=["a2"]))
c("subject-field-skips-body", "subject: doesn't look at the body.",
  [msg("m-subject", "Forecast"), msg("m-body", "Notes", "forecast inside")], search("subject:forecast"))
c("from-field-skips-recipients", "from: doesn't match a recipient.",
  [msg("m-from", "Hi", sender="alex@example.com"), msg("m-to", "Hi", sender="sam@example.com", name="Sam", to=["alex@example.com"])],
  search("from:alex"))
c("field-with-phrase", "A field takes a quoted phrase.",
  [msg("m-full", "Hi", name="Alex Rivera"), msg("m-part", "Hi", sender="sam@example.com", name="Rivera Alex")],
  search('from:"alex rivera"'))
c("field-with-group", "A field applies to every term in its group.",
  [msg("m-alpha", "Alpha"), msg("m-beta", "Beta"), msg("m-body", "Gamma", "alpha beta")], search("subject:(alpha OR beta)"))
c("negated-field", "A minus before a field excludes its matches.",
  [msg("m-alex", "Plan", sender="alex@example.com"), msg("m-sam", "Plan", sender="sam@example.com", name="Sam")],
  search("plan -from:alex"))
c("flagged-label-counts-as-flagged", "A Flagged label makes a message flagged, without a \\Flagged membership.",
  [msg("m-label", "Hi", labels=["Flagged"]), msg("m-plain", "Hi")], search("is:flagged"))
c("document-needs-a-document-type", "has:document reads the MIME type before the filename extension.",
  [msg("m-pdf", "A", attachments=[{"filename": "report", "mimeType": "application/pdf"}]),
   msg("m-png-named-pdf", "B", attachments=[{"filename": "misleading.pdf", "mimeType": "image/png"}]),
   msg("m-docx", "C", attachments=["notes.docx"]),
   msg("m-image", "D", attachments=["photo.jpg"])],
  search("has:document"), search("has:attachment"))
c("in-sent", "in:sent needs a Sent membership.",
  [msg("m-sent", "Report", boxes=("Sent",), sender="me@example.com", name="Me", to=["bob@example.com"]),
   msg("m-inbox", "Report")], search("in:sent"))
c("sent-by-name-without-special-use", "A mailbox named Sent Items is Sent without a special-use flag.",
  [msg("m-sent", "Report", boxes=("Sent Items",)), msg("m-inbox", "Report")],
  search("in:sent"),
  mailboxes=A1_BOXES + [mailbox("mb-sent-items", "a1", "Sent Items")])
c("trash-by-name-without-special-use", "A mailbox named Deleted Items is Trash by name.",
  [msg("m-deleted-items", "Report", boxes=("Deleted Items",)), msg("m-inbox", "Report")],
  search("report"), search("in:trash"),
  mailboxes=[m for m in A1_BOXES if m["id"] != "mb-trash"] + [mailbox("mb-deleted-items", "a1", "Deleted Items")])
c("boolean-structure-with-trash", "Fields, OR and NOT combine; NOT in:trash doesn't bring Trash back.",
  [msg("m-project", "Project", seen=False), msg("m-flagged", "Other", labels=["Flagged"]), msg("m-read", "Project"),
   msg("m-trash", "Other", labels=["Flagged"], boxes=("Trash",))],
  search("(subject:project OR is:flagged) NOT in:trash"), search("is:unread NOT subject:other"))

# Dates
DATED = [
    msg("m-oct", "Report", sent="2026-10-31T22:30:00Z"),     # 31 Oct UTC, 1 Nov in Berlin
    msg("m-nov1", "Report", sent="2026-11-01T12:00:00Z"),
    msg("m-nov6", "Report", sent="2026-11-06T23:30:00Z"),    # 7 Nov in Berlin
    msg("m-nov7", "Report", sent="2026-11-07T09:00:00Z"),
    msg("m-undated", "Report", sent=None),
]
c("after-starts-the-next-local-day", "after: starts at the local midnight that ends the given day, in the given zone.", DATED, search("after:2026-11-01"))
c("before-is-exclusive-local-day", "before: ends at the given day's local midnight.", DATED, search("before:2026-11-01"))
c("on-is-one-local-day", "on: is one local calendar day.", DATED, search("on:2026-11-07"))
c("since-relative-days", "since:7d counts back from now.", DATED, search("since:7d"))
c("today", "on:today is the local day of now.", DATED, search("on:today"))
c("date-in-utc", "The same query in UTC draws the day boundaries elsewhere.", DATED, search("on:2026-11-01"), tz="UTC")
c("date-range-and-text", "A date range combines with text.",
  DATED + [msg("m-other", "Other", sent="2026-11-03T09:00:00Z")], search("report after:2026-10-31 before:2026-11-07"))
c("undated-mail-and-date-filters", "Mail with no sent time sorts last and dates from 1970, so before: matches it.", DATED,
  search("report"), search("before:2026-12-01"))

# Scopes, Trash and the selected account
SCOPED = [
    msg("m-a1", "Project", boxes=("INBOX",)),
    msg("m-a1-archive", "Project", boxes=("Archive",), sent=at(2)),
    msg("m-a2", "Project", account="a2", sent=at(3)),
    msg("m-trash", "Project", boxes=("Trash",), sent=at(4)),
    msg("m-trash-other", "Unrelated", boxes=("Trash",), sent=at(5)),
]
c("all-accounts-leave-out-trash", "With no scope every account is searched and Trash is left out.", SCOPED, search("project"))
c("account-scope", "An account scope keeps to its accounts.", SCOPED, search("project", accounts=["a1"]))
c("mailbox-scope", "A mailbox scope keeps to messages in those mailboxes.", SCOPED, search("project", mailboxes=["mb-archive", "mb2-inbox"]))
c("account-and-mailbox-scope", "Account and mailbox scopes both apply.", SCOPED, search("project", accounts=["a2"], mailboxes=["mb-archive"]))
c("in-trash-searches-trash", "in:trash searches Trash only.", SCOPED, search("project in:trash"))
c("or-in-trash-brings-trash-in", "Trash is searched when the query can match it.", SCOPED, search("project OR in:trash"))
c("trash-mailbox-scope-still-needs-in-trash", "Scoping to the Trash mailbox alone doesn't search Trash.", SCOPED,
  search("project", mailboxes=["mb-trash"]), search("in:trash", mailboxes=["mb-trash"]))
c("whitespace-query-with-scope-matches-all", "A blank query with a scope matches every non-Trash message in it.", SCOPED,
  search(" \n ", accounts=["a1"]))
c("empty-query-without-scope-is-refused", "A blank query needs an account or mailbox scope.", SCOPED, search("   "))
c("message-in-trash-and-inbox", "A message with a Trash membership is in Trash even when another copy is in Inbox.",
  [msg("m-both", "Project", boxes=("INBOX", "Trash")), msg("m-inbox", "Project", sent=at(2))],
  search("project"), search("project in:trash"))
c("too-many-accounts", "More than 64 scoped accounts is too large.", SCOPED,
  search("project", accounts=[f"acct-{i:02d}" for i in range(65)]))
c("too-many-mailboxes", "More than 256 scoped mailboxes is too large.", SCOPED,
  search("project", mailboxes=[f"box-{i:03d}" for i in range(257)]))
c("scope-identifier-too-long", "A scope identifier over 256 UTF-8 bytes is refused.", SCOPED,
  search("project", accounts=["a" * 257]))
c("maximum-scope-pages", "A scope at both limits still searches and pages.",
  [msg("m-newer", "Project", sent=at(2)), msg("m-older", "Project", sent=at(1))],
  search("project", limit=1, accounts=["a1"] + [f"account-{i:02d}" for i in range(1, 64)],
         mailboxes=["mb-inbox"] + [f"mailbox-{i:03d}" for i in range(1, 256)]),
  page("project", limit=1, accounts=["a1"] + [f"account-{i:02d}" for i in range(1, 64)],
       mailboxes=["mb-inbox"] + [f"mailbox-{i:03d}" for i in range(1, 256)]))
SELECTED = [
    msg("m-a1-1", "Shared project", thread="shared-thread", sent=at(3)),
    msg("m-a1-2", "Shared project", thread="shared-thread", sent=at(2)),
    msg("m-a2", "Shared project", thread="shared-thread", account="a2", sender="alice@node.example", name="Alice Node", sent=at(4)),
]
c("selected-account-searches-only-it", "A service bound to one account searches only that account.", SELECTED,
  search("shared"), search("shared", mode="conversations"), search("", mailboxes=[]), selected="a1")
c("selected-account-refuses-another-account-scope", "A bound service refuses a scope naming another account.", SELECTED,
  search("shared", accounts=["a2"]), search("shared", accounts=["a1", "a2"]), search("shared", accounts=["a1"]),
  selected="a1")
c("selected-account-other-mailbox-is-empty", "A bound service finds nothing in another account's mailbox.", SELECTED,
  search("shared", mailboxes=["mb2-inbox"]), selected="a1")
c("selected-account-pages-its-own-mail", "A bound service pages within its account.", SELECTED,
  search("shared", limit=1), page("shared", limit=1), selected="a1")

# Ranking
c("exact-subject-tier-first", "An exact subject match outranks everything; then field weight, recency and id.",
  [msg("m-exact", "Project", sent=at(1)), msg("m-subject", "Project planning", sent=at(2)),
   msg("m-body", "Unrelated", "Project planning project", sent=at(3)), msg("m-newer", "Project note", sent=at(5)),
   msg("m-older-a", "Project note", sent=at(4)), msg("m-older-b", "Project note", sent=at(4))],
  search("project", limit=20))
c("exact-sender-tier", "An exact sender address or name is the second tier.",
  [msg("m-name", "Hello", sender="x@example.com", name="Alex", sent=at(1)),
   msg("m-email", "Hello", sender="alex", name="Someone", sent=at(2)),
   msg("m-prefix", "Hello", sender="alexandra@example.com", name="Alexandra", sent=at(5)),
   msg("m-subject", "Alex", sender="sam@example.com", name="Sam", sent=at(1))],
  search("alex"))
c("exact-filename-tier", "An exact filename is the lowest exact tier.",
  [msg("m-file", "Hi", attachments=["budget"], sent=at(1)), msg("m-body", "Hi", "budget budget budget", sent=at(5)),
   msg("m-sender", "Hi", sender="budget", name="Budget", sent=at(1))],
  search("budget"))
c("field-exact-tiers", "A fielded term has its field's exact tier.",
  [msg("m-to-exact", "Hi", to=["bob@example.com"], sent=at(1)),
   msg("m-to-more", "Hi", to=["bob@example.com", "carol@example.com"], sent=at(5))],
  search("to:bob@example.com"))
c("subject-outweighs-body", "A subject match outweighs a body match of the same recency.",
  [msg("m-body", "Notes", "forecast", sent=at(3)), msg("m-subject", "Forecast notes", sent=at(3))], search("forecast"))
c("recency-breaks-lexical-ties", "Equal scores order newest first.",
  [msg("m-old", "Report draft", sent=at(1)), msg("m-new", "Report draft", sent=at(6)), msg("m-mid", "Report draft", sent=at(3))],
  search("report"))
c("message-id-breaks-full-ties", "A complete tie orders by message ID.",
  [msg("m-c", "Project note", sent=at(2)), msg("m-a", "Project note", sent=at(2)), msg("m-b", "Project note", sent=at(2))],
  search("project"))
c("structured-only-orders-by-date", "With no text the order is newest first, then message ID.",
  [msg("m-1", "One", seen=False, sent=at(1)), msg("m-3", "Three", seen=False, sent=at(3)),
   msg("m-2b", "Two", seen=False, sent=at(2)), msg("m-2a", "Two", seen=False, sent=at(2))],
  search("is:unread"))
c("term-frequency-matters", "More occurrences in the same column rank higher.",
  [msg("m-once", "Notes", "alpha one two three", sent=at(2)), msg("m-thrice", "Notes", "alpha alpha alpha", sent=at(1))],
  search("alpha"))

# Snippets and highlights
c("body-match-highlighted", "A body match is the context line, its terms marked by UTF-16 range.",
  [msg("m-1", "Notes", "The roadmap slipped a week.")], search("roadmap"))
c("subject-match-marks-subject", "A subject match marks the subject; the context comes from the body's own match.",
  [msg("m-both", "Q4 roadmap review", "Thanks all. Attached is the updated roadmap with the dates we discussed.")],
  search("roadmap"))
c("subject-only-match-takes-body-opening", "When only the subject matched, the context is the body's opening words.",
  [msg("m-subject", "Roadmap", "See you Thursday at the office.")], search("roadmap"))
c("prefix-match-highlight", "A prefix match marks the whole word.",
  [msg("m-1", "Notes", "We finalised the projections today.")], search("project"))
c("diacritic-match-highlight", "A diacritic-folded match marks the original text.",
  [msg("m-1", "Notes", "Meet at the café at noon.")], search("cafe"))
c("several-highlights", "Every matched term is marked.",
  [msg("m-1", "Notes", "alpha then beta then alpha again")], search("alpha beta"))
c("long-body-window", "A match deep in a long body gives a bounded window with ellipses.",
  [msg("m-long", "Status", " ".join(f"word{i}" for i in range(200)) + " project finish " + " ".join(f"tail{i}" for i in range(50)))],
  search("project"))
c("emoji-utf16-ranges", "Highlights count UTF-16 units past emoji and accents.",
  [msg("m-unicode", "Status", "longword " * 100 + "\U0001F600 café project finish")], search("project"))
c("snippet-bounded-to-320-utf16", "A context line never passes 320 UTF-16 units.",
  [msg("m-wide", "Wide", "project " + "\U0001F600" * 400)], search("project"))
c("structured-snippet-is-preview", "Without text the context line is the preview, unmarked.",
  [msg("m-1", "Hi", "Body text that differs", preview="Preview text", seen=False)], search("is:unread"))
c("structured-snippet-preview-bounded", "The preview context line is bounded to 320 UTF-16 units too.",
  [msg("m-1", "Hi", "x", preview="p" * 400, seen=False)], search("is:unread"))
c("separator-characters-drop-highlights", "A subject holding record or unit separators gets no subject snippet; the body context keeps its marks.",
  [msg("m-markers", "Project \u001eunsafe\u001f", "Project")], search("project"))
LEGACY_START = "\u001eplainpost-search-start["
LEGACY_END = "]plainpost-search-end\u001f"
NONCE = "review-nonce"
ACTIVE_START = f"\u001eplainpost-search-{NONCE}-start["
ACTIVE_END = f"]plainpost-search-{NONCE}-end\u001f"
c("forged-markers-never-highlight", "Literal markers in the mail, old or this request's, never make highlights.",
  [msg("m-complete", f"Project {LEGACY_START}forged complete{LEGACY_END}", "body"),
   msg("m-bare", "Project \u001ebare separators\u001f", "body"),
   msg("m-active-balanced", f"Project {ACTIVE_START}forged active{ACTIVE_END}", "body"),
   msg("m-start-only", f"Project {ACTIVE_START}start only", "body"),
   msg("m-end-only", f"Project end only{ACTIVE_END}", "body"),
   msg("m-nested", f"Project {ACTIVE_START}outer {ACTIVE_START}nested{ACTIVE_END}{ACTIVE_END}", "body"),
   msg("m-duplicate", f"Project {ACTIVE_START}duplicate {ACTIVE_START}", "body"),
   msg("m-normal", "Project normal", "project body")],
  search("project", limit=10), nonce=NONCE)
c("active-marker-in-body", "This request's marker in the body suppresses that row's highlights only.",
  [msg("m-forged", "Notes", f"project {ACTIVE_START}fake{ACTIVE_END} text", sent=at(2)),
   msg("m-normal", "Notes", "project plain text", sent=at(1))],
  search("project"), nonce=NONCE)
c("conversation-subject-snippet", "A conversation hit carries the best message's marked subject and body context.",
  [msg("m-both", "Q4 roadmap review", "Attached is the updated roadmap.", thread="t-1")],
  search("roadmap", mode="conversations"))

# Conversations
CONVERSATION = [
    msg("alpha-exact", "Project", thread="thread-alpha", sender="alex@example.com", name="Alex", to=["team@example.com"], sent=at(1)),
    msg("alpha-body", "Re: plan", "Project details", thread="thread-alpha", sender="team@example.com", name=None,
        to=["alex@example.com"], sent=at(2), attachments=["spec.pdf"]),
    msg("alpha-latest", "Unrelated update", thread="thread-alpha", sender="owner@example.com", name=None,
        to=["alex@example.com", "team@example.com"], seen=False, sent=at(3), attachments=["photo.jpg"]),
    msg("beta", "Project beta", thread="thread-beta", sent=at(2, 12)),
    msg("loser", "Project loser", thread="thread-loser", sent="2026-10-20T09:00:00Z"),
]
c("conversation-best-match-and-aggregates", "Conversation mode picks each thread's best match and aggregates the whole thread.",
  CONVERSATION, search("project", mode="conversations", limit=2))
c("conversation-all-threads", "Every matching thread is a hit, ranked by its best message.",
  CONVERSATION, search("project", mode="conversations"))
c("conversation-best-match-sender", "The hit names the best-matching message's sender; participants are sorted.",
  [msg("parcel-notice", "Parcel update", thread="thread-parcel", sender="notifications@post.example.test",
       name="Post CH Ltd", to=["aaron@example.com"], sent=at(1)),
   msg("parcel-reply", "Re: something else", thread="thread-parcel", sender="aaron@example.com", name="Aaron",
       to=["notifications@post.example.test"], sent=at(2)),
   msg("nameless", "Parcel receipt", thread="thread-nameless", sender="zed@example.com", name=None,
       to=["aaron@example.com"], sent="2026-10-31T09:00:00Z")],
  search("parcel", mode="conversations", limit=10))
c("conversation-identity-by-account-and-threadless", "The same thread ID in two accounts is two conversations; a threadless message is its own.",
  [msg("shared-a1", "Project", thread="shared"), msg("shared-a2", "Project", thread="shared", account="a2"),
   msg("threadless-one", "Project", thread=""), msg("threadless-two", "Project", thread="")],
  search("project", mode="conversations", limit=10))
c("conversation-received-count-skips-sent", "receivedMessageCount leaves out Sent copies; totals count every live message.",
  [msg("in-1", "Budget", thread="t-budget", sent=at(1)),
   msg("out-1", "Re: Budget", thread="t-budget", sender="me@example.com", name="Me", to=["alex@example.com"],
       boxes=("Sent",), sent=at(2)),
   msg("in-2", "Re: Budget", thread="t-budget", seen=False, sent=at(3)),
   msg("gone", "Re: Budget", thread="t-budget", deleted=True, sent=at(4))],
  search("budget", mode="conversations"))
c("conversation-counts-trash-members", "A thread's Trash copies still count toward its aggregates.",
  [msg("t-live", "Invoice", thread="t-inv", sent=at(1)), msg("t-trash", "Re: Invoice", thread="t-inv", boxes=("Trash",), seen=False, sent=at(2))],
  search("invoice", mode="conversations"))
c("conversation-ranks-by-tier-then-activity", "Conversations rank by their best message, then activity, then identity.",
  [msg("a-1", "Note", "project", thread="t-a", sent=at(1)), msg("a-2", "Other", thread="t-a", sent=at(6)),
   msg("b-1", "Note", "project", thread="t-b", sent=at(4)),
   msg("c-1", "Note", "project", thread="t-c", sent=at(1))],
  search("project", mode="conversations"))
c("conversation-structured-only", "A structured-only conversation search ranks by the best matching message's date, not the thread's activity.",
  [msg("x-1", "One", thread="t-x", seen=False, sent=at(1)), msg("x-2", "Two", thread="t-x", sent=at(5)),
   msg("y-1", "Three", thread="t-y", seen=False, sent=at(3))],
  search("is:unread", mode="conversations"))
c("conversation-matching-count", "matchingMessageCount counts the thread's messages that match.",
  [msg("m-1", "Plan", "launch", thread="t-1", sent=at(1)), msg("m-2", "Plan", "launch again", thread="t-1", sent=at(2)),
   msg("m-3", "Plan", "nothing", thread="t-1", sent=at(3))],
  search("launch", mode="conversations"))
c("conversation-scope-limits-matches", "A mailbox scope limits which messages match, not the thread's aggregates.",
  [msg("s-1", "Plan", thread="t-s", boxes=("Archive",), sent=at(1)), msg("s-2", "Plan", thread="t-s", sent=at(2))],
  search("plan", mode="conversations", mailboxes=["mb-archive"]))
c("conversation-thread-id-with-delimiters", "Stable IDs hex-encode account and thread, so delimiters can't collide.",
  [msg("d-1", "Project", thread="a|b", account="a1"), msg("d-2", "Project", thread="b", account="a1|a"),],
  search("project", mode="conversations"),
  accounts=[A1, account("a1|a", "pipe@example.com")])
c("conversation-latest-activity-undated", "A thread with no dated message has no latest activity.",
  [msg("u-1", "Undated", thread="t-u", sent=None)], search("undated", mode="conversations"))

# Paging
FIVE = [msg(f"m-{i}", f"Project {i}", sent=at(1 + i)) for i in range(5)]
c("message-pages", "Pages don't overlap; the last has no next cursor.", FIVE,
  search("project", limit=2), page("project", limit=2), page("project", limit=2))
c("tie-pages-by-message-id", "A complete tie pages by message ID.",
  [msg(i, "Project note", sent=at(2)) for i in ("m-a", "m-b", "m-c")],
  search("project", limit=1), page("project", limit=1), page("project", limit=1))
c("conversation-pages", "Conversation pages don't overlap.",
  [msg(f"c-{i}", "Project", thread=f"t-{i}", sent=at(1 + i)) for i in range(3)] + [msg("c-0b", "Re: Project", thread="t-0", sent=at(6))],
  search("project", mode="conversations", limit=2), page("project", mode="conversations", limit=2))
c("conversation-tie-pages-by-identity", "Conversations with equal rank and activity page by their identity.",
  [msg(f"z-{i}", "Project", thread=f"t-{i}", sent=at(2)) for i in ("b", "a", "c")],
  search("project", mode="conversations", limit=1), page("project", mode="conversations", limit=1),
  page("project", mode="conversations", limit=1))
c("structured-pages", "Structured-only queries page too.",
  [msg(f"u-{i}", f"Item {i}", seen=False, sent=at(1 + i)) for i in range(3)],
  search("is:unread", limit=2), page("is:unread", limit=2))
c("limit-clamps-to-one", "A limit under 1 is 1.", FIVE, search("project", limit=0))
c("normalised-query-keeps-cursor", "A cursor follows the parsed query, so an equivalent spelling continues it.",
  [msg("m-1", "Files", attachments=["report-one.pdf"], sent=at(2)), msg("m-2", "Files", attachments=["report-two.pdf"], sent=at(1))],
  search("attachment:report", limit=1), page("  filename : report  ", limit=1))
c("changed-query-is-stale", "A cursor from another query is stale.", FIVE, search("project", limit=1), page("other", limit=1))
c("changed-limit-is-stale", "A cursor from another page size is stale.", FIVE, search("project", limit=1), page("project", limit=2))
c("changed-mode-is-stale", "A cursor from the other mode is stale.", FIVE, search("project", limit=1), page("project", mode="conversations", limit=1))
c("changed-scope-is-stale", "A cursor from another scope is stale.", FIVE, search("project", limit=1), page("project", limit=1, accounts=["a1"]))
c("new-mail-makes-cursor-stale", "Mail written to a searched account after page 1 makes its cursor stale.", FIVE,
  search("project", limit=1), commit(msg("m-new", "Unrelated", sent=at(9))), page("project", limit=1))
c("other-account-mail-keeps-mailbox-cursor", "Mail written to an account outside a mailbox scope keeps the cursor.",
  [msg("m-a1-1", "Project", sent=at(2)), msg("m-a1-2", "Project", sent=at(1)), msg("m-a2-1", "Project", account="a2")],
  search("project", limit=1, mailboxes=["mb-inbox"]),
  commit(msg("m-a2-2", "Project", account="a2", sent=at(5))),
  page("project", limit=1, mailboxes=["mb-inbox"]))
c("expired-cursor-is-invalid", "A cursor older than 24 hours is invalid.",
  [msg("m-newer", "Project", sent=at(2)), msg("m-older", "Project", sent=at(1))],
  search("project", limit=1), advance(25 * 60 * 60), page("project", limit=1))
c("cursor-at-23-hours-still-works", "A cursor younger than 24 hours still pages.",
  [msg("m-newer", "Project", sent=at(2)), msg("m-older", "Project", sent=at(1))],
  search("project", limit=1), advance(23 * 60 * 60), page("project", limit=1))
c("relative-dates-keep-the-first-page-anchor", "Later pages resolve since:7d against the first page's now.",
  [msg("m-newer", "A", sent="2026-11-01T10:00:00Z"), msg("m-boundary", "B", sent="2026-10-31T10:00:00Z"),
   msg("m-outside", "C", sent="2026-10-31T09:59:59Z")],
  search("since:7d", limit=1), advance(24 * 60 * 60), page("since:7d", limit=1))
c("garbage-cursor-is-invalid", "A cursor that isn't one is invalid.", FIVE,
  search("project", limit=1, cursor={"text": "not-a-cursor"}))
c("oversized-cursor-is-invalid", "An oversized cursor is invalid.", FIVE,
  search("project", limit=1, cursor={"text": "A" * 4097}))
c("index-not-ready-before-cursor", "A rebuilding index refuses page 2 before reading the cursor.", FIVE,
  search("project", limit=1), set_state("a1", "rebuilding"), page("project", limit=1))

# Index state and errors
c("index-state-empty-store", "A store with no documents is ready.", [], INDEX_STATE)
c("index-state-ready", "Every account ready is ready.", [msg("m-1", "Project"), msg("m-2", "Project", account="a2")], INDEX_STATE)
STATE_MAIL = [msg("m-1", "Project"), msg("m-2", "Project", account="a2")]
c("index-state-preparing", "One account preparing makes the index preparing.", STATE_MAIL,
  set_state("a2", "preparing"), INDEX_STATE, search("project"))
c("index-state-rebuilding-outranks-preparing", "Rebuilding outranks preparing.", STATE_MAIL,
  set_state("a1", "preparing"), set_state("a2", "rebuilding"), INDEX_STATE, search("project"))
c("index-state-unavailable-outranks-all", "Unavailable outranks every other state; a search fails on the first not-ready account in ID order.", STATE_MAIL,
  set_state("a1", "rebuilding"), set_state("a2", "unavailable"), INDEX_STATE, search("project"))
c("not-ready-account-outside-scope", "An account outside the scope doesn't block the search.", STATE_MAIL,
  set_state("a2", "rebuilding"), search("project", accounts=["a1"]), search("project", mailboxes=["mb2-inbox"]))
c("selected-account-index-state", "A bound service reports its own account's state only.", STATE_MAIL,
  set_state("a2", "unavailable"), INDEX_STATE, search("project"), selected="a1")
c("selected-account-without-state-row", "A bound service whose account has no index row is unavailable.", STATE_MAIL,
  INDEX_STATE, selected="a3")
c("parse-error-unsupported-field", "An unknown field is UNSUPPORTED_FIELD with its range.", FIVE, search("color:red"))
c("parse-error-unsupported-value", "An unknown is: value is UNSUPPORTED_VALUE.", FIVE, search("is:spam"))
c("parse-error-invalid-query", "A broken query is INVALID_QUERY with its reason and range.", FIVE, search("project AND"))

# Suggestions
PEOPLE = [msg(f"person-{i}", "Mail", sender=f"alex{i}@example.com", name=f"Alex {i}", sent=at(1, i)) for i in range(12)]
c("suggestions-sections-and-global-bound", "Recent, people, fields, filters, in that order, 30 items at most.", PEOPLE,
  suggest("a", (0, 1), recent=[f"recent {i}" for i in range(10)]))
c("suggestions-empty-query", "An empty query suggests recent searches, people, every field and every filter.",
  [msg("m-1", "Hi", sender="alice@example.com", name="Alice")], suggest("", recent=["budget", "Budget", "  ", "invoice"]))
c("suggestions-people-scoped-to-account", "People come from the scope's accounts, by sender only, never bodies or Trash.",
  [msg("alice", "Hi", sender="alice@example.com", name="Alice", sent=at(3)),
   msg("adam", "Hi", sender="adam@example.com", name="Adam", sent=at(2)),
   msg("mallory", "Hi", account="a2", sender="mallory@example.com", name="Mallory"),
   msg("body-only", "Hi", "alice", sender="nobody@example.com", name="Nobody"),
   msg("trashed", "Hi", sender="anna@example.com", name="Anna", boxes=("Trash",))],
  suggest("a", (0, 1), accounts=["a1"]))
c("suggestions-people-grouped-by-address", "One person per address (case-folded), newest activity first, any display name.",
  [msg("p-1", "Hi", sender="Alice@Example.com", name="Alice", sent=at(1)),
   msg("p-2", "Hi", sender="alice@example.com", name="Alice Smith", sent=at(4)),
   msg("p-3", "Hi", sender="albert@example.com", name=None, sent=at(2))],
  suggest("al", (0, 2)))
c("suggestions-no-people-for-subject-field", "Inside a non-person field there are no people.",
  [msg("emile", "Hi", sender="emile@example.com", name="émile")], suggest("subject:a", (8, 1)))
c("suggestions-no-people-inside-quoted-subject", "A quoted non-person field value has no people.",
  [msg("alice", "Hi", sender="alice@example.com", name="Alice")], suggest('subject:"al"', (9, 2)), suggest('filename:"al', (10, 2)))
c("suggestions-people-inside-quoted-from", "A quoted person field value keeps people.",
  [msg("alice", "Hi", sender="alice@example.com", name="Alice")], suggest('from:"al"', (6, 2)), suggest('from:"al', (6, 2)))
c("suggestions-person-insertion-range", "A person replaces the active UTF-16 range, inserted bare inside a field.",
  [msg("alice", "Hi", sender="alice@example.com", name="Alice")], suggest("from:ali", (5, 3)))
c("suggestions-person-outside-a-field", "Outside a field a person is inserted as participants:.",
  [msg("alice", "Hi", sender="alice@example.com", name="Alice Liddell")], suggest("ali", (0, 3)))
c("suggestions-grouped-field-stays-local", "Inside a field group the people stay field-local.",
  [msg("alice", "Hi", sender="alice@example.com", name="Alice")], suggest("from:(al OR bob)", (8, 0)), suggest("from:   ", (8, 0)))
c("suggestions-unicode-without-range", "Without an active range the replacement covers the whole query in UTF-16 units.",
  [], suggest("\U0001F600", recent=["emoji recent"]))
c("suggestions-range-inside-surrogate-pair", "A range inside an emoji widens to the whole emoji.",
  [msg("alice", "Hi", sender="alice@example.com", name="\U0001F600 Alice")], suggest("from:\U0001F600", (6, 0)))
c("suggestions-range-inside-decomposed-grapheme", "A range inside a decomposed character widens to the grapheme.",
  [msg("emile", "Hi", sender="emile@example.com", name="émile")], suggest("from:é", (5, 1)))
c("suggestions-field-names", "A partial field name suggests matching fields and filters.", [], suggest("sub", (0, 3)))
c("suggestions-filter-values", "Inside is: the filter values are suggested.", [], suggest("is:un", (3, 2)))
c("suggestions-mailboxes", "Inside mailbox: up to 8 mailboxes by name.", [],
  suggest("mailbox:Pro", (8, 3)),
  mailboxes=A1_BOXES + [mailbox(f"mb-project-{i}", "a1", f"Project {i}") for i in range(10)])
c("suggestions-mailbox-names-quoted", "A mailbox name with spaces is inserted quoted; scope limits mailboxes.",
  [msg("m-a2", "Hi", account="a2")], suggest("mailbox:", (8, 0), accounts=["a2"]),
  mailboxes=A1_BOXES + A2_BOXES + [mailbox("mb2-old", "a2", "Old Stuff")])
c("suggestions-selected-account-drops-recent", "A bound service suggests no recent searches and only its own people and mailboxes.",
  SELECTED, suggest("", recent=["private search"]), suggest("mailbox:", (8, 0)), suggest("", accounts=["a2"]), selected="a1")
c("suggestions-oversized-scope", "Suggestions refuse an oversized scope.", [], suggest("a", accounts=[f"x{i}" for i in range(65)]))


# --- knowledge-v1: Ask Mail's lexical retrieval --------------------------------------------------------------------

knowledge_cases = []


def kfilter(unread=False, mailbox="any", sender=None, after=None, before=None, categories=()):
    return {"unreadOnly": unread, "mailbox": mailbox, "senderContains": sender, "sentAfter": after,
            "sentBefore": before, "categories": list(categories)}


def ranked(text, scope="all_mail", key=None, account=None, filter=None, limit=24):
    return {"ranked": {"text": text, "scope": scope, "activeConversationKey": key, "accountID": account,
                       "filter": filter or kfilter(), "limit": limit}}


def phrase(query, limit=100):
    return {"searchMessages": {"query": query, "limit": limit}}


def k(id, doc, messages, request, accounts=None):
    if accounts is None:
        accounts = [A1] + ([A2] if any(m["accountID"] == "a2" for m in messages) else [])
    mailboxes = A1_BOXES + (A2_BOXES if any(a["id"] == "a2" for a in accounts) else [])
    knowledge_cases.append({"id": id, "doc": doc, "input": {
        "accounts": accounts, "mailboxes": mailboxes, "messages": messages, "request": request}})


ASK = [
    msg("k-flight", "Flight confirmation", "Your flight to Lisbon departs at 9:40 from gate B12.", sent=at(3),
        category="travel", sender="noreply@airline.example", name="Airline"),
    msg("k-hotel", "Hotel booking", "Your hotel in Lisbon is booked for three nights.", sent=at(4), category="travel",
        sender="stay@hotel.example", name="Hotel"),
    msg("k-invoice", "Invoice 1042", "Please find the invoice for October attached.", sent=at(2), seen=False,
        category="finance", sender="billing@vendor.example", name="Vendor Billing"),
    msg("k-lunch", "Lunch?", "Shall we have lunch on Friday?", sent=at(5), sender="sam@example.com", name="Sam",
        thread="thr-lunch"),
    msg("k-lunch-reply", "Re: Lunch?", "Friday works, see you at noon.", sent=at(6), sender="me@example.com",
        name="Me", boxes=("Sent",), thread="thr-lunch"),
    msg("k-archived", "Old flight", "An old flight receipt from Lisbon.", sent="2026-09-01T09:00:00Z",
        boxes=("Archive",), category="receipt"),
    msg("k-deleted", "Flight cancelled", "This flight was cancelled.", sent=at(1), deleted=True),
]
k("ranked-stop-words-dropped", "Stop words and one-letter tokens are dropped; the rest are ORed prefixes.", ASK,
  ranked("When is my flight to Lisbon?"))
k("ranked-only-stop-words", "A question of stop words only searches nothing.", ASK, ranked("what is the of it?"))
k("ranked-prefix-terms", "Each token is a prefix.", ASK, ranked("invo"))
k("ranked-duplicate-tokens", "Repeated tokens count once (case folded).", ASK, ranked("Lisbon lisbon LISBON"))
k("ranked-twelve-token-cap", "Only the first twelve distinct tokens are searched.", ASK,
  ranked("alpha bravo charlie delta echo foxtrot golf hotel india juliet kilo lima lisbon"))
k("ranked-punctuation-splits", "Anything not a letter or digit splits tokens.", ASK, ranked("gate-B12/lisbon"))
k("ranked-deleted-left-out", "Deleted mail is never a candidate.", ASK, ranked("cancelled flight"))
k("ranked-evidence-snippet", "The evidence is the body's snippet (no marks, ' … ' ellipsis), else the preview.",
  ASK + [msg("k-long", "Notes", " ".join(f"word{i}" for i in range(80)) + " lisbon " + " ".join(f"tail{i}" for i in range(40)), sent=at(7))],
  ranked("lisbon"))
k("ranked-subject-only-match-uses-preview", "A subject-only match has an empty body snippet, so the preview is the evidence.",
  [msg("k-subject", "Lisbon trip", "Packing list attached", preview="Packing list attached")], ranked("lisbon"))
k("ranked-limit", "The limit caps the candidates; ranks count from 1.", ASK, ranked("lisbon flight hotel", limit=2))
k("ranked-unread-only", "unreadOnly keeps unseen mail.", ASK, ranked("invoice lisbon", filter=kfilter(unread=True)))
k("ranked-mailbox-inbox", "mailbox inbox keeps INBOX mail.", ASK, ranked("lisbon lunch", filter=kfilter(mailbox="inbox")))
k("ranked-mailbox-sent", "mailbox sent keeps paths containing sent.", ASK, ranked("lunch friday", filter=kfilter(mailbox="sent")))
k("ranked-mailbox-archive", "mailbox archive keeps archive and all-mail paths.", ASK, ranked("lisbon", filter=kfilter(mailbox="archive")))
k("ranked-sender-contains", "senderContains matches address or display name, case folded.", ASK,
  ranked("lisbon", filter=kfilter(sender="HOTEL")))
k("ranked-sent-window", "sentAfter is inclusive and sentBefore exclusive.", ASK,
  ranked("lisbon", filter=kfilter(after=at(3), before=at(4))))
k("ranked-categories", "categories keep the listed smart categories.", ASK,
  ranked("lisbon invoice", filter=kfilter(categories=["finance", "receipt"])))
k("ranked-account", "accountID keeps one account's mail.",
  ASK + [msg("k-other", "Lisbon too", "Lisbon from the other account", account="a2", sent=at(8))],
  ranked("lisbon", account="a2"))
k("ranked-active-conversation", "The active conversation scope keeps one thread.", ASK,
  ranked("lunch friday", scope="active_conversation", key="thr-lunch"))
k("ranked-threadless-message-key", "A message_ key keeps that threadless message; a threaded one's key is its thread.",
  ASK + [msg("k-solo", "Lisbon notes", "Lisbon packing notes", thread="", sent=at(8))],
  ranked("lisbon", scope="active_conversation", key="message_k-solo"))
k("ranked-legacy-subject-key", "A legacy_subject_ key keeps legacy threads with that normalised subject; ranks keep the gaps of the rows it drops.",
  [msg("k-legacy-1", "Budget", "budget numbers", thread="thr_uid_1", sent=at(1)),
   msg("k-legacy-2", "Re: Budget", "budget reply", thread="thr_uid_2", sent=at(2)),
   msg("k-modern", "Budget", "budget elsewhere", thread="thr-modern", sent=at(3))],
  ranked("budget", scope="active_conversation", key="legacy_subject_budget"))
k("phrase-search", "searchMessages matches the whole text as one phrase, bm25 then message ID.", ASK, phrase("flight to Lisbon"))
k("phrase-search-blank", "A blank query finds nothing.", ASK, phrase("   "))
k("phrase-search-quotes", "Quotes inside the text are escaped.",
  [msg("k-quote", 'He said "hello there"', 'He said "hello there" today')], phrase('said "hello'))
k("phrase-search-limit", "The limit caps the IDs.", ASK, phrase("lisbon", limit=1))
k("phrase-search-includes-deleted", "searchMessages doesn't leave deleted mail out.", ASK, phrase("cancelled"))


# The Inbox chip (after the knowledge cases, so earlier cases keep their UIDs)
INBOX_HOLDS = [
    msg("m-held", "Project", boxes=("INBOX", "Archive")),
    msg("m-junked", "Project", sent=at(2)),
    msg("m-snoozed", "Project", boxes=("INBOX", "Archive"), sent=at(3)),
    msg("m-shown", "Project", sent=at(4)),
]
c("inbox-chip-leaves-out-rule-held-mail", "The Inbox chip finds what the Inbox shows: mail an unreleased Skip Inbox or "
  "Move to Junk rule holds is left out, as in:inbox leaves it out.", INBOX_HOLDS,
  hold("m-held", "skipInbox"), hold("m-junked", "moveToJunk"), search("project", mailboxes=["mb-inbox"]))
c("inbox-chip-leaves-out-snoozed-mail", "The Inbox chip leaves out a message under a live Direct snooze.", INBOX_HOLDS,
  hold("m-snoozed", "directSnooze"), search("project", mailboxes=["mb-inbox"]))
c("other-chip-keeps-held-and-snoozed-mail", "Another mailbox's chip still finds held and snoozed mail; with the Inbox "
  "chip too, only the Inbox membership is narrowed.", INBOX_HOLDS,
  hold("m-held", "skipInbox"), hold("m-snoozed", "directSnooze"),
  search("project", mailboxes=["mb-archive"]), search("project", mailboxes=["mb-inbox", "mb-archive"]))
c("inbox-chip-by-path", "A mailbox whose path is INBOX is the Inbox without a special-use flag.", INBOX_HOLDS,
  hold("m-held", "skipInbox"), search("project", mailboxes=["mb-inbox"]),
  mailboxes=[mailbox("mb-inbox", "a1", "Inbox", "inbox")] + A1_BOXES[1:])


# The rank score (after every earlier case, so their UIDs stay): near-identical mail newest first, a strong match over
# a newer passing mention, plural stems, proximity, and a stable order across pages.
def receipt(id, items, sent, **kw):
    return msg(id, "Your Corner Coffee order", f"Thanks for your order at Corner Coffee Shop. Items: {items}. "
               "Pick it up at the counter.", sender="orders@corner.example", name="Corner Coffee", sent=sent, **kw)


RECEIPTS = [
    receipt("r-oct", "Flat white, almond croissant, cookie and a bottle of water", "2026-10-31T08:00:00Z"),
    receipt("r-sep", "Cappuccino", "2026-09-12T08:00:00Z"),
    receipt("r-aug", "Oat latte and banana bread", "2026-08-02T08:00:00Z"),
    receipt("r-nov", "Flat white and a croissant", at(5, 8)),
    receipt("r-jun", "Cold brew", "2026-06-20T08:00:00Z"),
]
c("rank-near-identical-mail-newest-first", "Mail that differs only in length or a few words ties on relevance, so the "
  "newest comes first, whichever is shortest; conversations alike.", RECEIPTS,
  search("corner coffee order"), search("corner coffee order", mode="conversations"))
c("rank-strong-match-over-newer-mention", "A subject and body match outranks a passing mention a few weeks newer; a "
  "mention far newer than an old match comes first.",
  [msg("m-match", "Lisbon itinerary", "Your Lisbon itinerary: flights, hotel and the Lisbon tram pass.",
       sent="2026-10-10T09:00:00Z"),
   msg("m-mention", "Weekend", "Back from the trip, Lisbon was lovely, photos soon of the whole family and the dog.",
       sent=at(5)),
   msg("m-ancient", "Lisbon itinerary 2023", "Your Lisbon itinerary: flights, hotel and the Lisbon tram pass.",
       sent="2023-05-01T09:00:00Z")],
  search("lisbon"))
c("rank-plural-finds-singular", "An unquoted plural searches its stem: orders finds order and ordered; a quoted "
  "word, a fielded address and a word ending in ss stay as typed.",
  [msg("m-singular", "Your order", "Order 1042 is on its way.", sender="order@shop.example", name="Shop", sent=at(3)),
   msg("m-past", "Shipped", "We ordered the parts.", sent=at(2)),
   msg("m-plural", "Open orders", "Two orders are open.", sender="orders@shop.example", name="Shop", sent=at(1)),
   msg("m-class", "Class", "The class starts at nine.", sent=at(4)),
   msg("m-classes", "Classes", "All classes start at nine.", sent=at(4, 10))],
  search("orders"), search('"orders"'), search("from:orders"), search("class"), search("classes"))
c("rank-proximity-boosts-adjacent-words", "Of two matches of the same age and length, the one with the words side by "
  "side ranks first.",
  [msg("m-apart", "Notes", "The shop sold out, so no coffee for the team today.", sent=at(4)),
   msg("m-adjacent", "Notes", "The coffee shop sold out, so no lunch for the team today.", sent=at(4))],
  search("coffee shop"))
c("rank-pages-alike-as-time-passes", "Recency is taken at the first page's now, so a later page continues the same "
  "order however much time has passed.", RECEIPTS,
  search("corner coffee order", limit=2), advance(20 * 60 * 60), page("corner coffee order", limit=2),
  page("corner coffee order", limit=2))
HOLD_PAGING = [
    msg("m-best", "Invoice", "Invoice attached: the invoice for the invoice run.", sent=at(3)),
    msg("m-b", "Notes", "An invoice is attached somewhere in this rather long note about many other things.", sent=at(2)),
    msg("m-c", "Notes", "An invoice is attached somewhere in this rather long note about many other things.", sent=at(2)),
    msg("m-d", "Notes", "An invoice is attached somewhere in this rather long note about many other things.", sent=at(2)),
]
c("rank-pages-alike-when-the-best-match-leaves", "Relevance is measured against the first page's best match, so a "
  "later page continues the order when that match leaves the results (a rule hold) and skips or repeats nothing.",
  HOLD_PAGING, search("in:inbox invoice", limit=2), hold("m-best", "skipInbox"), page("in:inbox invoice", limit=2),
  search("in:inbox invoice", limit=2))
k("ranked-recency-weekly-receipt", "Ask Mail ranks by relevance and recency at the newest match: the latest receipt "
  "comes first, and a plural finds the singular.", RECEIPTS, ranked("my last corner coffee orders"))


FAMILY = "search-results-v1"
FILES = [
    {
        "file": "search-v1.json",
        "description": "Search results over a stored corpus: SQLiteMailSearchService (messages and conversations, tiers and ranking order, fields, phrases, prefixes, negation and dates, scopes and Trash, the Inbox chip over held and snoozed mail, snippets and highlights in UTF-16 units, subject snippets and marker collisions, conversation aggregates, paging through the cursor and its refusals, suggestions, index states and errors). Each case stores its messages through SQLiteMailStore.commitIncomingMessage and the Swift projection writer, then runs its steps with now, the time zone and (where it matters) the snippet marker nonce fixed. Raw bm25 scores, the index revision and cursor bytes are not pinned, only order and content. Captured from Swift (the service deleted in P5-S2b); read through the core by Tests/PlainpostDBTests/CoreSearchResultsVectorTests.swift, and by Services/PlainpostGo/core/store/sqlite (the core's engine).",
        "cases": search_cases,
    },
    {
        "file": "knowledge-v1.json",
        "description": "Ask Mail's lexical retrieval over a stored corpus: SQLiteMailStore.rankedMailSearch (the natural-language FTS query: stop words, prefixes, the twelve-token cap; filters, account, active conversation; order and evidence snippet, not the raw score) and searchMessages (one phrase, bm25 order). Captured from Swift (the service deleted in P5-S2b); read through the core by Tests/PlainpostDBTests/CoreSearchResultsVectorTests.swift, and by Services/PlainpostGo/core/store/sqlite (KnowledgeSearch).",
        "cases": knowledge_cases,
    },
]
