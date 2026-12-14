"""draft-render-v1 cases: the outgoing message the apps build from a draft (DraftRenderer.render), the Markdown
profile it renders (MarkdownEmailRenderer) and the mailbox header forms (MailboxHeaderFormat). Swift capture,
Spec A phase 4, decision 13: the Go port in core/mail/compose has to match these bytes exactly.
"""
import base64

FAMILY = "draft-render-v1"

CRLF = "\r\n"
STABLE = "Thu, 08 Jul 2026 20:00:00 +0000"
NOW = "2026-11-08T09:30:05Z"


def b64(data):
    return base64.b64encode(data).decode("ascii")


PNG = bytes.fromhex(
    "89504e470d0a1a0a0000000d4948445200000001000000010806000000"
    "1f15c4890000000d49444154789c6360f8cf00000301010018dd8db40000000049454e44ae426082"
)
PDF = b"%PDF-1.4\n1 0 obj << /Type /Catalog >> endobj\ntrailer << /Root 1 0 R >>\n%%EOF\n"
ICS = (
    "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:1@example.test\r\nSUMMARY:Lunch\r\n"
    "DTSTART:20261110T120000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
).encode()


def draft(**fields):
    base = {
        "id": "draft-1",
        "from": "me@example.test",
        "to": ["anna@example.test"],
        "subject": "Hello",
        "bodyPlain": "Hi Anna,\nSee you soon.",
    }
    base.update(fields)
    return base


def att(id, filename, mime, data):
    return {"id": id, "filename": filename, "mimeType": mime, "data": b64(data)}


renders = []


def r(id, doc, d, dateHeader=None, now=None):
    case = {"draft": d}
    if now is not None:
        case["now"] = now
    else:
        case["dateHeader"] = dateHeader or STABLE
    renders.append({"id": id, "doc": doc, "input": case})


# Plain text
r("plain-minimal", "A plain draft: text/plain, the header order, Message-ID from the draft ID.", draft())
r("plain-now-date", "Date from the clock: RFC 5322 in UTC (+0000), English names.", draft(), now=NOW)
r("plain-now-date-single-digit-day", "The day of month is two digits.", draft(), now="2027-01-03T00:00:00Z")
r("plain-stable-save-date", "Node save_draft's fixed Date, the same on every retry.", draft(id="draft-save"), dateHeader=STABLE)
r("plain-empty-body", "An empty body: the header block, a blank line and nothing.", draft(bodyPlain=""))
r("plain-line-endings-crlf", "CRLF, LF and bare CR all go out as CRLF.", draft(bodyPlain="one\r\ntwo\nthree\rfour"))
r("plain-very-long-line-qp", "A 1200-character ASCII line passes 998: quoted-printable, soft breaks at 76.", draft(bodyPlain="x" * 1200))
r("plain-unicode-body-qp", "A UTF-8 body is quoted-printable: 7-bit on the wire.", draft(bodyPlain="Grüße aus Köln 🇩🇪 — до встречи"))
r("plain-dot-lines", "Lines starting with a dot aren't stuffed here (SMTP does that); 7bit, CRLF.", draft(bodyPlain=".\n..hidden\n."))
r("plain-empty-subject", "An empty subject is still a Subject header.", draft(subject=""))
r("plain-subject-trailing-spaces", "An ASCII subject is written as is, spaces kept.", draft(subject="  spaced  "))
r("plain-long-ascii-subject", "A long ASCII subject isn't folded.", draft(subject="A very long subject line " * 5))
r("plain-from-trimmed", "Addresses are trimmed (EmailAddress).", draft(**{"from": "  me@example.test \n", "to": [" anna@example.test\t"]}))

