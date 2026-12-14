"""message-identity-v1 cases: the IDs the apps give a synced message, its thread, its mailbox and its Node mirror copy
(Swift capture, Spec A phase 4, decision 8). The core keeps them, so rows and AI caches keyed by them survive.
"""

FAMILY = "message-identity-v1"

ACC = "acc-1"
UUID_ACC = "4F2C1C9E-6B1D-4C35-9F0A-2B7E9D1A3C55"

ids = []


def m(id, doc, **input):
    ids.append({"id": id, "doc": doc, "input": input})


# Canonical (RFC Message-ID) IDs
m("canonical-plain", "A Message-ID hashes with the account ID.", op="canonical", accountID=ACC, rfcMessageID="<a1@mail.example.com>")
m("canonical-other-account", "The same Message-ID in another account is another message.", op="canonical", accountID="acc-2", rfcMessageID="<a1@mail.example.com>")
m("canonical-uppercase-folds", "Case doesn't matter: uppercase hashes as lowercase.", op="canonical", accountID=ACC, rfcMessageID="<A1@MAIL.Example.COM>")
m("canonical-trims-whitespace", "Surrounding spaces, tabs and line breaks are trimmed.", op="canonical", accountID=ACC, rfcMessageID=" \t<a1@mail.example.com>\r\n")
m("canonical-without-brackets", "Brackets are part of what's hashed: a bare ID is another message.", op="canonical", accountID=ACC, rfcMessageID="a1@mail.example.com")
m("canonical-uuid-account", "The account ID is hashed as it is, case kept.", op="canonical", accountID=UUID_ACC, rfcMessageID="<a1@mail.example.com>")
m("canonical-unicode", "A non-ASCII Message-ID lowercases each scalar (É to é).", op="canonical", accountID=ACC, rfcMessageID="<ÉCOLE.1@exemple.fr>")
m("canonical-dotted-capital-i", "İ lowercases to i plus a combining dot (full mapping).", op="canonical", accountID=ACC, rfcMessageID="<İD-1@example.com>")
m("canonical-nbsp-trimmed", "A no-break space at the ends is whitespace.", op="canonical", accountID=ACC, rfcMessageID=" <a1@mail.example.com> ")
m("canonical-zero-width-space-trimmed", "Foundation's whitespace set holds U+200B, so it is trimmed at the ends.", op="canonical", accountID=ACC, rfcMessageID="​<a1@mail.example.com>​")
m("canonical-inner-space-kept", "Whitespace inside is kept.", op="canonical", accountID=ACC, rfcMessageID="<a 1@mail.example.com>")
m("direct-sent", "A draft sent directly is the canonical ID of <draft ID@plainpost.local>.", op="directSent", accountID=ACC, draftID="draft_7F3A")
m("direct-sent-uuid", "The draft ID lowercases inside the Message-ID.", op="directSent", accountID=ACC, draftID="0E1F2A3B-4C5D-6E7F-8091-A2B3C4D5E6F7")
m("request-sent", "P4-f2: a send request's copy is the canonical ID of <draft ID@plainpost.local>, as a direct send's (the synced Sent copy is the same row).", op="sent", accountID=ACC, requestID="req_123", draftID="draft_7F3A")
m("request-sent-ignores-request-id", "Another request for the same draft names the same copy.", op="sent", accountID=ACC, requestID="5B7E1D2C-0A9F-4E3B-8C6D-1F2A3B4C5D6E", draftID="draft_7F3A")
m("request-sent-uuid", "The draft ID lowercases inside the Message-ID.", op="sent", accountID=ACC, requestID="req_9", draftID="0E1F2A3B-4C5D-6E7F-8091-A2B3C4D5E6F7")

