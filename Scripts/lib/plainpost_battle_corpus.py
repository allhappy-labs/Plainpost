"""Mail corpus for the Sync Node battle test.

Writes one Maildir per user under OUT/<user>/mail, ready to be copied into the
Dovecot store (mail_home=/srv/vmail/<user>). Folders that need no messages
(nested, modified UTF-7, \\Noselect parents, duplicate special-use) are created
by the driver through doveadm so Dovecot names them itself.

Users:
  plain   a small, ordinary INBOX
  purely  a small INBOX, imported through the Purelymail-profile endpoint
  dupuse  a small INBOX, imported through the endpoint with two \\Sent folders
  spare*  small INBOXes imported while DNS or the network is broken
  rotate  a small INBOX whose password the driver changes
  poison  good messages mixed with messages that have broken real clients
  medium  enough messages to restart the Node mid-sync, below the UID SEARCH cap
  bulk    enough messages that `UID SEARCH ALL` answers with a line over 64 KiB
  gmailish  a Gmail-shaped account: six folders, two of them large (Archive
          and Sent), first-synced through the latency endpoint

Every good message's Subject starts with "good" or "bulk"; every poison
message's Subject (when it has one) starts with "poison <name>".

Usage: plainpost_battle_corpus.py OUT [--medium N] [--bulk N]
                                     [--gmailish-archive N] [--gmailish-sent N]
"""

import argparse
import base64
import json
import os
import sys

DOMAIN = "battle.example"
SEARCH_LINE_CAP = 64 * 1024


def crlf(text):
    return text.replace("\r\n", "\n").replace("\n", "\r\n").encode("utf-8")


def plain_message(index, subject, sender="sender@example.org", to="user@battle.example", body=None, date_offset=0):
    day = 1 + (index + date_offset) % 28
    minute = (index * 7) % 60
    return crlf(
        f"Message-ID: <{subject.replace(' ', '-')}-{index}@battle.example>\n"
        f"Date: Tue, {day:02d} Sep 2026 10:{minute:02d}:00 +0000\n"
        f"From: Sender {index} <{sender}>\n"
        f"To: <{to}>\n"
        f"Subject: {subject}\n"
        "MIME-Version: 1.0\n"
        "Content-Type: text/plain; charset=utf-8\n"
        "\n"
        f"{body or 'Battle corpus message ' + str(index)}\n"
    )


def headers(*lines):
    return "".join(line + "\r\n" for line in lines)


