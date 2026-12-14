# Microsoft app registration

Outlook.com and Microsoft 365 accounts need two Microsoft app registrations:

- **The apps' registration**, for accounts synced directly from a Mac or an iPhone. The owner does
  this once for Plainpost.
- **The Node's registration**, for accounts on a Node. The owner does this once for Plainpost Sync.
  Anyone running their own server does it once for that server: each Node signs in with its own
  registration, as with Google.

Both are set up the same way. Until a client ID is set, the apps hide "Continue with Microsoft" and a
Node answers `authorize: false`.

These steps have not been run against a live Microsoft tenant yet. Check each against what the Entra
admin center shows, and correct this page where it differs.

## Why Graph

Many Microsoft 365 tenants turn SMTP AUTH off (security defaults), and some new Outlook.com mailboxes
come with it off; their owners often can't turn it on. SMTP then answers
`535 5.7.139 ... SmtpClientAuthentication is disabled`, and OAuth doesn't change that. So Plainpost
sends through Microsoft Graph (`POST /me/sendMail`), which doesn't use SMTP AUTH, and keeps SMTP with
XOAUTH2 for a message too large for Graph (about 2.9 MB) or an account Graph won't send for. Mail is
read over IMAP with XOAUTH2. Graph also names the signed-in account (`/me`), which proves it is the
address the person chose.

## Register

1. Open the Microsoft Entra admin center, then **App registrations**, then **New registration**.
2. Name it. People see this name on the consent page. The apps' registration is "Plainpost"; the
   hosted Node's is "Plainpost Sync".
3. Under **Supported account types**, choose "Accounts in any organizational directory and personal
   Microsoft accounts".
4. Leave the redirect URI empty and register.

It is a public client: no client secret (but see below for a Node). **Allow public client flows**
under **Authentication** can stay off: it is for device-code and password flows, and the apps use the
authorization code flow with PKCE.

## Redirect URIs

Both registrations list the same two redirects, and nothing else:

| Device | Redirect URI | Where it goes |
|---|---|---|
| iPhone | `msauth.com.marynavdovenko.plainpost.ios://auth` | **Authentication**, **Add Redirect URI**, **iOS / macOS**, Bundle ID `com.marynavdovenko.plainpost.ios` (lowercase, without `msauth.`; the portal adds it) |
| Mac | `http://127.0.0.1/oauth/mail/microsoft` | **Add Redirect URI**, **Mobile and desktop applications**, custom redirect URI (never **Web**, which wants `https` and a secret); the manifest (below) if refused |

Don't type the app's real bundle ID (`com.marynavdovenko.Plainpost.iOS`): the portal keeps its case and
the redirect would not match the lowercase one the app sends.

The Mac signs in through a loopback address on a free port; Entra ignores the port of a loopback
redirect. If the portal refuses `http://127.0.0.1...`, add the Mac's in **Manifest**: find
`replyUrlsWithType` and add an entry beside the iPhone's, then save.

```json
"replyUrlsWithType": [
    { "url": "msauth.com.marynavdovenko.plainpost.ios://auth", "type": "InstalledClient" },
    { "url": "http://127.0.0.1/oauth/mail/microsoft", "type": "InstalledClient" }
]
```

An app that takes personal accounts can't use a query string in a redirect, and neither redirect has
one. A Node accepts exactly these two forms (any port on the loopback one).

## Permissions

Under **API permissions**, add these delegated permissions, all from **Microsoft APIs**, **Microsoft
Graph**, **Delegated permissions**:

| Permission | For |
|---|---|
| `User.Read` | the signed-in address |
| `Mail.Send` | sending through Graph |
| `offline_access` | a refresh token |
| `IMAP.AccessAsUser.All` | reading mail |
| `SMTP.Send` | SMTP sending when Graph can't |

None needs admin consent. A directory without Microsoft 365 has no "Office 365 Exchange Online" under
**APIs my organization uses**; Graph's IMAP and SMTP entries are the ones to add. The apps and the Node
still request the `https://outlook.office.com/...` scopes at sign-in. One consent covers both. Don't add any other permission,
and don't grant admin consent for your own tenant unless you mean to.

