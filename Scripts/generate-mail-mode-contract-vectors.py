#!/usr/bin/env python3
"""Derive node-sync-v1 mail-mode contract vectors from the closed schema.

One canonical seed per family is the root of every vector. For each seed this
generator emits the family's canonical accept vector, then derives rejects for
unknown and duplicate fields (top level and nested), missing required fields,
wrong or unknown family kinds, type confusion, every string, integer and array
bound at and one past its limit, every closed enum value plus near misses,
non-canonical decimals, identity, host and credential syntax, ordering and
uniqueness rules, cross-field rules and JSON syntax (non-canonical bytes,
invalid UTF-8, byte order mark, trailing data).

A small reference validator for the schema subset plus the codec rules that
JSON Schema cannot express confirms each expectation before it is written, so
the fixture cannot silently disagree with the schema.

Wires are raw-base64url bytes so invalid UTF-8 is representable. Every accept
vector is canonical: both codecs must decode it and re-encode identical bytes.

`expect` is the strict codec's answer, which the Node and the Swift codec share
for every family. A vector may also carry `reader`: the answer of the app's
forward-compatible reader of the Node's read-only answers (READER_FAMILIES).
That reader sets aside a member whose name it doesn't know and reads an account
state or reason it doesn't know as unknown, so a newer Node that grows these families
doesn't break an older app. Everything else, including non-canonical bytes and
a null for a known optional member, it still rejects. Without `reader`, the
reader's answer is `expect`.

The families in GO_ONLY_FAMILIES (the mailbox-page and view-page requests) are
each written to a fixture of their own (fixtures/mailbox-page-request-v1.json,
fixtures/view-page-request-v1.json), in the same shape: only the Go core calls
those routes, so the Node's and the core's Go codecs read them and the Swift
codec, which never sends them, does not. Their shared definitions are probed
again there rather than once across the files.

Usage: generate-mail-mode-contract-vectors.py [--check]
"""

import base64
import copy
import datetime
import json
import pathlib
import re
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent / "Protocol" / "node-sync-v1"
SCHEMA = json.loads((ROOT / "node-sync-mail-mode.schema.json").read_text())
FIXTURE_PATH = ROOT / "fixtures" / "mail-mode-v1.json"
DEFS = SCHEMA["$defs"]
MAX_CANONICAL = SCHEMA["x-plainpost-maxCanonicalBytes"]


def b64url(raw):
    return base64.urlsafe_b64encode(raw).rstrip(b"=").decode()


def logical(byte_values):
    return b64url(bytes(byte_values))


LOGICAL_A = logical([7] * 32)
LOGICAL_B = logical([8] * 32)
# Accounts the catalog names without describing: removed from the Node, and held but not describable.
# Accounts a delta page names to snapshot again (resetAccounts, issue #84).
LOGICAL_RESET = logical([13] * 32)
LOGICAL_RESET_2 = logical([14] * 32)
LOGICAL_REMOVED = [logical([9] * 32), logical([10] * 32)]
LOGICAL_UNAVAILABLE = [logical([11] * 32), logical([12] * 32)]

# The Node's read-only answers the app reads forward-compatibly (see the module
# docstring). Requests stay strict on both sides.
READER_FAMILIES = {"mailCapabilities", "mailAccountsResult", "providerImportResult", "googleProviderCapabilities"}


def reader_expectation(name, family, expect):
    """The forward-compatible reader's answer when it differs from the strict one."""
    # A delta page is read strictly, except that a change of an unknown kind is left out (issue #22).
    if expect == "reject" and family == "mailDeltaPage" and name.startswith("mailDeltaPage.reader."):
        return "accept"
    if expect != "reject" or family not in READER_FAMILIES:
        return None
    if name == family + ".unknownField" or name.startswith(family + ".reader."):
        return "accept"
    # Any account state or reason string is read; one it doesn't know reads as unknown.
    if family == "mailAccountsResult" and re.fullmatch(r"mailAccountsResult\.accounts\.\d+\.(state|reason)\.enum\.reject\.\w+", name):
        return "accept"
    return None


FAMILIES = {
    "mailCapabilities": "node-sync.mail-capabilities.v1",
    "mailAccountsResult": "node-sync.mail-accounts-result.v1",
    "googleTokenImportRequest": "node-sync.google-token-import-request.v1",
    "imapProviderImportRequest": "node-sync.imap-provider-import-request.v1",
    "providerImportResult": "node-sync.provider-import-result.v1",
    "providerRemoveRequest": "node-sync.provider-remove-request.v1",
    "providerRemoveResult": "node-sync.provider-remove-result.v1",
    "accountSnapshotRequest": "node-sync.account-snapshot-request.v1",
    "mirrorCoordinatesRequest": "node-sync.mirror-coordinates-request.v1",
    "mirrorCoordinatesResult": "node-sync.mirror-coordinates-result.v1",
    "mailDeltaPage": "node-sync.mail-delta-page.v1",
    "googleProviderCapabilities": "node-sync.google-provider-capabilities.v1",
    "googleAuthorizeRequest": "node-sync.google-authorize-request.v1",
    "gmailPasswordImportRequest": "node-sync.gmail-password-import-request.v1",
    "microsoftProviderCapabilities": "node-sync.microsoft-provider-capabilities.v1",
    "microsoftAuthorizeRequest": "node-sync.microsoft-authorize-request.v1",
    "mailboxPageRequest": "node-sync.mailbox-page-request.v1",
    "viewPageRequest": "node-sync.view-page-request.v1",
}

# Families only the Go core sends (see the module docstring), each with its fixture and description.
GO_ONLY_FAMILIES = {
    "mailboxPageRequest": (
        ROOT / "fixtures" / "mailbox-page-request-v1.json",
        "The mailbox-page request (POST /v1/mail/mailbox-page), generated with mail-mode-v1.json. Only the Go core "
        "sends it: read by internal/node/clientapi TestMailModeContractVectors and core/nodeclient/wire/mailmode "
        "TestVectorMailModeContract.",
    ),
    "viewPageRequest": (
        ROOT / "fixtures" / "view-page-request-v1.json",
        "The view-page request (POST /v1/mail/view-page), generated with mail-mode-v1.json. Only the Go core "
        "sends it: read by internal/node/clientapi TestMailModeContractVectors and core/nodeclient/wire/mailmode "
        "TestVectorMailModeContract.",
    ),
}

PKCE_VERIFIER = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
LOOPBACK_REDIRECT = "http://127.0.0.1:49152/oauth/google"
MICROSOFT_REDIRECT = "http://127.0.0.1:49152/oauth/mail/microsoft"
MICROSOFT_SCOPES = [  # sorted, as the apps and the Node compare it exactly
    "https://graph.microsoft.com/Mail.Send", "https://graph.microsoft.com/User.Read",
    "https://outlook.office.com/IMAP.AccessAsUser.All", "https://outlook.office.com/SMTP.Send", "offline_access",
]

SEEDS = {
    "mailCapabilities": {
        "googleImport": True, "imapImport": True, "kind": FAMILIES["mailCapabilities"],
        "mirrorCoordinates": True, "multiAccount": True, "version": "1",
    },
    "mailAccountsResult": {
        "accounts": [
            {
                "assignments": [], "logicalMailboxID": LOGICAL_B, "primary": False,
                "providerIdentity": "grace@example.test", "providerKind": "generic", "state": "degraded",
            },
            {
                "assignments": [
                    {"displayName": "Promotions", "logicalMailboxID": None, "mailboxHandle": "handle-promotions", "role": "other"},
                    {"authorityEpoch": "3", "displayName": "Inbox", "logicalMailboxID": LOGICAL_A, "mailboxHandle": "handle-inbox", "role": "inbox"},
                ],
                "logicalMailboxID": LOGICAL_A, "primary": True, "providerIdentity": "ada@example.test",
                "providerKind": "gmail", "reason": "provider_authentication", "state": "authentication_required",
            },
        ],
        "kind": FAMILIES["mailAccountsResult"], "primaryState": "available",
        "removed": list(LOGICAL_REMOVED), "unavailable": list(LOGICAL_UNAVAILABLE),
    },
    "googleTokenImportRequest": {
        "expectedProviderIdentity": "ada@example.test", "kind": FAMILIES["googleTokenImportRequest"],
        "logicalMailboxID": LOGICAL_A, "refreshToken": "1//refresh-token",
    },
    "imapProviderImportRequest": {
        "expectedProviderIdentity": "grace@example.test",
        "imap": {"host": "imap.example.test", "port": "993", "security": "implicit_tls"},
        "kind": FAMILIES["imapProviderImportRequest"], "logicalMailboxID": LOGICAL_B, "password": "app-password",
        "roles": {"archive": "Archive", "drafts": "Drafts", "inbox": "INBOX", "sent": "Sent", "trash": "Trash"},
        "smtp": {"host": "smtp.example.test", "port": "587", "security": "starttls"},
        "username": "grace@example.test",
    },
    "providerImportResult": {
        "assignments": [{"authorityEpoch": "1", "displayName": "Inbox", "logicalMailboxID": LOGICAL_B, "mailboxHandle": "handle-inbox", "role": "inbox"}],
        "kind": FAMILIES["providerImportResult"], "logicalMailboxID": LOGICAL_B,
        "providerIdentity": "grace@example.test", "state": "created",
    },
    "providerRemoveRequest": {
        "expectedProviderIdentity": "grace@example.test", "kind": FAMILIES["providerRemoveRequest"], "logicalMailboxID": LOGICAL_B,
    },
    "providerRemoveResult": {"kind": FAMILIES["providerRemoveResult"], "logicalMailboxID": LOGICAL_B, "state": "removed"},
    "accountSnapshotRequest": {"after": "", "kind": FAMILIES["accountSnapshotRequest"], "limit": 50, "logicalMailboxID": LOGICAL_A},
    "mirrorCoordinatesRequest": {"kind": FAMILIES["mirrorCoordinatesRequest"], "messageIDs": ["gm2.message-001", "gm2.message-002"]},
    "mirrorCoordinatesResult": {
        "kind": FAMILIES["mirrorCoordinatesResult"],
        "records": [
            {"memberships": [], "messageID": "gm2.message-001", "rfcMessageID": None},
            {
                "memberships": [
                    {"flags": ["flagged", "seen"], "logicalMailboxID": LOGICAL_A, "mailboxPath": "INBOX", "uid": "42", "uidValidity": "7"},
                    {"flags": [], "logicalMailboxID": LOGICAL_B, "mailboxPath": "[Gmail]/All Mail", "uid": "4294967295", "uidValidity": "1"},
                ],
                "messageID": "gm2.message-002", "rfcMessageID": "<message-002@example.test>",
            },
        ],
    },
    "mailDeltaPage": {
        "changes": [
            {"kind": "baseline_complete", "logicalMailboxID": LOGICAL_A, "messageID": None, "threadID": None},
            {"kind": "tombstoned", "logicalMailboxID": LOGICAL_A, "messageID": "gm2.message-001", "threadID": None},
            {"kind": "upsert", "logicalMailboxID": LOGICAL_A, "messageID": "gm2.message-002", "threadID": "gm2.thread-002"},
        ],
        "kind": FAMILIES["mailDeltaPage"], "nextCursor": "opaque-tail-001", "revision": "7", "waitingAccounts": [LOGICAL_B],
    },
    "googleProviderCapabilities": {"googleAuthorize": True, "kind": FAMILIES["googleProviderCapabilities"]},
    "googleAuthorizeRequest": {
        "authorizationCode": "4/0Adeu5BW-authorization-code", "codeVerifier": PKCE_VERIFIER,
        "expectedProviderIdentity": "ada@example.test", "kind": FAMILIES["googleAuthorizeRequest"],
        "logicalMailboxID": LOGICAL_A, "redirectURI": LOOPBACK_REDIRECT,
    },
    "gmailPasswordImportRequest": {
        "expectedProviderIdentity": "me@gmail.com", "kind": FAMILIES["gmailPasswordImportRequest"],
        "logicalMailboxID": LOGICAL_A, "password": "abcdabcdabcdabcd",
        "roles": {"drafts": "[Gmail]/Drafts", "inbox": "INBOX", "sent": "[Gmail]/Sent Mail", "trash": "[Gmail]/Trash"},
    },
    "microsoftProviderCapabilities": {
        "authorize": True, "clientID": "5b0e8c1a-1f4e-4c9e-9a59-0d3f1f6a7b21", "kind": FAMILIES["microsoftProviderCapabilities"], "scopes": MICROSOFT_SCOPES,
    },
    "microsoftAuthorizeRequest": {
        "authorizationCode": "M.C501_authorization-code", "codeVerifier": PKCE_VERIFIER,
        "expectedProviderIdentity": "ada@example.test", "kind": FAMILIES["microsoftAuthorizeRequest"],
        "logicalMailboxID": LOGICAL_A, "redirectURI": MICROSOFT_REDIRECT,
    },
    "mailboxPageRequest": {
        "before": {"messageID": "message-0042", "receivedAt": "2026-09-14T12:00:00Z"},
        "kind": FAMILIES["mailboxPageRequest"], "limit": 50, "logicalMailboxID": LOGICAL_A, "mailboxPath": "Archive/2019",
    },
    "viewPageRequest": {
        "before": {"messageID": "message-0042", "receivedAt": "2026-09-14T12:00:00Z"},
        "filter": {"kind": "thread", "roots": ["1234.5678@example.test", "thread-0042@example.test"]},
        "kind": FAMILIES["viewPageRequest"], "limit": 50, "logicalMailboxID": LOGICAL_A,
    },
}