# Local (no Message-ID) IDs: stableID of the account and the path
m("local-inbox", "No Message-ID: account, path, UIDVALIDITY and UID.", op="local", accountID=ACC, mailboxPath="INBOX", uidValidity=7, uid=42)
m("local-nested-path", "Separators and spaces become underscores; letters lowercase.", op="local", accountID=ACC, mailboxPath="Work/Projects 2026", uidValidity=1, uid=1)
m("local-gmail-path", "[Gmail]/Sent Mail.", op="local", accountID=ACC, mailboxPath="[Gmail]/Sent Mail", uidValidity=600000001, uid=99999)
m("local-uuid-account", "The account ID goes through stableID too: hyphens become underscores.", op="local", accountID=UUID_ACC, mailboxPath="INBOX", uidValidity=3, uid=5)
m("local-large-numbers", "UIDVALIDITY and UID up to 2^32-1.", op="local", accountID=ACC, mailboxPath="INBOX", uidValidity=4294967295, uid=4294967295)
m("local-utf7-path", "A modified UTF-7 name stays as LIST sent it: & and - become underscores.", op="local", accountID=ACC, mailboxPath="Entw&APw-rfe", uidValidity=1, uid=2)
m("local-precomposed", "A precomposed letter is a letter.", op="local", accountID=ACC, mailboxPath="Entwürfe", uidValidity=1, uid=2)
m("local-combining-mark", "A letter with a combining mark is one character, kept whole.", op="local", accountID=ACC, mailboxPath="Entwürfe", uidValidity=1, uid=2)
m("local-leading-combining-mark", "A combining mark opening the path is a character of its own, not a letter.", op="local", accountID=ACC, mailboxPath="́Archive", uidValidity=1, uid=2)
m("local-space-combining-mark", "A space carrying a combining mark is one character: one underscore.", op="local", accountID=ACC, mailboxPath="A ́B", uidValidity=1, uid=2)
m("local-emoji", "An emoji is one underscore.", op="local", accountID=ACC, mailboxPath="Ideas 💡", uidValidity=1, uid=2)
m("local-emoji-zwj", "A ZWJ family emoji is one character: one underscore.", op="local", accountID=ACC, mailboxPath="👨‍👩‍👧 Family", uidValidity=1, uid=2)
m("local-emoji-skin-tone", "An emoji with a skin-tone modifier is one character.", op="local", accountID=ACC, mailboxPath="👍🏽Done", uidValidity=1, uid=2)
m("local-flag", "A flag (two regional indicators) is one character.", op="local", accountID=ACC, mailboxPath="Trips🇩🇪🇫🇷", uidValidity=1, uid=2)
m("local-keycap", "A keycap starts with a digit, so the whole character is kept.", op="local", accountID=ACC, mailboxPath="Top 1️⃣", uidValidity=1, uid=2)
m("local-cyrillic", "Cyrillic letters lowercase and stay.", op="local", accountID=ACC, mailboxPath="Входящие/Работа", uidValidity=1, uid=2)
m("local-cjk", "CJK ideographs are letters.", op="local", accountID=ACC, mailboxPath="受信トレイ・仕事", uidValidity=1, uid=2)
m("local-hangul-jamo", "Conjoining jamo make one character.", op="local", accountID=ACC, mailboxPath="각 x", uidValidity=1, uid=2)
m("local-devanagari", "Devanagari letters with vowel signs and a virama stay.", op="local", accountID=ACC, mailboxPath="हिन्दी मेल", uidValidity=1, uid=2)
m("local-arabic-digits", "Arabic-Indic digits are numbers.", op="local", accountID=ACC, mailboxPath="٢٠٢٦ أرشيف", uidValidity=1, uid=2)
m("local-roman-numeral", "A Roman numeral (Nl) is a letter.", op="local", accountID=ACC, mailboxPath="Ⅻ-Ⅳ", uidValidity=1, uid=2)
m("local-superscript-digit", "A superscript digit (No) is a number.", op="local", accountID=ACC, mailboxPath="x²", uidValidity=1, uid=2)
m("local-dotted-capital-i", "İ lowercases to i plus a combining dot, one character kept.", op="local", accountID=ACC, mailboxPath="İŞ", uidValidity=1, uid=2)
m("local-final-sigma", "Σ lowercases to σ without context, even at a word end.", op="local", accountID=ACC, mailboxPath="ΟΔΟΣ", uidValidity=1, uid=2)
m("local-crlf", "CR LF is one character: one underscore.", op="local", accountID=ACC, mailboxPath="a\r\nb", uidValidity=1, uid=2)
m("local-zero-width-joiner-alone", "A ZWJ after a letter joins it: kept with the letter.", op="local", accountID=ACC, mailboxPath="a‍b", uidValidity=1, uid=2)
m("local-punctuation", "Punctuation and symbols are underscores, one each.", op="local", accountID=ACC, mailboxPath="a.b-c_d+e@f€", uidValidity=1, uid=2)
m("local-empty-path", "An empty path leaves an empty segment.", op="local", accountID=ACC, mailboxPath="", uidValidity=1, uid=2)
m("local-zero-uid", "Zero values are written as they are.", op="local", accountID=ACC, mailboxPath="INBOX", uidValidity=0, uid=0)