## Publisher domain

Under **Branding & properties**, verify your publisher domain. For Plainpost that is
`plainpost.dev`, with publisher verification through the Microsoft AI Cloud Partner Program. Many
organizations block unverified apps, so a work account may meet the "Ask your IT admin" sheet until
this is done.

## Give the apps the ID

Copy the apps' registration's **Application (client) ID**, a UUID:

| App | Where |
|---|---|
| Mac | the default of `PLAINPOST_MICROSOFT_OAUTH_CLIENT_ID` in `Scripts/package-app-bundle.sh`, which writes `PlainpostMicrosoftMacOAuthClientID` into the bundle (set the variable to override it, or empty to build without Microsoft) |
| iPhone | `PLAINPOST_MICROSOFT_IOS_OAUTH_CLIENT_ID` in `Apps/PlainpostiOS/Config/Base.xcconfig` |

## Give the Node the ID

Copy the Node's registration's **Application (client) ID** and set it:

| Node | Where |
|---|---|
| Your own server (`compose.yml`) | `PLAINPOST_NODE_MICROSOFT_OAUTH_CLIENT_ID` in its environment |
| Plainpost Sync cell Node | `sync_node_microsoft_oauth_client_id` in the Node's host vars |

Restart the Node. `GET /v1/mail/providers/microsoft/capabilities` then answers `authorize: true`.

### A Node's client secret is optional

Without one the Node is a public client, which is what the steps above set up. A secret only helps if
your tenant's policy requires one, and it expires. To use one, add it under **Certificates &
secrets**, mount it as a file with mode `0600`, and set
`PLAINPOST_NODE_MICROSOFT_OAUTH_CLIENT_SECRET_FILE` to the path. When it expires, accounts keep their
sign-in but the Node can't refresh them until you replace it: the Node logs
`sync node microsoft oauth client configuration rejected`. The apps never use a secret.

## When sign-in comes back with an error

Microsoft's errors at the redirect reach the person as a short reason with the `AADSTS` code
(or the OAuth `error` when there's none), on the Mac and the iPhone alike: for example "Microsoft
didn't accept this version of Plainpost's sign-in (AADSTS50011)" for a redirect the registration
lacks. Look the code up in Microsoft's AADSTS error reference. The iPhone accepts its return as
`msauth.<bundle id>://auth` or `…://auth/`: Microsoft's personal-account sign-in matches both
against the registration.

## When a work account is blocked

An organization may require its admin to approve the app. The app then shows "Ask your IT admin" with
this link for the person to send:

`https://login.microsoftonline.com/<tenant>/adminconsent?client_id=<client ID>`

An organization may also block Graph `Mail.Send`. Such an account still moves if its SMTP sign-in
works; if neither works, it can't be added. With SMTP AUTH off, a message too large for Graph fails
with "Your Microsoft account doesn't allow sending from mail apps over SMTP, and this message is too
large to send another way."

## Erasing

Microsoft offers a token holder no way to revoke a token. A hosted erase destroys the tenant's key, so
the stored tokens can't be read, and logs `tenant_erase_microsoft_tokens_not_revoked` with a count.
People can remove the app themselves from their Microsoft app permissions page.

## Live checks

Once both registrations exist, run the checks in the **Unverified until the owner's live run** table of
`docs/superpowers/plans/2026-11-05-microsoft-oauth-graph-send.md` with one personal and one work
account, and record the results there. The Node's side runs as
`go test ./core/provider -run TestLiveMicrosoft -count=1 -v` from `Services/PlainpostGo`, with
`PLAINPOST_TEST_MICROSOFT_CLIENT_ID`, `PLAINPOST_TEST_MICROSOFT_ADDRESS` and
`PLAINPOST_TEST_MICROSOFT_REFRESH_TOKEN` set (see `microsoft_live_test.go`).
