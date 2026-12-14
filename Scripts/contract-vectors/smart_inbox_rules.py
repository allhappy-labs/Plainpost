"""smart-inbox-rules-v1 cases: the deterministic, non-AI triage (Swift capture, Spec E, E-5).

- category-v1: SmartCategoryClassifier, the local category rules from sender, subject, headers and preview. Go has the
  twin (mailfilter.Classify), which reads these too.
- split-validation-v1: InboxSplit.validated, a split as it's saved.
- split-assignment-v1: InboxSplitPlan, which tab a message is in and whether Important also shows it.
- mute-v1 / block-v1: the Mute and Block rule factories, which rules count as mutes and blocks, and the indexes that
  find the rule muting or blocking a conversation or sender.
- notification-record-v1: NotificationMailFilterRecord(policies:splits:overrides:smartInboxEnabled:), the notification
  extension's record from the splits: which categories leave Important and which senders are pinned in or out.
"""

FAMILY = "smart-inbox-rules-v1"

# MARK: category-v1

category = []


def cat(id, doc, sender, subject="Hello", headers=None, preview=""):
    category.append({"id": id, "doc": doc, "input": {
        "from": sender, "subject": subject, "headers": headers or {}, "bodyPreview": preview}})


cat("category-person", "A plain lowercase local part of 3–32 letters looks like a person.", "anna@example.test")
cat("category-person-with-dot", "A dot, dash or underscore in the local part looks like a person.", "anna.smith@example.test")
cat("category-dash-beats-automated-word", "A dash makes a person even with an automated word in it.", "billing-team@example.test")
cat("category-automated-word", "An automated word in the local part isn't a person.", "support@example.test")
cat("category-newsletter-word", "newsletter@ alone is no person and no newsletter: unknown.", "newsletter@example.test")
cat("category-short-local-part", "Two letters are too short for a person.", "ab@example.test")
cat("category-digit-local-part", "A digit stops a person.", "anna2@example.test")
cat("category-long-local-part", "33 letters are too long for a person.", "a" * 33 + "@example.test")
cat("category-non-ascii-person", "Non-ASCII letters are letters.", "jörg@example.test")
cat("category-empty-sender", "An empty sender is unknown.", "")
cat("category-display-name-form", "A 'Name <address>' sender isn't unwrapped: the space stops a person.", "Anna <anna@example.test>")
cat("category-no-reply", "no-reply senders are notifications.", "no-reply@shop.example.test")
cat("category-noreply-in-domain", "noreply anywhere in the address counts.", "billing@noreply.example.test")
cat("category-notifications-local-part", "notifications@ is a notification sender.", "notifications@github.com")
cat("category-alert-local-part", "alert@ and alerts@ are notification senders.", "Alerts@bank.example.test")
cat("category-notify-local-part", "notify@ is a notification sender.", "notify@example.test")
cat("category-list-unsubscribe", "List-Unsubscribe makes a newsletter.", "weekly@digest.example.test",
    headers={"List-Unsubscribe": "<mailto:unsub@digest.example.test>"})
cat("category-header-names-fold-case", "Header names compare case-insensitively.", "weekly@digest.example.test",
    headers={"list-UNSUBSCRIBE": "<https://digest.example.test/u>"})
cat("category-list-unsubscribe-empty-value", "An empty List-Unsubscribe still counts: only presence matters.", "weekly@digest.example.test",
    headers={"List-Unsubscribe": ""})
cat("category-list-id-alone", "List-Id alone isn't read: this sender looks like a person.", "weekly@digest.example.test",
    headers={"List-Id": "<weekly.digest.example.test>"})
cat("category-precedence-bulk", "Precedence: bulk makes a newsletter.", "deals@shop.example.test",
    headers={"Precedence": "BULK"})
cat("category-precedence-list", "Precedence: list isn't bulk.", "deals@shop.example.test",
    headers={"Precedence": "list"})
cat("category-precedence-junk", "Precedence: junk isn't bulk either: digits stop a person, so unknown.", "deals2@shop.example.test",
    headers={"Precedence": "junk"})
cat("category-auto-submitted", "Auto-Submitted other than no is a notification.", "anna@example.test",
    headers={"Auto-Submitted": "auto-generated"})
cat("category-auto-replied", "auto-replied counts too.", "anna@example.test",
    headers={"Auto-Submitted": "auto-replied"})
cat("category-auto-submitted-no", "Auto-Submitted: no is a person's mail.", "anna@example.test",
    headers={"Auto-Submitted": " No "})
cat("category-auto-submitted-empty", "An empty Auto-Submitted is ignored.", "anna@example.test",
    headers={"Auto-Submitted": " "})
cat("category-auto-submitted-zero-width-space",
    "Apple's CharacterSet.whitespaces holds U+200B ZERO WIDTH SPACE (though it is Cf, not Zs), so an Auto-Submitted "
    "of only U+200B trims to empty and is ignored.", "anna@example.test",
    headers={"Auto-Submitted": "\u200b"})