# Mailbox IDs
m("mailbox-inbox", "A mailbox ID keeps the account ID as it is and stableIDs the path.", op="mailbox", accountID=UUID_ACC, mailboxPath="INBOX")
m("mailbox-nested", "Nested path.", op="mailbox", accountID=ACC, mailboxPath="[Gmail]/All Mail")
m("mailbox-emoji", "Emoji and combining marks as in message IDs.", op="mailbox", accountID=ACC, mailboxPath="Ideas 💡/Entwürfe")

# PRV-5: colliding paths. listedPaths is the account's whole LIST; a path whose stableID no other listed path shares
# keeps its plain ID, so nobody without a collision sees an ID change. Among paths sharing one, the bytewise lowest keeps
# it and each other gets "-" and the first 12 hex digits of the SHA-256 of its exact path.
WORK_PROJECTS = ["Work/Projects", "Work Projects", "work.projects", "Work_Projects", "WORK-PROJECTS"]
m("mailbox-listed-no-collision", "A listing without a collision changes no ID.", op="mailbox", accountID=ACC, mailboxPath="[Gmail]/All Mail", listedPaths=["INBOX", "[Gmail]/All Mail", "[Gmail]/Sent Mail", "Receipts"])
m("mailbox-collision-case-lowest", "Receipts and receipts collide: the bytewise lowest (R before r) keeps the plain ID.", op="mailbox", accountID=ACC, mailboxPath="Receipts", listedPaths=["receipts", "Receipts"])
m("mailbox-collision-case-other", "The other colliding path gets the hash of its exact path.", op="mailbox", accountID=ACC, mailboxPath="receipts", listedPaths=["receipts", "Receipts"])
m("mailbox-collision-separators-lowest", "Five paths that stableID folds together: WORK-PROJECTS is the bytewise lowest.", op="mailbox", accountID=ACC, mailboxPath="WORK-PROJECTS", listedPaths=WORK_PROJECTS)
m("mailbox-collision-separators-slash", "Work/Projects among them is suffixed.", op="mailbox", accountID=ACC, mailboxPath="Work/Projects", listedPaths=WORK_PROJECTS)
m("mailbox-collision-separators-space", "Work Projects among them is suffixed.", op="mailbox", accountID=ACC, mailboxPath="Work Projects", listedPaths=WORK_PROJECTS)
m("mailbox-collision-separators-dot", "work.projects among them is suffixed.", op="mailbox", accountID=ACC, mailboxPath="work.projects", listedPaths=WORK_PROJECTS)
m("mailbox-collision-order-free", "The listing's order doesn't matter.", op="mailbox", accountID=ACC, mailboxPath="Work/Projects", listedPaths=list(reversed(WORK_PROJECTS)))
m("mailbox-listed-twice", "A path listed twice collides with nothing.", op="mailbox", accountID=ACC, mailboxPath="Receipts", listedPaths=["Receipts", "Receipts", "INBOX"])
m("mailbox-collision-normalization", "NFC and NFD spellings are different bytes, so their stableIDs differ and nothing collides.", op="mailbox", accountID=ACC, mailboxPath="Caf\u00e9", listedPaths=["Caf\u00e9", "Cafe\u0301"])
m("local-collision-lowest", "A message without a Message-ID in the lowest colliding folder keeps its plain local ID.", op="local", accountID=ACC, mailboxPath="Receipts", uidValidity=1, uid=2, listedPaths=["Receipts", "receipts"])
m("local-collision-other", "The same UIDVALIDITY and UID in the other folder is another message.", op="local", accountID=ACC, mailboxPath="receipts", uidValidity=1, uid=2, listedPaths=["Receipts", "receipts"])
m("local-collision-unlisted-path", "A path missing from the listing is checked against it too.", op="local", accountID=ACC, mailboxPath="receipts", uidValidity=1, uid=2, listedPaths=["Receipts", "INBOX"])
m("local-listed-no-collision", "Without a collision the local ID is as before.", op="local", accountID=ACC, mailboxPath="Work/Projects", uidValidity=1, uid=2, listedPaths=["INBOX", "Work/Projects"])

