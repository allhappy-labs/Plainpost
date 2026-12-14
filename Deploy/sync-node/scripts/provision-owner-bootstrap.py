#!/usr/bin/env python3
"""Provision a v3 Server Setup file and verifier from a public Node identity."""

import base64
import binascii
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import sys
import urllib.parse
import uuid


IDENTITY_KIND = "sync-node.installation-identity.v1"
PROFILE_KIND = "sync-node.bootstrap-profile.v3"
VERIFIER_KIND = "sync-node.bootstrap-verifier.v3"
RECEIPT_KIND = "sync-node.bootstrap-provisioning-receipt.v3"
PURPOSES = ("genesis", "replace")
USAGE = (
    "usage: provision-owner-bootstrap.py [--purpose genesis|replace] [--public-origin] "
    "IDENTITY_JSON HTTPS_ORIGIN NEW_OUTPUT_DIR\n"
)
CAPABILITY_DOMAIN = b"Plainpost.SyncNodeBootstrapCapability.v1"
VERIFIER_FILE = "node-bootstrap-verifier.json"
MAX_IDENTITY_BYTES = 1024
MAX_RANDOM_ATTEMPTS = 16
# Names that never resolve publicly; a host equal to one, or under one, is local.
RESERVED_ORIGIN_SUFFIXES = ("localhost", "local", "internal", "home.arpa", "lan", "test")
EXPECTED_IDENTITY_FIELDS = [
    "kind",
    "nodeDeviceID",
    "signingPublicKey",
    "signingKeyDigest",
]

P256_PRIME = 0xFFFFFFFF00000001000000000000000000000000FFFFFFFFFFFFFFFFFFFFFFFF
P256_B = 0x5AC635D8AA3A93E7B3EBBD55769886BC651D06B0CC53B0F63BCE3C3E27D2604B


class ProvisioningError(Exception):
    """A deliberately detail-free provisioning failure."""


def encode_base64url(value):
    return base64.urlsafe_b64encode(value).rstrip(b"=").decode("ascii")


def _decode_base64url(value, size, allow_zero=False):
    if not isinstance(value, str) or not re.fullmatch(r"[A-Za-z0-9_-]+", value):
        raise ValueError
    padding = "=" * ((4 - len(value) % 4) % 4)
    try:
        decoded = base64.b64decode(value + padding, altchars=b"-_", validate=True)
    except (binascii.Error, ValueError):
        raise ValueError from None
    if len(decoded) != size or encode_base64url(decoded) != value:
        raise ValueError
    if not allow_zero and not any(decoded):
        raise ValueError
    return decoded


def _read_bounded_regular_file(path):
    path = os.fspath(path)
    before = os.lstat(path)
    if not stat.S_ISREG(before.st_mode) or before.st_size <= 0 or before.st_size > MAX_IDENTITY_BYTES:
        raise ValueError
    flags = os.O_RDONLY | getattr(os, "O_CLOEXEC", 0) | getattr(os, "O_NOFOLLOW", 0)
    descriptor = os.open(path, flags)
    try:
        opened = os.fstat(descriptor)
        if not stat.S_ISREG(opened.st_mode) or (opened.st_dev, opened.st_ino) != (before.st_dev, before.st_ino):
            raise ValueError
        chunks = []
        remaining = MAX_IDENTITY_BYTES + 1
        while remaining:
            chunk = os.read(descriptor, remaining)
            if not chunk:
                break
            chunks.append(chunk)
            remaining -= len(chunk)
        content = b"".join(chunks)
        if len(content) > MAX_IDENTITY_BYTES:
            raise ValueError
        after = os.fstat(descriptor)
        if (after.st_dev, after.st_ino, after.st_size) != (opened.st_dev, opened.st_ino, opened.st_size):
            raise ValueError
        return content
    finally:
        os.close(descriptor)


def _unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError
        result[key] = value
    return result


def _valid_p256_public_key(public_key):
    if len(public_key) != 65 or public_key[0] != 4:
        return False
    x = int.from_bytes(public_key[1:33], "big")
    y = int.from_bytes(public_key[33:], "big")
    if x >= P256_PRIME or y >= P256_PRIME:
        return False
    return (y * y - (x * x * x - 3 * x + P256_B)) % P256_PRIME == 0