# Recipients and names
r("to-several", "Several To addresses on one line.", draft(to=["anna@example.test", "ben@example.test", "cleo@example.test"]))
r("to-many-unnamed-no-fold", "Unnamed lists are one line however long.", draft(to=[f"person{n}@example.test" for n in range(12)]))
r("cc-after-mime-version", "Cc comes after MIME-Version.", draft(cc=["ben@example.test", "cleo@example.test"]))
r("bcc-envelope-only", "Bcc is in the envelope only, never a header.", draft(bcc=["secret@example.test"]))
r("bcc-only", "A Bcc-only draft has an empty To header.", draft(to=[], bcc=["secret@example.test"]))
r("envelope-order", "Envelope: To, Cc, Bcc, duplicates kept.", draft(to=["a@example.test"], cc=["b@example.test", "a@example.test"], bcc=["c@example.test"]))
r("name-ascii", "A named recipient: Name <address>.", draft(recipientNames={"anna@example.test": "Anna Berg"}))
r("name-key-case", "Names key on the lowercased address.", draft(to=["Anna@Example.test"], recipientNames={"ANNA@example.TEST": "Anna Berg"}))
r("name-specials-quoted", "A name with a comma is quoted.", draft(recipientNames={"anna@example.test": "Berg, Anna"}))
r("name-quote-backslash-escaped", "Quotes and backslashes in a name are escaped.", draft(recipientNames={"anna@example.test": 'Anna "The \\ Boss" Berg'}))
r("name-dot-quoted", "A dot isn't atext: quoted.", draft(recipientNames={"anna@example.test": "Anna B. Berg"}))
r("name-unicode-encoded", "A non-ASCII name goes as RFC 2047 words.", draft(recipientNames={"anna@example.test": "Jürgen Müller"}))
r("name-long-unicode-folds", "A long non-ASCII name splits into words and folds the line.", draft(recipientNames={"anna@example.test": "Ännchen von Thäringen-Großmünster und Söhne GmbH & Co. KG"}))
r("name-equals-address", "A name that is just the address is dropped.", draft(recipientNames={"anna@example.test": "ANNA@example.test"}))
r("name-blank-dropped", "A blank name is dropped.", draft(recipientNames={"anna@example.test": "  \n "}))
r("name-control-chars-cleaned", "Line breaks and tabs in a name become one space.", draft(recipientNames={"anna@example.test": "Anna\r\n\tBerg"}))
r("name-for-other-address-ignored", "A name for an address not on the draft is ignored.", draft(recipientNames={"zed@example.test": "Zed"}))
r("name-in-recipient-legacy", "An older draft's 'Name <address>' recipient keeps its name; the envelope is bare.", draft(to=['"Berg, Anna" <anna@example.test>']))
r("name-draft-beats-legacy", "The draft's name wins over one in the recipient.", draft(to=["Old Name <anna@example.test>"], recipientNames={"anna@example.test": "New Name"}))
r("name-legacy-key-by-bare", "A legacy recipient finds the draft's name by its bare address.", draft(to=["Old <anna@example.test>"], recipientNames={"anna@example.test": "Anna"}))
r("from-named", "A From with a name is written the same way.", draft(**{"from": "Me Myself <me@example.test>"}))
r("from-unicode-name", "A non-ASCII From name is encoded.", draft(**{"from": "Zoë <me@example.test>"}))
r("named-list-folds", "A named list longer than 78 folds between mailboxes.", draft(
    to=["anna@example.test", "ben@example.test", "cleo@example.test"],
    recipientNames={"anna@example.test": "Anna Berg", "ben@example.test": "Ben Carter", "cleo@example.test": "Cleo Dubois"}))
r("named-cc-folds", "Cc folds the same way.", draft(
    cc=["anna@example.test", "ben@example.test", "cleo@example.test", "dan@example.test"],
    recipientNames={"ben@example.test": "Ben Carter-Longname", "dan@example.test": "Dan Ünal"}))
r("name-emoji-zwj", "ZWJ is a format character: cleaning makes it a space.", draft(recipientNames={"anna@example.test": "Anna 👩‍💻"}))

# Subjects
r("subject-unicode-short", "A non-ASCII subject: one encoded word.", draft(subject="Grüße"))
r("subject-unicode-long", "A long non-ASCII subject folds into several words.", draft(subject="Einladung zur Weihnachtsfeier — Glühwein, Plätzchen und Überraschungen für alle Mitarbeiter"))
r("subject-cjk", "CJK subject: 3-byte characters never split.", draft(subject="会議の議事録と来週の予定についてのお知らせです。よろしくお願いします"))
r("subject-emoji-graphemes", "Emoji clusters (flags, ZWJ families) never split across words.", draft(subject="Trip 🇩🇪🇫🇷🇮🇹🇪🇸 with 👨‍👩‍👧‍👦 and 👍🏽 " * 3))
r("subject-combining-marks", "A base letter and its combining marks stay together.", draft(subject="é" * 40))
r("subject-mixed-ascii-first", "Mostly ASCII with one accent: the whole subject is encoded.", draft(subject="Re: Meeting notes from the café on Tuesday afternoon about the budget"))
r("subject-re-unicode", "A reply prefix is part of the encoded text.", draft(subject="Re: Привет"))