threads = []


def t(id, doc, subject="Hello", sender="alice@example.com", messageID=None, inReplyTo=None, references=(), accountID=ACC,
      gmailThreadID=None, expect=None):
    input = {"accountID": accountID}
    if messageID is not None:
        input["messageID"] = messageID
    if inReplyTo is not None:
        input["inReplyTo"] = inReplyTo
    input["references"] = list(references)
    input["subject"] = subject
    input["sender"] = sender
    case = {"id": id, "doc": doc, "input": input}
    if gmailThreadID is not None:
        # Spec A phase 5, decision 10 (P5-h1b): the core's rule, never Swift's, so its expect is written here.
        input["gmailThreadID"] = gmailThreadID
        case["expect"] = expect
    threads.append(case)


t("thread-own-message-id", "A message without reply headers roots its own thread.", messageID="<a@x.example>")
t("thread-in-reply-to", "In-Reply-To is the root without References.", messageID="<b@x.example>", inReplyTo="<a@x.example>")
t("thread-references-first", "The first References ID is the root, before In-Reply-To.", messageID="<c@x.example>", inReplyTo="<b@x.example>", references=["<a@x.example>", "<b@x.example>"])
t("thread-same-root-same-id", "Another message with the same References root gets the same ID.", messageID="<d@x.example>", inReplyTo="<c@x.example>", references=["<a@x.example>", "<c@x.example>"])
t("thread-other-account", "The account is part of the ID.", messageID="<a@x.example>", accountID="acc-2")
t("thread-fallback", "No IDs: sender and normalised subject.", subject="Lunch on Friday", sender="Alice@Example.com")
t("thread-fallback-reply-prefixes", "The fallback strips Re/Fwd prefixes, so a reply joins.", subject="Re: Fwd: Lunch on Friday", sender="alice@example.com")
t("thread-fallback-counted-prefix", "Re[2]: and spaces before the colon count as prefixes.", subject="RE[2] : FW:lunch on friday  ", sender="alice@example.com")
t("thread-fallback-unicode-subject", "The subject lowercases by scalar.", subject="  Résumé ÜBER İstanbul ", sender="ALICE@example.com")
t("thread-fallback-empty-subject", "An empty subject.", subject="", sender="alice@example.com")
t("thread-gmail-split", "A Gmail thread that doesn't keep its header ID (another provider thread holds it) takes thr_ + "
  "FNV-1a of account | gm: + X-GM-THRID; the headers don't count.", messageID="<b@x.example>", inReplyTo="<a@x.example>",
  references=["<a@x.example>"], subject="Re: Hello", sender="bob@example.com", gmailThreadID="1690873466343546129",
  expect={"normalizedSubject": "hello", "threadID": "thr_830352e6b5b6903f"})
t("thread-gmail-split-other-account", "The account is part of the gm: ID too.", messageID="<b@x.example>",
  inReplyTo="<a@x.example>", references=["<a@x.example>"], subject="Re: Hello", sender="bob@example.com",
  accountID="acc-2", gmailThreadID="1690873466343546129",
  expect={"normalizedSubject": "hello", "threadID": "thr_e4b32487d87761dc"})
t("thread-gmail-split-without-ids", "A message without Message-ID or reply headers: still the X-GM-THRID's gm: ID, not "
  "the sender and subject fallback.", subject="Invoice", sender="alice@example.com", gmailThreadID="1690873466343546130",
  expect={"normalizedSubject": "invoice", "threadID": "thr_8306dfe6b5b9b5ad"})

subjects = []


def s(id, doc, subject):
    subjects.append({"id": id, "doc": doc, "input": {"subject": subject}})