def canon(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False)


def resolve(node):
    while "$ref" in node:
        node = DEFS[node["$ref"].split("/")[-1]]
    return node


def ref_name(node):
    return node["$ref"].split("/")[-1] if "$ref" in node else None


def type_ok(value, name):
    return {
        "string": isinstance(value, str), "boolean": isinstance(value, bool), "null": value is None,
        "integer": isinstance(value, int) and not isinstance(value, bool),
        "object": isinstance(value, dict), "array": isinstance(value, list),
    }[name]


def valid(value, node):
    """Reference validator for the JSON Schema subset used by this schema."""
    node = resolve(node)
    if "type" in node:
        types = node["type"] if isinstance(node["type"], list) else [node["type"]]
        if not any(type_ok(value, t) for t in types):
            return False
    if "const" in node and not (type(value) is type(node["const"]) and value == node["const"]):
        return False
    if "enum" in node and not any(type(value) is type(e) and value == e for e in node["enum"]):
        return False
    if isinstance(value, str):
        if len(value) < node.get("minLength", 0) or len(value) > node.get("maxLength", len(value)):
            return False
        if len(value.encode("utf-8", "surrogatepass")) > node.get("x-plainpost-maxUtf8Bytes", 1 << 62):
            return False
        if "pattern" in node and re.fullmatch(node["pattern"], value) is None:
            return False
    if isinstance(value, int) and not isinstance(value, bool):
        if value < node.get("minimum", value) or value > node.get("maximum", value):
            return False
    if isinstance(value, list):
        if not node.get("minItems", 0) <= len(value) <= node.get("maxItems", len(value)):
            return False
        if node.get("uniqueItems") and len({canon(v) for v in value}) != len(value):
            return False
        if "items" in node and not all(valid(v, node["items"]) for v in value):
            return False
    if isinstance(value, dict):
        if any(key not in value for key in node.get("required", [])):
            return False
        properties = node.get("properties", {})
        for key, child in value.items():
            if key in properties:
                if not valid(child, properties[key]):
                    return False
            elif node.get("additionalProperties") is False:
                return False
    if "oneOf" in node and sum(1 for v in node["oneOf"] if valid(value, v)) != 1:
        return False
    if "not" in node and valid(value, node["not"]):
        return False
    return True


def utf8(text):
    return text.encode("utf-8")


def calendar_timestamp(text):
    """An RFC 3339 UTC second the calendar has, after year 0000 (the codecs' validTimestamp)."""
    if text[:4] == "0000":
        return False
    try:
        datetime.datetime.strptime(text, "%Y-%m-%dT%H:%M:%SZ")
    except ValueError:
        return False
    return True


def strictly_sorted(keys):
    return all(keys[i - 1] < keys[i] for i in range(1, len(keys)))


def normalized_view_root(value):
    """A Message-ID as a thread filter names it (the codecs' NormalizedViewRoot): trimmed of ASCII spaces and tabs,
    without every enclosing pair of angle brackets, ASCII lowercased."""
    root = value.strip(" \t")
    while len(root) >= 2 and root[0] == "<" and root[-1] == ">":
        root = root[1:-1].strip(" \t")
    return "".join(c.lower() if "A" <= c <= "Z" else c for c in root)


def view_filter_ok(view_filter):
    """mailboxPath exactly for unseen, roots exactly for thread: sorted by UTF-8 bytes, unique, each normalized."""
    kind = view_filter["kind"]
    if ("mailboxPath" in view_filter) != (kind == "unseen") or ("roots" in view_filter) != (kind == "thread"):
        return False
    roots = view_filter.get("roots", [])
    return strictly_sorted([utf8(r) for r in roots]) and all(normalized_view_root(r) == r for r in roots)


def codec_rules(family, doc):
    """Codec rules beyond JSON Schema; the document is already schema-valid."""
    def own_assignments(assignments, owner):
        return all(a["logicalMailboxID"] in (None, owner) for a in assignments)

    if family == "mailAccountsResult":
        accounts = doc["accounts"]
        if len({a["logicalMailboxID"] for a in accounts}) != len(accounts):
            return False
        if len({a["providerIdentity"] for a in accounts}) != len(accounts):
            return False
        primaries = sum(1 for a in accounts if a["primary"])
        state = doc["primaryState"]
        if (state == "available") != (primaries == 1) or primaries > 1:
            return False
        if state == "none" and accounts:
            return False
        # removed and unavailable: each sorted by logical mailbox bytes, and no logical mailbox named twice
        # anywhere in the catalog.
        named = [a["logicalMailboxID"] for a in accounts]
        for member in ("removed", "unavailable"):
            listed = doc.get(member, [])
            if not strictly_sorted([base64.urlsafe_b64decode(v + "=") for v in listed]):
                return False
            named += listed
        if len(set(named)) != len(named):
            return False
        return all(own_assignments(a["assignments"], a["logicalMailboxID"]) for a in accounts)
    if family == "providerImportResult":
        return own_assignments(doc["assignments"], doc["logicalMailboxID"])
    if family == "mailDeltaPage":
        waiting = [base64.urlsafe_b64decode(w + "=") for w in doc["waitingAccounts"]]
        if not strictly_sorted(waiting):
            return False
        # resetAccounts (issue #84): sorted, none waiting, and none contributes a change.
        reset = doc.get("resetAccounts", [])
        if not strictly_sorted([base64.urlsafe_b64decode(r + "=") for r in reset]):
            return False
        if any(r in doc["waitingAccounts"] for r in reset):
            return False
        return all(c["logicalMailboxID"] not in doc["waitingAccounts"] and c["logicalMailboxID"] not in reset for c in doc["changes"])
    if family == "microsoftProviderCapabilities":
        # authorize comes with its client and only then; the scopes are one exact list.
        return doc["authorize"] == ("clientID" in doc) and doc["scopes"] == MICROSOFT_SCOPES
    if family in ("imapProviderImportRequest", "gmailPasswordImportRequest"):
        paths = [utf8(v) for v in doc["roles"].values()]
        return len(set(paths)) == len(paths)
    if family == "mirrorCoordinatesRequest":
        return strictly_sorted([utf8(v) for v in doc["messageIDs"]])
    if family in ("mailboxPageRequest", "viewPageRequest"):
        # A continuation already carries its position: after and before never come together.
        if "after" in doc and "before" in doc:
            return False
        if family == "viewPageRequest" and not view_filter_ok(doc["filter"]):
            return False
        return "before" not in doc or calendar_timestamp(doc["before"]["receivedAt"])
    if family == "mirrorCoordinatesResult":
        records = doc["records"]
        if not strictly_sorted([utf8(r["messageID"]) for r in records]):
            return False
        for record in records:
            keys = [(base64.urlsafe_b64decode(m["logicalMailboxID"] + "="), utf8(m["mailboxPath"])) for m in record["memberships"]]
            if not strictly_sorted(keys):
                return False
            if not all(strictly_sorted([utf8(f) for f in m["flags"]]) for m in record["memberships"]):
                return False
    return True


def accepts(family, doc):
    return valid(doc, DEFS[family]) and codec_rules(family, doc)


class Vectors:
    def __init__(self):
        self.items = []
        self.names = set()
        self.seen = set()

    def add(self, name, family, wire, expect, reason, check=True):
        """wire is a document (canonicalized) or raw text/bytes (syntax cases)."""
        if name in self.names:
            raise ValueError("duplicate vector " + name)
        if isinstance(wire, bytes):
            raw = wire
        elif isinstance(wire, str):
            raw = wire.encode("utf-8", "surrogatepass")
        else:
            raw = canon(wire).encode("utf-8")
            if check and accepts(family, wire) != (expect == "accept"):
                raise ValueError("reference validator disagrees with %s (%s)" % (name, reason))
        if expect == "accept":
            # Every accept vector must already be canonical and in bounds.
            if len(raw) > MAX_CANONICAL or canon(json.loads(raw)).encode("utf-8") != raw:
                raise ValueError("accept vector is not canonical: " + name)
            if not accepts(family, json.loads(raw)):
                raise ValueError("accept vector is invalid: " + name)
        self.names.add(name)
        item = {"name": name, "family": family, "expect": expect}
        reader = reader_expectation(name, family, expect)
        if reader is not None:
            item["reader"] = reader
        item.update({"reason": reason, "wire": b64url(raw)})
        self.items.append(item)


def get_path(doc, path):
    for key in path:
        doc = doc[key]
    return doc


def set_path(doc, path, value):
    get_path(doc, path[:-1])[path[-1]] = value


def delete_path(doc, path):
    del get_path(doc, path[:-1])[path[-1]]


def path_name(path):
    return ".".join(str(p) for p in path) or "root"


def mutated(seed, path, value):
    doc = copy.deepcopy(seed)
    set_path(doc, path, value)
    return doc


