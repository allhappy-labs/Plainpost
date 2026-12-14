# Plainpost Production Root Authorities

The production account and session trust roots are P-256 private keys generated inside this Mac's Secure Enclave and stored in the Data Protection Keychain. Their private keys are non-exportable. The source archive, helper app, and receipts document how the authorities were built and used; they are not backups of the roots. Loss of this Mac or its Secure Enclave used to require new roots and another app/server trust migration. A backup root on separate offline hardware is now pinned beside this one (#40). The backup can sign the next manifest, so a lost primary is replaced by promoting the backup: `docs/security/offline-root-rotation.md`.

The separate-session-root migration procedure and its recovery rules are documented in [Production session key authority](../../docs/verification/production-session-key-authority.md). After promotion, verify the canonical private, account-public, and session-public locations directly with `Scripts/verify-production-key-authority.sh` as described there.

## Historical one-root bootstrap

The following command was used to create the original account root and credential packet. That bootstrap is complete. Do not rerun it against the current dual-root packet: the runner pins the historical one-root verifier and requires the pre-migration public inputs.

```sh
/usr/bin/python3 '<your credentials folder>/Plainpost/Root Authority/tools/provision-production-authority.py'
```

Historically, this runner verified the exact installed signed helper, recorded or recovered matching public root metadata, performed two independent signing self-tests, created five purpose-separated private leaf rings plus two root-signed manifests, and ran the reviewed one-root Go verifier. It never overwrote an artifact and refused partial or conflicting state.

Preserve the Mac and its normal encrypted backup/recovery posture, the owner-only `Root Authority` directory, and the separately protected Unraid private credential packet. Renew and rebuild the helper before its provisioning profile expires on 2027-08-09.
