# oauth-v1

The OAuth rules the apps and the Go core share for Google and Microsoft mail accounts: the scopes asked for, the
redirect URIs accepted, how a token answer's scopes and a failed token call are read, the credential documents the
core keeps (Gmail v1, Microsoft v2) and who may open which mailbox. Behaviour vectors in the new envelope (`../README.md`); case shapes in
`vectors.schema.json`. A field named `app…` (`appScopes`, `appAccepted`, `appClass`) is the apps' answer where it
deliberately differs from the Node's.

| File | Pins | Go reader (`Services/PlainpostGo/core/provider/oauth_vector_test.go`) | Swift readers |
|---|---|---|---|
| `scopes-v1.json` | the scopes asked for at consent and on each token call | `TestVectorOAuthScopes` | `OAuthVectorTests` (the apps' token clients and consent), `OAuthNodeVectorTests` (the Microsoft consent from a Node) |
| `redirect-uri-v1.json` | the redirect URIs accepted | `TestVectorOAuthRedirectURIs` | both |
| `granted-scopes-v1.json` | a token answer's scopes: accepted, Graph identity and sending, Google calendar | `TestVectorOAuthGrantedScopes` | `OAuthVectorTests` |
| `token-errors-v1.json` | a failed token call's class (transient, reauthorize, client-rejected) | `TestVectorOAuthTokenErrors` | `OAuthVectorTests` |
| `credential-v1.json` | the Gmail credential document: what opens, what a refresh asks for and writes back | `TestVectorGmailCredentialDocument` | none (the apps write no such document) |
| `credential-v2.json` | the Microsoft credential document v2: subject, mailbox and grant beside the tokens; what opens and what a refresh keeps | `TestVectorMicrosoftCredentialDocument` | none (the apps write no such document) |
| `credential-subject-v1.json` | the subject policy: whether who signed in may open the mailbox (`subject == mailbox`, `shared_mailbox.v1`) | `TestVectorCredentialSubjectPolicy` | none (the Node's import alone checks it) |

## Google scopes (Spec A phase 7, decision 15)

One set, sorted, in both languages: `GoogleOAuthScopes` (`Sources/PlainpostAccounts/GoogleOAuth.swift`, also behind
`GmailOAuthAuthorizer.scope`) and `gmailCredentialScopes` (`core/provider/oauth.go`).

- `https://mail.google.com/`: IMAP and SMTP need the full mail scope.
- `https://www.googleapis.com/auth/calendar.calendarlist.readonly` and
  `https://www.googleapis.com/auth/calendar.events`: the account's calendar runs on these two narrow scopes (the
  Node's own Google Calendar asks for the same two). Never `auth/calendar`. Since SPEC-H §8.1 (2026-11-20) a Direct
  account's Google Calendar has its own grant, a calendar-only sign-in apart from the mail credential.

Rules:
- **Granted scopes are read from the token answer, never assumed.** Mail needs the mail scope; calendar needs
  both calendar scopes (`granted-scopes-v1`, `calendar`). A grant without them keeps mail working and leaves the
  calendar in `needsCalendarAccess`. A calendar grant (`token: google-calendar`) needs both calendar scopes and never
  the mail scope; an answer naming none proves no calendar.
- **The credential document** (`provider_oauth_credential`, 7 fields) holds the granted scopes: sorted, unique,
  each a known Google scope, the mail scope among them. A document from the writer before phase 7 (mail only) still
  opens and writes back byte for byte. Refusals stay what they were: `authentication`, never retried.
- **A refresh keeps the scopes it read**, whatever the answer names; only a new consent changes them. A mail-only
  credential's refresh names the mail scope, as the Node's always has (its Desktop client is shared with Google
  Calendar). A credential holding calendar scopes refreshes without a scope, so the token keeps the whole grant;
  naming every stored scope instead would turn a calendar scope Google no longer grants into `invalid_scope`, a
  re-auth that takes mail down too. The apps' refresh names no scope at all.
- **Consent.** A new sign-in asks for mail and calendar together; Sign in again asks for the mail scope with
  `include_granted_scopes=true`, keeping what the account still had. Connect Google Calendar (`calendar`, SPEC-H
  §8.1) asks for the two calendar scopes alone, without `include_granted_scopes`: the device core redeems that code
  and keeps it as the account's calendar grant (`googleCalendarRefreshToken`), whatever the mail signs in with. (The
  incremental "Allow calendar access" consent onto the mail grant went with SPEC-H §8.1.) The apps build Google's consent themselves
  (`GoogleOAuthConsent`, read by `OAuthVectorTests` from the consent page each app opens). The Go reader checks
  them against the credential the grant produces. `OAuthNodeVectorTests` reads only the
  Microsoft consent, by rule.

## Credential subject and mailbox (team-foundations design §2.6)

- **Document v2** (`credential-v2`). The Microsoft credential document holds who signed in (`subject`: `issuer`
  `microsoft`, `id` the Graph user ID from `/me`, `address` the address they signed in as), the mailbox it opens
  (`mailbox`, the account's provider identity) and how access was granted (`grant`). Version 1 is refused: the
  cutover re-adds every account. A refresh changes the tokens only. A session opens only the mailbox its credential
  names. The Gmail document stays v1: Gmail mail signs in with an app password (owner ruling, issue #50), so no
  Gmail document gains a subject. Passwords stay password secrets; their subject is the mailbox.
- **Grants.** `delegated` (the subject consented; the credential acts as them). `admin_consented` (app-only access an
  organisation's admin consented to) is reserved in the model and not built: every reader refuses it.
- **The subject policy** (`credential-subject-v1`, `CheckCredentialSubject`) is one check at the Node's import:
  `subject == mailbox`, compared case-insensitively. A tenant holding `shared_mailbox.v1` may also let a member's
  delegated Microsoft grant open a shared mailbox they hold Full Access to (Q5 a); such a mailbox sends over SMTP as
  itself, never through Graph `/me/sendMail` (which sends as the member). No Node turns the capability on yet.
- **Metadata.** The Node keeps a non-secret row per mailbox credential (`node_mailbox_credential_meta`: provider,
  subject address and digest, grant, who imported it, when). When the importing person leaves a team tenant the
  account reads `authentication_required` with reason `credential_subject_left` (`../node-sync-v1/mail-mode.md`).

Run them all with `Scripts/test-contracts.sh`, or one side:

```
cd Services/PlainpostGo && go test ./core/provider -run 'VectorOAuth|VectorGmailCredential|VectorMicrosoftCredential|VectorCredentialSubject'
swift test --filter 'OAuthVector|OAuthNodeVector'
```
