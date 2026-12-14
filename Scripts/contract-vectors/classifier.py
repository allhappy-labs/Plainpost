"""classifier-v1 cases: the category a synced message gets at import, from its headers and body, and the account
verification mail import deletes (Swift capture, Spec A phase 4, decision 9). SmartCategoryClassifier's rules on
ready inputs are smart-inbox-rules-v1/category-v1; these cases pin what import feeds it.
"""

FAMILY = "classifier-v1"

imports = []


def i(id, doc, sender, subject, body, headers=""):
    imports.append({"id": id, "doc": doc, "input": {"from": sender, "subject": subject, "headers": headers, "body": body}})


CRLF = "\r\n"

# People
i("person-plain", "A person's plain mail is personal.", "anna@example.test", "Dinner?", "Are you free on Friday?")
i("person-dotted", "A dotted local part looks like a person.", "anna.berg@example.test", "Photos", "Here are the photos from Sunday.")
i("person-short-local", "A two-letter local part isn't personal: unknown.", "ab@example.test", "Hi", "Quick question.")
i("person-digits-local", "Digits in the local part: unknown.", "anna2026@example.test", "Hi", "Hello there.")
i("person-auto-submitted-no", "Auto-Submitted: no is a person's mail.", "anna@example.test", "Hi", "Hello.", "Auto-Submitted: no" + CRLF)

# Notifications
i("noreply-sender", "A no-reply sender is a notification.", "no-reply@shop.example", "Your account", "Welcome to the shop.")
i("notifications-sender", "notifications@ is a notification.", "notifications@github.com", "[repo] New issue", "Someone opened an issue.", "List-Unsubscribe: <mailto:unsub@github.com>" + CRLF)
i("auto-submitted-header", "Auto-Submitted: auto-generated is a notification.", "calendar@example.test", "Reminder", "Meeting at 10.", "Auto-Submitted: auto-generated" + CRLF)
i("auto-submitted-folded-case", "Header names fold case; a folded value still counts.", "calendar@example.test", "Reminder", "Meeting at 10.", "auto-submitted:" + CRLF + " auto-replied" + CRLF)
i("verification-code-noreply", "A verification code from a no-reply sender is a notification.", "noreply@accounts.example", "Your verification code", "Your verification code is 482913. It expires in 10 minutes.")
i("verification-code-person-like", "A code from a person-like sender is personal: only the sender and headers decide.", "security-team@bank.example", "Verification code", "Use 482913 to sign in.")
i("verification-code-security", "security@ isn't human-like: unknown.", "security@bank.example", "Verification code", "Use 482913 to sign in.")

# Receipts
i("receipt-subject", "Receipt in the subject.", "orders@shop.example", "Your receipt from Shop", "Thanks for your order.")
i("invoice-subject", "Invoice in the subject.", "billing@service.example", "Invoice #1234", "Your invoice is attached.")
i("order-confirmation-body", "Order confirmation in the body preview.", "shop@store.example", "Thanks!", "Order Confirmation\n\nItem: Socks")
i("receipt-beats-list", "A receipt with List-Unsubscribe is a receipt.", "orders@shop.example", "Receipt for order 55", "Total 12 EUR", "List-Unsubscribe: <https://shop.example/u>" + CRLF)
i("order-confirmation-in-html-preview", "HTML in the plain part: the preview's text decides.", "store@shop.example", "Thanks", "<html><body><p>Order confirmation</p><p>Item: Socks</p></body></html>")
i("order-confirmation-after-link", "A link before the wording is left out of the preview, the wording stays.", "store@shop.example", "Thanks", "https://shop.example/track?id=1 order confirmation")

# Newsletters
i("list-unsubscribe", "List-Unsubscribe makes a newsletter.", "news@paper.example", "This week", "Top stories.", "List-Unsubscribe: <https://paper.example/u?x=1>, <mailto:u@paper.example>" + CRLF)
i("list-unsubscribe-folded", "A folded List-Unsubscribe still counts.", "digest@paper.example", "This week", "Top stories.", "List-Unsubscribe:" + CRLF + "\t<https://paper.example/u>" + CRLF)
i("list-unsubscribe-empty", "An empty List-Unsubscribe is no header.", "digest@paper.example", "This week", "Top stories.", "List-Unsubscribe:" + CRLF)
i("precedence-bulk", "Precedence: bulk makes a newsletter.", "digest@paper.example", "Weekly digest", "Stories.", "Precedence: bulk" + CRLF)
i("precedence-list", "Precedence: list isn't bulk.", "digest@paper.example", "Weekly digest", "Stories.", "Precedence: list" + CRLF)
i("precedence-bulk-uppercase", "Values fold case.", "digest@paper.example", "Weekly digest", "Stories.", "PRECEDENCE: BULK" + CRLF)
i("list-id-only", "List-Id alone doesn't decide.", "anna@example.test", "Meeting notes", "Notes attached.", "List-Id: <team.lists.example>" + CRLF)
i("view-in-browser-newsletter", "The preview drops a View in browser line; the header decides.", "news@paper.example", "Issue 12", "View in browser\nHello reader", "List-Unsubscribe: <https://paper.example/u>" + CRLF)
i("dkim-continuation-not-a-field", "A folded DKIM h= tag naming List-Unsubscribe isn't the header.", "anna@example.test", "Hi", "Hello.", "DKIM-Signature: v=1; a=rsa-sha256;" + CRLF + " h=From:List-Unsubscribe:Subject;" + CRLF)