cat("category-notification-beats-newsletter", "An automated sender wins over List-Unsubscribe.", "no-reply@shop.example.test",
    headers={"List-Unsubscribe": "<mailto:u@shop.example.test>"})
cat("category-receipt-subject", "receipt in the subject is a receipt.", "orders@shop.example.test", subject="Your Receipt #123")
cat("category-invoice-subject", "invoice in the subject is a receipt.", "anna@example.test", subject="Invoice for October")
cat("category-order-confirmation-preview", "order confirmation in the preview is a receipt.", "orders@shop.example.test",
    subject="Thanks", preview="Order Confirmation: 2 items")
cat("category-receipt-beats-newsletter", "A receipt wins over List-Unsubscribe.", "orders@shop.example.test", subject="Receipt",
    headers={"List-Unsubscribe": "<mailto:u@shop.example.test>"})
cat("category-notification-beats-receipt", "An automated sender wins over receipt wording.", "noreply@shop.example.test", subject="Receipt")

# MARK: split-validation-v1

validation = []


def val(id, doc, source, title="Work", split_id="work"):
    validation.append({"id": id, "doc": doc, "input": {"id": split_id, "title": title, "source": source}})


def categories(*names):
    return {"kind": "category", "categories": list(names)}


def label(label_id):
    return {"kind": "label", "labelID": label_id}


def flt(*criteria):
    return {"kind": "filter", "criteria": [{"field": f, "value": v} for f, v in criteria]}


val("validate-category", "A category split is saved as is, categories sorted.", categories("travel", "finance", "travel"))
val("validate-empty-categories", "A category split needs a category.", categories())
val("validate-label", "A label split is saved as is.", label("trips"))
val("validate-title-trimmed", "The title is trimmed.", label("trips"), title="  Trips \n")
val("validate-title-missing", "A blank title is refused.", label("trips"), title="   ")
val("validate-title-at-limit", "32 characters are allowed.", label("trips"), title="T" * 32)
val("validate-title-too-long", "33 characters are too many.", label("trips"), title="T" * 33)
val("validate-title-counts-characters", "The limit counts characters, not UTF-16 units.", label("trips"), title="\U0001F44D" * 32)
val("validate-reserved-id", "important is the fixed first tab's id, checked before the title.", label("trips"), title="", split_id="important")
val("validate-no-criteria", "A filter needs a criterion.", flt())
val("validate-criteria-at-limit", "Eight criteria are allowed.", flt(*[("label", f"l{i}") for i in range(8)]))
val("validate-too-many-criteria", "Nine are too many.", flt(*[("label", f"l{i}") for i in range(9)]))
val("validate-sender-normalised", "A sender is the address inside any display name, lowercased.", flt(("sender", " Anna <Anna@X.com> ")))
val("validate-sender-not-an-address", "A sender needs an @.", flt(("sender", "anna")))
val("validate-sender-two-at-signs", "A sender has one @.", flt(("sender", "a@b@x.com")))
val("validate-sender-space-in-local-part", "No whitespace in the local part.", flt(("sender", "an na@x.com")))
val("validate-sender-empty-local-part", "The local part can't be empty.", flt(("sender", "@x.com")))
val("validate-sender-undotted-domain", "The domain needs a dot.", flt(("sender", "anna@localhost")))
val("validate-sender-domain-trailing-dot", "The domain can't end in a dot.", flt(("sender", "anna@x.com.")))
val("validate-domain-lowercased", "A domain is trimmed and lowercased.", flt(("domain", " Work.TEST ")))
val("validate-domain-with-at", "A domain can't contain @.", flt(("domain", "@work.test")))
val("validate-domain-leading-dot", "A domain can't start with a dot.", flt(("domain", ".work.test")))
val("validate-recipient", "A recipient is normalised like a sender.", flt(("recipient", "Team@List.TEST")))
val("validate-subject-trimmed", "Subject text is trimmed, case kept.", flt(("subjectContains", "  Budget ")))
val("validate-subject-blank", "Blank subject text is refused.", flt(("subjectContains", "  ")))
val("validate-label-criterion-blank", "A blank label criterion is refused.", flt(("label", "")))
val("validate-query", "A query criterion must parse.", flt(("query", " from:alice has:attachment ")))
val("validate-query-unparseable", "An unparseable query is refused.", flt(("query", "from:(")))
val("validate-query-unknown-field", "A query with an unknown field is refused.", flt(("query", "foo:bar")))
val("validate-first-bad-criterion-reported", "The first invalid criterion is the one reported.", flt(("domain", "ok.test"), ("sender", "nope"), ("domain", "@bad")))

# MARK: split-assignment-v1

DEFAULTS = [
    {"id": "notifications", "title": "Notifications", "source": categories("notification", "security", "system"), "position": 1, "alsoShowInImportant": False},
    {"id": "newsletters", "title": "Newsletters", "source": categories("newsletter"), "position": 2, "alsoShowInImportant": False},
    {"id": "updates", "title": "Updates", "source": categories("receipt", "finance", "travel", "support", "social", "unknown"), "position": 3, "alsoShowInImportant": False},
]

assignment = []