s("subject-plain", "A plain subject lowercases.", "Quarterly Report")
s("subject-re", "Re: goes.", "Re: Quarterly Report")
s("subject-repeated-prefixes", "Every leading prefix goes.", "RE: Fwd: fw: Re:Quarterly Report")
s("subject-counted", "A bracketed count goes with its prefix.", "Re[3]: Quarterly Report")
s("subject-spaced-colon", "Spaces around the colon.", "Fwd :  Quarterly Report")
s("subject-prefix-not-word", "A word starting with re isn't a prefix.", "Report: Q3")
s("subject-inner-re-kept", "A prefix after the start stays.", "Quarterly Re: Report")
s("subject-only-prefix", "A subject that is only a prefix is empty.", "Re:")
s("subject-trims", "Surrounding whitespace and line breaks are trimmed.", "\t Re: Hello \r\n")
s("subject-nbsp", "A no-break space counts as \\s and as whitespace.", "Re: Hello ")
s("subject-ideographic-space", "U+3000 is \\s between prefix parts.", "Re　:　Hello")
s("subject-localised-prefix-kept", "Localised prefixes (AW:, SV:) aren't removed.", "AW: Hallo")
s("subject-bracket-tag-kept", "A list tag before the prefix stops the prefix match.", "[list] Re: Hello")
s("subject-dotted-capital-i", "İ lowercases to i plus a combining dot.", "Re: İzmir")
s("subject-zero-width-space", "U+200B at the ends is trimmed.", "​Re: Hello​")

mirror = []


def mm(id, doc, memberships, rfcMessageID=None, accountID=ACC):
    input = {"accountID": accountID}
    if rfcMessageID is not None:
        input["rfcMessageID"] = rfcMessageID
    input["memberships"] = [{"mailboxPath": p, "uidValidity": v, "uid": u} for p, v, u in memberships]
    mirror.append({"id": id, "doc": doc, "input": input})


mm("mirror-message-id", "A Node message with a Message-ID takes the canonical ID.", [("INBOX", 7, 1)], rfcMessageID="<m1@example.test>")
mm("mirror-message-id-uppercase", "The same canonical ID as direct sync, whatever the case.", [("Archive", 2, 9)], rfcMessageID="<M1@Example.TEST>")
mm("mirror-blank-message-id", "A blank Message-ID is no Message-ID: the lowest membership's local ID.", [("INBOX", 7, 5), ("Archive", 2, 9)], rfcMessageID="  ")
mm("mirror-no-message-id-lowest-path", "Lowest by path bytes: uppercase before lowercase, Archive before INBOX.", [("INBOX", 7, 5), ("Archive", 2, 9), ("archive", 1, 1)])
mm("mirror-lowest-uidvalidity", "Same path: lowest UIDVALIDITY, then UID.", [("INBOX", 9, 1), ("INBOX", 7, 8), ("INBOX", 7, 3)])
mm("mirror-unicode-path-bytes", "Paths compare by UTF-8 bytes: ASCII before é.", [("é", 1, 1), ("z", 1, 1)])
mm("mirror-preferred-inbox-any-case", "The row shows INBOX in any case, before a lower path.", [("Archive", 1, 1), ("inbox", 7, 2)])
mm("mirror-preferred-first-inbox", "Two INBOX spellings: the first listed.", [("Inbox", 7, 2), ("INBOX", 7, 1)])
mm("mirror-no-memberships", "No Message-ID and no membership: no ID, no path.", [])
mm("mirror-no-memberships-message-id", "A Message-ID without memberships still has its ID.", [], rfcMessageID="<m2@example.test>")

# Mail account IDs, v2 (conversation-state design §2.4, #23): acc2_ + the first 32 hex digits of SHA-256 of
# "plainpost.mail-account.v2" 0x00 scope 0x00 address, the address trimmed (Foundation's whitespacesAndNewlines) and
# lowercased (Swift's lowercased(): each scalar's full mapping, no context, no normalization). Each case lists
# accounts in input order; its expect is derived here from the address written out by hand (`normalized`), not from
# Python's str.lower (which has a final-sigma rule Swift lacks).
import hashlib  # noqa: E402

TEAM = "4f2c1c9e-6b1d-4c35-9f0a-2b7e9d1a3c55"
account_ids = []


def account_id(scope, normalized):
    digest = hashlib.sha256(b"plainpost.mail-account.v2\x00" + scope.encode() + b"\x00" + normalized.encode()).hexdigest()
    return "acc2_" + digest[:32]