def locations(value, node, path):
    """Yield (path, property node) for every property, descending into objects and last array items.

    The last item is mutated so byte-bound probes keep sorted collections sorted."""
    resolved = resolve(node)
    if "oneOf" in resolved:
        for variant in resolved["oneOf"]:
            if valid(value, variant):
                yield from locations(value, variant, path)
                return
    if isinstance(value, dict):
        for key, child in sorted(value.items()):
            prop = resolved.get("properties", {}).get(key)
            if prop is None:
                continue
            yield path + [key], prop
            yield from locations(child, prop, path + [key])
    if isinstance(value, list) and "items" in resolved and value:
        yield from locations(value[-1], resolved["items"], path + [len(value) - 1])


def field_def(prop):
    """The named definition a property uses, looking through a nullable oneOf."""
    if "$ref" in prop:
        return ref_name(prop)
    for variant in prop.get("oneOf", []):
        if "$ref" in variant:
            return ref_name(variant)
    return None


def nullable(prop):
    return any(v.get("type") == "null" for v in prop.get("oneOf", []))


def bounded_string(def_name, length, unit):
    """A pattern-valid string of exactly `length` units for a string definition."""
    if def_name == "providerIdentity":
        suffix = "@example.test"
        return unit * (length - len(suffix)) + suffix
    if def_name == "host":
        return "h" + unit * (length - 1)
    if def_name == "loopbackRedirectURI":
        prefix = "http://127.0.0.1:49152/"
        return prefix + unit * (length - len(prefix))
    if def_name == "microsoftRedirectURI":
        return "msauth." + unit.lower() * (length - len("msauth.://auth")) + "://auth"
    if def_name == "gmailAppPassword":
        return "abcd" * 4 + " " * (length - 16)
    return unit * length


# String definitions whose byte bound is also probed with two-byte scalars.
MULTIBYTE_OK = {"identifier", "messageReference", "credentialSecret", "username", "mailboxPath", "authorizationCode"}
NUL_REJECT = {"identifier", "messageReference", "cursor", "displayName", "credentialSecret", "username", "mailboxPath",
              "authorizationCode", "pkceCodeVerifier", "loopbackRedirectURI"}


def field_cases(vectors, family, seed, path, prop, once):
    base = "%s.%s" % (family, path_name(path))
    key = path[-1]
    name = field_def(prop)
    resolved = resolve(prop)
    label = (name or "inline") + ":" + str(key)
    value = get_path(seed, path)

    def add(tag, doc, expect, reason, check=True):
        vectors.add("%s.%s" % (base, tag), family, doc, expect, reason, check=check)

    # Required / optional members.
    if isinstance(key, str) and key != "kind":
        doc = copy.deepcopy(seed)
        delete_path(doc, path)
        expect = "accept" if accepts(family, doc) else "reject"
        add("missing", doc, expect, ("optional member may be omitted " if expect == "accept" else "required member ") + label)
        if expect == "accept":
            add("null", mutated(seed, path, None), "reject", "optional member is omitted, never null " + label)
        elif value is not None and not nullable(prop):
            add("null", mutated(seed, path, None), "reject", "non-nullable member " + label)
    if nullable(prop) and value is not None:
        add("null", mutated(seed, path, None), "accept", "nullable member " + label)

    # Closed nested objects.
    if isinstance(value, dict) and resolved.get("additionalProperties") is False and once(("object", name or label)):
        doc = copy.deepcopy(seed)
        get_path(doc, path)["unexpected"] = True
        add("unknownField", doc, "reject", "closed nested object " + label)
        first = sorted(value)[0]
        doc = copy.deepcopy(seed)
        get_path(doc, path)["@@DUPLICATE@@"] = None
        wire = canon(doc).replace('"@@DUPLICATE@@":null,', canon(first) + ":" + canon(value[first]) + ",", 1)
        add("duplicateField", wire, "reject", "duplicate nested key " + label, check=False)
        add("type.array", mutated(seed, path, [value]), "reject", "object type " + label)

    # Booleans.
    if resolved.get("type") == "boolean":
        add("boolean.flip", mutated(seed, path, not value), "accept" if accepts(family, mutated(seed, path, not value)) else "reject", "boolean value " + label)
        for other, tag in [("true", "string"), (1, "number")]:
            add("boolean." + tag, mutated(seed, path, other), "reject", "boolean type " + label)

    # Constants.
    if "const" in resolved and key != "kind":
        add("const.other", mutated(seed, path, "2"), "reject", "constant member " + label)
        add("const.number", mutated(seed, path, 1), "reject", "constant member type " + label)

    # Closed enums: every value and near misses.
    enum = resolved.get("enum")
    if enum and once(("enum", label)):
        for option in enum:
            doc = mutated(seed, path, option)
            if option != value:
                add("enum." + option, doc, "accept" if accepts(family, doc) else "reject", "closed enum value " + label)
        for miss, tag in [("unknown", "unknown"), (enum[-1].upper(), "upperCase"), (" " + enum[0], "leadingSpace"), ("", "empty")]:
            add("enum.reject." + tag, mutated(seed, path, miss), "reject", "value outside closed enum " + label)

    # Integers (page limits).
    if resolved.get("type") == "integer" and once(("integer", label)):
        low, high = resolved["minimum"], resolved["maximum"]
        for number, expect in [(low - 1, "reject"), (low, "accept"), (high, "accept"), (high + 1, "reject")]:
            add("integer.%d" % number, mutated(seed, path, number), expect, "integer bound %d..%d %s" % (low, high, label))
        add("integer.string", mutated(seed, path, str(value)), "reject", "integer type " + label)
        doc = mutated(seed, path, "@@NUMBER@@")
        for lexeme, tag in [("50.0", "fraction"), ("5e1", "exponent"), ("050", "leadingZero"), ("-1", "negative")]:
            add("integer." + tag, canon(doc).replace('"@@NUMBER@@"', lexeme), "reject", "non-canonical integer lexeme " + label, check=False)

    # Strings.
    if isinstance(value, str) and resolved.get("type") == "string" and once(("string", label)):
        limit = resolved.get("x-plainpost-maxUtf8Bytes")
        if limit and name not in ("logicalMailboxID", "port", "uint32Decimal", "positiveDecimal"):
            units = [("x" if name != "host" else "a", "ascii")]
            if name in MULTIBYTE_OK and once(("twoByte", name)):
                units.append(("\u00e9", "twoByte"))
            for unit, tag in units:
                count = limit // len(utf8(unit))
                at_bound = bounded_string(name, count, unit)
                if tag == "twoByte":
                    # One byte over while still far below maxLength code points.
                    over = at_bound + "x"
                else:
                    over = bounded_string(name, count + 1, unit)
                add("maxBytes.%s.atBound" % tag, mutated(seed, path, at_bound), "accept" if accepts(family, mutated(seed, path, at_bound)) else "reject", "%d UTF-8 byte bound %s" % (limit, label))
                add("maxBytes.%s.overBound" % tag, mutated(seed, path, over), "reject", "%d UTF-8 byte bound %s" % (limit, label))
        if resolved.get("minLength", 0) > 0:
            add("empty", mutated(seed, path, ""), "reject", "empty string " + label)
        if name in NUL_REJECT:
            add("nul", mutated(seed, path, "a\u0000b"), "reject", "NUL in string " + label)
        add("type.number", mutated(seed, path, 7), "reject", "string type " + label)

    # Arrays.
    if isinstance(value, list) and "maxItems" in resolved and once(("array", family, label)):
        limit = resolved["maxItems"]
        items = resolve(resolved["items"])
        if "minItems" in resolved:
            low = resolved["minItems"]
            add("minItems.%d" % (low - 1), mutated(seed, path, bounded_items(name, items, path, seed, low - 1)), "reject", "array lower bound %s" % label)
            add("minItems.%d" % low, mutated(seed, path, bounded_items(name, items, path, seed, low)), "accept", "array lower bound %s" % label)
        add("maxItems.atBound", mutated(seed, path, bounded_items(name, items, path, seed, limit)), "accept", "array bound %d items %s" % (limit, label))
        add("maxItems.overBound", mutated(seed, path, bounded_items(name, items, path, seed, limit + 1)), "reject", "array bound %d items %s" % (limit, label))
        add("type.object", mutated(seed, path, {}), "reject", "array type " + label)


def bounded_items(name, items, path, seed, count):
    """Distinct, correctly ordered items so only the count is under test."""
    key = path[-1]
    owner = get_path(seed, path[:-1])
    if key == "accounts":
        result = []
        for i in range(count):
            logical_id = logical([(i >> 8) & 255, i & 255] + [1] * 30)
            result.append({"assignments": [], "logicalMailboxID": logical_id, "primary": i == 0, "providerIdentity": "a%03d@x" % i, "providerKind": "gmail", "state": "ready"})
        return result
    if key == "assignments":
        return [{"displayName": "", "logicalMailboxID": None, "mailboxHandle": "h%03d" % i, "role": "other"} for i in range(count)]
    if key == "memberships":
        return [{"flags": [], "logicalMailboxID": LOGICAL_A, "mailboxPath": "m%03d" % i, "uid": str(i + 1), "uidValidity": "1"} for i in range(count)]
    if key == "records":
        return [{"memberships": [], "messageID": "m%03d" % i, "rfcMessageID": None} for i in range(count)]
    if key == "messageIDs":
        return ["m%03d" % i for i in range(count)]
    if key == "roots":
        return ["r%03d@example.test" % i for i in range(count)]
    if key == "changes":
        return [{"kind": "upsert", "logicalMailboxID": LOGICAL_A, "messageID": "m%03d" % i, "threadID": "t%03d" % i} for i in range(count)]
    if key == "waitingAccounts":
        return [logical([(i >> 8) & 255, i & 255] + [2] * 30) for i in range(count)]
    if key == "resetAccounts":
        return [logical([(i >> 8) & 255, i & 255] + [5] * 30) for i in range(count)]
    if key in ("removed", "unavailable"):
        return [logical([(i >> 8) & 255, i & 255] + [3 if key == "removed" else 4] * 30) for i in range(count)]
    if key == "flags":
        values = items["enum"]
        return (values * 2)[:count] if count > len(values) else values[:count]
    raise ValueError("no bounded items for " + key)