def split(id, source, position, also=False, title=None):
    return {"id": id, "title": title or id.title(), "source": source, "position": position, "alsoShowInImportant": also}


def asg(id, doc, splits=None, overrides=(), sender="anna@example.test", to=("me@example.test",), cc=(), subject="Hello",
        category="personal", labels=(), written_in=False, returned=False):
    assignment.append({"id": id, "doc": doc, "input": {
        "splits": DEFAULTS if splits is None else splits,
        "overrides": [{"address": a, "target": t} for a, t in overrides],
        "message": {"sender": sender, "to": list(to), "cc": list(cc), "subject": subject, "category": category,
                    "labelIDs": list(labels), "writtenIn": written_in, "returnedReminder": returned},
    }})


TRIPS = split("label.trips", label("trips"), 0.5, title="Trips")
WORK_BUDGET = split("work-budget", flt(("domain", "work.test"), ("subjectContains", "budget")), 0.25, title="Work budget")

asg("assign-personal-important", "Personal mail no split claims stays in Important.")
asg("assign-notification", "A notification goes to Notifications.", category="notification")
asg("assign-security", "Security is in the Notifications bundle.", category="security")
asg("assign-newsletter", "A newsletter goes to Newsletters.", category="newsletter")
asg("assign-receipt", "A receipt is in the Updates bundle.", category="receipt")
asg("assign-unknown", "unknown is in the Updates bundle.", category="unknown")
asg("assign-future-category", "A category this build doesn't know reads as unknown.", category="future_kind")
asg("assign-invitation", "No default split claims invitations.", category="invitation")
asg("assign-no-splits", "With no splits there's only Important.", splits=[], category="newsletter")
asg("assign-written-in", "A conversation the account wrote in stays in Important.", category="newsletter", written_in=True)
asg("assign-returned-reminder", "A returned reminder goes to Important, over everything.", category="newsletter", returned=True,
    overrides=[("anna@example.test", "newsletters")])
asg("assign-override-to-split", "A sender override pins the sender to a split.", overrides=[("anna@example.test", "updates")])
asg("assign-override-to-important", "An override to Important beats the category.", category="newsletter",
    overrides=[("anna@example.test", "important")])
asg("assign-override-normalised", "Overrides and senders compare trimmed and lowercased.", sender=" Moved@Shop.TEST\t",
    overrides=[("moved@shop.test", "newsletters")])
asg("assign-override-display-name", "An override's 'Name <address>' is the address.", sender="moved@shop.test",
    overrides=[("Shop <Moved@Shop.test>", "newsletters")])
asg("assign-override-to-removed-split", "An override naming a split that no longer exists is ignored.", category="newsletter",
    overrides=[("anna@example.test", "removed")])
asg("assign-override-beats-written-in", "An override comes before written-in.", written_in=True,
    overrides=[("anna@example.test", "updates")])
asg("assign-label-split", "A label split claims mail with the label.", splits=DEFAULTS + [TRIPS], category="travel", labels=["trips"])
asg("assign-label-split-without-label", "Without the label the category decides.", splits=DEFAULTS + [TRIPS], category="travel")
asg("assign-filter-all-criteria", "A filter needs every criterion.", splits=DEFAULTS + [WORK_BUDGET], sender="x@work.test",
    subject="Q3 BUDGET review", category="unknown")
asg("assign-filter-one-criterion-fails", "One failing criterion leaves the message to the next split.", splits=DEFAULTS + [WORK_BUDGET],
    sender="x@work.test", subject="Lunch", category="unknown")
asg("assign-filter-domain-not-subdomain", "A domain criterion doesn't catch a subdomain.", splits=DEFAULTS + [WORK_BUDGET],
    sender="x@mail.work.test", subject="Budget", category="unknown")
asg("assign-filter-domain-case", "The sender's case doesn't matter.", splits=DEFAULTS + [WORK_BUDGET], sender="X@Work.Test",
    subject="budget", category="unknown")
TEAM = split("team", flt(("recipient", "team@list.test")), 2.25, also=True)
asg("assign-filter-recipient-cc", "A recipient criterion matches a Cc address.", splits=DEFAULTS + [TEAM], cc=["Team@List.test"])
asg("assign-filter-recipient-whole-address", "A recipient matches a whole address, not a suffix.", splits=DEFAULTS + [TEAM],
    to=["ateam@list.test"])
asg("assign-also-show-in-important", "A split that also shows in Important says so.", splits=DEFAULTS + [TEAM], to=["team@list.test"])
asg("assign-filter-sender", "A sender criterion.", splits=[split("vip", flt(("sender", "boss@work.test")), 1)], sender="Boss@Work.test")
asg("assign-filter-subject-literal", "Subject text matches literally: % and _ are plain characters.",
    splits=[split("sale", flt(("subjectContains", "50%_off")), 1)], subject="Now 50%_OFF everything")
asg("assign-filter-subject-wildcard-not-special", "A % in the criterion isn't a wildcard.",
    splits=[split("sale", flt(("subjectContains", "50%off")), 1)], subject="Now 50 percent off")
