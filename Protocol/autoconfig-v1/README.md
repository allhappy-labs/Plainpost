# autoconfig-v1

Provider detection for account setup: what an email address routes to, and how autoconfig files are read. The Go
core's `core/provider/autoconfig` does it for both apps, which call it as `DetectProvider` (Spec A phase 3, P3-f:
`PlainpostCoreBridge.CoreProviderDetector`). It is the port of the apps' former Swift detection (`MailProviderDetector`,
`MailAutoconfigClient`, `MailAutoconfigXML`, deleted in P3-f), whose behaviour the cases pinned (`source: swift`).

Readers:
- Go: `Services/PlainpostGo/core/provider/autoconfig/vector_test.go` (`TestVectorAutoconfig…`), every file.
- Swift: `Tests/PlainpostCoreBridgeTests/AutoconfigVectorTests.swift` (macOS and iOS), detection.json only, through the
  C archive: the core's `DebugDetectProviderScripted` (debugHooks only) runs a case's world with the same scripted
  DNS and HTTP as the Go reader (`autoconfig.DetectScripted`), and the reader checks the ABI profile and the
  `MailSetupRoute` the app makes of it. xml-parse.json has no Swift reader: the apps don't parse autoconfig files.
- Swift: `Tests/PlainpostAccountsTests/ConsumerDomainVectorTests.swift` (macOS and iOS), consumer-domains.json, on
  `MailProviderCatalog`.
- Go: `Services/PlainpostGo/core/policy/transport/vector_test.go` (`TestVectorTransportSecurity`), transport-security.json.
- Swift: `Tests/PlainpostCoreNodeStoreTests/TransportSecurityVectorTests.swift` (macOS and iOS), transport-security.json,
  on `CoreMailEngine.Endpoints.standard`, the rule Swift registers accounts with until CR-6 moves registration into the
  core (core-account-registry design) and the reader goes with the Swift rule.

## Files

- `fixtures/xml-parse.json`: a Thunderbird `clientConfig` 1.1 file (and optionally the address's domain, for
  `%EMAILDOMAIN%`) → every supported IMAP × SMTP pair in file order, with the file's provider name. Covers multiple
  servers, `socketType` SSL/STARTTLS/plain, `%EMAILADDRESS%`/`%EMAILLOCALPART%` usernames, OAuth-only and POP
  servers, discovered loopback/IP hosts and malformed XML.
- `fixtures/detection.json`: an address plus a scripted world (MX and SRV answers by name, HTTP answers by URL) →
  `found` and the profile (the Go `autoconfig.Profile` JSON). `found: false` is the Server settings guess
  (`imap.<domain>:993` SSL, `smtp.<domain>:587` STARTTLS). Optional `dnsQueries`/`httpRequests` list, sorted, every
  name and URL asked for; they appear only in cases where every source is asked, so they pin that only the domain is
  sent.
- `fixtures/consumer-domains.json`: Google's and Microsoft's consumer mail domains, and some that are neither. The
  provider picker keeps its own copy (`MailProviderCatalog.consumerRoute`): when the user has already picked Google or
  Microsoft, the address's domain only chooses the consumer or the business flavour, with no lookup, so the picker
  doesn't call `DetectProvider` (a submit, async) for it. This file holds that copy and the catalog's to one list.
- `fixtures/transport-security.json`: a server known only by host and port (IMAP or SMTP) → how its connection is
  protected (`security`), whether the port rule decided it (`known`; SMTP on a port other than 465 or 587 is an
  implicit-TLS guess) and the host every check reads (`normalizedHost`). A loopback host (`localhost`, `::1`,
  127.0.0.0/8, after normalising) is plaintext on this machine (`onThisMac`); otherwise IMAP 143 is STARTTLS and any
  other port implicit TLS, SMTP 465 implicit TLS and 587 STARTTLS. The core's account registry uses it
  (`core/policy/transport`, CR-3).

## The stages

1. The catalog by domain (no network).
2. MX (one stage budget) → a known provider by the best matching host.
3. Every autoconfig source at once, each in its own stage budget, answers taken in this order: ISPDB for the domain,
   `autoconfig.<domain>`, `<domain>/.well-known/…`, ISPDB for the best MX host's provider domain, then SRV
   (`_imaps`, `_imap`, `_submissions`, `_submission`, each its own stage budget).
4. Nothing found, or the overall budget ran out: the guess.

The budgets are 8 s overall and 3 s per stage. Time in a case is abstract: `delaySeconds` (answers late) and `hang`
(never answers) are in seconds, and readers scale a second and both budgets alike (150 ms per second). `budgets`
overrides the two budgets for one case.

## The world

- A name or URL missing from the world answers nothing: no records, or HTTP 404.
- An HTTP answer's `status` defaults to 200. `padBytes` appends that many spaces, for the 64 KB cap.
- `redirectTo` answers with a 302. It is followed only to HTTPS (the client's `CheckRedirect`), and the target is then answered from the world.
- `fail` makes a DNS lookup throw, which detection treats as no answer.