# Threading headers
r("reply-in-reply-to", "In-Reply-To and References after the address headers.", draft(subject="Re: Hello", inReplyTo="<orig@mail.example>", references=["<root@mail.example>", "<orig@mail.example>"]))
r("references-dedup", "References drop repeats, first kept.", draft(references=["<a@x>", "<b@x>", "<a@x>"]))
r("references-fold", "A long References folds before 78 characters.", draft(references=[f"<message-{n}-0123456789@mail.example.com>" for n in range(6)]))
r("references-single-long", "One reference longer than 78 stays on the first line.", draft(references=["<" + "a" * 90 + "@mail.example.com>"]))
r("in-reply-to-only", "In-Reply-To without References.", draft(inReplyTo="<orig@mail.example>"))
# PRV-9: the draft ID and the Date header are checked before they reach the headers and boundaries
r("draft-id-crlf", "A draft ID with CR LF would start a header: refused.", draft(id="d\r\nBcc: evil@example.test"))
r("draft-id-quote", "A quote in the draft ID would end the boundary parameter: refused.", draft(id='d"x', bodyMarkdown="**hi**"))
r("draft-id-angle", "A > in the draft ID would end the Message-ID: refused.", draft(id="d>x"))
r("draft-id-space", "A space in the draft ID: refused.", draft(id="d x"))
r("draft-id-nbsp", "A no-break space is a separator: refused.", draft(id="d\u00a0x"))
r("draft-id-at", "An @ in the draft ID would split the Message-ID: refused.", draft(id="d@x"))
r("draft-id-local-message-letters", "An AI draft of a message in a non-ASCII folder keeps its letters.", draft(id="drf_ai_msg_acc_1_entw\u00fcrfe-3619a1d05b1f_1_2"))
r("draft-id-uuid", "The apps' drf_<uuid> IDs render.", draft(id="drf_0e1f2a3b-4c5d-6e7f-8091-a2b3c4d5e6f7"))
r("date-header-crlf", "A Date header with CR LF: refused.", draft(), dateHeader="Thu, 08 Jul 2026 20:00:00 +0000\r\nBcc: evil@example.test")
r("date-header-trailing-newline", "A trailing line feed is not part of a date.", draft(), dateHeader="Thu, 08 Jul 2026 20:00:00 +0000\n")
r("date-header-free-text", "Anything but the RFC 5322 form the apps write is refused.", draft(), dateHeader="tomorrow")
r("in-reply-to-invalid", "An In-Reply-To without brackets is refused.", draft(inReplyTo="orig@mail.example"))
r("in-reply-to-space", "A Message-ID with a space is refused.", draft(inReplyTo="<orig @mail.example>"))
r("in-reply-to-nbsp", "A no-break space is whitespace for the check.", draft(inReplyTo="<orig x@mail.example>"))
r("in-reply-to-vertical-tab-inside", "A vertical tab inside is whitespace.", draft(inReplyTo="<orig\u000bx@mail.example>"))
r("in-reply-to-trailing-line-separator", "A trailing U+2028 after the bracket.", draft(inReplyTo="<orig@mail.example> "))
r("in-reply-to-trailing-vertical-tab", "A trailing vertical tab after the bracket.", draft(inReplyTo="<orig@mail.example>\u000b"))
r("in-reply-to-too-long", "Over 900 bytes is refused.", draft(inReplyTo="<" + "a" * 900 + "@x>"))
r("in-reply-to-crlf", "CR or LF in a Message-ID is refused.", draft(inReplyTo="<a@x>\r\nBcc: evil@x"))
r("references-invalid", "One bad reference refuses the draft.", draft(references=["<a@x>", "b@x"]))
r("forward-quoted", "A forward's quoted body (no threading headers).", draft(subject="Fwd: Plans", bodyPlain="FYI\n\n> Original line one\n>\n> Original line two"))

# Validation
r("no-recipients", "No recipients at all is refused.", draft(to=[]))
r("too-many-recipients", "More than 256 recipients is refused.", draft(to=[f"p{n}@example.test" for n in range(200)], cc=[f"q{n}@example.test" for n in range(57)]))
r("max-recipients", "Exactly 256 recipients is fine.", draft(to=[f"p{n}@example.test" for n in range(256)]))
r("subject-crlf", "A line break in the subject is refused.", draft(subject="Hello\nBcc: evil@example.test"))
r("subject-cr", "A bare CR in the subject is refused.", draft(subject="Hello\rthere"))
r("subject-line-separator-allowed", "U+2028 isn't CR or LF: it is encoded.", draft(subject="Hello there"))
r("recipient-crlf", "A line break inside a recipient is refused.", draft(to=["anna@example.test\r\nX: y"]))
r("attachment-bad-mime", "An attachment with an invalid MIME type is refused.", draft(attachments=[att("a1", "a.txt", "text", b"x")]))
r("attachment-bad-filename", "A slash in a filename is refused.", draft(attachments=[att("a1", "dir/a.txt", "text/plain", b"x")]))
r("attachment-duplicate-id", "Two attachments with one ID are refused.", draft(attachments=[att("a1", "a.txt", "text/plain", b"x"), att("a1", "b.txt", "text/plain", b"y")]))
r("attachment-too-many", "More than 10 attachments are refused.", draft(attachments=[att(f"a{n}", f"{n}.txt", "text/plain", b"x") for n in range(11)]))
r("attachment-dot-filename", "A filename of '..' is refused.", draft(attachments=[att("a1", "..", "text/plain", b"x")]))
r("attachment-empty-data", "An empty attachment is fine: an empty base64 body.", draft(attachments=[att("a1", "empty.txt", "text/plain", b"")]))