asg("assign-filter-label", "A label criterion.", splits=[split("l", flt(("label", "trips")), 1)], labels=["trips", "x"])
asg("assign-empty-filter", "An empty filter (only from an unvalidated record) matches nothing.",
    splits=[split("empty", flt(), 1)])
asg("assign-equal-positions-by-id", "Equal positions order by id, so the same split wins on every device.",
    splits=[split("zeta", categories("newsletter"), 1), split("alpha", categories("newsletter"), 1)], category="newsletter")
asg("assign-overlap-first-wins", "Overlapping categories: the first split in order wins.",
    splits=[split("all-mail", categories("newsletter", "personal"), 2), split("news", categories("newsletter"), 1)], category="newsletter")
asg("assign-negative-position", "Positions may be negative; tabs follow them.",
    splits=DEFAULTS + [split("first", categories("personal"), -1)])
# P5-T2a: a split this build can't read is absent on both sides (written by hand; the host leaves out a stored payload
# that doesn't decode, and the core's plan leaves out a split that isn't Readable).
asg("assign-unreadable-category-split-absent", "A split naming a category this build doesn't know is unreadable and "
    "absent: no tab, and the sender pinned to it isn't pinned, so the receipt goes to Updates (P5-T2a; Swift leaves out a "
    "stored split whose payload doesn't decode).",
    splits=[split("shipping", {"kind": "category", "categories": ["receipt", "shipment"]}, 0.5)] + DEFAULTS,
    overrides=[("shop@example.test", "shipping")], sender="shop@example.test", subject="Your order", category="receipt")
asg("assign-unreadable-kind-split-absent", "A split of a source kind this build doesn't know (a newer device's) is "
    "absent: a sender pinned to it falls through to the splits it can read.",
    splits=[split("smart-folder", {"kind": "smartFolder"}, 0, also=True, title="Folder")] + DEFAULTS,
    overrides=[("news@example.test", "smart-folder")], sender="news@example.test", subject="Weekly", category="newsletter")

# MARK: mute-v1 and block-v1


def rule(id, name, conditions, actions, scope=None, enabled=True, labels=()):
    return {"id": id, "name": name, "isEnabled": enabled, "scope": scope or {"kind": "allAccounts"},
            "conditions": [{"field": f, "operator": o, "value": v} for f, o, v in conditions],
            "actions": list(actions), "labelIDs": list(labels)}


def account(id):
    return {"kind": "account", "accountID": id}


MUTE = ["skipInbox", "suppressNotification"]
BLOCK = ["moveToJunk", "suppressNotification"]
mute = []


def mt(id, doc, **input):
    mute.append({"id": id, "doc": doc, "input": input})


def msg(rfc=None, reply=None, refs=()):
    return {"rfcMessageID": rfc, "inReplyTo": reply, "references": list(refs)}


mt("mute-thread-rule", "Muting a thread: its root in its account, Skip Inbox and Suppress Notification.", op="rule",
   target={"kind": "thread", "rootMessageID": " <Root@X.com> ", "subject": "  Plans ", "accountID": "acc-work"})
mt("mute-thread-rule-no-subject", "A thread without a subject is named (No subject).", op="rule",
   target={"kind": "thread", "rootMessageID": "root@x.com", "subject": " ", "accountID": "acc-work"})
mt("mute-sender-rule", "Muting a sender: its address in every account.", op="rule",
   target={"kind": "sender", "address": " Anna <Anna@X.com> "})
THREAD_MUTE = rule("r1", "Muted: Plans", [("thread", "threadIs", "root@x.com")], MUTE, scope=account("acc-work"))
SENDER_MUTE = rule("r2", "Muted: anna@x.com", [("from", "emailIs", "anna@x.com")], MUTE)
mt("mute-target-thread", "A thread mute reads its subject back from the name.", op="target", rule=THREAD_MUTE)
mt("mute-target-thread-unprefixed-name", "A renamed thread mute's subject is its whole name.", op="target",
   rule=rule("r1", "Quiet please", [("thread", "threadIs", "<Root@X.com>")], MUTE, scope=account("acc-work")))
mt("mute-target-sender", "A sender mute's address is normalised.", op="target",
   rule=rule("r2", "Muted: x", [("from", "emailIs", "Anna@X.com")], MUTE))
mt("mute-target-disabled", "A disabled rule isn't a mute.", op="target",
   rule=rule("r2", "Muted: anna@x.com", [("from", "emailIs", "anna@x.com")], MUTE, enabled=False))
mt("mute-target-extra-action", "Mark as Read makes it the user's own rule.", op="target",
   rule=rule("r2", "Muted: anna@x.com", [("from", "emailIs", "anna@x.com")], MUTE + ["markAsRead"]))
mt("mute-target-missing-action", "Skip Inbox alone isn't a mute.", op="target",
   rule=rule("r2", "Muted: anna@x.com", [("from", "emailIs", "anna@x.com")], ["skipInbox"]))
mt("mute-target-label", "A rule that adds a label isn't a mute.", op="target",
   rule=rule("r2", "Muted: anna@x.com", [("from", "emailIs", "anna@x.com")], MUTE, labels=["l"]))