def a(id, doc, accounts, distinct=False):
    """accounts: (email, scope, normalized) triples. scope is "personal" or a team tenant UUID as given (the reader
    canonicalizes it to lowercase); `normalized` is the scope as hashed when it differs (an uppercase UUID)."""
    inputs, ids = [], []
    for entry in accounts:
        email, scope, normalized = entry[:3]
        hashed_scope = entry[3] if len(entry) > 3 else scope
        inputs.append({"email": email, "scope": scope})
        ids.append(account_id(hashed_scope, normalized))
    if distinct:
        assert len(set(ids)) == len(ids), id
    else:
        assert len(set(ids)) == 1, id
    account_ids.append({"id": id, "doc": doc, "input": {"accounts": inputs}, "expect": {"accountIDs": ids}})


P = "personal"
a("plain-address", "A plain address in the personal scope.", [("ada@example.com", P, "ada@example.com")])
a("dot-and-underscore-differ", "a.b@ and a_b@ (one acc_a_b_x_com in v1) are two accounts.",
  [("a.b@x.com", P, "a.b@x.com"), ("a_b@x.com", P, "a_b@x.com")], distinct=True)
a("plus-and-hyphen-differ", "a+b@ and a-b@ (one acc_a_b_x_com in v1) are two accounts, and differ from a.b@.",
  [("a+b@x.com", P, "a+b@x.com"), ("a-b@x.com", P, "a-b@x.com"), ("a.b@x.com", P, "a.b@x.com")], distinct=True)
a("domain-punctuation-differs", "ab@x-y.com and ab@x.y.com are two accounts.",
  [("ab@x-y.com", P, "ab@x-y.com"), ("ab@x.y.com", P, "ab@x.y.com")], distinct=True)
a("case-folds", "Case doesn't matter: one account.",
  [("Ada.Lovelace@Example.COM", P, "ada.lovelace@example.com"), ("ada.lovelace@example.com", P, "ada.lovelace@example.com")])
a("trims", "Spaces, tabs and line breaks at the ends are trimmed; one account.",
  [(" \tada@example.com\r\n", P, "ada@example.com"), ("ada@example.com", P, "ada@example.com")])
a("trims-no-break-and-zero-width-space", "A no-break space and U+200B at the ends are in Foundation's whitespace set.",
  [("​ada@example.com ", P, "ada@example.com")])
a("inner-space-kept", "Whitespace inside the address is kept.", [("a b@example.com", P, "a b@example.com")])
a("team-scope-differs", "One address held personally and through a team tenant is two accounts.",
  [("ada@example.com", P, "ada@example.com"), ("ada@example.com", TEAM, "ada@example.com")], distinct=True)
a("team-scope-uuid-lowercased", "The team tenant ID is hashed as a lowercase canonical UUID, however it was written.",
  [("ada@example.com", TEAM.upper(), "ada@example.com", TEAM), ("ada@example.com", TEAM, "ada@example.com")])
a("teams-differ", "The same address in two team tenants is two accounts.",
  [("ada@example.com", TEAM, "ada@example.com"),
   ("ada@example.com", "0e1f2a3b-4c5d-4e7f-8091-a2b3c4d5e6f7", "ada@example.com")], distinct=True)
a("unicode-address", "A non-ASCII address lowercases each scalar (Ö to ö, É to é).",
  [("Zoë.Örnek@Exämple.DE", P, "zoë.örnek@exämple.de")])
a("unicode-dotted-capital-i", "İ lowercases to i and a combining dot above (the full mapping).",
  [("İLKER@örnek.com", P, "i̇lker@örnek.com")])
a("unicode-no-final-sigma", "Σ lowercases to σ without context, even at a word end.",
  [("ΟΔΟΣ@example.gr", P, "οδοσ@example.gr")])
a("unicode-canonical-equivalents-differ", "No normalization: a precomposed ë and e with a combining diaeresis are hashed as written.",
  [("zoë@x.de", P, "zoë@x.de"), ("zoë@x.de", P, "zoë@x.de")], distinct=True)
a("unicode-cjk", "Ideographs are kept.", [("山田@例え.jp", P, "山田@例え.jp")])

