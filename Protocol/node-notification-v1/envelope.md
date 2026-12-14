# Plainpost Producer Notification Envelope v2

`PPN2` is the clean-break binary, ciphertext-only producer-to-iOS notification
envelope. There is no JSON production wire and no `PPN1` compatibility path.
All multibyte integers are unsigned big-endian.

The unsigned header binds the recipient routing handle and device, producer
device, opaque logical mailbox ID, producer assignment generation, current
trust epoch/revision/head, policy version, message digest, replay ID,
timestamps, collapse digest, ephemeral P-256 point, HKDF salt, and GCM nonce.
The header through nonce is AES-GCM AAD. A Sync Node sends envelopes only
under its Central link, which has no producer assignments: its envelopes carry
the fixed assignment generation 2^62, and Central's relay checks the
recipient's route under the link instead.

The content key is HKDF-SHA256(ECDH-P256, random salt,
SHA-256(`Plainpost.ProducerNotification.v2.content-key` || AAD)). The raw
64-byte low-S P-256 signature is over SHA-256(
`Plainpost.ProducerNotification.v2.signature` || unsigned envelope).

The encrypted plaintext is version `2`, a content format byte, exactly six
length-prefixed UTF-8 fields (opaque mailbox token, opaque thread token, opaque
message token, normalized sender, subject, preview), uint16 badge, replay ID,
and issued and expiry Unix seconds. All three opaque identity tokens are
required and must match the signed content identity. Bounds are
256/160/200/240 bytes, badge <= 999, plaintext <= 1024 bytes, ciphertext <= 2048
bytes, and complete envelope <= 4096 bytes. All fields are UTF-8 and reject NUL.
`PPN1` is rejected. HTML, attachments, headers, labels, provider IDs, routes,
credentials, and full bodies are invalid inputs.

Content formats:

- `0xA2`: new mail, no hints. The Generic policy always sends this.
- `0xA3`: a kind byte follows; every kind but new mail. Never hints.
- `0xA4`: new mail with classifier hints: after the expiry seconds, a uint16
  block length and that many bytes of hint entries, ending the plaintext. A
  sender pads it to exactly 1024 bytes.

A hint entry is tag byte, length byte, value. Readers skip tags and flag bits
they don't know, so a later hint needs no new format; a repeated or empty known
tag is malformed. Addresses are lowercase UTF-8, 1-254 bytes:

| Tag | Hint | Value |
|---|---|---|
| 1 | account address | the receiving mailbox's own address |
| 2 | from address | the first From address |
| 3 | flags | one or more bytes; bit 0 of the first: has List-Unsubscribe |
| 255 | padding | zero bytes, up to 255 per entry; readers skip it as unknown |

Hints exist so the recipient's notification extension can sort an alert; the
Node doesn't classify. They are sealed, and padding keeps their lengths out of
the ciphertext's: every `0xA4` envelope is 1486 bytes (APNs body 2201 bytes).
The relay can still see the length of a `0xA2` or `0xA3` envelope, as before,
which tracks its text, and can tell those apart from the fixed `0xA4` size, so it
can tell hinted new mail from Generic mail and typed events. A sender leaves out
any hint it can't state and shortens the preview, then the subject, to fit them
in the plaintext bound; if that isn't enough it sends the whole text in `0xA2`
with no hints.

An app that doesn't know a format fails closed to the fixed APNs alert below. So
roll `0xA4` out to the iPhone app first, then the Node. On a build from before it,
new-mail pushes show that fixed alert until the app is updated, even if that
build has new-mail alerts muted.

The relay verifies only the signed header and expiry. It sends the fixed APNs
fallback `New mail is available.` with mutable-content, exact envelope bytes,
opaque collapse digest, and expiry; live APNs token/topic/environment are not
persisted in the relay queue.