mt("mute-target-two-conditions", "Two conditions aren't a mute.", op="target",
   rule=rule("r2", "Muted", [("from", "emailIs", "anna@x.com"), ("subject", "contains", "x")], MUTE))
mt("mute-target-thread-all-accounts", "A thread mute is scoped to one account.", op="target",
   rule=rule("r1", "Muted: Plans", [("thread", "threadIs", "root@x.com")], MUTE))
mt("mute-target-sender-one-account", "A sender mute covers every account.", op="target",
   rule=rule("r2", "Muted: anna@x.com", [("from", "emailIs", "anna@x.com")], MUTE, scope=account("acc-work")))
mt("mute-target-domain", "A domain rule isn't a mute.", op="target",
   rule=rule("r2", "Muted: x.com", [("from", "domainIs", "x.com")], MUTE))
mt("mute-target-blank-value", "A blank condition value isn't a mute.", op="target",
   rule=rule("r2", "Muted:", [("from", "emailIs", "  ")], MUTE))
mt("mute-root-first-message", "The root is the first message's Message-ID, normalised.", op="root",
   messages=[msg("<Root@X.com>"), msg("<r2@x.com>", refs=["<other@x.com>"])])
mt("mute-root-from-references", "Without one, the newest message's first reference.", op="root",
   messages=[msg(None), msg("<r2@x.com>", refs=["<Root@X.com>", "<r1@x.com>"])])
mt("mute-root-empty-id-skipped", "An id that normalises to nothing is skipped.", op="root",
   messages=[msg("<>"), msg("<r2@x.com>", refs=["<root@x.com>"])])
mt("mute-root-none", "Neither: the conversation can't be muted.", op="root", messages=[msg(None), msg("<r2@x.com>")])
mt("mute-root-no-messages", "No messages: no root.", op="root", messages=[])
DUP_THREAD = rule("r0", "Muted: Plans again", [("thread", "threadIs", "<ROOT@x.com>")], MUTE, scope=account("acc-home"))
NOT_A_MUTE = rule("r3", "Archive news", [("from", "emailIs", "news@x.com")], ["skipInbox"])
DUP_SENDER = rule("r9", "Muted: anna@x.com", [("from", "emailIs", "ANNA@x.com")], MUTE)
RULES = [SENDER_MUTE, NOT_A_MUTE, THREAD_MUTE, DUP_SENDER, DUP_THREAD]
mt("mute-index-rules", "The index keeps the lowest rule id per account and root and per sender: threads, then senders.", op="index", rules=RULES)
mt("mute-thread-by-message-id", "A message whose own Message-ID is the muted root.", op="threadRule", rules=[THREAD_MUTE],
   messages=[msg("<root@x.com>")], accountID="acc-work")
mt("mute-thread-by-in-reply-to", "A reply naming the root in In-Reply-To.", op="threadRule", rules=[THREAD_MUTE],
   messages=[msg("<r2@x.com>", reply="<Root@X.com>")], accountID="acc-work")
mt("mute-thread-by-references", "A reply naming the root in References.", op="threadRule", rules=[THREAD_MUTE],
   messages=[msg("<r3@x.com>", refs=["<a@x.com>", "<root@x.com>"])], accountID="acc-work")
mt("mute-thread-other-account", "A thread mute in another account doesn't apply.", op="threadRule", rules=[THREAD_MUTE],
   messages=[msg("<root@x.com>")], accountID="acc-home")
mt("mute-thread-any-account", "Without an account, any account's thread mute applies.", op="threadRule", rules=[THREAD_MUTE],
   messages=[msg("<root@x.com>")])
mt("mute-thread-same-root-two-accounts", "One conversation muted in two accounts: each account finds its own mute.",
   op="threadRule", rules=[THREAD_MUTE, DUP_THREAD], messages=[msg("<root@x.com>")], accountID="acc-work")
mt("mute-thread-same-root-other-account", "The other account finds the other mute.",
   op="threadRule", rules=[THREAD_MUTE, DUP_THREAD], messages=[msg("<root@x.com>")], accountID="acc-home")
mt("mute-root-rule-in-account", "A root's mute in one account.", op="rootRule", rules=RULES, rootMessageID=" <Root@X.com> ",
   accountID="acc-work")
mt("mute-root-rule-any-account", "Without an account, the lowest-id mute of the root in any account.", op="rootRule", rules=RULES,
   rootMessageID="root@x.com")
mt("mute-root-rule-unmuted-account", "A root muted elsewhere isn't muted in a third account.", op="rootRule", rules=RULES,
   rootMessageID="root@x.com", accountID="acc-other")
mt("mute-thread-none", "A conversation that names no muted root.", op="threadRule", rules=RULES,
   messages=[msg("<new@x.com>", refs=["<older@x.com>"])], accountID="acc-work")
mt("mute-sender-match", "A sender mute matches in any case.", op="senderRule", rules=RULES, address=" ANNA@X.COM ")
mt("mute-sender-display-name", "The address inside a display name matches.", op="senderRule", rules=RULES, address="Anna <anna@x.com>")
mt("mute-sender-none", "A sender no mute names.", op="senderRule", rules=RULES, address="news@x.com")