# Attachments
r("attachment-pdf", "A PDF: multipart/mixed with the text part first.", draft(attachments=[att("a1", "Plan.pdf", "application/pdf", PDF)]))
r("attachment-several-types", "PNG, calendar and binary attachments in order.", draft(attachments=[
    att("a1", "photo.png", "image/png", PNG),
    att("a2", "invite.ics", "text/calendar", ICS),
    att("a3", "blob.bin", "application/octet-stream", bytes(range(256))),
]))
r("attachment-unicode-filename-rfc2231", "A non-ASCII filename: RFC 2047 words in name=, RFC 2231 filename*=UTF-8''.", draft(attachments=[att("a1", "Rechnung März 2026 – Kopie.pdf", "application/pdf", PDF)]))
r("attachment-quote-filename", "A quote in a filename is backslash-escaped.", draft(attachments=[att("a1", 'say "hi".txt', "text/plain", b"hi")]))
r("attachment-emoji-filename", "An emoji filename: encoded, never raw UTF-8.", draft(attachments=[att("a1", "🎉 party.png", "image/png", PNG)]))
r("attachment-long-base64-wrapped", "A 3000-byte attachment: base64 in CRLF lines of 76.", draft(attachments=[att("a1", "big.bin", "application/octet-stream", bytes((n * 7) % 256 for n in range(3000)))]))
r("attachment-mime-params-case", "The MIME type is written as given.", draft(attachments=[att("a1", "x.vcf", "Text/X-vCard", b"BEGIN:VCARD\r\nEND:VCARD\r\n")]))
r("attachment-image-not-inline", "An image is an attachment, never inline: no Content-ID.", draft(bodyMarkdown="See the photo", bodyPlain="See the photo", attachments=[att("img1", "inline.png", "image/png", PNG)]))
r("attachment-with-reply", "A reply with an attachment keeps the threading headers.", draft(subject="Re: Hello", inReplyTo="<orig@mail.example>", references=["<orig@mail.example>"], attachments=[att("a1", "a.txt", "text/plain", b"note")]))
r("attachment-empty-body", "An empty body with an attachment.", draft(bodyPlain="", attachments=[att("a1", "a.txt", "text/plain", b"note")]))

# Markdown (multipart/alternative)
r("markdown-alternative", "A Markdown draft: multipart/alternative, plain then HTML.", draft(bodyMarkdown="Hi **Anna**,\n\nSee [the plan](https://example.test/plan).", bodyPlain="Hi Anna,\n\nSee the plan <https://example.test/plan>."))
r("markdown-empty", "An empty Markdown body still sends both parts.", draft(bodyMarkdown="", bodyPlain=""))
r("markdown-with-attachments", "Markdown with attachments: mixed around alternative.", draft(bodyMarkdown="- one\n- two", bodyPlain="- one\n- two", attachments=[att("a1", "a.txt", "text/plain", b"note"), att("a2", "Plan.pdf", "application/pdf", PDF)]))
r("markdown-reply-quote", "A reply with a quote renders a blockquote.", draft(subject="Re: Hello", inReplyTo="<orig@mail.example>", references=["<orig@mail.example>"],
    bodyMarkdown="Sounds good.\n\nOn Monday Anna wrote:\n> Shall we meet?\n> > Earlier: maybe Tuesday\n>\n> Thanks", bodyPlain="Sounds good."))
r("markdown-plain-differs", "The plain part is bodyPlain as given, not derived from the Markdown.", draft(bodyMarkdown="*Different*", bodyPlain="Plain version"))
r("markdown-unicode-subject-names", "Markdown with an encoded subject and named recipients.", draft(subject="Über das Projekt", bodyMarkdown="Grüße", bodyPlain="Grüße",
    cc=["ben@example.test"], recipientNames={"anna@example.test": "Anna Ünal", "ben@example.test": "Ben"}))
r("markdown-link-ampersand", "A link with & in its query.", draft(bodyMarkdown="[search](https://example.test/s?a=1&b=2)", bodyPlain="search"))

# Transfer encodings (RFC 2045): every part states one; text is 7bit or quoted-printable, lines end in CRLF.
r("plain-ascii-7bit-crlf", "Pure ASCII with short lines: 7bit, LF made CRLF, a trailing line ending kept.", draft(bodyPlain="Hi Anna,\nSee you.\n"))
r("plain-line-998-7bit", "An ASCII line of exactly 998 bytes is still 7bit.", draft(bodyPlain="y" * 998 + "\nshort"))
r("plain-line-999-qp", "999 bytes is one too many: quoted-printable.", draft(bodyPlain="y" * 999))
r("plain-qp-trailing-space-tab", "In quoted-printable a space or tab ending a line is encoded; inside, it is not.", draft(bodyPlain="Grüße \nend\t\nmid dle"))
r("plain-qp-equals", "= is always =3D in quoted-printable.", draft(bodyPlain="a=b, c==d — e"))
r("plain-nul-qp", "A NUL isn't 7bit: quoted-printable =00.", draft(bodyPlain="a\u0000b"))
r("plain-qp-no-split-escape", "A soft break never splits an =XX.", draft(bodyPlain="é" * 40))
r("plain-qp-cr-only-and-blank-lines", "Bare CRs and blank lines in a non-ASCII body.", draft(bodyPlain="ü\r\rü\n\n"))
r("plain-qp-line-exactly-75", "A 75-character encoded line needs no soft break; 76 does.", draft(bodyPlain="ä" + "x" * 69 + "\n" + "ä" + "x" * 70))
r("markdown-long-html-line-qp", "A long quoted run is one HTML line: past 998, the HTML part is quoted-printable while the plain part stays 7bit.",
  draft(bodyMarkdown="> " + "word " * 250, bodyPlain="Short."))
