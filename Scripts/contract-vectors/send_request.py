"""send-request-v1 cases: the pending send request SendRequestPolicy.requestSend makes of a draft (Swift capture,
phase 4 plan P4-d3): who may ask, the risk flags in order, the score, the request ID, the draft hash it pins and the
payload members Swift's store writes. Go reads it in core/policy/sendrequest (the policy) and core/store/sqlite
(the payload a core-written request carries).
"""

FAMILY = "send-request-v1"

cases = []

USER = {"id": "local-user", "kind": "user", "requestSend": True}
AGENT = {"id": "claude-desktop", "kind": "mcpAgent", "requestSend": True}


def draft(**overrides):
    base = {
        "id": "drf_vector",
        "accountID": "acc_vector",
        "from": "me@example.com",
        "to": ["you@example.com"],
        "cc": [],
        "bcc": [],
        "subject": "Lunch on Friday",
        "bodyPlain": "Shall we meet at noon?",
        "createdBy": "local-user",
        "aiGenerated": False,
        "attachments": [],
    }
    base.update(overrides)
    return base


def c(id, doc, d=None, actor=USER, reason=None):
    entry = {"draft": d or draft(), "actor": actor}
    if reason is not None:
        entry["reason"] = reason
    cases.append({"id": id, "doc": doc, "input": entry})


c("user-plain", "The user's own plain reply has no flags: score 0.")
c("user-with-reason", "The reason is kept as given.", reason="Direct reply authorized in Plainpost browser extension")
c("agent", "Anyone but the user is an agent's request.", actor=AGENT, reason="Reply drafted by the assistant")
c("cli-actor", "A CLI actor isn't the user.", actor={"id": "plainpost-cli", "kind": "cli", "requestSend": True})
c("system-actor", "A system actor isn't the user.", actor={"id": "plainpost-service", "kind": "system", "requestSend": True})
c("not-allowed", "An actor without requestSend is refused.", actor={"id": "reader-agent", "kind": "mcpAgent", "requestSend": False})
c("user-not-allowed", "The permission decides, not the kind.", actor={"id": "local-user", "kind": "user", "requestSend": False})
c("ai-body", "An AI-written body.", draft(aiGenerated=True))
c("bcc", "A Bcc recipient.", draft(bcc=["hidden@example.com"]))
c("empty-subject", "An empty subject.", draft(subject=""))
c("blank-subject", "Whitespace and newlines only is empty.", draft(subject=" \t\r\n "))
c("nbsp-subject", "A no-break space is whitespace.", draft(subject=" "))
c("ideographic-space-subject", "U+3000 is whitespace.", draft(subject="　"))
c("zero-width-subject", "Foundation counts U+200B as whitespace too: empty.", draft(subject="​"))
c("five-recipients", "Five recipients aren't many.", draft(to=["a@example.com", "b@example.com", "c@example.com"], cc=["d@example.com"], bcc=["e@example.com"]))
c("six-recipients", "Six are many, across To, Cc and Bcc.", draft(to=["a@example.com", "b@example.com", "c@example.com"], cc=["d@example.com", "f@example.com"], bcc=["e@example.com"]))
c("attachment", "An attachment.", draft(attachments=[{"id": "att1", "filename": "notes.txt", "mimeType": "text/plain", "data": "aGk="}]))
c("https-link", "An https link is suspicious.", draft(bodyPlain="See https://example.com/x"))
c("http-uppercase", "Matching folds case.", draft(bodyPlain="Visit HTTP://EXAMPLE.COM"))
c("punycode", "An xn-- label is suspicious.", draft(bodyPlain="Go to xn--80ak6aa92e.com"))
c("at-http", "@http is suspicious.", draft(bodyPlain="user@http"))
c("bare-domain", "A bare domain isn't a link.", draft(bodyPlain="See example.com"))
c("link-only-in-markdown", "Only the plain body is read.", draft(bodyPlain="See the page", bodyMarkdown="See [the page](https://example.com)"))
c("everything", "Every flag at once: 7 × 15 caps at 100.",
  draft(aiGenerated=True, subject=" ", to=["a@example.com", "b@example.com", "c@example.com", "d@example.com", "e@example.com"],
        bcc=["f@example.com"], bodyPlain="https://example.com",
        attachments=[{"id": "att1", "filename": "a.pdf", "mimeType": "application/pdf", "data": "JVBERi0="}]),
  actor=AGENT)
c("six-flags", "Six flags score 90.",
  draft(aiGenerated=True, subject="", bcc=["f@example.com"], bodyPlain="https://example.com",
        attachments=[{"id": "att1", "filename": "a.pdf", "mimeType": "application/pdf", "data": "JVBERi0="}]),
  actor=AGENT)
c("reply-draft", "A reply's threading fields go into the hash, not the flags.",
  draft(id="drf_browser_1", sourceThreadID="thr_1", inReplyTo="<a@example.com>", references=["<z@example.com>", "<a@example.com>"],
        recipientNames={"you@example.com": "You"}, bodyMarkdown="Shall we *meet* at noon?"))

FILES = [
    {"file": "request-send-v1.json", "cases": cases, "description":
        "SendRequestPolicy.requestSend (Sources/PlainpostCore/SendPolicy.swift): the pending request a draft's send "
        "request starts as. Input: the draft in Swift's Draft encoding, the actor (id, kind, requestSend) and the "
        "reason. Expect: refused (permission_denied) or the request: its id (srq_<draft id>), draftID, requestedBy, "
        "status, requestedDraftHash (Draft.contentHash), riskFlags in order, riskScore, reason, expiresAfterSeconds "
        "(from now) and payloadKeys (the members Swift's JSONEncoder writes into send_requests.payload_json). "
        "Captured from Swift; readers: Tests/PlainpostCoreTests/SendRequestVectorTests.swift, "
        "Services/PlainpostGo/core/policy/sendrequest/vector_test.go and "
        "Services/PlainpostGo/core/store/sqlite/send_request_vector_test.go (the payload)."},
]