block = []


def bl(id, doc, **input):
    block.append({"id": id, "doc": doc, "input": input})


bl("block-sender-rule", "Blocking a sender: Move to Junk and Suppress Notification, address lowercased.", op="rule",
   target={"kind": "sender", "value": "  Bob@X.com "}, scope={"kind": "allAccounts"})
bl("block-sender-rule-unwraps-display-name", "A sender with a display name stores the address inside it (EmailAddress.normalized, as Mute does), so the rule can match.", op="rule",
   target={"kind": "sender", "value": "Bob <Bob@X.com>"}, scope={"kind": "allAccounts"})
bl("block-domain-rule", "Blocking a domain strips leading @ signs.", op="rule",
   target={"kind": "domain", "value": "@X.com"}, scope=account("acc-work"))
bl("block-domain-rule-spaced-at-signs", "Spaces between the @ signs go too.", op="rule",
   target={"kind": "domain", "value": " @ @Mail.X.com "}, scope={"kind": "allAccounts"})
SENDER_BLOCK = rule("b2", "Blocked: bob@x.com", [("from", "emailIs", "bob@x.com")], BLOCK)
DOMAIN_BLOCK = rule("b5", "Blocked: x.com", [("from", "domainIs", "x.com")], BLOCK)
bl("block-is-sender-rule", "A factory-shaped sender rule is a block.", op="isBlockRule", rule=SENDER_BLOCK)
bl("block-is-domain-rule", "A factory-shaped domain rule is a block.", op="isBlockRule", rule=DOMAIN_BLOCK)
bl("block-is-disabled", "A disabled rule isn't a block.", op="isBlockRule",
   rule=rule("b2", "Blocked: bob@x.com", [("from", "emailIs", "bob@x.com")], BLOCK, enabled=False))
bl("block-is-junk-only", "Junk without Suppress Notification isn't a block.", op="isBlockRule",
   rule=rule("b2", "x", [("from", "emailIs", "bob@x.com")], ["moveToJunk"]))
bl("block-is-extra-action", "Junk plus Mark as Read is the user's own rule.", op="isBlockRule",
   rule=rule("b2", "x", [("from", "emailIs", "bob@x.com")], BLOCK + ["markAsRead"]))
bl("block-is-label", "Junk plus a label is the user's own rule.", op="isBlockRule",
   rule=rule("b2", "x", [("from", "emailIs", "bob@x.com")], BLOCK, labels=["l"]))
bl("block-is-recipients-field", "A recipients condition isn't a block.", op="isBlockRule",
   rule=rule("b2", "x", [("recipients", "emailIs", "bob@x.com")], BLOCK))
bl("block-is-subject", "A subject condition isn't a block.", op="isBlockRule",
   rule=rule("b2", "x", [("subject", "contains", "bob")], BLOCK))
bl("block-is-two-conditions", "Two conditions aren't a block.", op="isBlockRule",
   rule=rule("b2", "x", [("from", "emailIs", "bob@x.com"), ("from", "domainIs", "x.com")], BLOCK))
TWIN = rule("b1", "Blocked: Bob@X.com", [("from", "emailIs", "Bob@X.com")], BLOCK)
OTHER_SCOPE = rule("b3", "Blocked: bob@x.com", [("from", "emailIs", "bob@x.com")], BLOCK, scope=account("acc-work"))
RICHER = rule("b4", "Bob to junk, read", [("from", "emailIs", "bob@x.com")], BLOCK + ["markAsRead"])
DOMAIN_TWIN = rule("b6", "Blocked: @X.COM", [("from", "domainIs", "@X.COM")], BLOCK)
ALL = [SENDER_BLOCK, TWIN, OTHER_SCOPE, RICHER, DOMAIN_BLOCK, DOMAIN_TWIN]
bl("block-same-sender-twins", "Two devices blocked one sender: both rules, ids sorted; another scope and a richer rule aren't the same block.",
   op="sameRules", ruleID="b2", rules=ALL)
bl("block-same-domain-twins", "Domain twins compare normalised.", op="sameRules", ruleID="b6", rules=ALL)
bl("block-same-other-scope", "A block in one account is its own.", op="sameRules", ruleID="b3", rules=ALL)
bl("block-same-not-a-block", "A rule that isn't a block is only itself.", op="sameRules", ruleID="b4", rules=ALL)
bl("block-same-unknown-id", "An unknown id is only itself.", op="sameRules", ruleID="nope", rules=ALL)
SUB_DOMAIN_BLOCK = rule("b0", "Blocked: mail.x.com", [("from", "domainIs", "mail.x.com")], BLOCK)
TLD_BLOCK = rule("b7", "Blocked: test", [("from", "domainIs", "test")], BLOCK)
WORK_ONLY = rule("a1", "Blocked: amy@x.com", [("from", "emailIs", "amy@x.com")], BLOCK, scope=account("acc-work"))
bl("block-match-sender-before-domain", "A sender rule beats a domain rule.", op="match", rules=[DOMAIN_BLOCK, SENDER_BLOCK],
   sender="BOB@x.com", accountID="acc-home")