r("markdown-link-star-url", "A * in a link URL stays in the href (and the plain part).", draft(bodyMarkdown="See [x](https://example.test/*a*) *now*", bodyPlain="See x <https://example.test/*a*> now"))
r("attachment-base64-57-bytes", "57 bytes are exactly one 76-character base64 line.", draft(attachments=[att("a1", "a.bin", "application/octet-stream", bytes(range(57)))]))
r("attachment-base64-58-bytes", "58 bytes spill onto a second line.", draft(attachments=[att("a1", "a.bin", "application/octet-stream", bytes(range(58)))]))
r("attachment-long-unicode-filename", "A long non-ASCII filename: several encoded words, filename*0*= continuations; %XX never splits.",
  draft(attachments=[att("a1", "Überweisungsbestätigung für die Jahresabrechnung der Wohnungseigentümergemeinschaft Köln-Süd 2026 (endgültig).pdf", "application/pdf", PDF)]))
r("attachment-max-unicode-filename", "A 255-byte non-ASCII filename.", draft(attachments=[att("a1", "ä" * 125 + ".pdf", "application/pdf", PDF)]))
r("attachment-control-char-filename", "A tab isn't printable: the name is encoded.", draft(attachments=[att("a1", "a\tb.txt", "text/plain", b"x")]))
r("attachment-ascii-specials-filename", "Printable ASCII stays quoted, as written.", draft(attachments=[att("a1", "100% it's (final); v=2.txt", "text/plain", b"x")]))
r("attachment-unicode-filename-quote", "A non-ASCII name with a quote: encoded, no escaping needed.", draft(attachments=[att("a1", 'Café "Zur Post".txt', "text/plain", b"x")]))
r("attachment-unicode-body-and-name", "A non-ASCII body with a non-ASCII attachment: quoted-printable text, encoded name.",
  draft(bodyPlain="Anbei die Rechnung für März.", attachments=[att("a1", "Rechnung März.pdf", "application/pdf", PDF)]))

markdown = []


def md(id, doc, text):
    markdown.append({"id": id, "doc": doc, "input": {"markdown": text}})