def _load_identity(path):
    wire = _read_bounded_regular_file(path)
    try:
        text = wire.decode("ascii")
        document = json.loads(text, object_pairs_hook=_unique_object)
    except (UnicodeDecodeError, json.JSONDecodeError, ValueError):
        raise ValueError from None
    if not isinstance(document, dict) or list(document) != EXPECTED_IDENTITY_FIELDS:
        raise ValueError
    if any(not isinstance(value, str) for value in document.values()):
        raise ValueError
    canonical = json.dumps(document, separators=(",", ":")).encode("ascii") + b"\n"
    if wire != canonical or document["kind"] != IDENTITY_KIND:
        raise ValueError
    try:
        node_id = uuid.UUID(document["nodeDeviceID"])
    except (ValueError, AttributeError):
        raise ValueError from None
    if node_id.int == 0 or str(node_id) != document["nodeDeviceID"]:
        raise ValueError
    public_key = _decode_base64url(document["signingPublicKey"], 65)
    if not _valid_p256_public_key(public_key):
        raise ValueError
    signing_digest = _decode_base64url(document["signingKeyDigest"], 32)
    if hashlib.sha256(public_key).digest() != signing_digest:
        raise ValueError
    return document["nodeDeviceID"], document["signingKeyDigest"]


def _canonical_origin(value, public_origin=False):
    """Return ``value`` when it is a canonical Node origin.

    The rule is shared with the Node and the apps through
    Protocol/node-sync-v1/fixtures/origin-v1.json. Without ``public_origin``
    the host must also be a Tailscale MagicDNS name under ts.net.
    """
    if not isinstance(value, str) or len(value) > 512:
        raise ValueError
    try:
        parsed = urllib.parse.urlsplit(value)
        host = parsed.hostname
        port = parsed.port
    except ValueError:
        raise ValueError from None
    if (
        parsed.scheme != "https"
        or parsed.username is not None
        or parsed.password is not None
        or parsed.path != ""
        or parsed.query != ""
        or parsed.fragment != ""
        or host is None
        or port is None
        or not 1 <= port <= 65535
        or host != host.lower()
        or len(host) > 253
    ):
        raise ValueError
    if not _valid_origin_host(host):
        raise ValueError
    if not public_origin and not host.endswith(".ts.net"):
        raise ValueError
    port_text = parsed.netloc.rsplit(":", 1)[-1]
    canonical = f"https://{host}:{port}"
    if port_text != str(port) or value != canonical:
        raise ValueError
    return canonical


def _valid_origin_host(host):
    labels = host.split(".")
    if len(labels) < 2:
        return False
    for label in labels:
        if (
            not 1 <= len(label) <= 63
            or label[0] == "-"
            or label[-1] == "-"
            or re.fullmatch(r"[a-z0-9-]+", label) is None
        ):
            return False
    # An IP literal: the last label reads as an IPv4 part (decimal or 0x hex).
    if re.fullmatch(r"[0-9]+|0x[0-9a-f]*", labels[-1]) is not None:
        return False
    return not any(host == suffix or host.endswith("." + suffix) for suffix in RESERVED_ORIGIN_SUFFIXES)


def _random_nonzero(random_bytes, size):
    for _ in range(MAX_RANDOM_ATTEMPTS):
        value = random_bytes(size)
        if not isinstance(value, bytes) or len(value) != size:
            raise ValueError
        if any(value):
            return value
    raise ValueError


# Frozen wire key order.
PROFILE_ORDER = (
    "capability", "capabilityID", "canonicalOrigin",
    "kind", "nodeDeviceID", "purpose", "signingKeyDigest",
)
VERIFIER_ORDER = (
    "capabilityID", "capabilityVerifier", "canonicalOrigin",
    "kind", "nodeDeviceID", "purpose", "signingKeyDigest",
)


def _ordered(fields, order):
    return {key: fields[key] for key in order}


def _canonical_json(document):
    return json.dumps(document, separators=(",", ":")).encode("ascii")


def write_artifact(directory_fd, name, data):
    if Path(name).name != name or not isinstance(data, bytes):
        raise ValueError
    flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_CLOEXEC", 0) | getattr(os, "O_NOFOLLOW", 0)
    descriptor = os.open(name, flags, 0o600, dir_fd=directory_fd)
    try:
        os.fchmod(descriptor, 0o600)
        offset = 0
        while offset < len(data):
            written = os.write(descriptor, data[offset:])
            if written <= 0:
                raise OSError
            offset += written
        os.fsync(descriptor)
    finally:
        os.close(descriptor)


def _remove_owned_output(output_dir, directory_fd, directory_identity, names):
    if directory_fd is not None:
        for name in names:
            try:
                os.unlink(name, dir_fd=directory_fd)
            except FileNotFoundError:
                pass
            except OSError:
                return
    try:
        current = os.lstat(output_dir)
        if stat.S_ISDIR(current.st_mode) and (current.st_dev, current.st_ino) == directory_identity:
            os.rmdir(output_dir)
    except OSError:
        pass