bl("block-match-domain", "A domain rule catches the domain.", op="match", rules=[DOMAIN_BLOCK, SENDER_BLOCK],
   sender="amy@x.com", accountID="acc-home")
bl("block-match-subdomain", "A domain rule catches its subdomains.", op="match", rules=[DOMAIN_BLOCK],
   sender="amy@mail.x.com", accountID="acc-home")
bl("block-match-not-a-suffix", "notx.com isn't x.com.", op="match", rules=[DOMAIN_BLOCK], sender="amy@notx.com", accountID="acc-home")
bl("block-match-lowest-id-across-depths", "Among domain matches the lowest id wins, whichever is more specific.", op="match",
   rules=[DOMAIN_BLOCK, SUB_DOMAIN_BLOCK], sender="amy@mail.x.com", accountID="acc-home")
bl("block-match-lowest-id-parent", "A parent domain with a lower id wins over a subdomain rule.", op="match",
   rules=[rule("a0", "Blocked: x.com", [("from", "domainIs", "x.com")], BLOCK), SUB_DOMAIN_BLOCK],
   sender="amy@mail.x.com", accountID="acc-home")
bl("block-match-top-level", "A rule for a top-level label catches everything under it.", op="match", rules=[TLD_BLOCK],
   sender="amy@shop.example.test", accountID="acc-home")
bl("block-match-scope", "A block in another account doesn't apply.", op="match", rules=[WORK_ONLY], sender="amy@x.com",
   accountID="acc-home")
bl("block-match-scope-same-account", "A block in this account applies.", op="match", rules=[WORK_ONLY], sender="amy@x.com",
   accountID="acc-work")
bl("block-match-twins-lowest-id", "Twin sender blocks: the lowest id.", op="match", rules=ALL, sender="bob@x.com", accountID="acc-home")
bl("block-match-not-a-block-ignored", "A richer rule isn't offered for Unblock.", op="match", rules=[RICHER], sender="bob@x.com",
   accountID="acc-home")
bl("block-match-no-at", "A sender without @ has no domain.", op="match", rules=[TLD_BLOCK], sender="test", accountID="acc-home")
bl("block-match-empty-sender", "An empty sender matches nothing.", op="match", rules=ALL, sender="  ", accountID="acc-home")
bl("block-match-sender-trimmed", "The sender is trimmed and lowercased.", op="match", rules=[SENDER_BLOCK], sender="  Bob@X.COM ",
   accountID="acc-home")
bl("block-match-display-name-sender", "A 'Name <address>' sender is its address.", op="match", rules=[SENDER_BLOCK],
   sender="Bob <Bob@X.com>", accountID="acc-home")
bl("block-match-stored-display-name-rule", "A sender block saved before senders were unwrapped ('bob <bob@x.com>') is found by its address, so Unblock can remove it.",
   op="match", rules=[rule("b8", "Blocked: bob <bob@x.com>", [("from", "emailIs", "bob <bob@x.com>")], BLOCK)],
   sender="bob@x.com", accountID="acc-home")

# MARK: notification-record-v1

record = []


def rec(id, doc, splits=None, overrides=(), policies=(("me@example.test", "important"),), enabled=True):
    record.append({"id": id, "doc": doc, "input": {
        "policies": [{"address": a, "policy": p} for a, p in policies],
        "splits": DEFAULTS if splits is None else splits,
        "overrides": [{"address": a, "target": t, "updatedAt": u} for a, t, u in overrides],
        "smartInboxEnabled": enabled,
    }})


T0 = "2026-11-01T09:00:00Z"
T1 = "2026-11-02T09:00:00Z"
T2 = "2026-11-03T09:00:00Z"
NEWS_ALSO = split("news-too", categories("newsletter"), 1.5, also=True, title="News too")

rec("record-defaults", "The default splits claim every category they hold; no pins.")
rec("record-no-splits", "No splits: nothing is claimed.", splits=[])
rec("record-smart-inbox-off", "Without Smart Inbox there's no Important tab: nothing claimed, nothing pinned, the policy kept.",
    enabled=False, overrides=[("anna@example.test", "important", T0)])
rec("record-also-show-in-important", "A category split also shown in Important claims nothing, and its categories stay decided.",
    splits=DEFAULTS + [NEWS_ALSO])
rec("record-first-category-split-decides", "Overlapping category splits: the first in order decides each category.",
    splits=[split("all-mail", categories("newsletter", "personal"), 2), split("news", categories("newsletter"), 1, also=True)])
rec("record-label-split-stops-claiming", "A label split may take any category after it, so nothing after it is claimed: "
    "only the Notifications bundle before it is.", splits=DEFAULTS + [split("label.trips", label("trips"), 1.5, title="Trips")])