md("empty", "Empty Markdown.", "")
md("paragraph", "One line is one paragraph.", "Hello there")
md("paragraph-lines", "Lines without a blank between are one paragraph with <br>.", "Line one\nLine two\nLine three")
md("paragraphs", "A blank line starts a new paragraph.", "First\n\nSecond")
md("many-blank-lines", "Several blank lines are one gap.", "First\n\n\n\nSecond")
md("crlf-and-cr", "CRLF and CR become LF first.", "a\r\nb\rc")
md("trim-lines", "Each line is trimmed of spaces and tabs; leading and trailing blank lines go.", "\n\n  \tHello  \n   world\t\n\n")
md("bold-italic-code", "Bold, italic and code spans.", "This is **bold**, *italic* and `code`.")
md("bold-inside-italic-edge", "Unmatched stars are left.", "a * b ** c *d")
md("triple-star", "Three stars around a word.", "***strong***")
md("escape-html", "<, > and & are escaped; quotes aren't.", "1 < 2 && 3 > 2 \"quoted\" 'single'")
md("link-https", "An https link.", "Read [the docs](https://example.test/docs) now")
md("link-http-mailto", "http and mailto links.", "[site](http://example.test) or [mail](mailto:anna@example.test)")
md("link-uppercase-scheme", "The scheme compares case-insensitively.", "[site](HTTPS://EXAMPLE.TEST/)")
md("link-javascript-dropped", "A javascript: link keeps only its label.", "[click](javascript:alert(1))")
md("link-cid-dropped", "A cid: link (an inline image reference) keeps only its label.", "[logo](cid:logo@plainpost)")
md("image-syntax-not-supported", "Image syntax isn't supported: ! stays and the link is dropped.", "![logo](cid:logo@plainpost) and ![pic](https://example.test/p.png)")
md("link-no-scheme", "A relative link keeps only its label.", "[home](/index.html)")
md("link-ampersand-query", "A query with & (escaped before the link is read).", "[q](https://example.test/s?a=1&b=2)")
md("link-quote-in-url", "A quote in the URL is escaped in the attribute.", "[q](https://example.test/\"x\")")
md("link-unicode-url", "A non-ASCII URL.", "[wiki](https://de.wikipedia.org/wiki/Köln)")
md("link-pipe-url", "A URL with a character URLs don't allow.", "[x](https://example.test/a|b)")
md("link-brace-url", "A URL with braces.", "[x](https://example.test/{id})")
md("link-bad-port", "A URL with a non-numeric port.", "[x](https://example.test:abc/)")
md("link-ipv6", "An IPv6 host.", "[x](http://[::1]:8080/)")
md("link-star-in-url", "Stars inside a URL are kept: the destination is verbatim.", "[x](https://example.test/*a*)")
md("link-backtick-in-url", "A backtick in a URL is kept; code spans around it still work.", "[x](https://example.test/`a`) and `code`")
md("link-star-url-between-emphasis", "Emphasis on both sides of a link with stars in its URL.", "*a* [x](https://example.test/*b*) *c*")
md("link-inside-emphasis", "A link inside emphasis, a * in its URL.", "*see [x](https://example.test/a*b) now*")
md("link-lt-in-host", "A < in the host makes the URL invalid: the label only.", "[x](https://exa<mple.test/)")
md("link-escaped-entity-text", "Text that looks like an entity is escaped once.", "[x](https://example.test/?q=&lt;&amp;)")
md("link-backtick-plain-text", "plainText keeps a URL's backticks and stars.", "`code` [l](https://x.test/`a`*b*) **bold**")
md("link-underscore-url", "Underscores are kept.", "[x](https://example.test/a_b_c)")
md("link-two", "Two links on a line.", "[a](https://a.test) and [b](https://b.test)")
md("link-bold-label", "Bold inside a link label.", "[**bold** link](https://example.test)")
md("link-nested-brackets", "A ] ends the label.", "[a [b] c](https://example.test)")
md("link-empty-port", "An empty port after the colon.", "[x](https://example.test:/a)")
md("link-port-out-of-range", "A port past 65535.", "[x](https://example.test:99999/)")
md("link-userinfo", "User info before the host.", "[x](https://user:pw@example.test/)")
md("link-pipe-host", "A | in the host.", "[x](https://exa|mple.test/)")
md("link-bracket-host", "An unclosed [ in the host.", "[x](https://[::1/)")
md("link-percent-bad", "A broken percent escape.", "[x](https://example.test/%zz)")
md("link-percent-host", "A percent escape in the host.", "[x](https://ex%41mple.test/)")
md("link-scheme-only", "Just the scheme.", "[x](https:)")
md("link-empty-authority", "An empty authority.", "[x](https://)")
md("link-mailto-empty", "mailto: with nothing after.", "[x](mailto:)")
md("link-scheme-with-digits", "A scheme that isn't one of the three.", "[x](https2://example.test)")
md("link-fragment-hash", "Two # in a URL.", "[x](https://example.test/a#b#c)")
md("link-backslash", "A backslash in the path.", "[x](https://example.test/a\\b)")
md("link-caret-backtick", "^ and a backtick in the query.", "[x](https://example.test/?q=^`)")
md("link-lt-gt", "< and > in a URL (escaped first).", "[x](https://example.test/<b>)")
md("link-host-unicode", "A non-ASCII host.", "[x](https://bücher.example/)")
md("link-host-space-like", "A no-break space in the host.", "[x](https://exa\u00a0mple.test/)")
md("link-colon-in-path-relative", "A colon after a slash is no scheme.", "[x](/a:b)")
md("link-leading-digit-scheme", "A scheme starting with a digit.", "[x](1http://example.test)")
md("link-mailto-query", "mailto with a query.", "[x](mailto:a@example.test?subject=Hi&body=Yo)")
md("unordered-list", "A - or * list.", "- one\n- two\n* three")
md("ordered-list", "A numbered list.", "1. one\n2. two\n10. ten")
md("ordered-list-tab", "Whitespace after the number can be a tab.", "1.\tone")
md("ordered-arabic-digits", "Unicode digits count as numbers.", "١. واحد")
md("list-switch-kind", "Switching from - to 1. closes one list and opens the other.", "- a\n1. b")
md("list-then-paragraph", "A paragraph line closes the list.", "- a\ntext after")
md("list-inline", "Inline markup in list items.", "- **bold** item\n- [link](https://example.test)")
md("dash-without-space", "-text isn't a list item.", "-not a list\n1.not either")
md("code-block", "A fenced code block, escaped, no inline markup.", "Before\n```\nlet x = a < b && **c**\n  indented\n```\nAfter")
md("code-block-unclosed", "An unclosed fence is closed at the end.", "```\ncode")
md("code-block-language", "A fence with a language tag.", "```swift\nprint(1)\n```")
md("code-block-quote-inside", "> inside a code block isn't a quote.", "```\n> not quoted\n```")
md("quote-simple", "A quoted run is one blockquote.", "> one\n> two")
md("quote-nested", "Nested quotes, by depth.", "> outer\n> > inner\n>> also inner\n> back out")
md("quote-empty-line-paragraph", "An empty quoted line starts a new paragraph in the quote.", "> one\n>\n> two")
md("quote-no-space-not-quote", ">text isn't a quote marker.", ">not a quote")
md("quote-escapes-only", "Quoted text is escaped and nothing more.", "> **not bold** <b>tag</b> [l](https://x.test)")
md("quote-between-paragraphs", "Text, a quote, text.", "Hello\n> quoted\nBye")
md("quote-depth-jumps", "A jump from depth 0 to 3 and back to 1.", "> > > deep\n> shallow")
md("quote-trailing-empty", "A quote that ends with an empty quoted line.", "> one\n>")
md("reply-shape", "A typical reply: text, attribution line and quote.", "Thanks!\n\nOn Mon, 2 Nov 2026 at 10:00, Anna <anna@example.test> wrote:\n> Can you send the file?\n> \n> Anna")
md("plain-text-strips", "plainText drops ** and backticks, unwraps links and italics, strips '> '.", "**Bold** `code` *it* [l](https://x.test)\n> quote\n```\nfenced\n```")
md("unicode-text", "Non-ASCII text and emoji pass through.", "Grüße 👋🏽 — *schön*")
md("line-separator", "A U+2028 inside a line.", "a b")
md("nbsp-not-trimmed", "A no-break space is Zs: trimmed at line ends.", " hello ")
md("zwsp-trimmed", "U+200B is in Foundation's whitespace set.", "​hello​")