def provision(
    identity_path,
    origin,
    output_dir,
    *,
    purpose="genesis",
    random_bytes=os.urandom,
    artifact_writer=None,
    public_origin=False,
):
    """Write the v3 profile/verifier pair for ``purpose`` and return the receipt.

    ``purpose`` is "genesis" (a new Node account) or "replace".
    ``public_origin`` lifts only the ts.net restriction on ``origin``.
    """
    artifact_writer = write_artifact if artifact_writer is None else artifact_writer
    directory_fd = None
    directory_identity = None
    created_names = []
    output_dir = Path(output_dir)
    succeeded = False
    try:
        node_id, signing_digest = _load_identity(identity_path)
        canonical_origin = _canonical_origin(origin, public_origin=public_origin is True)
        if purpose not in PURPOSES:
            raise ValueError
        capability_id_raw = _random_nonzero(random_bytes, 16)
        capability_raw = _random_nonzero(random_bytes, 32)
        capability_id = encode_base64url(capability_id_raw)
        capability = encode_base64url(capability_raw)
        verifier = encode_base64url(
            hashlib.sha256(CAPABILITY_DOMAIN + capability_id_raw + capability_raw).digest()
        )
        profile_name = f"plainpost-sync-node-{capability_id}.plainpostserver"
        profile_fields = {
            "capability": capability,
            "capabilityID": capability_id,
            "canonicalOrigin": canonical_origin,
            "kind": PROFILE_KIND,
            "nodeDeviceID": node_id,
            "purpose": purpose,
            "signingKeyDigest": signing_digest,
        }
        verifier_fields = {
            "capabilityID": capability_id,
            "capabilityVerifier": verifier,
            "canonicalOrigin": canonical_origin,
            "kind": VERIFIER_KIND,
            "nodeDeviceID": node_id,
            "purpose": purpose,
            "signingKeyDigest": signing_digest,
        }
        profile_wire = _canonical_json(_ordered(profile_fields, PROFILE_ORDER)) + b"\n"
        verifier_wire = _canonical_json(_ordered(verifier_fields, VERIFIER_ORDER))

        os.mkdir(output_dir, 0o700)
        created = os.lstat(output_dir)
        if not stat.S_ISDIR(created.st_mode):
            raise ValueError
        directory_identity = (created.st_dev, created.st_ino)
        directory_fd = os.open(
            output_dir,
            os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | getattr(os, "O_CLOEXEC", 0) | getattr(os, "O_NOFOLLOW", 0),
        )
        opened = os.fstat(directory_fd)
        current = os.lstat(output_dir)
        if not stat.S_ISDIR(opened.st_mode) or (opened.st_dev, opened.st_ino) != (current.st_dev, current.st_ino):
            raise ValueError
        os.fchmod(directory_fd, 0o700)

        for name, wire in ((profile_name, profile_wire), (VERIFIER_FILE, verifier_wire)):
            created_names.append(name)
            artifact_writer(directory_fd, name, wire)
        os.fsync(directory_fd)

        receipt = {
            "kind": RECEIPT_KIND,
            "profileFile": profile_name,
            "profileSHA256": hashlib.sha256(profile_wire).hexdigest(),
            "purpose": purpose,
            "verifierFile": VERIFIER_FILE,
            "verifierSHA256": hashlib.sha256(verifier_wire).hexdigest(),
        }
        succeeded = True
        return receipt
    except Exception:
        raise ProvisioningError("provisioning failed") from None
    finally:
        if not succeeded and directory_identity is not None:
            _remove_owned_output(output_dir, directory_fd, directory_identity, created_names)
        if directory_fd is not None:
            os.close(directory_fd)


def _parse_arguments(arguments):
    """Return (identity, origin, output_dir, purpose, public_origin) or None for a usage error."""
    purpose = None
    public_origin = False
    positional = []
    index = 0
    while index < len(arguments):
        argument = arguments[index]
        index += 1
        if argument == "--public-origin":
            if public_origin:
                return None
            public_origin = True
            continue
        if argument == "--purpose":
            if index >= len(arguments):
                return None
            value = arguments[index]
            index += 1
        elif argument.startswith("--purpose="):
            value = argument.split("=", 1)[1]
        else:
            positional.append(argument)
            continue
        if purpose is not None or value not in PURPOSES:
            return None
        purpose = value
    if len(positional) != 3:
        return None
    return positional[0], positional[1], positional[2], purpose or "genesis", public_origin


def run(arguments, *, stdout=sys.stdout, stderr=sys.stderr, random_bytes=os.urandom, artifact_writer=None):
    parsed = _parse_arguments(arguments)
    if parsed is None:
        stderr.write(USAGE)
        return 2
    identity, origin, output_dir, purpose, public_origin = parsed
    try:
        receipt = provision(
            identity,
            origin,
            output_dir,
            purpose=purpose,
            random_bytes=random_bytes,
            artifact_writer=artifact_writer,
            public_origin=public_origin,
        )
    except ProvisioningError:
        stderr.write("provision-owner-bootstrap: provisioning failed\n")
        return 1
    except KeyboardInterrupt:
        stderr.write("provision-owner-bootstrap: interrupted\n")
        return 130
    stdout.write(json.dumps(receipt, sort_keys=True, separators=(",", ":")) + "\n")
    return 0


if __name__ == "__main__":
    raise SystemExit(run(sys.argv[1:]))