def family_cases(vectors, family, seed):
    text = canon(seed)
    vectors.add(family + ".seed", family, seed, "accept", "canonical seed")
    doc = copy.deepcopy(seed)
    del doc["kind"]
    vectors.add(family + ".kind.missing", family, doc, "reject", "family kind is required")
    vectors.add(family + ".kind.unknownVersion", family, mutated(seed, ["kind"], seed["kind"].replace(".v1", ".v2")), "reject", "unknown family version")
    other = "node-sync.problem.v1" if family != "mailCapabilities" else "node-sync.mail-accounts-result.v1"
    vectors.add(family + ".kind.otherFamily", family, mutated(seed, ["kind"], other), "reject", "family kind names another family")
    doc = copy.deepcopy(seed)
    doc["unexpected"] = True
    vectors.add(family + ".unknownField", family, doc, "reject", "closed object rejects unknown field")
    first = sorted(seed)[0]
    vectors.add(family + ".duplicateField", family, "{" + canon(first) + ":" + canon(seed[first]) + "," + text[1:], "reject", "duplicate top-level key", check=False)
    vectors.add(family + ".syntax.whitespace", family, text.replace(":", ": ", 1), "reject", "insignificant whitespace is not canonical", check=False)
    vectors.add(family + ".syntax.trailingNewline", family, text + "\n", "reject", "trailing bytes are not canonical", check=False)
    keys = sorted(seed)
    reordered = "{" + ",".join(canon(k) + ":" + canon(seed[k]) for k in reversed(keys)) + "}"
    vectors.add(family + ".syntax.keyOrder", family, reordered, "reject", "object keys sort by UTF-8 bytes", check=False)
    vectors.add(family + ".syntax.topLevelArray", family, "[" + text + "]", "reject", "family must be an object", check=False)
    def once(key):
        # Shared definitions are probed once across families; arrays per family.
        if key in vectors.seen:
            return False
        vectors.seen.add(key)
        return True

    for path, prop in locations(seed, DEFS[family], []):
        field_cases(vectors, family, seed, path, prop, once)


