#!/usr/bin/env python3

import base64
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import stat
import tempfile
import unittest


SCRIPT = Path(__file__).with_name("provision-owner-bootstrap.py")
ORIGIN_VECTORS = Path(__file__).resolve().parents[3] / "Protocol/node-sync-v1/fixtures/origin-v1.json"
SPEC = importlib.util.spec_from_file_location("provision_owner_bootstrap", SCRIPT)
assert SPEC is not None and SPEC.loader is not None
MODULE = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(MODULE)

NODE_ID = "11111111-1111-4111-8111-111111111111"
ORIGIN = "https://node.tailnet.ts.net:18443"
PUBLIC_KEY = (
    "BGsX0fLhLEJH-Lzm5WOkQPJ3A32BLeszoPShOUXYmMKWT-NC4v4af5uO5-"
    "tKfA-eFivOM1drMV7Oy7ZAaDe_UfU"
)
SIGNING_DIGEST = "aYvqY9xEo0RmP_FCmuoQhC3ye2uZHvJYZrLGwCzcxb4"
CAPABILITY_ID = "AQIDBAUGBwgJCgsMDQ4PEA"
CAPABILITY = "paWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaU"
CAPABILITY_VERIFIER = "6zNRjGPk4JoRGNU83lTPvEivR9aiOX2Hkbqrr8rNvps"


def identity_document(**updates):
    fields = {
        "kind": "sync-node.installation-identity.v1",
        "nodeDeviceID": NODE_ID,
        "signingPublicKey": PUBLIC_KEY,
        "signingKeyDigest": SIGNING_DIGEST,
    }
    fields.update(updates)
    return json.dumps(fields, separators=(",", ":")).encode("ascii") + b"\n"


class DeterministicRandom:
    def __init__(self, values):
        self.values = list(values)
        self.requests = []

    def __call__(self, size):
        self.requests.append(size)
        value = self.values.pop(0)
        if len(value) != size:
            raise AssertionError("fixture returned the wrong random byte count")
        return value


class ProvisionOwnerBootstrapTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.root = Path(self.temporary.name)
        self.identity = self.root / "installation-identity.json"
        self.identity.write_bytes(identity_document())
        self.output = self.root / "owner-bootstrap"

    def tearDown(self):
        self.temporary.cleanup()

    def provision(self, random_bytes=None, artifact_writer=None):
        if random_bytes is None:
            random_bytes = DeterministicRandom(
                [bytes(range(1, 17)), bytes([0xA5]) * 32]
            )
        return MODULE.provision(
            self.identity,
            ORIGIN,
            self.output,
            random_bytes=random_bytes,
            artifact_writer=artifact_writer,
        )

    def test_writes_frozen_cross_document_pair_and_redacted_receipt(self):
        receipt = self.provision()

        profile_name = f"plainpost-sync-node-{CAPABILITY_ID}.plainpostserver"
        expected_profile = (
            '{"capability":"%s","capabilityID":"%s","canonicalOrigin":"%s",'
            '"kind":"sync-node.bootstrap-profile.v3",'
            '"nodeDeviceID":"%s","purpose":"genesis","signingKeyDigest":"%s"}'
            % (CAPABILITY, CAPABILITY_ID, ORIGIN, NODE_ID, SIGNING_DIGEST)
        ).encode("ascii") + b"\n"
        expected_verifier = (
            '{"capabilityID":"%s","capabilityVerifier":"%s",'
            '"canonicalOrigin":"%s",'
            '"kind":"sync-node.bootstrap-verifier.v3",'
            '"nodeDeviceID":"%s","purpose":"genesis","signingKeyDigest":"%s"}'
            % (CAPABILITY_ID, CAPABILITY_VERIFIER, ORIGIN, NODE_ID, SIGNING_DIGEST)
        ).encode("ascii")

        profile = self.output / profile_name
        verifier = self.output / "node-bootstrap-verifier.json"
        self.assertEqual(profile.read_bytes(), expected_profile)
        self.assertEqual(verifier.read_bytes(), expected_verifier)
        self.assertEqual(stat.S_IMODE(self.output.stat().st_mode), 0o700)
        self.assertEqual(stat.S_IMODE(profile.stat().st_mode), 0o600)
        self.assertEqual(stat.S_IMODE(verifier.stat().st_mode), 0o600)
        self.assertEqual(
            receipt,
            {
                "kind": "sync-node.bootstrap-provisioning-receipt.v3",
                "profileFile": profile_name,
                "profileSHA256": hashlib.sha256(expected_profile).hexdigest(),
                "purpose": "genesis",
                "verifierFile": "node-bootstrap-verifier.json",
                "verifierSHA256": hashlib.sha256(expected_verifier).hexdigest(),
            },
        )
        self.assertNotIn(CAPABILITY, verifier.read_text(encoding="ascii"))

    def test_requests_exact_random_sizes_and_retries_all_zero_values(self):
        random_bytes = DeterministicRandom(
            [
                bytes(16),
                bytes(range(1, 17)),
                bytes(32),
                bytes([0xA5]) * 32,
            ]
        )

        self.provision(random_bytes=random_bytes)

        self.assertEqual(random_bytes.requests, [16, 16, 32, 32])

    def test_rejects_noncanonical_or_invalid_identity_before_output(self):
        canonical = identity_document()
        invalid_documents = {
            "unknown field": identity_document(additional=True),
            "duplicate field": canonical.replace(
                b'"nodeDeviceID":', b'"nodeDeviceID":"' + NODE_ID.encode() + b'","nodeDeviceID":', 1
            ),
            "trailing data": canonical + b" ",
            "missing newline": canonical[:-1],
            "leading whitespace": b" " + canonical,
            "noncanonical field order": json.dumps(
                {
                    "nodeDeviceID": NODE_ID,
                    "kind": "sync-node.installation-identity.v1",
                    "signingPublicKey": PUBLIC_KEY,
                    "signingKeyDigest": SIGNING_DIGEST,
                },
                separators=(",", ":"),
            ).encode("ascii")
            + b"\n",
            "padded public key": identity_document(signingPublicKey=PUBLIC_KEY + "="),
            "short public key": identity_document(signingPublicKey=PUBLIC_KEY[:-2]),
            "invalid curve point": identity_document(
                signingPublicKey=MODULE.encode_base64url(b"\x04" + b"\x01" * 64),
                signingKeyDigest=MODULE.encode_base64url(
                    hashlib.sha256(b"\x04" + b"\x01" * 64).digest()
                ),
            ),
            "wrong digest": identity_document(signingKeyDigest="E" * 43),
            "uppercase UUID": identity_document(
                nodeDeviceID="aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaA"
            ),
            "zero UUID": identity_document(
                nodeDeviceID="00000000-0000-0000-0000-000000000000"
            ),
            "wrong kind": identity_document(kind="sync-node.installation-identity.v2"),
            "oversized": b"{" + b"x" * 1024 + b"}",
        }
        for index, (name, document) in enumerate(invalid_documents.items()):
            with self.subTest(name=name):
                self.output = self.root / f"invalid-identity-{index}"
                self.identity.write_bytes(document)
                with self.assertRaises(MODULE.ProvisioningError):
                    self.provision()
                self.assertFalse(self.output.exists())

    def test_rejects_noncanonical_origins_before_output(self):
        invalid_origins = [
            "http://node.tailnet.ts.net:18443",
            "https://NODE.tailnet.ts.net:18443",
            "https://node.tailnet.ts.net",
            "https://node.tailnet.ts.net:018443",
            "https://node.tailnet.ts.net:18443/",
            "https://node.tailnet.ts.net:18443?x=1",
            "https://node.tailnet.ts.net:18443#fragment",
            "https://user@node.tailnet.ts.net:18443",
            "https://127.0.0.1:18443",
            "https://node.example.com:18443",
            "https://ts.net:443",
        ]
        for origin in invalid_origins:
            with self.subTest(origin=origin):
                with self.assertRaises(MODULE.ProvisioningError):
                    MODULE.provision(self.identity, origin, self.output)
                self.assertFalse(self.output.exists())

    def load_origin_vectors(self):
        self.assertTrue(ORIGIN_VECTORS.is_file(), ORIGIN_VECTORS)
        vectors = json.loads(ORIGIN_VECTORS.read_text(encoding="utf-8"))
        self.assertTrue(vectors["accept"])
        self.assertTrue(vectors["reject"])
        return vectors

    def test_public_origin_vectors(self):
        vectors = self.load_origin_vectors()
        for index, vector in enumerate(vectors["accept"]):
            with self.subTest(origin=vector["input"]):
                self.output = self.root / f"accept-{index}"
                MODULE.provision(
                    self.identity, vector["input"], self.output,
                    random_bytes=self.random(), public_origin=True,
                )
                profile_path = next(self.output.glob("*.plainpostserver"))
                profile = json.loads(profile_path.read_text())
                verifier = json.loads((self.output / MODULE.VERIFIER_FILE).read_text())
                self.assertEqual(profile["canonicalOrigin"], vector["canonical"])
                self.assertEqual(verifier["canonicalOrigin"], vector["canonical"])
        for index, origin in enumerate(vectors["reject"]):
            with self.subTest(origin=origin):
                self.output = self.root / f"reject-{index}"
                with self.assertRaises(MODULE.ProvisioningError):
                    MODULE.provision(self.identity, origin, self.output, public_origin=True)
                self.assertFalse(self.output.exists())
        tailnet = [vector["input"] for vector in vectors["accept"] if vector["input"].split(":")[1].endswith(".ts.net")]
        self.assertTrue(tailnet)
        for index, origin in enumerate(tailnet):
            with self.subTest(origin=origin, flag=False):
                self.output = self.root / f"tailnet-{index}"
                MODULE.provision(self.identity, origin, self.output, random_bytes=self.random())
                self.assertTrue((self.output / MODULE.VERIFIER_FILE).is_file())

    def test_public_origin_requires_flag(self):
        with self.assertRaises(MODULE.ProvisioningError):
            MODULE.provision(self.identity, "https://mail.example.org:8443", self.output)
        self.assertFalse(self.output.exists())
        result, stdout, stderr = self.run_cli([str(self.identity), "https://mail.example.org:8443", str(self.output)])
        self.assertEqual(result, 1)
        self.assertFalse(self.output.exists())
        for flags in (["--public-origin"], ["--public-origin", "--purpose", "replace"]):
            with self.subTest(flags=flags):
                self.output = self.root / ("cli-" + "-".join(flags).strip("-"))
                result, stdout, stderr = self.run_cli(
                    [str(self.identity), "https://mail.example.org:8443", str(self.output)] + flags
                )
                self.assertEqual((result, stderr), (0, ""))
                self.assertTrue((self.output / MODULE.VERIFIER_FILE).is_file())
        self.output = self.root / "cli-twice"
        result, stdout, stderr = self.run_cli(
            ["--public-origin", "--public-origin", str(self.identity), "https://mail.example.org:8443", str(self.output)]
        )
        self.assertEqual((result, stdout, stderr), (2, "", MODULE.USAGE))
        self.assertFalse(self.output.exists())

    def test_rejects_identity_symlink_before_output(self):
        real_identity = self.root / "real-identity.json"
        self.identity.rename(real_identity)
        self.identity.symlink_to(real_identity)

        with self.assertRaises(MODULE.ProvisioningError):
            self.provision()

        self.assertFalse(self.output.exists())

    def test_existing_destination_is_unchanged(self):
        self.output.mkdir(mode=0o755)
        marker = self.output / "keep"
        marker.write_text("unchanged", encoding="ascii")
        before = (self.output.stat().st_ino, self.output.stat().st_mode, marker.read_bytes())

        with self.assertRaises(MODULE.ProvisioningError):
            self.provision()

        after = (self.output.stat().st_ino, self.output.stat().st_mode, marker.read_bytes())
        self.assertEqual(after, before)

    def test_destination_symlink_is_rejected_without_touching_target(self):
        target = self.root / "existing-target"
        target.mkdir()
        marker = target / "keep"
        marker.write_text("unchanged", encoding="ascii")
        self.output.symlink_to(target, target_is_directory=True)

        with self.assertRaises(MODULE.ProvisioningError):
            self.provision()

        self.assertTrue(self.output.is_symlink())
        self.assertEqual(marker.read_text(encoding="ascii"), "unchanged")

    def test_injected_second_write_failure_removes_only_owned_output(self):
        calls = []

        def fail_second_write(directory_fd, name, data):
            calls.append(name)
            if len(calls) == 2:
                raise OSError("injected-private-detail")
            MODULE.write_artifact(directory_fd, name, data)

        with self.assertRaises(MODULE.ProvisioningError) as raised:
            self.provision(artifact_writer=fail_second_write)

        self.assertEqual(str(raised.exception), "provisioning failed")
        self.assertFalse(self.output.exists())
        self.assertEqual(calls, [
            f"plainpost-sync-node-{CAPABILITY_ID}.plainpostserver",
            "node-bootstrap-verifier.json",
        ])
        self.assertTrue(self.identity.exists())

    def test_keyboard_interrupt_during_second_write_removes_owned_output_and_reraises(self):
        calls = []

        def interrupt_second_write(directory_fd, name, data):
            calls.append(name)
            if len(calls) == 2:
                raise KeyboardInterrupt
            MODULE.write_artifact(directory_fd, name, data)

        with self.assertRaises(KeyboardInterrupt):
            self.provision(artifact_writer=interrupt_second_write)

        self.assertFalse(self.output.exists())
        self.assertEqual(
            calls,
            [
                f"plainpost-sync-node-{CAPABILITY_ID}.plainpostserver",
                "node-bootstrap-verifier.json",
            ],
        )
        self.assertTrue(self.identity.exists())

        calls.clear()
        stdout = io.StringIO()
        stderr = io.StringIO()
        result = MODULE.run(
            [str(self.identity), ORIGIN, str(self.output)],
            stdout=stdout,
            stderr=stderr,
            random_bytes=DeterministicRandom(
                [bytes(range(1, 17)), bytes([0xA5]) * 32]
            ),
            artifact_writer=interrupt_second_write,
        )
        self.assertEqual(result, 130)
        self.assertFalse(self.output.exists())
        self.assertEqual(stdout.getvalue(), "")
        self.assertEqual(
            stderr.getvalue(), "provision-owner-bootstrap: interrupted\n"
        )
        self.assertNotIn("Traceback", stderr.getvalue())

    def test_cli_success_output_is_bounded_and_secret_free(self):
        # "replace" is the longest purpose and so the worst case for receipt size.
        for index, purpose in enumerate(["genesis", "replace"]):
            with self.subTest(purpose=purpose):
                output = self.root / f"owner-bootstrap-bounded-{index}"
                stdout = io.StringIO()
                stderr = io.StringIO()
                random_bytes = DeterministicRandom(
                    [bytes(range(1, 17)), bytes([0xA5]) * 32]
                )

                result = MODULE.run(
                    ["--purpose", purpose, str(self.identity), ORIGIN, str(output)],
                    stdout=stdout,
                    stderr=stderr,
                    random_bytes=random_bytes,
                )

                self.assertEqual(result, 0)
                self.assertEqual(stderr.getvalue(), "")
                receipt = json.loads(stdout.getvalue())
                self.assertEqual(receipt["kind"], "sync-node.bootstrap-provisioning-receipt.v3")
                self.assertEqual(receipt["purpose"], purpose)
                self.assertLessEqual(len(stdout.getvalue().encode("utf-8")), 640)
                for forbidden in (
                    CAPABILITY,
                    CAPABILITY_VERIFIER,
                    PUBLIC_KEY,
                    repr(bytes([0xA5]) * 32),
                ):
                    self.assertNotIn(forbidden, stdout.getvalue())
                    self.assertNotIn(forbidden, stderr.getvalue())

    def test_cli_failure_is_generic_and_does_not_echo_arguments_or_errors(self):
        secret_path = self.root / "sensitive-input-name"
        stdout = io.StringIO()
        stderr = io.StringIO()

        result = MODULE.run(
            [str(secret_path), ORIGIN, str(self.output)],
            stdout=stdout,
            stderr=stderr,
        )

        self.assertEqual(result, 1)
        self.assertEqual(stdout.getvalue(), "")
        self.assertEqual(stderr.getvalue(), "provision-owner-bootstrap: provisioning failed\n")
        self.assertNotIn(str(secret_path), stderr.getvalue())

    def test_cli_rejects_wrong_argument_count_without_echoing_arguments(self):
        usage = MODULE.USAGE
        arguments_by_case = {
            "single": ["private-value"],
            "two": [str(self.identity), ORIGIN],
            "four": ["a", "b", "c", "d"],
            "five": ["a", "b", "c", "d", "e"],
        }
        for name, arguments in arguments_by_case.items():
            with self.subTest(case=name):
                stdout = io.StringIO()
                stderr = io.StringIO()

                result = MODULE.run(arguments, stdout=stdout, stderr=stderr)

                self.assertEqual(result, 2)
                self.assertEqual(stdout.getvalue(), "")
                self.assertEqual(stderr.getvalue(), usage)
                self.assertNotIn("private-value", stderr.getvalue())
                self.assertFalse(self.output.exists())

    # ---- purpose ----

    def random(self):
        return DeterministicRandom([bytes(range(1, 17)), bytes([0xA5]) * 32])

    def run_cli(self, arguments):
        stdout = io.StringIO()
        stderr = io.StringIO()
        result = MODULE.run(arguments, stdout=stdout, stderr=stderr, random_bytes=self.random())
        return result, stdout.getvalue(), stderr.getvalue()

    def expected_v3(self, purpose):
        profile = (
            '{"capability":"%s","capabilityID":"%s","canonicalOrigin":"%s",'
            '"kind":"sync-node.bootstrap-profile.v3","nodeDeviceID":"%s",'
            '"purpose":"%s","signingKeyDigest":"%s"}'
            % (CAPABILITY, CAPABILITY_ID, ORIGIN, NODE_ID, purpose, SIGNING_DIGEST)
        ).encode("ascii") + b"\n"
        verifier = (
            '{"capabilityID":"%s","capabilityVerifier":"%s","canonicalOrigin":"%s",'
            '"kind":"sync-node.bootstrap-verifier.v3","nodeDeviceID":"%s",'
            '"purpose":"%s","signingKeyDigest":"%s"}'
            % (CAPABILITY_ID, CAPABILITY_VERIFIER, ORIGIN, NODE_ID, purpose, SIGNING_DIGEST)
        ).encode("ascii")
        return profile, verifier

    def check_v3(self, purpose, result, stdout, stderr):
        profile_name = f"plainpost-sync-node-{CAPABILITY_ID}.plainpostserver"
        profile, verifier = self.expected_v3(purpose)
        self.assertEqual(result, 0)
        self.assertEqual(stderr, "")
        self.assertEqual((self.output / profile_name).read_bytes(), profile)
        self.assertEqual((self.output / "node-bootstrap-verifier.json").read_bytes(), verifier)
        self.assertNotIn("centralAudience", profile.decode())
        self.assertNotIn("centralAudience", verifier.decode())
        self.assertEqual(
            stdout,
            '{"kind":"sync-node.bootstrap-provisioning-receipt.v3","profileFile":"%s",'
            '"profileSHA256":"%s","purpose":"%s","verifierFile":"node-bootstrap-verifier.json",'
            '"verifierSHA256":"%s"}\n'
            % (profile_name, hashlib.sha256(profile).hexdigest(), purpose,
               hashlib.sha256(verifier).hexdigest()),
        )
        self.assertEqual(
            set(json.loads(stdout)),
            {"kind", "profileFile", "profileSHA256", "purpose", "verifierFile", "verifierSHA256"},
        )
        self.assertEqual(stat.S_IMODE(self.output.stat().st_mode), 0o700)

    def test_v3_default_purpose_is_genesis(self):
        out = self.run_cli([str(self.identity), ORIGIN, str(self.output)])
        self.check_v3("genesis", *out)

    def test_v3_explicit_genesis_and_replace_both_option_spellings(self):
        for index, (purpose, flags) in enumerate([
            ("genesis", ["--purpose", "genesis"]),
            ("replace", ["--purpose", "replace"]),
            ("replace", ["--purpose=replace"]),
        ]):
            with self.subTest(flags=flags):
                self.output = self.root / f"v3-{index}"
                out = self.run_cli(flags + [str(self.identity), ORIGIN, str(self.output)])
                self.check_v3(purpose, *out)

    def test_v3_purpose_option_may_follow_positionals(self):
        out = self.run_cli([str(self.identity), ORIGIN, str(self.output), "--purpose=replace"])
        self.check_v3("replace", *out)

    def test_v3_verifier_hash_derivation(self):
        receipt = MODULE.provision(
            self.identity, ORIGIN, self.output, purpose="replace",
            random_bytes=self.random(),
        )
        verifier = json.loads((self.output / "node-bootstrap-verifier.json").read_text())
        expected = MODULE.encode_base64url(
            hashlib.sha256(
                MODULE.CAPABILITY_DOMAIN + bytes(range(1, 17)) + bytes([0xA5]) * 32
            ).digest()
        )
        self.assertEqual(verifier["capabilityVerifier"], expected)
        self.assertEqual(expected, CAPABILITY_VERIFIER)
        self.assertEqual(receipt["purpose"], "replace")

    def test_invalid_purpose_is_usage_error_without_output(self):
        for purpose in ["", "Genesis", "genesis ", "adopt", "replace\n"]:
            with self.subTest(purpose=purpose):
                for flags in (["--purpose", purpose], ["--purpose=" + purpose]):
                    result, stdout, stderr = self.run_cli(
                        flags + [str(self.identity), ORIGIN, str(self.output)]
                    )
                    self.assertEqual(result, 2)
                    self.assertEqual(stdout, "")
                    self.assertEqual(stderr, MODULE.USAGE)
                    self.assertFalse(self.output.exists())

    def test_python_api_rejects_invalid_purpose(self):
        with self.assertRaises(MODULE.ProvisioningError):
            MODULE.provision(self.identity, ORIGIN, self.output, purpose="adopt")
        self.assertFalse(self.output.exists())

    def test_removed_central_audience_forms_are_usage_errors(self):
        cases = [
            [str(self.identity), ORIGIN, "plainpost-central-private-beta", str(self.output)],
            ["--central-audience", "plainpost-central-private-beta",
             str(self.identity), ORIGIN, str(self.output)],
            ["--central-audience=plainpost-central-private-beta",
             str(self.identity), ORIGIN, str(self.output)],
            ["--purpose", "genesis", "--purpose", "replace",
             str(self.identity), ORIGIN, str(self.output)],
        ]
        for arguments in cases:
            with self.subTest(arguments=arguments):
                result, stdout, stderr = self.run_cli(arguments)
                self.assertEqual(result, 2)
                self.assertEqual(stdout, "")
                self.assertEqual(stderr, MODULE.USAGE)
                self.assertFalse(self.output.exists())

    def test_usage_mentions_only_the_v3_form(self):
        self.assertIn("--purpose", MODULE.USAGE)
        self.assertNotIn("audience", MODULE.USAGE.lower())

if __name__ == "__main__":
    unittest.main()