# Unknown
i("system-sender", "system@ is automated but not a notification sender: unknown.", "system@host.example", "Disk usage", "Disk is 90% full.")
i("empty-body", "An empty body.", "anna@example.test", "(No subject)", "")

verification = []

VID = "<plainpost-account-verification-1b4e28ba-2d1f-4c3a-9f0e-6a7b8c9d0e1f@local.plainpost>"


def header(sender="<me@example.test>", subject="Plainpost account verification", message_id=VID, marker="v1", extra=""):
    lines = []
    if sender is not None:
        lines.append("From: " + sender)
    lines.append("To: <me@example.test>")
    if subject is not None:
        lines.append("Subject: " + subject)
    if message_id is not None:
        lines.append("Message-ID: " + message_id)
    if marker is not None:
        lines.append("X-Plainpost-Account-Verification: " + marker)
    lines.append("Content-Type: text/plain; charset=utf-8")
    return CRLF.join(lines) + CRLF + extra + CRLF


def v(id, doc, hdr, body="Testing local SMTP credentials.", account="me@example.test"):
    verification.append({"id": id, "doc": doc, "input": {"header": hdr, "body": body, "accountEmail": account}})


v("verification-exact", "The message Plainpost sends to check SMTP is recognised.", header())
v("verification-trailing-crlf", "SMTP DATA's one trailing CRLF is dropped.", header(), body="Testing local SMTP credentials.\r\n")
v("verification-trailing-lf", "One trailing LF is dropped.", header(), body="Testing local SMTP credentials.\n")
v("verification-two-line-endings", "Only one line ending is dropped.", header(), body="Testing local SMTP credentials.\r\n\r\n")
v("verification-body-differs", "Another body isn't ours.", header(), body="Testing local SMTP credentials")
v("verification-uppercase-message-id", "The Message-ID compares case-insensitively.", header(message_id=VID.upper()))
v("verification-bad-uuid", "The Message-ID must hold a UUID.", header(message_id="<plainpost-account-verification-not-a-uuid@local.plainpost>"))
v("verification-uuid-without-hyphens", "A UUID without hyphens isn't one.", header(message_id="<plainpost-account-verification-1b4e28ba2d1f4c3a9f0e6a7b8c9d0e1f@local.plainpost>"))
v("verification-other-domain", "Another Message-ID domain isn't ours.", header(message_id=VID.replace("local.plainpost", "example.test")))
v("verification-from-other-account", "From another address isn't this account's check.", header(sender="<other@example.test>"))
v("verification-from-display-name", "A display name and case around the address are fine.", header(sender="Me <ME@Example.test>"))
v("verification-from-bare", "A bare From address.", header(sender="me@example.test"))
v("verification-account-case", "The account address compares lowercased.", header(), account="Me@Example.test")
v("verification-subject-differs", "The subject must be exact.", header(subject="plainpost account verification"))
v("verification-marker-missing", "Without the marker header it isn't ours.", header(marker=None))
v("verification-marker-uppercase", "The marker value compares case-insensitively.", header(marker="V1"))
v("verification-marker-other", "Another marker version isn't ours.", header(marker="v2"))
v("verification-no-message-id", "No Message-ID: not ours.", header(message_id=None))
v("verification-folded-subject", "A folded subject joins with one space.", header(subject="Plainpost account" + CRLF + " verification"))
v("verification-header-name-case", "Header names fold case.", header().replace("Subject:", "SUBJECT:").replace("X-Plainpost-Account-Verification", "x-plainpost-account-verification"))
v("verification-first-field-wins", "The first Message-ID field is read.", header(extra="Message-ID: <other@example.test>" + CRLF))
v("verification-lf-header", "LF-only header lines.", header().replace(CRLF, "\n"))

FILES = [
    {"file": "import-category-v1.json", "cases": imports, "description":
        "The category import gives a synced message (IMAPSyncService.downloadMessage): From mailbox and Subject as "
        "parsed, the List-Unsubscribe, Precedence and Auto-Submitted header values (IMAPMessageParser.headerValue: "
        "first field, case-insensitive name, folded lines joined with one space, empty is absent) and the preview "
        "(MailPreviewNormalizer of the trimmed plain body) go through SmartCategoryClassifier. Input: from (a bare "
        "address) and subject (plain text) as the parser returns them, headers (raw extra header lines, CRLF), body "
        "(the text/plain UTF-8 body). Expect: category and the preview. Captured from Swift's importer, which phase 4 "
        "deleted (P4-g): the Go core is the only implementation; reader: "
        "Services/PlainpostGo/core/mail/classify/vector_test.go."},
    {"file": "verification-v1.json", "cases": verification, "description":
        "AccountVerificationMessage.recognizes: the SMTP check message Plainpost sends itself, which import deletes "
        "instead of storing (IMAPSyncService.downloadMessage). Input: the raw header block, the decoded plain body "
        "and the account address. Captured from Swift's importer, which phase 4 deleted (P4-g); reader: "
        "Services/PlainpostGo/core/mail/classify/vector_test.go."},
]