FILES = [
    {"file": "message-ids-v1.json", "cases": ids, "description":
        "Message and mailbox IDs (Spec A phase 4, decision 8). op canonical: MailMessageIdentity.canonicalMessageID "
        "(msg_rfc_ + hex SHA-256 of account ID, U+001F, the trimmed and lowercased Message-ID). op local: "
        "MailMessageIdentity.localMessageID (msg_<stableID(account)>_<stableID(path)>_<uidvalidity>_<uid>; stableID "
        "lowercases, then keeps each Character whose first scalar is Alphabetic or numeric and makes any other one "
        "underscore). op sent / directSent (both take accountID and draftID; sent also a requestID that "
        "doesn't change it): SQLiteMailStore.recordSentMessage and recordDirectSentMessage, both the canonical ID of "
        "<draft ID@plainpost.local> (a send request's copy was msg_sent_<request ID> before P4-f2). op mailbox: "
        "MailMessageIdentity.accountMailboxes (mbx_<account ID>_<stableID(path)>). Captured from Swift; readers: "
        "Tests/PlainpostDBTests/MessageIdentityVectorTests.swift, "
        "Services/PlainpostGo/core/mail/identity/vector_test.go."},
    {"file": "thread-ids-v1.json", "cases": threads, "description":
        "Exact thread IDs: the header formula (Swift's MailThreading.threadID until P5-h2: thr_ + hex FNV-1a 64 of \"<account>|<References[0] ?? "
        "In-Reply-To ?? Message-ID ?? fallback|<sender lowercased>|<normalized subject>>\"). Inputs are the canonical "
        "header values (Protocol/threading-v1 pins grouping from raw headers). Captured from Swift, which no longer "
        "computes thread IDs (Spec A phase 5, P5-h2: the Node mirror's threads moved into the core with its last "
        "caller); reader: Services/PlainpostGo/core/policy/threading/vector_test.go (Go only). The thread-gmail-split "
        "cases (input gmailThreadID) are the core's (decision 10, P5-h1b): a Gmail thread that doesn't keep its header "
        "ID because another provider thread holds it takes thr_ + hex FNV-1a 64 of \"<account>|gm:<X-GM-THRID>\"; their "
        "expects are written from that rule."},
    {"file": "normalized-subject-v1.json", "cases": subjects, "description":
        "MailThreading.normalizedSubject: trimmed, leading Re/Fw/Fwd prefixes (any case, optional [n], \\s around "
        "the colon) removed, trimmed, lowercased; it keys the fallback thread and the thread's subject. Captured from "
        "Swift; readers: Tests/PlainpostDBTests/MessageIdentityVectorTests.swift, "
        "Services/PlainpostGo/core/policy/threading/vector_test.go."},
    {"file": "node-mirror-v1.json", "cases": mirror, "description":
        "The Node mirror's local message ID and row mailbox (NodeMailMirrorMapping.computedMessageID and "
        "preferred): the canonical ID when the Message-ID isn't blank, else the local ID of the lowest membership "
        "(path UTF-8 bytes, UIDVALIDITY, UID); the row's path is the first INBOX (any case), else the lowest. "
        "Captured from Swift; readers: Tests/PlainpostNodeMailModeTests/NodeMirrorIdentityVectorTests.swift "
        "(macOS only), Services/PlainpostGo/core/mail/identity/vector_test.go."},
    {"file": "account-ids-v2.json", "cases": account_ids, "source": "spec", "description":
        "Mail account IDs, v2 (docs/plans/2026-11-19-conversation-state-design.md §2.4, #23): acc2_ + the first 32 "
        "lowercase hex digits of SHA-256(\"plainpost.mail-account.v2\" 0x00 scope 0x00 address), UTF-8. scope is "
        "\"personal\", or the team tenant ID as a lowercase canonical UUID for a mailbox held through a team "
        "membership; address is trimmed (Foundation's whitespacesAndNewlines) and lowercased as Swift's lowercased() "
        "does (each scalar's full mapping, no context, no normalization). Injective up to SHA-256, unlike v1 "
        "(acc_ + the address with every non-letter/digit as _, kept only as the rule/label rescope's matcher: "
        "Protocol/mail-rules-v1 stableAccountIDs). Written from the design, not captured; readers: "
        "Tests/PlainpostCoreTests/MailAccountIDVectorTests.swift (AccountID.stableAccountID), "
        "Services/PlainpostGo/core/policy/rules/vector_account_ids_test.go (rules.StableAccountID)."},
]
