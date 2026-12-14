# plainpost-node-canary

A synthetic Plainpost device. Every cycle it saves a draft to its own mailbox, schedules a Send Later
for 60 s ahead, waits for the message in INBOX, schedules a Remind Me (`snooze_return`) for 120 s
ahead, and measures how late each fired. A Remind Me fires when the message is back in INBOX and its
job has ended (its "Back in your Inbox" push goes out then), whichever is later. It reaches the Node the way an app does, through the
public client edge, using the device simulator library (`internal/devicesim`).

```
plainpost-node-canary enroll      --bootstrap <file> --state <dir> --label <text> [--dial host:port --ca-file f]
plainpost-node-canary import-imap --state <dir> --host h --port p --security implicit_tls|starttls \
                                  --user u --address a --password-file f \
                                  [--smtp-host h (default --host) --smtp-port p (587) --smtp-security s (starttls)]
plainpost-node-canary run         --state <dir> --name <slug> [--interval 15m] [--metrics-addr 127.0.0.1:9464] \
                                  [--once [--metrics-file f]] [--dial host:port --ca-file f]
```

- `enroll` creates `--state` (mode 0700) when it is missing and refuses an existing directory that is
  not exactly 0700. The bootstrap file is the tenant's bootstrap profile; delete it afterwards.
  After genesis it waits (up to 60 s) until the Node serves the new account (`GET /v1/status` 200):
  until the account's activation finishes the Node answers 503 unavailable, and `import-imap` would be
  refused.
- `import-imap` prints the logical mailbox ID and stores it, with the address, in `<state>/canary.json`
  (mode 0600). The mailbox roles are INBOX, Sent, Drafts and Trash.
- `run` starts a cycle every `--interval` (cycles never overlap) and serves `GET /metrics` on
  `--metrics-addr`. On SIGTERM it stops after the current poll and exits 0. With `--once` it runs one
  cycle, writes the final metrics exposition to stdout (or `--metrics-file`) and exits 1 unless the
  cycle was `ok`; no listener is started.
- `--name` is a slug (`^[a-z0-9-]{1,32}$`), the `canary` label. Logs carry the name, outcome and
  lateness only.
- A state directory has a single writer: run one process per directory.

## Metrics

```
plainpost_canary_cycles_total{canary,outcome="ok|send_failed|remind_failed|error"}   counter
plainpost_canary_send_later_late_seconds{canary}   histogram, buckets 5,10,15,30,45,60,90,120,180,300
plainpost_canary_remind_me_late_seconds{canary}    histogram, same buckets
plainpost_canary_last_late_seconds{canary,check="send_later|remind_me"}               gauge
plainpost_canary_last_success_timestamp_seconds{canary,check="send_later|remind_me"}  gauge (Unix seconds)
```

The two gauges are absent until a check completes. A check that fired is observed at its measured
lateness. A check that was scheduled and never fired (the job failed or stayed pending past due+5 min,
the sent message never reached INBOX, or the reminder never left or returned to INBOX) is counted in
`_count` and the `+Inf` bucket only (not in `_sum`), and sets `last_late_seconds` to 360 (send_later) or 420
(remind_me), so the lateness alerts fire and the p99 SLO sees it; `last_success_timestamp_seconds` is left
alone. Transport failures are retried until the check's deadline; one still failing then is outcome
`error` and is not a measurement (a send that had already fired keeps its value).

SLO queries (recorded by the hosted stack as `plainpost:canary_send_later_late_p99_30d` and
`plainpost:canary_remind_me_late_p99_30d`):

```
histogram_quantile(0.99, sum by (le) (increase(plainpost_canary_send_later_late_seconds_bucket[30d]))) <= 60
histogram_quantile(0.99, sum by (le) (increase(plainpost_canary_remind_me_late_seconds_bucket[30d]))) <= 120
```

## Image

`Dockerfile.node-canary` (in `Services/PlainpostGo`) builds a static, non-root (uid 65532) image with
`ENTRYPOINT ["/plainpost-node-canary"]`. It needs no writable path except the mounted state volume.
Build args: `SOURCE_REVISION`, `SOURCE_DATE_EPOCH`, `TARGETOS`, `TARGETARCH`.