mailboxes = []


def mb(id, doc, address, name=None):
    case = {"address": address}
    if name is not None:
        case["name"] = name
    mailboxes.append({"id": id, "doc": doc, "input": case})


mb("no-name", "No name: the bare address.", "anna@example.test")
mb("atom-name", "Atoms and spaces need no quotes.", "anna@example.test", "Anna Berg")
mb("comma-name", "A comma needs quotes.", "anna@example.test", "Berg, Anna")
mb("dot-name", "A dot: quoted in headers and in the composer.", "anna@example.test", "A. Berg")
mb("paren-name", "Parentheses.", "anna@example.test", "Anna (work)")
mb("quote-backslash", "Escapes.", "anna@example.test", 'a "b" \\ c')
mb("apostrophe-name", "An apostrophe is atext.", "anna@example.test", "O'Brien")
mb("unicode-name", "Non-ASCII: encoded words in headers, as is in the composer.", "anna@example.test", "Jürgen Müller")
mb("unicode-specials", "Non-ASCII with a comma: encoded, not quoted, in headers.", "anna@example.test", "Müller, Jürgen")
mb("long-unicode", "A long non-ASCII name: several words.", "anna@example.test", "Ä" * 40)
mb("empty-name", "An empty name is no name.", "anna@example.test", "")
mb("whitespace-name", "Whitespace only is no name.", "anna@example.test", " \t ")
mb("name-is-address", "A name equal to the address (any case) is no name.", "anna@example.test", "Anna@Example.TEST")
mb("control-chars", "Control characters become spaces; runs collapse.", "anna@example.test", "Anna\u0000\u0007 Berg\n\n")
mb("format-chars", "Format characters (Cf) become spaces.", "anna@example.test", "An‍na­Berg")
mb("nbsp-name", "A no-break space is whitespace when collapsing.", "anna@example.test", "Anna  Berg")
mb("tab-and-ideographic-space", "Tabs and U+3000 collapse to one space.", "anna@example.test", "\tAnna　Berg ")
mb("at-sign-name", "An @ in the name.", "anna@example.test", "anna@home")
mb("brackets-name", "Square brackets.", "anna@example.test", "[team] Anna")
mb("colon-semicolon", "Colon and semicolon.", "anna@example.test", "Re: Anna; Ben")
mb("ascii-symbols-atext", "atext symbols need no quotes in headers.", "anna@example.test", "a+b=c ~ {x} | ^_^")

parts = []


def pt(id, doc, value):
    parts.append({"id": id, "doc": doc, "input": {"value": value}})


pt("bare", "A bare address.", "anna@example.test")
pt("bare-trimmed", "Whitespace around is trimmed.", "  anna@example.test\n")
pt("named", "Name <address>.", "Anna Berg <anna@example.test>")
pt("quoted-name", "A quoted name is unquoted.", '"Berg, Anna" <anna@example.test>')
pt("quoted-escapes", "Backslash escapes in a quoted name.", '"a \\"b\\" \\\\ c" <anna@example.test>')
pt("no-space", "No space before <.", "Anna<anna@example.test>")
pt("inner-spaces", "Spaces inside the brackets are trimmed.", "Anna < anna@example.test >")
pt("empty-brackets", "Empty brackets: the whole value is the address.", "Anna <>")
pt("only-brackets", "<address> alone: no name.", "<anna@example.test>")
pt("two-brackets", "The last < counts.", "A <b> <anna@example.test>")
pt("no-closing", "No closing >: a bare value.", "Anna <anna@example.test")
pt("single-quote-char", "A lone quote is not a quoted name.", '" <anna@example.test>')
pt("parts-unicode-name", "A non-ASCII name.", "Jürgen Müller <j@example.test>")
pt("empty-quoted", "An empty quoted name is no name.", '"" <anna@example.test>')

