# conversation-key-v1

The conversation key (issue #23; design `docs/plans/2026-11-19-conversation-state-design.md`, §2.2 and §2.3). A key is
a property of one message, computed from its own headers only, so it never changes once something hangs on it.
Go only: the core computes it for Direct accounts and the Node at ingest, which sends it on every node-sync-v1 message
(`message.conversationKey`, required; the core's Node mirror stores the Node's value, D7); the apps read it through core-api-v1
(`messageSummary.conversationKey`, `ConversationOpenResult.anchor` and `keySet`; core store schema 23), so Swift has no
reader and every case stays pending on Swift (`{"swift": …}`).

```
canon(id) = message-identity-v1's Message-ID form (trim Foundation whitespace, Swift's full lowercase mapping,
            brackets kept); absent unless it is one token ^<[^<>\s]+>$ (\s: Foundation's whitespace or Unicode White_Space)
root(m)   = canon(first valid References entry) ?? canon(first valid In-Reply-To entry) ?? canon(Message-ID)
cv1_      = hex(SHA-256("plainpost.conversation-key.v1" 0x00 root))[:40]
cv1s_     = hex(SHA-256("plainpost.conversation-key.v1.synthetic" 0x00 Date 0x00 From 0x00 subject))[:40]
            no root: Date as RFC 3339 UTC whole seconds (a fraction dropped), From lowercased, threading's
            normalised subject
cvl_      = hex(SHA-256("plainpost.conversation-key.v1.local" 0x00 mail account ID 0x00 provider stable ID))[:40]
            no root and no Date or no From; matches only in its own mailbox
gmt1_     = hex(SHA-256("plainpost.gmail-thread.v1" 0x00 lowercased account address 0x00 X-GM-THRID))[:40]
            a Gmail thread's alias, never a message's key
```

- `fixtures/message-key-v1.json`: one message → its key (`op: key`), a Gmail thread → its alias (`op: gmailAlias`),
  or `{error}`. The reader also checks that a portable or synthetic key doesn't change under another account.
  `minimal-message-with-references` (`op: minimalFetch`, header lines) is read in `core/provider`: a fixture server
  returns only the fields the minimal fetch names, so the case fails unless that set includes `IN-REPLY-TO REFERENCES`.
- `fixtures/key-set-v1.json`: one mailbox's stored messages → its conversations. Grouping is the existing thread
  rule (`threading.ThreadIDs`); each conversation gets its **anchor** (the key of the header-rule top of its earliest
  member's parent chain) and its **key set** (the anchor, then the members' distinct keys and each Gmail thread's
  alias, ascending, at most 32). The reader checks every arrival order of a set of up to six messages, and four
  orders of a larger one.

Expects are computed from the formulas above, not captured from the Go code: a new case's `expect` is worked out
independently (for one value, `printf 'plainpost.conversation-key.v1\0<root@x>' | sha256sum | cut -c1-40`), with the
grouping of a key-set case stated by hand. Readers: `core/policy/convkey` `TestVectorConversationKey`,
`TestVectorConversationKeySets`; `core/provider` `TestVectorConversationKeyMinimalFetch` (the `minimalFetch` cases).