def poison_messages():
    """(name, raw bytes) pairs. Each has broken a client somewhere."""
    common = ["Date: Wed, 02 Sep 2026 09:00:00 +0000", "MIME-Version: 1.0"]
    out = []

    def add(name, head, body, extra_common=True):
        top = headers(*((common if extra_common else []) + head))
        raw = top.encode("utf-8") + b"\r\n" + (body if isinstance(body, bytes) else body.encode("utf-8"))
        out.append((name, raw))

    addresses = [f"r{i}@example.org" for i in range(330)]
    add("recipients-330", [
        "Message-ID: <poison-recipients@battle.example>", "From: a@example.org",
        "To: " + ",\r\n ".join(addresses[:110]), "Cc: " + ",\r\n ".join(addresses[110:220]),
        "Bcc: " + ",\r\n ".join(addresses[220:]), "Subject: poison recipients-330",
        "Content-Type: text/plain"], "Over 256 recipients across To, Cc and Bcc.\r\n")
    add("message-id-a-at", ["Message-ID: <a@>", "From: a@example.org", "To: u@battle.example",
                            "Subject: poison message-id-a-at", "Content-Type: text/plain"], "Message-ID with an empty domain.\r\n")
    add("display-name-5k", ["Message-ID: <poison-display@battle.example>",
                            'From: "' + ("N" * 5_120) + '" <a@example.org>', "To: u@battle.example",
                            "Subject: poison display-name-5k", "Content-Type: text/plain"], "A 5 KB display name.\r\n")
    depth = 120
    nested = "".join(f"--b{i}\r\nContent-Type: multipart/mixed; boundary=\"b{i + 1}\"\r\n\r\n" for i in range(depth))
    nested += f"--b{depth}\r\nContent-Type: text/plain\r\n\r\ndeep\r\n--b{depth}--\r\n"
    nested += "".join(f"--b{i}--\r\n" for i in reversed(range(depth)))
    add("mime-depth-120", ["Message-ID: <poison-deep@battle.example>", "From: a@example.org", "To: u@battle.example",
                           "Subject: poison mime-depth-120", 'Content-Type: multipart/mixed; boundary="b0"'], nested)
    references = " ".join(f"<ref{i}@example.org>" for i in range(300))
    add("references-300", ["Message-ID: <poison-references@battle.example>", "From: a@example.org", "To: u@battle.example",
                           "Subject: poison references-300", "References: " + references, "In-Reply-To: <ref299@example.org>",
                           "Content-Type: text/plain"], "Over 256 References.\r\n")
    huge = "X-Battle-Huge: " + "\r\n ".join("h" * 76 for _ in range((2 * 1024 * 1024 + 4096) // 79 + 1))
    add("header-2mib", ["Message-ID: <poison-header@battle.example>", "From: a@example.org", "To: u@battle.example",
                        "Subject: poison header-2mib", huge, "Content-Type: text/plain"], "A header over 2 MiB.\r\n")
    add("charset-unknown-8bit", ["Message-ID: <poison-unknown8bit@battle.example>", "From: a@example.org", "To: u@battle.example",
                                 "Subject: poison charset-unknown-8bit", "Content-Type: text/plain; charset=unknown-8bit",
                                 "Content-Transfer-Encoding: 8bit"], b"Bytes: \xe9\xff\xfe\x80 end\r\n")
    add("charset-utf-7", ["Message-ID: <poison-utf7@battle.example>", "From: a@example.org", "To: u@battle.example",
                          "Subject: =?utf-7?Q?poison_charset-utf-7_+AOk-?=", "Content-Type: text/plain; charset=utf-7"], "Hi +AOk- there\r\n")
    add("cte-x-uuencode", ["Message-ID: <poison-uuencode@battle.example>", "From: a@example.org", "To: u@battle.example",
                           "Subject: poison cte-x-uuencode", 'Content-Type: multipart/mixed; boundary="u"'],
        "--u\r\nContent-Type: text/plain\r\n\r\nsee attachment\r\n--u\r\nContent-Type: application/octet-stream; name=\"a.bin\"\r\n"
        "Content-Transfer-Encoding: x-uuencode\r\nContent-Disposition: attachment; filename=\"a.bin\"\r\n\r\n"
        "begin 644 a.bin\r\n#86)C\r\n`\r\nend\r\n--u--\r\n")
    add("cte-unknown", ["Message-ID: <poison-cte@battle.example>", "From: a@example.org", "To: u@battle.example",
                        "Subject: poison cte-unknown", "Content-Type: text/plain", "Content-Transfer-Encoding: x-battle-unknown"],
        "Unknown transfer encoding.\r\n")
    long_name = "f" * 600 + ".txt"
    add("filename-600", ["Message-ID: <poison-filename@battle.example>", "From: a@example.org", "To: u@battle.example",
                         "Subject: poison filename-600", 'Content-Type: multipart/mixed; boundary="f"'],
        f"--f\r\nContent-Type: text/plain\r\n\r\nbody\r\n--f\r\nContent-Type: text/plain; name=\"{long_name}\"\r\n"
        f"Content-Disposition: attachment; filename=\"{long_name}\"\r\n\r\nattached\r\n--f--\r\n")
    add("filename-rfc2231-bad", ["Message-ID: <poison-rfc2231@battle.example>", "From: a@example.org", "To: u@battle.example",
                                 "Subject: poison filename-rfc2231-bad", 'Content-Type: multipart/mixed; boundary="g"'],
        "--g\r\nContent-Type: text/plain\r\n\r\nbody\r\n--g\r\nContent-Type: application/octet-stream\r\n"
        "Content-Disposition: attachment; filename*0*=x-unknown''%FF%FE; filename*2=\"gap\"\r\n\r\nx\r\n--g--\r\n")
    add("control-characters", ["Message-ID: <poison-control@battle.example>", "From: a@example.org", "To: u@battle.example",
                               "Subject: poison control-characters \x01\x07\x1b[31m", "Content-Type: text/plain"],
        b"NUL:\x00 BEL:\x07 ESC:\x1b[0m DEL:\x7f\r\n")
    add("raw-8bit-headers", ["Message-ID: <poison-8bit@battle.example>", "From: Zoë <a@example.org>", "To: u@battle.example",
                             "Subject: poison raw-8bit-headers 日本語", "Content-Type: text/plain; charset=utf-8"],
        "Raw UTF-8 in headers.\r\n")
    out.append(("latin1-8bit-headers", headers("Message-ID: <poison-latin1@battle.example>", "From: a@example.org", "To: u@battle.example",
                                               "Date: Wed, 02 Sep 2026 09:00:00 +0000").encode() + b"Subject: poison latin1-8bit-headers \xe9\xe8\r\n\r\nLatin-1 header bytes.\r\n"))
    add("encoded-word-garbage", ["Message-ID: <poison-ew@battle.example>", "From: =?utf-8?B?!!!?= <a@example.org>", "To: u@battle.example",
                                 "Subject: poison encoded-word-garbage =?x-unknown?Q?abc?= =?utf-8?B?/w==?=", "Content-Type: text/plain"], "x\r\n")
    add("invalid-date", ["Message-ID: <poison-date@battle.example>", "From: a@example.org", "To: u@battle.example",
                         "Subject: poison invalid-date", "Content-Type: text/plain"], "x\r\n", extra_common=False)
    out[-1] = ("invalid-date", b"Date: not a date at all\r\n" + out[-1][1])
    add("invalid-addresses", ["Message-ID: <poison-addresses@battle.example>", "From: @@@", "To: a@b@c, undisclosed-recipients:;, <>",
                              "Cc: \"unterminated <x@example.org>", "Subject: poison invalid-addresses", "Content-Type: text/plain"], "x\r\n")
    add("duplicate-headers", ["Message-ID: <poison-dup1@battle.example>", "Message-ID: <poison-dup2@battle.example>"]
        + ["From: f%d@example.org" % i for i in range(50)] + ["To: u@battle.example", "Subject: poison duplicate-headers", "Subject: second subject", "Content-Type: text/plain"], "x\r\n")
    add("multipart-no-boundary", ["Message-ID: <poison-noboundary@battle.example>", "From: a@example.org", "To: u@battle.example",
                                  "Subject: poison multipart-no-boundary", "Content-Type: multipart/mixed"], "--x\r\nbody\r\n--x--\r\n")
    add("multipart-unterminated", ["Message-ID: <poison-unterminated@battle.example>", "From: a@example.org", "To: u@battle.example",
                                   "Subject: poison multipart-unterminated", 'Content-Type: multipart/mixed; boundary="t"'],
        "--t\r\nContent-Type: text/plain\r\n\r\nno closing boundary\r\n--t\r\nContent-Type: text/html\r\n\r\n<p>cut")
    add("base64-garbage", ["Message-ID: <poison-b64@battle.example>", "From: a@example.org", "To: u@battle.example",
                           "Subject: poison base64-garbage", "Content-Type: text/plain", "Content-Transfer-Encoding: base64"], "!!!not*base64###\r\n====\r\n")
    add("bare-lf-long-line", ["Message-ID: <poison-lf@battle.example>", "From: a@example.org", "To: u@battle.example",
                              "Subject: poison bare-lf-long-line", "Content-Type: text/plain"], "line\nwith\nbare\nLF\n" + "z" * (1024 * 1024) + "\n")
    out.append(("no-header-separator", b"Subject: poison no-header-separator\r\nFrom: a@example.org\r\nthis line is not a header and there is no blank line\r\n"))
    out.append(("empty-message", b""))
    attachment = base64.encodebytes(os.urandom(12 * 1024 * 1024)).decode("ascii").replace("\n", "\r\n")
    add("attachment-12mib", ["Message-ID: <poison-big@battle.example>", "From: a@example.org", "To: u@battle.example",
                             "Subject: poison attachment-12mib", 'Content-Type: multipart/mixed; boundary="big"'],
        "--big\r\nContent-Type: text/plain\r\n\r\nbig attachment\r\n--big\r\nContent-Type: application/octet-stream\r\n"
        "Content-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=\"big.bin\"\r\n\r\n" + attachment + "--big--\r\n")
    add("duplicate-message-id", ["Message-ID: <good-00-0@battle.example>", "From: a@example.org", "To: u@battle.example",
                                 "Subject: poison duplicate-message-id", "Content-Type: text/plain"], "Same Message-ID as a good message.\r\n")
    return out


class Maildir:
    def __init__(self, root):
        self.root = root
        self.count = 0
        for sub in ("cur", "new", "tmp"):
            os.makedirs(os.path.join(root, sub), exist_ok=True)

    def add(self, raw, seen=True):
        self.count += 1
        name = f"{1790000000 + self.count}.M{self.count}P1.battle"
        path = os.path.join(self.root, "cur", name + ":2," + ("S" if seen else "")) if seen else os.path.join(self.root, "new", name)
        with open(path, "wb") as handle:
            handle.write(raw)


def search_line_bytes(count):
    return len("* SEARCH") + sum(len(str(uid)) + 1 for uid in range(1, count + 1)) + 2


GMAILISH_SMALL_FOLDERS = (("INBOX", 300), ("Junk", 40), ("Trash", 150), ("Drafts", 10))


def build(out, medium, bulk, gmailish_archive=6000, gmailish_sent=4000):
    manifest = {"users": {}, "poison": []}
    plain = Maildir(os.path.join(out, "plain", "mail"))
    for i in range(25):
        plain.add(plain_message(i, f"good plain {i:02d}"))
    manifest["users"]["plain"] = {"inbox": plain.count}

    for user in ("purely", "dupuse", "spare", "spare2"):
        box = Maildir(os.path.join(out, user, "mail"))
        for i in range(5):
            box.add(plain_message(i, f"good {user} {i:02d}"))
        manifest["users"][user] = {"inbox": box.count}

    rotate = Maildir(os.path.join(out, "rotate", "mail"))
    for i in range(10):
        rotate.add(plain_message(i, f"good rotate {i:02d}"))
    manifest["users"]["rotate"] = {"inbox": rotate.count}

    poison = Maildir(os.path.join(out, "poison", "mail"))
    good = 0
    for i in range(30):
        poison.add(plain_message(i, f"good {i:02d}"))
        good += 1
    for name, raw in poison_messages():
        poison.add(raw, seen=False)
        manifest["poison"].append(name)
    manifest["users"]["poison"] = {"inbox": poison.count, "good": good}

    medium_box = Maildir(os.path.join(out, "medium", "mail"))
    for i in range(medium):
        medium_box.add(plain_message(i, f"bulk medium {i:05d}"))
    manifest["users"]["medium"] = {"inbox": medium, "search_line_bytes": search_line_bytes(medium)}

    bulk_box = Maildir(os.path.join(out, "bulk", "mail"))
    for i in range(bulk):
        bulk_box.add(plain_message(i, f"bulk {i:05d}"))
    manifest["users"]["bulk"] = {"inbox": bulk, "search_line_bytes": search_line_bytes(bulk)}

    # Maildir++: INBOX is the Maildir itself, every other folder ".<name>".
    folders = {}
    for name, count in GMAILISH_SMALL_FOLDERS + (("Archive", gmailish_archive), ("Sent", gmailish_sent)):
        box = Maildir(os.path.join(out, "gmailish", "mail", "" if name == "INBOX" else "." + name))
        for i in range(count):
            box.add(plain_message(i, f"gmailish {name.lower()} {i:05d}"))
        folders[name] = count
    manifest["users"]["gmailish"] = {"folders": folders, "messages": sum(folders.values())}
    return manifest


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("out")
    parser.add_argument("--medium", type=int, default=6000)
    parser.add_argument("--bulk", type=int, default=14000)
    parser.add_argument("--gmailish-archive", type=int, default=6000)
    parser.add_argument("--gmailish-sent", type=int, default=4000)
    arguments = parser.parse_args()
    if search_line_bytes(arguments.medium) >= SEARCH_LINE_CAP:
        sys.exit("medium mailbox must stay below the UID SEARCH line cap")
    if search_line_bytes(arguments.bulk) <= SEARCH_LINE_CAP:
        sys.exit("bulk mailbox must cross the UID SEARCH line cap")
    manifest = build(arguments.out, arguments.medium, arguments.bulk, arguments.gmailish_archive, arguments.gmailish_sent)
    with open(os.path.join(arguments.out, "manifest.json"), "w", encoding="utf-8") as handle:
        json.dump(manifest, handle, indent=1)
    print(json.dumps({user: value for user, value in manifest["users"].items()}))
    print("poison=%d" % len(manifest["poison"]))


if __name__ == "__main__":
    main()