lists = []


def ls(id, doc, header, entries):
    lists.append({"id": id, "doc": doc, "input": {"header": header, "mailboxes": entries}})


def e(address, name=None):
    return {"address": address} if name is None else {"address": address, "name": name}


ls("unnamed-long", "Unnamed lists stay on one line.", "To", [e(f"someone.with.a.long.address{n}@example.test") for n in range(5)])
ls("named-short", "A short named list is one line.", "To", [e("a@x.test", "A"), e("b@x.test")])
ls("named-fold", "A named list folds between mailboxes.", "To", [e("anna@example.test", "Anna Berg"), e("ben@example.test", "Ben Carter"), e("cleo@example.test", "Cleo Dubois")])
ls("encoded-words-fold", "Encoded words of one name fold among themselves.", "Cc", [e("anna@example.test", "Ä" * 30), e("ben@example.test", "Bö")])
ls("long-address-alone", "An entry longer than 78 stays whole on its line.", "To", [e("x@x.test", "X"), e("a-really-long-local-part-that-goes-on-and-on-and-on-forever@a-long-domain.example.test")])
ls("quoted-name-spaces-fold", "A quoted name can fold at its inner spaces.", "To", [e("anna@example.test", "Berg, Anna Maria Theresa Katharina"), e("ben@example.test", "Carter, Ben Alexander Maximilian")])
ls("names-dropped-unnamed", "Names equal to the address make the list unnamed again.", "To", [e("a@x.test", "a@x.test"), e("b@x.test", " ")])
ls("no-mailboxes", "No mailboxes.", "To", [])

FILES = [
    {"file": "render-v1.json", "cases": renders, "description":
        "DraftRenderer.render (Sources/PlainpostCore/Drafts.swift): the outgoing RFC 5322 message the apps send, save "
        "to the Node and hold. Input: draft (id, from, to, cc, bcc, subject, bodyPlain, bodyMarkdown, inReplyTo, "
        "references, attachments with base64 data, recipientNames; built through Draft.init, which trims addresses and "
        "keeps only own, cleaned recipient names) and exactly one of dateHeader (DraftRenderer(dateHeader:), e.g. the "
        "Node save_draft's stable Date) or now (DraftRenderer(now:)). Boundaries and the Message-ID derive from the draft "
        "ID (multipart/mixed plainpost-mixed-<id>, multipart/alternative plainpost-alternative-<id>: neither a prefix of the "
        "other, RFC 2046 5.1.1), so nothing else is random. Every line ends in CRLF and the message is 7-bit: text parts are 7bit (ASCII, lines "
        "<= 998, no NUL) or quoted-printable (lines <= 76), attachments base64 in lines of 76, and a filename that isn't "
        "printable ASCII goes as RFC 2047 words in Content-Type name= and RFC 2231 filename*=UTF-8'' (with *0* "
        "continuations past 78 characters) in Content-Disposition, as Thunderbird and Apple Mail send it. Expect: headers and body (the message is headers + CRLF CRLF + body) and "
        "envelopeRecipients, or error (the validation message). Captured from Swift; readers: "
        "Tests/PlainpostCoreTests/DraftRenderVectorTests.swift, Services/PlainpostGo/core/mail/compose/vector_test.go."},
    {"file": "markdown-v1.json", "cases": markdown, "description":
        "MarkdownEmailRenderer (Sources/PlainpostCore/MarkdownEmailRenderer.swift): canonicalize, plainText(from:) and "
        "html(from:), the Markdown profile the composer writes and the renderer turns into the HTML part. Captured from "
        "Swift; readers: Tests/PlainpostCoreTests/DraftRenderVectorTests.swift, "
        "Services/PlainpostGo/core/mail/compose/vector_test.go."},
    {"file": "mailbox-v1.json", "cases": mailboxes, "description":
        "MailboxHeaderFormat for one mailbox: cleanedName (of name, when given), quotedIfNeeded (of the cleaned name), "
        "displayForm (the composer's text) and headerMailbox (the header's form, RFC 2047 for non-ASCII names). "
        "Captured from Swift; readers: Tests/PlainpostCoreTests/DraftRenderVectorTests.swift, "
        "Services/PlainpostGo/core/mail/compose/vector_test.go."},
    {"file": "parts-v1.json", "cases": parts, "description":
        "MailboxHeaderFormat.parts(of:): a recipient value split into its address and (unquoted) name. Captured from "
        "Swift; readers: Tests/PlainpostCoreTests/DraftRenderVectorTests.swift, "
        "Services/PlainpostGo/core/mail/compose/vector_test.go."},
    {"file": "address-list-v1.json", "cases": lists, "description":
        "MailboxHeaderFormat.addressListLines: a To or Cc header's lines (joined with CRLF in the message). Captured "
        "from Swift; readers: Tests/PlainpostCoreTests/DraftRenderVectorTests.swift, "
        "Services/PlainpostGo/core/mail/compose/vector_test.go."},
]