rec("record-label-split-first", "A label split first: no category is claimed.", splits=DEFAULTS + [split("label.trips", label("trips"), 0)])
rec("record-filter-split-stops-claiming", "A filter split stops claiming too: Notifications and Newsletters before it are "
    "claimed, Updates after it isn't.",
    splits=DEFAULTS + [split("work-budget", flt(("domain", "work.test"), ("subjectContains", "budget")), 2.5, title="Work budget")])
rec("record-equal-positions-by-id", "Equal positions order by id, as the plan does.",
    splits=[split("zeta", categories("newsletter"), 1), split("alpha", categories("newsletter"), 1, also=True)])
rec("record-pins", "Pins to Important, to a split Important also shows, to a split it doesn't, and to a removed split.",
    splits=DEFAULTS + [NEWS_ALSO], overrides=[
        ("boss@work.test", "important", T0), ("digest@news.test", "news-too", T1), ("shop@store.test", "updates", T2),
        ("gone@old.test", "removed", T2)])
rec("record-pin-canonical", "Pinned senders are canonical: the address inside a display name, lowercased, and a Gmail "
    "address without its dots and +tag.",
    overrides=[("Anna <A.Nna+Lists@Googlemail.com>", "important", T0), ("Shop <Orders@Store.TEST>", "newsletters", T1)])
rec("record-policies", "Each account keeps its own policy under its canonical address; the splits and pins are shared.",
    policies=[("Me <Me@Example.test>", "important"), ("j.doe+x@gmail.com", "all"), ("quiet@example.test", "none")],
    overrides=[("boss@work.test", "important", T0)])
rec("record-policy-same-canonical-address", "Two rows for one canonical address: the later one wins.",
    policies=[("jdoe@gmail.com", "none"), ("J.Doe@gmail.com", "all")])
rec("record-no-accounts", "No accounts: an empty record.", policies=[])
rec("record-unreadable-split-absent", "A split this build can't read (here one naming an unknown category) is absent: "
    "it claims nothing, doesn't stop the category splits after it, and a pin to it is no pin (P5-T2a).",
    splits=[split("shipping", {"kind": "category", "categories": ["personal", "shipment"]}, 0)] + DEFAULTS,
    overrides=[("shop@example.test", "shipping", T1), ("anna@example.test", "important", T0)])

FILES = [
    {"file": "category-v1.json", "cases": category, "description":
        "SmartCategoryClassifier: the local category rules (sender, subject, headers, preview), the non-AI part of Smart Inbox triage. Captured from Swift; read by Tests/PlainpostCoreTests/SmartInboxRulesVectorTests.swift and by its Go twin notifyfilter.Classify (Services/PlainpostGo/core/policy/notifyfilter/vector_test.go)."},
    {"file": "split-validation-v1.json", "cases": validation, "description":
        "InboxSplit.validated: a split as it's saved (trimmed title, normalised filter values) or why it's refused. Captured from Swift; since P5-T2a the core's (ValidateInboxSplit): read by Services/PlainpostGo/core/policy/triage (ValidateSplit) and, through the C archive, Tests/PlainpostCoreBridgeTests/CoreSmartInboxRulesVectorTests.swift."},
    {"file": "split-assignment-v1.json", "cases": assignment, "description":
        "InboxSplitPlan: a message's split tab (returned reminder, sender overrides, written-in, then the splits in order) and whether Important shows it; a split this build can't read is absent (P5-T2a, the assign-unreadable cases, written by hand). Captured from Swift; since P5-T2a the core's: read by Services/PlainpostGo/core/policy/triage (NewPlan with ReferenceFacts), core/store/sqlite (the split SQL) and, through a store's reader core, Tests/PlainpostDBTests/CoreSplitAssignmentVectorTests.swift."},
    {"file": "mute-v1.json", "cases": mute, "description":
        "Mute: MuteRuleFactory's rules, which rules are mutes (MailRule.muteTarget), conversation roots, and MuteRuleIndex lookups. Captured from Swift; read by Tests/PlainpostCoreTests/SmartInboxRulesVectorTests.swift, and by Services/PlainpostGo/core/policy/triage (MakeMuteRule, MuteTargetOf, MuteRootMessageID, MuteIndex)."},
    {"file": "block-v1.json", "cases": block, "description":
        "Block: BlockRuleFactory's rules, which rules are blocks, twin blocks from two devices, and BlockRuleIndex lookups. Captured from Swift; read by Tests/PlainpostCoreTests/SmartInboxRulesVectorTests.swift, and by Services/PlainpostGo/core/policy/triage (MakeBlockRule, IsBlockRule, SameBlockRuleIDs, BlockIndex)."},
    {"file": "notification-record-v1.json", "cases": record, "description":
        "NotificationMailFilterRecord(policies:splits:overrides:smartInboxEnabled:): the notification extension's record from the splits, each account's policy with the categories that leave Important and the senders pinned in or out of it (sets sorted); a split this build can't read is absent (P5-T2a, record-unreadable-split-absent, written by hand). Captured from Swift; since P5-T2a the core's (NotificationFilterRecord): read by Services/PlainpostGo/core/policy/triage (NotificationRecord) and, through the C archive, Tests/PlainpostCoreBridgeTests/CoreSmartInboxRulesVectorTests.swift."},
]