def special_cases(vectors):
    add = vectors.add
    # Logical mailbox identities.
    seed = SEEDS["providerRemoveRequest"]
    for value, tag in [("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "allZero"), (LOGICAL_B + "=", "padded"), (LOGICAL_B[:-1], "short"),
                       (LOGICAL_B[:-1] + "B", "nonCanonicalTrailingBits"), (LOGICAL_B.replace("C", "+"), "standardAlphabet")]:
        add("providerRemoveRequest.logicalMailboxID." + tag, "providerRemoveRequest", mutated(seed, ["logicalMailboxID"], value), "reject", "logical mailbox ID is 32 nonzero bytes in canonical raw base64url")

    # Provider identities: lower-case addr-spec.
    for value, expect, tag in [
        ("Ada@example.test", "reject", "upperCaseLocal"), ("ada@Example.test", "reject", "upperCaseDomain"), ("ada", "reject", "missingAt"),
        ("@example.test", "reject", "emptyLocal"), ("ada@", "reject", "emptyDomain"), ("ada@b@example.test", "reject", "twoAts"),
        ("ada @example.test", "reject", "space"), ("ada@example.test\n", "reject", "trailingNewline"), ("ad\u00e1@example.test", "reject", "nonASCII"),
        ("a.b+tag@mail.example-host.test", "accept", "dotAtom"), ("a@b", "accept", "minimum"),
    ]:
        add("providerRemoveRequest.expectedProviderIdentity.syntax." + tag, "providerRemoveRequest", mutated(seed, ["expectedProviderIdentity"], value), expect, "identity is a lower-case addr-spec of at most 320 bytes")
    accounts = SEEDS["mailAccountsResult"]
    add("mailAccountsResult.accounts.1.providerIdentity.syntax.upperCase", "mailAccountsResult", mutated(accounts, ["accounts", 1, "providerIdentity"], "ADA@example.test"), "reject", "identity is lower-case")
    add("providerImportResult.providerIdentity.syntax.upperCase", "providerImportResult", mutated(SEEDS["providerImportResult"], ["providerIdentity"], "Grace@example.test"), "reject", "identity is lower-case")

    # Credentials: CR, LF and NUL are rejected; invalid UTF-8 never decodes.
    for family, field in [("googleTokenImportRequest", "refreshToken"), ("imapProviderImportRequest", "password"), ("imapProviderImportRequest", "username"),
                          ("googleAuthorizeRequest", "authorizationCode")]:
        seed = SEEDS[family]
        for char, tag in [("\r", "carriageReturn"), ("\n", "lineFeed"), ("\u0000", "nul"), ("\r\n", "crlf")]:
            add("%s.%s.control.%s" % (family, field, tag), family, mutated(seed, [field], "secret" + char + "value"), "reject", "credential text excludes CR, LF and NUL")
        add("%s.%s.control.tab" % (family, field), family, mutated(seed, [field], "secret\tvalue"), "accept", "other control characters are carried verbatim")
        marker = mutated(seed, [field], "secret@@INVALID@@")
        wire = canon(marker).encode("utf-8").replace(b"@@INVALID@@", b"\xff")
        add("%s.%s.invalidUTF8" % (family, field), family, wire, "reject", "invalid UTF-8 byte sequence", check=False)
        wire = canon(marker).encode("utf-8").replace(b"@@INVALID@@", b"\\ud800")
        add("%s.%s.loneSurrogateEscape" % (family, field), family, wire, "reject", "lone surrogate escape", check=False)
        wire = canon(mutated(seed, [field], "a")).encode("utf-8").replace(b'"a"', b'"\\u0061"')
        add("%s.%s.escapedLetter" % (family, field), family, wire, "reject", "escapes beyond minimal RFC 8259 escaping are not canonical", check=False)

    # Endpoints.
    seed = SEEDS["imapProviderImportRequest"]
    for value, expect, tag in [("0", "reject", "zero"), ("1", "accept", "one"), ("65535", "accept", "max"), ("65536", "reject", "overMax"),
                               ("01", "reject", "leadingZero"), ("993 ", "reject", "trailingSpace"), ("+993", "reject", "plusSign"), ("-1", "reject", "negative")]:
        add("imapProviderImportRequest.imap.port.decimal." + tag, "imapProviderImportRequest", mutated(seed, ["imap", "port"], value), expect, "port is a canonical decimal string 1...65535")
    for value, expect, tag in [("IMAP.example.test", "reject", "upperCase"), ("imap.example.test.", "reject", "trailingDot"), ("-imap.example.test", "reject", "leadingHyphen"),
                               ("imap example.test", "reject", "space"), ("imap_example.test", "reject", "underscore"), ("192.0.2.10", "accept", "ipv4"), ("[2001:db8::1]", "reject", "ipv6Literal"),
                               ("mail", "accept", "singleLabel")]:
        add("imapProviderImportRequest.smtp.host.syntax." + tag, "imapProviderImportRequest", mutated(seed, ["smtp", "host"], value), expect, "host is a lower-case DNS name or IPv4 address of at most 253 bytes")

    # Mailbox role paths are distinct.
    for role in ["archive", "drafts", "sent", "trash"]:
        add("imapProviderImportRequest.roles.duplicate." + role, "imapProviderImportRequest", mutated(seed, ["roles", role], "INBOX"), "reject", "each role names a distinct mailbox path")
    doc = copy.deepcopy(seed)
    del doc["roles"]["archive"]
    doc["roles"]["trash"] = "Drafts"
    add("imapProviderImportRequest.roles.duplicate.withoutArchive", "imapProviderImportRequest", doc, "reject", "each role names a distinct mailbox path")
    add("imapProviderImportRequest.roles.caseDistinct", "imapProviderImportRequest", mutated(seed, ["roles", "archive"], "inbox"), "accept", "paths compare as exact UTF-8 bytes")

    # Capabilities version.
    seed = SEEDS["mailCapabilities"]
    for value, tag in [("2", "two"), ("0", "zero"), ("", "empty"), ("1.0", "fraction"), ("v1", "prefixed")]:
        add("mailCapabilities.version.reject." + tag, "mailCapabilities", mutated(seed, ["version"], value), "reject", "only version 1 decodes")
    add("mailCapabilities.allFalse", "mailCapabilities", {**seed, "googleImport": False, "imapImport": False, "mirrorCoordinates": False, "multiAccount": False}, "accept", "every capability may be absent")
    add("mailCapabilities.mailboxLimit", "mailCapabilities", {**seed, "mailboxLimit": 10}, "accept", "a Node with a mailbox cap names it")
    add("mailCapabilities.mailboxLimit.max", "mailCapabilities", {**seed, "mailboxLimit": 200}, "accept", "the cap is at most the account listing bound")
    for value, tag in [(0, "zero"), (201, "overListingBound"), (-1, "negative"), ("10", "string")]:
        add("mailCapabilities.mailboxLimit.reject." + tag, "mailCapabilities", {**seed, "mailboxLimit": value}, "reject", "a cap is 1 to 200; no cap is omitted")

    # Account catalogs.
    seed = SEEDS["mailAccountsResult"]
    empty = mutated(seed, ["accounts"], [])
    add("mailAccountsResult.accounts.empty", "mailAccountsResult", mutated(empty, ["primaryState"], "none"), "accept", "a Node without provider accounts")
    add("mailAccountsResult.accounts.emptyUnavailable", "mailAccountsResult", mutated(empty, ["primaryState"], "unavailable"), "accept", "only an unrepresentable primary account exists")
    add("mailAccountsResult.accounts.emptyAvailable", "mailAccountsResult", empty, "reject", "primaryState available names a listed primary account")
    doc = copy.deepcopy(seed)
    doc["accounts"] = [doc["accounts"][0]]
    doc["primaryState"] = "unavailable"
    add("mailAccountsResult.primaryState.unavailableWithSecondaries", "mailAccountsResult", doc, "accept", "an unrepresentable primary is omitted while secondaries are listed")
    add("mailAccountsResult.primaryState.noneWithAccounts", "mailAccountsResult", mutated(doc, ["primaryState"], "none"), "reject", "primaryState none means no provider accounts")
    add("mailAccountsResult.primaryState.availableWithoutPrimary", "mailAccountsResult", mutated(doc, ["primaryState"], "available"), "reject", "primaryState available names a listed primary account")
    add("mailAccountsResult.primaryState.unavailableWithPrimary", "mailAccountsResult", mutated(seed, ["primaryState"], "unavailable"), "reject", "a listed primary account is available")

    doc = copy.deepcopy(seed)
    doc["accounts"][0]["primary"] = True
    add("mailAccountsResult.primary.two", "mailAccountsResult", doc, "reject", "exactly one primary account")
    doc = copy.deepcopy(seed)
    doc["accounts"][1]["primary"] = False
    add("mailAccountsResult.primary.none", "mailAccountsResult", doc, "reject", "exactly one primary account")
    doc = copy.deepcopy(seed)
    doc["accounts"] = [doc["accounts"][1], doc["accounts"][0]]
    add("mailAccountsResult.order.primaryFirst", "mailAccountsResult", doc, "accept", "the Node chooses account order")
    doc = copy.deepcopy(seed)
    doc["accounts"][0]["logicalMailboxID"] = LOGICAL_A
    add("mailAccountsResult.logicalMailboxID.duplicate", "mailAccountsResult", doc, "reject", "each account is one logical mailbox")
    doc = copy.deepcopy(seed)
    doc["accounts"][0]["providerIdentity"] = "ada@example.test"
    add("mailAccountsResult.providerIdentity.duplicate", "mailAccountsResult", doc, "reject", "each provider identity is bound to one logical mailbox")
    doc = copy.deepcopy(seed)
    doc["accounts"][1]["assignments"][1]["logicalMailboxID"] = LOGICAL_B
    add("mailAccountsResult.assignments.otherLogicalMailbox", "mailAccountsResult", doc, "reject", "assignments belong to their own account")
    add("mailAccountsResult.assignments.authorityEpoch.zero", "mailAccountsResult", mutated(seed, ["accounts", 1, "assignments", 1, "authorityEpoch"], "0"), "reject", "authority epoch is positive")
    # Accounts the catalog names without describing.
    bare = copy.deepcopy(seed)
    del bare["removed"], bare["unavailable"]
    add("mailAccountsResult.bare", "mailAccountsResult", bare, "accept", "a Node that names no removed or unavailable account, and one that predates them")
    for member in ("removed", "unavailable"):
        add("mailAccountsResult.%s.unsorted" % member, "mailAccountsResult", mutated(seed, [member], list(reversed(seed[member]))), "reject", "sorted by logical mailbox bytes")
        add("mailAccountsResult.%s.duplicate" % member, "mailAccountsResult", mutated(seed, [member], [seed[member][0]] * 2), "reject", "each logical mailbox once")
        add("mailAccountsResult.%s.listedAccount" % member, "mailAccountsResult", mutated(seed, [member], [LOGICAL_A]), "reject", "a described account is neither removed nor unavailable")
    add("mailAccountsResult.removed.alsoUnavailable", "mailAccountsResult", mutated(seed, ["removed"], [LOGICAL_UNAVAILABLE[0]]), "reject", "a removed account is not held")
    doc = copy.deepcopy(seed)
    doc["accounts"], doc["primaryState"] = [], "none"
    add("mailAccountsResult.accounts.emptyWithRemoved", "mailAccountsResult", doc, "accept", "the last account was removed, and others are held but not describable")
    doc = copy.deepcopy(SEEDS["providerImportResult"])
    doc["assignments"][0]["logicalMailboxID"] = LOGICAL_A
    add("providerImportResult.assignments.otherLogicalMailbox", "providerImportResult", doc, "reject", "assignments belong to the imported account")
    add("providerImportResult.assignments.empty", "providerImportResult", mutated(SEEDS["providerImportResult"], ["assignments"], []), "accept", "import without assigned mailboxes")

    # All-account delta pages.
    seed = SEEDS["mailDeltaPage"]
    add("mailDeltaPage.waitingAccounts.empty", "mailDeltaPage", mutated(seed, ["waitingAccounts"], []), "accept", "no account is waiting for its first import")
    add("mailDeltaPage.changes.empty", "mailDeltaPage", mutated(seed, ["changes"], []), "accept", "no committed change")
    add("mailDeltaPage.waitingAccounts.unsorted", "mailDeltaPage", mutated(seed, ["waitingAccounts"], [LOGICAL_B, LOGICAL_A[:-1] + "A"]), "reject", "waiting accounts sort by logical mailbox bytes")
    add("mailDeltaPage.waitingAccounts.sorted", "mailDeltaPage", mutated(mutated(seed, ["changes"], []), ["waitingAccounts"], [LOGICAL_A, LOGICAL_B]), "accept", "waiting accounts sort by logical mailbox bytes")
    add("mailDeltaPage.waitingAccounts.duplicate", "mailDeltaPage", mutated(seed, ["waitingAccounts"], [LOGICAL_B, LOGICAL_B]), "reject", "a waiting account is listed once")
    add("mailDeltaPage.changes.namesWaitingAccount", "mailDeltaPage", mutated(seed, ["changes", 2, "logicalMailboxID"], LOGICAL_B), "reject", "a waiting account contributes no change")
    add("mailDeltaPage.revision.zero", "mailDeltaPage", mutated(seed, ["revision"], "0"), "reject", "revision is a positive decimal")
    add("mailDeltaPage.changes.upsertWithoutThread", "mailDeltaPage", mutated(seed, ["changes", 2, "threadID"], None), "reject", "an upsert names its thread")
    for kind in ["epoch_reset", "membership_removed"]:
        add("mailDeltaPage.changes.kind." + kind, "mailDeltaPage", mutated(seed, ["changes", 0, "kind"], kind), "accept", "metadata-only change kind")
    add("mailDeltaPage.changes.kind.unknown", "mailDeltaPage", mutated(seed, ["changes", 0, "kind"], "moved"), "reject", "closed change kind")
    add("mailDeltaPage.changes.tombstoneWithThread", "mailDeltaPage", mutated(seed, ["changes", 1, "threadID"], "gm2.thread-001"), "reject", "a tombstone carries no thread")
    add("mailDeltaPage.changes.baselineWithMessage", "mailDeltaPage", mutated(seed, ["changes", 0, "messageID"], "gm2.message-003"), "reject", "metadata-only changes carry no message")
    # hasCalendarPart: only on an upsert, only as true, only for a client that asked (calendarFlags); the seed is
    # an older Node's page, or one for a client that didn't ask, with no member at all.
    calendar = mutated(seed, ["changes", 2, "hasCalendarPart"], True)
    add("mailDeltaPage.changes.upsert.hasCalendarPart", "mailDeltaPage", calendar, "accept", "an upsert whose message has a calendar part (an inline or attached text/calendar leaf)")
    add("mailDeltaPage.changes.upsert.hasCalendarPart.false", "mailDeltaPage", mutated(seed, ["changes", 2, "hasCalendarPart"], False), "reject", "hasCalendarPart is omitted, never false")
    add("mailDeltaPage.changes.upsert.hasCalendarPart.null", "mailDeltaPage", mutated(seed, ["changes", 2, "hasCalendarPart"], None), "reject", "hasCalendarPart is omitted, never null")
    add("mailDeltaPage.changes.upsert.hasCalendarPart.string", "mailDeltaPage", mutated(seed, ["changes", 2, "hasCalendarPart"], "true"), "reject", "hasCalendarPart is the boolean true")
    add("mailDeltaPage.changes.tombstone.hasCalendarPart", "mailDeltaPage", mutated(seed, ["changes", 1, "hasCalendarPart"], True), "reject", "only an upsert carries hasCalendarPart")
    add("mailDeltaPage.changes.baseline.hasCalendarPart", "mailDeltaPage", mutated(seed, ["changes", 0, "hasCalendarPart"], True), "reject", "only an upsert carries hasCalendarPart")
    text = canon(calendar)
    add("mailDeltaPage.changes.upsert.hasCalendarPart.keyOrder", "mailDeltaPage", text.replace('{"hasCalendarPart":true,"kind":"upsert",', '{"kind":"upsert","hasCalendarPart":true,', 1), "reject", "hasCalendarPart sorts first in its change", check=False)

    # A removal names the message that left the mailbox (issue #55), so a device re-coordinates that one message;
    # null is a removal the Node could not name, which a device answers by auditing the account.
    removal = mutated(mutated(seed, ["changes", 0, "kind"], "membership_removed"), ["changes", 0, "messageID"], "gm2.message-003")
    add("mailDeltaPage.changes.removal.namesMessage", "mailDeltaPage", removal, "accept", "a removal names the message that left the mailbox")
    add("mailDeltaPage.changes.removal.withThread", "mailDeltaPage", mutated(removal, ["changes", 0, "threadID"], "gm2.thread-003"), "reject", "a removal carries no thread")
    add("mailDeltaPage.changes.removal.emptyMessage", "mailDeltaPage", mutated(removal, ["changes", 0, "messageID"], ""), "reject", "a named message is an identifier")
    add("mailDeltaPage.changes.epochResetWithMessage", "mailDeltaPage", mutated(mutated(seed, ["changes", 0, "kind"], "epoch_reset"), ["changes", 0, "messageID"], "gm2.message-003"), "reject", "only a removal among the metadata changes names a message")
    # flagsOnly: an upsert that changed nothing but flags or labels (issue #55), so a device reads the message's
    # coordinates and not the message. Only on an upsert, only as true.
    flags = mutated(seed, ["changes", 2, "flagsOnly"], True)
    add("mailDeltaPage.changes.upsert.flagsOnly", "mailDeltaPage", flags, "accept", "an upsert that changed only flags or labels")
    add("mailDeltaPage.changes.upsert.flagsOnly.withCalendarPart", "mailDeltaPage", mutated(flags, ["changes", 2, "hasCalendarPart"], True), "accept", "a flag change of a message that has a calendar part")
    add("mailDeltaPage.changes.upsert.flagsOnly.false", "mailDeltaPage", mutated(seed, ["changes", 2, "flagsOnly"], False), "reject", "flagsOnly is omitted, never false")
    add("mailDeltaPage.changes.upsert.flagsOnly.null", "mailDeltaPage", mutated(seed, ["changes", 2, "flagsOnly"], None), "reject", "flagsOnly is omitted, never null")
    add("mailDeltaPage.changes.tombstone.flagsOnly", "mailDeltaPage", mutated(seed, ["changes", 1, "flagsOnly"], True), "reject", "only an upsert carries flagsOnly")
    add("mailDeltaPage.changes.removal.flagsOnly", "mailDeltaPage", mutated(removal, ["changes", 0, "flagsOnly"], True), "reject", "only an upsert carries flagsOnly")
    text = canon(flags)
    add("mailDeltaPage.changes.upsert.flagsOnly.keyOrder", "mailDeltaPage", text.replace('{"flagsOnly":true,"kind":"upsert",', '{"kind":"upsert","flagsOnly":true,', 1), "reject", "flagsOnly sorts first in its change", check=False)
    # resetAccounts (issue #84, NA-1): only for a client that names delta_account_reset.v1, and only when non-empty.
    # The seed leaves it out, as every page to any other client does.
    reset = mutated(seed, ["resetAccounts"], [LOGICAL_RESET])
    add("mailDeltaPage.resetAccounts.one", "mailDeltaPage", reset, "accept", "an account whose own scope changed: its changes are left out and the device snapshots it again")
    add("mailDeltaPage.resetAccounts.withoutChanges", "mailDeltaPage", mutated(reset, ["changes"], []), "accept", "a page that only names an account to snapshot again")
    add("mailDeltaPage.resetAccounts.sorted", "mailDeltaPage", mutated(seed, ["resetAccounts"], [LOGICAL_RESET, LOGICAL_RESET_2]), "accept", "reset accounts sort by logical mailbox bytes")
    add("mailDeltaPage.resetAccounts.unsorted", "mailDeltaPage", mutated(seed, ["resetAccounts"], [LOGICAL_RESET_2, LOGICAL_RESET]), "reject", "reset accounts sort by logical mailbox bytes")
    add("mailDeltaPage.resetAccounts.duplicate", "mailDeltaPage", mutated(seed, ["resetAccounts"], [LOGICAL_RESET, LOGICAL_RESET]), "reject", "a reset account is listed once")
    add("mailDeltaPage.resetAccounts.empty", "mailDeltaPage", mutated(seed, ["resetAccounts"], []), "reject", "resetAccounts is omitted, never empty")
    add("mailDeltaPage.resetAccounts.null", "mailDeltaPage", mutated(seed, ["resetAccounts"], None), "reject", "resetAccounts is omitted, never null")
    add("mailDeltaPage.resetAccounts.type.object", "mailDeltaPage", mutated(seed, ["resetAccounts"], {}), "reject", "resetAccounts is an array")
    add("mailDeltaPage.resetAccounts.invalidLogical", "mailDeltaPage", mutated(seed, ["resetAccounts"], ["AAAA"]), "reject", "a reset account is a logical mailbox")
    add("mailDeltaPage.resetAccounts.maxItems.atBound", "mailDeltaPage", mutated(mutated(seed, ["changes"], []), ["resetAccounts"], bounded_items("resetAccounts", None, ["resetAccounts"], seed, 200)), "accept", "array bound 200 items resetAccounts")
    add("mailDeltaPage.resetAccounts.maxItems.overBound", "mailDeltaPage", mutated(mutated(seed, ["changes"], []), ["resetAccounts"], bounded_items("resetAccounts", None, ["resetAccounts"], seed, 201)), "reject", "array bound 200 items resetAccounts")
    add("mailDeltaPage.resetAccounts.isWaiting", "mailDeltaPage", mutated(seed, ["resetAccounts"], [LOGICAL_B]), "reject", "a waiting account is not reset")
    add("mailDeltaPage.changes.namesResetAccount", "mailDeltaPage", mutated(seed, ["resetAccounts"], [LOGICAL_A]), "reject", "a reset account contributes no change")
    text = canon(reset)
    swapped = text.replace('"nextCursor":"opaque-tail-001","resetAccounts":["' + LOGICAL_RESET + '"]', '"resetAccounts":["' + LOGICAL_RESET + '"],"nextCursor":"opaque-tail-001"', 1)
    add("mailDeltaPage.resetAccounts.keyOrder", "mailDeltaPage", swapped, "reject", "resetAccounts sorts between nextCursor and revision", check=False)

    # Account snapshot cursors.
    seed = SEEDS["accountSnapshotRequest"]
    add("accountSnapshotRequest.after.opaque", "accountSnapshotRequest", mutated(seed, ["after"], "opaque/+=cursor"), "accept", "opaque continuation cursor")

    # Mirror coordinate requests.
    seed = SEEDS["mirrorCoordinatesRequest"]
    for value, tag in [(["gm2.message-002", "gm2.message-001"], "unsorted"), (["gm2.message-001", "gm2.message-001"], "duplicate"),
                       (["b", "B"], "byteOrder"), (["gm2.message-001", ""], "emptyIdentifier")]:
        add("mirrorCoordinatesRequest.messageIDs." + tag, "mirrorCoordinatesRequest", mutated(seed, ["messageIDs"], value), "reject", "message IDs are 1...200 identifiers sorted by UTF-8 bytes without duplicates")
    add("mirrorCoordinatesRequest.messageIDs.byteOrderAccepted", "mirrorCoordinatesRequest", mutated(seed, ["messageIDs"], ["B", "b"]), "accept", "message IDs sort by UTF-8 bytes")
    add("mirrorCoordinatesRequest.messageIDs.single", "mirrorCoordinatesRequest", mutated(seed, ["messageIDs"], ["gm2.message-001"]), "accept", "one message ID")

    # Mirror coordinate results.
    seed = SEEDS["mirrorCoordinatesResult"]
    membership = ["records", 1, "memberships", 0]
    for field in ["uid", "uidValidity"]:
        for value, expect, tag in [("0", "reject", "zero"), ("1", "accept", "one"), ("4294967295", "accept", "max"), ("4294967296", "reject", "overMax"),
                                   ("01", "reject", "leadingZero"), ("00", "reject", "zeros"), ("-1", "reject", "negative"), ("+7", "reject", "plusSign"), (" 7", "reject", "leadingSpace"),
                                   ("18446744073709551616", "reject", "overUInt64")]:
            add("mirrorCoordinatesResult.%s.decimal.%s" % (field, tag), "mirrorCoordinatesResult", mutated(seed, membership + [field], value), expect, "%s is a canonical decimal 1...4294967295" % field)
        add("mirrorCoordinatesResult.%s.type.number" % field, "mirrorCoordinatesResult", mutated(seed, membership + [field], 42), "reject", "%s is a decimal string" % field)
    for value, expect, tag in [(["seen", "flagged"], "reject", "unsorted"), (["seen", "seen"], "reject", "duplicate"), (["Seen"], "reject", "upperCase"),
                               (["\\Seen"], "reject", "imapSystemFlag"), (["answered", "deleted", "draft", "flagged", "seen"], "accept", "all")]:
        add("mirrorCoordinatesResult.flags." + tag, "mirrorCoordinatesResult", mutated(seed, membership + ["flags"], value), expect, "flags are a sorted unique subset of the closed flag set")
    doc = copy.deepcopy(seed)
    doc["records"] = [doc["records"][1], doc["records"][0]]
    add("mirrorCoordinatesResult.records.unsorted", "mirrorCoordinatesResult", doc, "reject", "records sort by message ID bytes")
    doc = copy.deepcopy(seed)
    doc["records"][0]["messageID"] = doc["records"][1]["messageID"]
    add("mirrorCoordinatesResult.records.duplicate", "mirrorCoordinatesResult", doc, "reject", "one record per message ID")
    doc = copy.deepcopy(seed)
    memberships = doc["records"][1]["memberships"]
    doc["records"][1]["memberships"] = [memberships[1], memberships[0]]
    add("mirrorCoordinatesResult.memberships.unsorted", "mirrorCoordinatesResult", doc, "reject", "memberships sort by logical mailbox bytes, then mailbox path bytes")
    doc = copy.deepcopy(seed)
    doc["records"][1]["memberships"][1]["logicalMailboxID"] = LOGICAL_A
    doc["records"][1]["memberships"][1]["mailboxPath"] = "INBOX"
    add("mirrorCoordinatesResult.memberships.duplicate", "mirrorCoordinatesResult", doc, "reject", "one membership per logical mailbox and path")
    doc = copy.deepcopy(seed)
    doc["records"][1]["memberships"][1]["mailboxPath"] = "INBOX"
    add("mirrorCoordinatesResult.memberships.samePathOtherLogicalMailbox", "mirrorCoordinatesResult", doc, "accept", "the same path in two logical mailboxes is two memberships")
    doc = copy.deepcopy(seed)
    doc["records"][1]["memberships"][1]["logicalMailboxID"] = LOGICAL_A
    add("mirrorCoordinatesResult.memberships.pathOrder", "mirrorCoordinatesResult", doc, "accept", "memberships of one logical mailbox sort by path bytes")
    doc = copy.deepcopy(seed)
    doc["records"][1]["memberships"][0]["mailboxPath"] = "[Gmail]/All Mail"
    doc["records"][1]["memberships"][1]["logicalMailboxID"] = LOGICAL_A
    doc["records"][1]["memberships"][1]["mailboxPath"] = "INBOX"
    add("mirrorCoordinatesResult.memberships.pathOrderReversed", "mirrorCoordinatesResult", doc, "reject", "memberships of one logical mailbox sort by path bytes")
    add("mirrorCoordinatesResult.records.empty", "mirrorCoordinatesResult", mutated(seed, ["records"], []), "accept", "no known messages")
    doc = mutated(seed, ["records", 1, "memberships", 1, "mailboxPath"], "INBOX/\u00e9t\u00e9 <&>")
    add("mirrorCoordinatesResult.mailboxPath.literalCharacters", "mirrorCoordinatesResult", doc, "accept", "slash, <, >, & and non-ASCII stay literal")
    add("mirrorCoordinatesResult.rfcMessageID.empty", "mirrorCoordinatesResult", mutated(seed, ["records", 1, "rfcMessageID"], ""), "reject", "RFC Message-ID is null or nonempty")

    # Google authorization: an RFC 8252 loopback redirect and an RFC 7636 verifier.
    seed = SEEDS["googleAuthorizeRequest"]
    for value, expect, tag in [
        ("http://127.0.0.1:1024/", "accept", "lowestPort"), ("http://[::1]:65535/oauth/google", "accept", "ipv6Loopback"),
        ("http://127.0.0.1:8080/a/b-c_d.e~f", "accept", "unreservedPath"), ("http://127.0.0.1:53682/oauth/mail/google", "accept", "appMailPath"), ("http://127.0.0.1:1023/", "reject", "privilegedPort"),
        ("http://127.0.0.1:65536/", "reject", "overMaxPort"), ("http://127.0.0.1:08080/", "reject", "leadingZeroPort"),
        ("http://127.0.0.1/", "reject", "missingPort"), ("http://127.0.0.1:8080", "reject", "missingPath"),
        ("https://127.0.0.1:8080/", "reject", "https"), ("http://localhost:8080/", "reject", "localhost"),
        ("http://127.0.0.2:8080/", "reject", "otherLoopbackAddress"), ("http://[::2]:8080/", "reject", "otherIPv6"),
        ("http://user@127.0.0.1:8080/", "reject", "userinfo"), ("http://127.0.0.1:8080/?code=x", "reject", "query"),
        ("http://127.0.0.1:8080/#x", "reject", "fragment"), ("http://127.0.0.1:8080/a%2Fb", "reject", "percentEscape"),
        ("HTTP://127.0.0.1:8080/", "reject", "upperCaseScheme"), ("http://example.test:8080/", "reject", "remoteHost"),
    ]:
        add("googleAuthorizeRequest.redirectURI.syntax." + tag, "googleAuthorizeRequest", mutated(seed, ["redirectURI"], value), expect, "redirect URI is an http loopback URI on port 1024...65535 with an unreserved path")
    for value, expect, tag in [("x" * 42, "reject", "under43"), ("x" * 43, "accept", "minimum43"), ("a+b" + "x" * 41, "reject", "plus"),
                               ("a/b" + "x" * 41, "reject", "slash"), ("a=b" + "x" * 41, "reject", "equals"), ("-._~" + "x" * 39, "accept", "unreservedPunctuation")]:
        add("googleAuthorizeRequest.codeVerifier.syntax." + tag, "googleAuthorizeRequest", mutated(seed, ["codeVerifier"], value), expect, "code verifier is 43...128 unreserved characters")

    # Microsoft authorization: exactly the Mac's loopback path and the iPhone's msauth.<bundle id>://auth.
    seed = SEEDS["microsoftAuthorizeRequest"]
    for value, expect, tag in [
        ("http://127.0.0.1:1024/oauth/mail/microsoft", "accept", "lowestPort"), ("http://127.0.0.1:65535/oauth/mail/microsoft", "accept", "highestPort"),
        ("msauth.com.marynavdovenko.plainpost.ios://auth", "accept", "msauthScheme"), ("msauth.dev.plain-post+x://auth", "accept", "msauthSchemePunctuation"),
        ("msauth." + "a" * 121 + "://auth", "accept", "msauthSchemeLongest"), ("msauth." + "a" * 122 + "://auth", "reject", "msauthSchemeTooLong"),
        ("http://127.0.0.1:1023/oauth/mail/microsoft", "reject", "privilegedPort"),
        ("http://127.0.0.1:65536/oauth/mail/microsoft", "reject", "overMaxPort"), ("http://127.0.0.1:08080/oauth/mail/microsoft", "reject", "leadingZeroPort"),
        ("http://[::1]:53682/oauth/mail/microsoft", "reject", "ipv6"), ("http://localhost:53682/oauth/mail/microsoft", "reject", "localhost"),
        ("http://127.0.0.1:53682/oauth/mail/google", "reject", "googlePath"), ("http://127.0.0.1:53682/oauth/mail/microsoft/", "reject", "trailingSlash"),
        ("http://127.0.0.1:53682/oauth/mail/microsoft?x=1", "reject", "query"), ("https://127.0.0.1:53682/oauth/mail/microsoft", "reject", "https"),
        ("dev.plainpost-oauth+x:/oauth/microsoft", "reject", "oldCustomScheme"), ("msauth.com.example.app:/oauth/microsoft", "reject", "msauthOldPath"),
        ("msauth.://auth", "reject", "msauthNoBundle"), ("msauth.Com.example://auth", "reject", "msauthUpperCase"), ("MSAUTH.com.example://auth", "reject", "msauthUpperPrefix"),
        ("msauth.1app://auth", "reject", "msauthDigitFirst"), ("msauth.com_example://auth", "reject", "msauthUnderscore"),
        ("msauth.com.example://auth/", "reject", "msauthTrailingSlash"), ("msauth.com.example://auth?x=1", "reject", "msauthQuery"),
        ("msauth.com.example://Auth", "reject", "msauthHostCase"), ("msauth.com.example:/auth", "reject", "msauthSingleSlash"),
        ("com.example.app://auth", "reject", "noMsauthPrefix"), ("plainpost:/oauth/google", "reject", "customSchemeGooglePath"),
    ]:
        add("microsoftAuthorizeRequest.redirectURI.syntax." + tag, "microsoftAuthorizeRequest", mutated(seed, ["redirectURI"], value), expect, "the Mac's loopback path or the iPhone's msauth.<bundle id>://auth, nothing else")
    seed = SEEDS["microsoftProviderCapabilities"]
    off = {key: value for key, value in seed.items() if key != "clientID"}
    add("microsoftProviderCapabilities.off", "microsoftProviderCapabilities", dict(off, authorize=False), "accept", "a Node without its own client")
    add("microsoftProviderCapabilities.offWithClient", "microsoftProviderCapabilities", dict(seed, authorize=False), "reject", "off names no client")
    add("microsoftProviderCapabilities.onWithoutClient", "microsoftProviderCapabilities", off, "reject", "on names its client")
    add("microsoftProviderCapabilities.scopesReordered", "microsoftProviderCapabilities", dict(seed, scopes=list(reversed(MICROSOFT_SCOPES))), "reject", "the scopes are one exact list")

    # Gmail app passwords: 16 lower-case letters, spaces anywhere (Google shows four groups of four).
    seed = SEEDS["gmailPasswordImportRequest"]
    for value, expect, tag in [
        ("abcd abcd abcd abcd", "accept", "groupsOfFour"), (" abcdabcdabcdabcd ", "accept", "outerSpaces"), ("a b c d e f g h i j k l m n o p", "accept", "spacedLetters"),
        ("abcdabcdabcdabc", "reject", "fifteenLetters"), ("abcdabcdabcdabcda", "reject", "seventeenLetters"), ("ABCDABCDABCDABCD", "reject", "upperCase"),
        ("abcdabcdabcdabc1", "reject", "digit"), ("abcd-abcd-abcd-abcd", "reject", "hyphen"), ("abcd\tabcdabcdabcd", "reject", "tab"),
        ("abcdabcdabcdabc\u00e9", "reject", "nonASCII"), ("                ", "reject", "onlySpaces"),
    ]:
        add("gmailPasswordImportRequest.password.syntax." + tag, "gmailPasswordImportRequest", mutated(seed, ["password"], value), expect, "an app password is 16 lower-case letters, optionally separated by spaces")
    doc = mutated(seed, ["roles", "archive"], "[Gmail]/All Mail")
    add("gmailPasswordImportRequest.roles.archive", "gmailPasswordImportRequest", doc, "accept", "an archive path may name All Mail")
    add("gmailPasswordImportRequest.roles.duplicate.sent", "gmailPasswordImportRequest", mutated(seed, ["roles", "sent"], "INBOX"), "reject", "each role names a distinct mailbox path")

    # Whole-document syntax on one family.
    seed = canon(SEEDS["providerRemoveResult"])
    for wire, tag, reason in [
        (b"\xef\xbb\xbf" + seed.encode(), "bom", "byte order mark"), (b"", "empty", "empty body"), (seed.encode() + b"{}", "trailingValue", "trailing JSON value"),
        (seed[:-1].encode(), "unterminated", "unterminated object"), (seed.replace('"', "'").encode(), "singleQuotes", "single quotes"),
        (b'"removed"', "topLevelString", "family must be an object"), (b"null", "topLevelNull", "family must be an object"),
    ]:
        add("providerRemoveResult.syntax." + tag, "providerRemoveResult", wire, "reject", reason, check=False)
    wire = seed.replace('"state"', '"st\\u0061te"')
    add("providerRemoveResult.syntax.escapedKey", "providerRemoveResult", wire, "reject", "escaped keys are not canonical", check=False)
    wire = seed.replace('"state":"removed"', '"state":"removed","st\\u0061te":"absent"')
    add("providerRemoveResult.syntax.escapedDuplicateKey", "providerRemoveResult", wire, "reject", "duplicate key after unescaping", check=False)
    add("providerRemoveResult.syntax.caseAliasKey", "providerRemoveResult", seed.replace('"state"', '"State"'), "reject", "keys are case-sensitive", check=False)


def mailbox_page_cases(vectors):
    """The mailbox-page request's own rules: after or before or neither, never both; before is a calendar second."""
    add = vectors.add
    seed = SEEDS["mailboxPageRequest"]
    family = "mailboxPageRequest"
    first = copy.deepcopy(seed)
    del first["before"]
    add(family + ".first", family, first, "accept", "neither bound: the folder's newest page")
    after = dict(first, after="opaque/+=cursor")
    add(family + ".after.only", family, after, "accept", "a continuation carries its own position")
    add(family + ".after.withBefore", family, dict(seed, after="opaque/+=cursor"), "reject", "after and before never come together")
    add(family + ".after.empty", family, dict(first, after=""), "reject", "an absent continuation is omitted, never empty")
    add(family + ".after.null", family, dict(first, after=None), "reject", "an absent continuation is omitted, never null")
    add(family + ".after.nul", family, dict(first, after="a\u0000b"), "reject", "NUL in the continuation")
    add(family + ".after.maxBytes.atBound", family, dict(first, after="x" * 4096), "accept", "4096 UTF-8 byte bound")
    add(family + ".after.maxBytes.overBound", family, dict(first, after="x" * 4097), "reject", "4096 UTF-8 byte bound")
    add(family + ".after.type.number", family, dict(first, after=7), "reject", "string type")
    for value, expect, tag in [
        ("2024-02-29T23:59:59Z", "accept", "leapDay"), ("0001-01-01T00:00:00Z", "accept", "firstYear"),
        ("2026-02-29T12:00:00Z", "reject", "notALeapYear"), ("2026-04-31T12:00:00Z", "reject", "dayPastTheMonth"),
        ("2026-13-01T12:00:00Z", "reject", "month13"), ("2026-00-10T12:00:00Z", "reject", "month0"),
        ("2026-09-14T24:00:00Z", "reject", "hour24"), ("2026-09-14T12:60:00Z", "reject", "minute60"),
        ("2026-09-14T23:59:60Z", "reject", "leapSecond"), ("0000-01-01T00:00:00Z", "reject", "yearZero"),
        ("2026-09-14T12:00:00+00:00", "reject", "offset"), ("2026-09-14T12:00:00.000Z", "reject", "fraction"),
        ("2026-09-14t12:00:00z", "reject", "lowerCase"), ("2026-09-14 12:00:00Z", "reject", "space"),
    ]:
        add(family + ".before.receivedAt.syntax." + tag, family, mutated(seed, ["before", "receivedAt"], value), expect,
            "receivedAt is an RFC 3339 UTC second the calendar has")
    add(family + ".mailboxPath.unicode", family, mutated(seed, ["mailboxPath"], "Archiv/R\u00fcckblick"), "accept",
        "a provider mailbox name is any UTF-8 text without NUL")


def view_page_cases(vectors):
    """The view-page request's own rules: the mailbox page's bounds, and a filter whose members follow its kind (a
    mailbox path exactly for unseen, roots exactly for thread: sorted, unique, each already normalized)."""
    add = vectors.add
    family = "viewPageRequest"
    seed = SEEDS[family]
    first = copy.deepcopy(seed)
    del first["before"]
    add(family + ".first", family, first, "accept", "neither bound: the view's newest page")
    after = dict(first, after="opaque/+=cursor")
    add(family + ".after.only", family, after, "accept", "a continuation carries its own position")
    add(family + ".after.withBefore", family, dict(seed, after="opaque/+=cursor"), "reject", "after and before never come together")
    add(family + ".after.empty", family, dict(first, after=""), "reject", "an absent continuation is omitted, never empty")
    add(family + ".after.null", family, dict(first, after=None), "reject", "an absent continuation is omitted, never null")
    add(family + ".after.nul", family, dict(first, after="a\u0000b"), "reject", "NUL in the continuation")
    add(family + ".after.maxBytes.atBound", family, dict(first, after="x" * 4096), "accept", "4096 UTF-8 byte bound")
    add(family + ".after.maxBytes.overBound", family, dict(first, after="x" * 4097), "reject", "4096 UTF-8 byte bound")
    for value, expect, tag in [
        ("2024-02-29T23:59:59Z", "accept", "leapDay"), ("2026-02-29T12:00:00Z", "reject", "notALeapYear"),
        ("2026-09-14T23:59:60Z", "reject", "leapSecond"), ("0000-01-01T00:00:00Z", "reject", "yearZero"),
        ("2026-09-14T12:00:00+00:00", "reject", "offset"), ("2026-09-14T12:00:00.000Z", "reject", "fraction"),
    ]:
        add(family + ".before.receivedAt.syntax." + tag, family, mutated(seed, ["before", "receivedAt"], value), expect,
            "receivedAt is an RFC 3339 UTC second the calendar has")

    def with_filter(view_filter):
        return mutated(seed, ["filter"], view_filter)

    roots = seed["filter"]["roots"]
    add(family + ".filter.flagged", family, with_filter({"kind": "flagged"}), "accept", "flagged names nothing else")
    add(family + ".filter.flagged.mailboxPath", family, with_filter({"kind": "flagged", "mailboxPath": "INBOX"}), "reject",
        "a mailbox path only for unseen")
    add(family + ".filter.flagged.roots", family, with_filter({"kind": "flagged", "roots": roots}), "reject", "roots only for thread")
    add(family + ".filter.unseen", family, with_filter({"kind": "unseen", "mailboxPath": "INBOX"}), "accept",
        "unseen names its mailbox")
    add(family + ".filter.unseen.unicode", family, with_filter({"kind": "unseen", "mailboxPath": "Archiv/R\u00fcckblick"}), "accept",
        "a provider mailbox name is any UTF-8 text without NUL")
    add(family + ".filter.unseen.mailboxPath.missing", family, with_filter({"kind": "unseen"}), "reject", "unseen needs its mailbox")
    add(family + ".filter.unseen.mailboxPath.empty", family, with_filter({"kind": "unseen", "mailboxPath": ""}), "reject",
        "empty mailbox path")
    add(family + ".filter.unseen.mailboxPath.nul", family, with_filter({"kind": "unseen", "mailboxPath": "a\u0000b"}), "reject",
        "NUL in the mailbox path")
    add(family + ".filter.unseen.mailboxPath.null", family, with_filter({"kind": "unseen", "mailboxPath": None}), "reject",
        "the mailbox path is never null")
    add(family + ".filter.unseen.mailboxPath.maxBytes.atBound", family, with_filter({"kind": "unseen", "mailboxPath": "x" * 512}),
        "accept", "512 UTF-8 byte bound")
    add(family + ".filter.unseen.mailboxPath.maxBytes.overBound", family, with_filter({"kind": "unseen", "mailboxPath": "x" * 513}),
        "reject", "512 UTF-8 byte bound")
    add(family + ".filter.unseen.roots", family, with_filter({"kind": "unseen", "mailboxPath": "INBOX", "roots": roots}), "reject",
        "roots only for thread")
    add(family + ".filter.thread.mailboxPath", family, with_filter({"kind": "thread", "mailboxPath": "INBOX", "roots": roots}),
        "reject", "a mailbox path only for unseen")
    add(family + ".filter.thread.roots.empty", family, with_filter({"kind": "thread", "roots": []}), "reject", "at least one root")
    add(family + ".filter.thread.roots.one", family, with_filter({"kind": "thread", "roots": ["a@b.test"]}), "accept", "one root")
    for value, expect, tag, reason in [
        (["b@x.test", "a@x.test"], "reject", "unsorted", "roots sort by UTF-8 bytes"),
        (["a@x.test", "a@x.test"], "reject", "duplicate", "roots are unique"),
        (["<a@x.test>"], "reject", "brackets", "a root comes without its enclosing angle brackets"),
        (["<<a@x.test>>"], "reject", "doubleBrackets", "a root comes without any enclosing pair of angle brackets"),
        (["A@x.test"], "reject", "upperCase", "a root is ASCII lowercased"),
        ([" a@x.test"], "reject", "leadingSpace", "a root is trimmed"),
        (["a@x.test\t"], "reject", "trailingTab", "a root is trimmed"),
        ([" "], "reject", "blank", "a blank root normalizes to nothing"),
        (["<>"], "reject", "emptyBrackets", "empty brackets normalize to nothing"),
        (["<a@x.test"], "accept", "openBracketOnly", "only an enclosing pair is stripped"),
        (["a@x.test>"], "accept", "closeBracketOnly", "only an enclosing pair is stripped"),
        (["a b@x.test"], "accept", "innerSpace", "only the ends are trimmed"),
        (["\u00c9t\u00e9@x.test"], "accept", "nonASCIIUpperCase", "only ASCII letters are lowercased"),
        (["<a@x.test", "a@x.test"], "accept", "bytesOrder", "< sorts before letters by UTF-8 bytes"),
        (["a@x.test", "\u00e9@x.test"], "accept", "multiByteOrder", "a multi-byte root sorts after ASCII by UTF-8 bytes"),
    ]:
        add(family + ".filter.thread.roots." + tag, family, with_filter({"kind": "thread", "roots": value}), expect, reason)
    for value, expect, tag in [
        ("x" * 998, "accept", "maxBytes.ascii.atBound"), ("x" * 999, "reject", "maxBytes.ascii.overBound"),
        ("\u00e9" * 499, "accept", "maxBytes.twoByte.atBound"), ("\u00e9" * 499 + "x", "reject", "maxBytes.twoByte.overBound"),
        ("a\u0000b", "reject", "nul"), (7, "reject", "type.number"),
    ]:
        add(family + ".filter.thread.roots.item." + tag, family, with_filter({"kind": "thread", "roots": ["a@x.test", value]}), expect,
            "a root is a message reference of 1...998 UTF-8 bytes without NUL")
    add(family + ".filter.thread.roots.null", family, with_filter({"kind": "thread", "roots": None}), "reject", "roots are never null")

def reader_cases(vectors):
    """Members a newer Node may add to its read-only answers: the strict codec rejects
    them, the app's reader sets them aside. `.reader.` names mark the reader accepting."""
    add = vectors.add
    seed = SEEDS["mailAccountsResult"]
    doc = copy.deepcopy(seed)
    doc["accounts"][0]["syncDetail"] = {"code": "first_sync", "progress": "40"}
    add("mailAccountsResult.reader.accountUnknownField", "mailAccountsResult", doc, "reject", "a member a newer Node adds to an account")
    doc = copy.deepcopy(seed)
    assigned = next(account for account in doc["accounts"] if account["assignments"])
    assigned["assignments"][0]["unreadCount"] = "3"
    add("mailAccountsResult.reader.assignmentUnknownField", "mailAccountsResult", doc, "reject", "a member a newer Node adds to a mailbox")
    doc = copy.deepcopy(seed)
    doc["accounts"][0]["lastError"] = None
    add("mailAccountsResult.reader.unknownNullField", "mailAccountsResult", doc, "reject", "a nullable member a newer Node adds")
    doc = copy.deepcopy(seed)
    doc["accounts"][0]["state"] = "importing"
    doc["accounts"][0]["stateDetail"] = "provider_rate_limited"
    add("mailAccountsResult.reader.unknownStateWithDetail", "mailAccountsResult", doc, "reject", "a state and detail a newer Node adds")
    for family in ["mailCapabilities", "googleProviderCapabilities", "providerImportResult"]:
        doc = copy.deepcopy(SEEDS[family])
        doc["zz"] = {"nested": [1, None, "x"]}
        add(family + ".reader.unknownObjectField", family, doc, "reject", "a structured member a newer Node adds")
    # A delta change of a kind a newer Node adds: the strict codec rejects the page, the reader leaves the change out.
    seed = SEEDS["mailDeltaPage"]
    known = copy.deepcopy(seed["changes"][0])
    doc = copy.deepcopy(seed)
    doc["changes"] = [known, {"kind": "assignment_changed", "logicalMailboxID": LOGICAL_A, "assignee": "u1"}]
    add("mailDeltaPage.reader.unknownChangeKind", "mailDeltaPage", doc, "reject", "a change kind a newer Node adds, beside one this reader knows")
    doc = copy.deepcopy(seed)
    doc["changes"] = [{"kind": "comment_added", "comment": {"id": "c1", "words": 12}}]
    add("mailDeltaPage.reader.onlyUnknownChangeKinds", "mailDeltaPage", doc, "reject", "a page of nothing but kinds this reader does not know still moves the cursor")
    # Still rejected by the reader: a known kind out of shape, a member the page does not have, a change without a kind.
    doc = copy.deepcopy(seed)
    doc["changes"] = [dict(known, extra=True), {"kind": "assignment_changed"}]
    add("mailDeltaPage.readerRejects.knownKindUnknownMember", "mailDeltaPage", doc, "reject", "an unknown kind does not excuse a known one out of shape")
    doc = copy.deepcopy(seed)
    doc["changes"] = [{"kind": "assignment_changed"}]
    doc["zz"] = True
    add("mailDeltaPage.readerRejects.unknownPageMember", "mailDeltaPage", doc, "reject", "the page itself is read strictly")
    doc = copy.deepcopy(seed)
    doc["changes"] = [{"logicalMailboxID": LOGICAL_A}]
    add("mailDeltaPage.readerRejects.changeWithoutKind", "mailDeltaPage", doc, "reject", "a change names its kind")
    doc = copy.deepcopy(seed)
    doc["changes"] = [{"kind": "Not A Kind"}]
    add("mailDeltaPage.readerRejects.kindOutOfPattern", "mailDeltaPage", doc, "reject", "a kind is a lower-case name")
    # Still rejected by the reader: unknown members don't excuse non-canonical bytes.
    text = canon(dict(SEEDS["mailCapabilities"], unexpected=True))
    add("mailCapabilities.readerRejects.unknownFieldWhitespace", "mailCapabilities", text.replace(":", ": ", 1), "reject",
        "insignificant whitespace is not canonical, even beside an unknown member", check=False)


def self_check():
    """Guard the decimal patterns against the integer ranges they encode."""
    port = DEFS["port"]
    uint32 = DEFS["uint32Decimal"]
    for number in list(range(0, 1200)) + list(range(9990, 10010)) + list(range(59990, 60010)) + list(range(64990, 65540)) + [99999]:
        if valid(str(number), port) != (1 <= number <= 65535):
            raise ValueError("port pattern disagrees at %d" % number)
    probes = [0, 1, 9, 10, 999999999, 1000000000, 3999999999, 4000000000, 4199999999, 4200000000, 4289999999, 4290000000,
              4293999999, 4294000000, 4294899999, 4294900000, 4294959999, 4294960000, 4294966999, 4294967000, 4294967199,
              4294967200, 4294967289, 4294967290, 4294967295, 4294967296, 4294967299, 4294967300, 4295000000, 5000000000, 9999999999]
    for number in probes:
        if valid(str(number), uint32) != (1 <= number <= 4294967295):
            raise ValueError("uint32 pattern disagrees at %d" % number)
    redirect = DEFS["loopbackRedirectURI"]
    for number in list(range(0, 1200)) + list(range(9990, 10010)) + list(range(59990, 60010)) + list(range(64990, 65540)) + [99999]:
        if valid("http://127.0.0.1:%d/" % number, redirect) != (1024 <= number <= 65535):
            raise ValueError("loopback redirect port pattern disagrees at %d" % number)


def render(families, vectors, description=None):
    fixture = {"kind": "node-sync-v1.mail-mode-vectors", "schemaVersion": 1}
    if description:
        fixture["description"] = description
    fixture.update({"families": families, "vectors": vectors.items})
    return json.dumps(fixture, indent=2, ensure_ascii=False) + "\n"


def main():
    self_check()
    if set(SEEDS) != set(FAMILIES) or set(FAMILIES) != {ref_name(v) for v in SCHEMA["oneOf"]}:
        raise ValueError("families, seeds and schema oneOf differ")
    shared = Vectors()
    go_only = {family: Vectors() for family in GO_ONLY_FAMILIES}
    for family in FAMILIES:
        if DEFS[family]["properties"]["kind"]["const"] != FAMILIES[family]:
            raise ValueError("kind constant differs for " + family)
        family_cases(go_only.get(family, shared), family, SEEDS[family])
    special_cases(shared)
    reader_cases(shared)
    mailbox_page_cases(go_only["mailboxPageRequest"])
    view_page_cases(go_only["viewPageRequest"])
    outputs = [(FIXTURE_PATH, render({k: v for k, v in FAMILIES.items() if k not in GO_ONLY_FAMILIES}, shared), shared)]
    for family, (path, description) in GO_ONLY_FAMILIES.items():
        outputs.append((path, render({family: FAMILIES[family]}, go_only[family], description), go_only[family]))
    if "--check" in sys.argv:
        for path, rendered, vectors in outputs:
            if not path.exists() or path.read_text() != rendered:
                print("node-sync-v1 mail-mode contract vectors are stale (%s); run Scripts/generate-mail-mode-contract-vectors.py" % path.name, file=sys.stderr)
                return 1
        print("node-sync-v1 mail-mode contract vectors are current: %s" % ", ".join("%s %d" % (path.name, len(v.items)) for path, _, v in outputs))
        return 0
    for path, rendered, vectors in outputs:
        path.write_text(rendered)
        print("wrote %d vectors to %s" % (len(vectors.items), path.name))
    return 0

if __name__ == "__main__":
    sys.exit(main())
