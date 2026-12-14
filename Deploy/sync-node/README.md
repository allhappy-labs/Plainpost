# Immutable Unraid Sync Node bundle

`compose.unraid.yml` is the release artifact. It does not extend the local
development Compose file, build source on the server, publish PostgreSQL,
admin, or metrics ports, or include credentials in environment values.

Render only with non-secret values:

```bash
docker compose --env-file Deploy/sync-node/env.unraid.example -f Deploy/sync-node/compose.unraid.yml config
bash Deploy/sync-node/scripts/validate-unraid-bundle.sh
```

Use immutable `name@sha256:<64 lowercase hex>` application images and the
pinned PostgreSQL 18 image `postgres:18.6-alpine3.24@sha256:d3e1620b530c944afa6e887d22eb899824da68e19c52024bf98f5220c88a65b2`.
`PLAINPOST_SECRET_ROOT` is a root-owned physical
cache directory outside `/mnt/user`; every private leaf is an individual,
read-only bind with mode `0600`, owned by its consuming UID (`70:70` for
PostgreSQL and `65532:65532` for Central/Node). Public trust material belongs
under the separate read-only public root. The current Node loader also checks
`node-tls.crt` with its secret-leaf rule, so that public certificate must
presently be an app-readable mode-`0600` leaf owned by `65532:65532`; do not
substitute a normal `0444` certificate until that separately scoped runtime
contract changes. Other Central public inputs use the root-or-current-UID,
single-link, non-group/other-writable public-file policy. No secret generation
happens here.

Central publishes TLS on `${PLAINPOST_TAILSCALE_IPV4}:18081` for Node and on
`127.0.0.1:18081` for the host-local Cloudflare Tunnel. Sync Node publishes
only `${PLAINPOST_TAILSCALE_IPV4}:18443`. Both services use the same MagicDNS
hostname for TLS. The bridge listeners remain `0.0.0.0:8080`; the Node's
enrollment endpoint and public client URL are the external
`https://${PLAINPOST_TAILSCALE_HOSTNAME}:18443` origin, while the Node's
Central link (push and entitlements) uses the public Central origin set in
`PLAINPOST_NODE_CENTRAL_API_URL` (today `https://plainpost-api.olhapi.com`).
It must be exactly the origin the apps are built with (their
`PLAINPOST_CENTRAL_ORIGIN` build setting): the Node reports it in its link
challenge and the apps refuse any other. Moving Central to another domain
changes only these two settings, no code. Production rejects LAN
and wildcard host publications, redirects, alternate authorities, and
bridge/public conflation.

The Node is the account. Set it up with a Server Setup file: provision one
with `scripts/provision-owner-bootstrap.py` (see `runbooks/unraid-install.md`),
open it on the iPhone to create the account, then join the Mac by code.
Central is optional: the Node starts and serves mail without it. Turning on
notifications in the apps links the Node to Central for push.

Configure the Cloudflare Tunnel's public Central route to preserve certificate
verification against the same MagicDNS identity (the example hostname matches
`env.unraid.example`):

```yaml
service: https://127.0.0.1:18081
originRequest:
  originServerName: plainpost-unraid.tail1234.ts.net
  noTLSVerify: false
```

Set `originServerName` to the deployed `PLAINPOST_TAILSCALE_HOSTNAME`. Never
enable `noTLSVerify`; loopback limits origin reachability but does not replace
TLS authentication.
PostgreSQL is private to the internal network; Central and Node retain a
separate egress network for provider and authority calls. Compose health
conditions provide liveness/start ordering only; they are not functional
acceptance.
Every service declares `platform: linux/amd64`.

## PostgreSQL 18 data and backup policy

PostgreSQL 18 is the only active server and client-tool major. Persistent
owners mount the official parent data root `/var/lib/postgresql`; the image's
versioned `PGDATA` is beneath that root (currently
`/var/lib/postgresql/18/docker`). Never mount the versioned child as the
persistent target, because that makes a recreated container appear healthy
while losing the cluster. The shared PostgreSQL 18 guard validates the mounted
`PG_VERSION` before handing control to the official entrypoint.

This release is a fresh-major cut. PostgreSQL 17 clusters are not opened
in-place by PostgreSQL 18, and PostgreSQL 17 backup containers are rejected.
New captures contain major 18 manifests; restore requires an exact major-18
client and manifest match. A future PostgreSQL 17 import requires a separately
approved compatibility design and disposable source owner.

After a final immutable release build exists, an operator can run the bounded
local owner `scripts/exercise-unraid-native-tls.sh <release-dir>`. It requires
an already assigned local Tailscale IPv4, supplied immutable image references
whose digests exactly match the verified release manifest, and a caller-owned,
disposable complete fixture tree at a normalized non-symlink path below
`/private/tmp/plainpost-native-tls-fixture-*`. The owner does not delete that
fixture tree: the caller owns its creation and removal. It validates the
generated environment with the same rendered-bundle validator before loading
any OCI image, renders the exact Compose file, starts only
PostgreSQL/Central/Node, verifies both externally published `/healthz`
endpoints with TLS 1.3, hostname verification, and the mounted server
certificate chain, then removes its Compose project and temporary rendering
inputs. It never requests a Tailscale certificate or contacts Unraid. Task 6
functional acceptance remains dependent on the separately owned Waves 1A/1B
integration.

## Google Calendar OAuth client (Desktop app, loopback redirect)

Google Calendar consent uses a Google Cloud OAuth client of type **Desktop
app** and an RFC 8252 loopback redirect. The Mac app starts a one-shot listener
on `127.0.0.1` at an OS-assigned port, opens Google's consent page in the
user's default browser with redirect
`http://127.0.0.1:<port>/oauth/calendar/google`, and sends the authorization
code, PKCE verifier and that exact redirect URI to the Sync Node. The Node
exchanges the code and refreshes tokens as its configured client; the client
secret never leaves the Node. No domain, DNS record, apple-app-site-association
file, Associated Domains entitlement or redirect-URI registration is involved,
and calendar consent never reuses the Gmail grant.

1. In Google Cloud Console, select or create the project and enable the
   **Google Calendar API** (APIs & Services → Library). When the same Desktop
   client also signs in Gmail on the Mac, enable the **Gmail API** in that
   project too. Gmail setup and reauthorization verify the signed-in address
   with `gmail/v1/users/me/profile`; with the API disabled Google answers
   `403`, which Plainpost reports as a missing mail scope even though the
   user granted it.
2. Configure the OAuth consent screen (APIs & Services → OAuth consent screen)
   and add the scopes
   `https://www.googleapis.com/auth/calendar.calendarlist.readonly` and
   `https://www.googleapis.com/auth/calendar.events`. While the app is in
   testing, add each Google account that will connect as a test user.
3. Create credentials → OAuth client ID → Application type **Desktop app**.
   Desktop clients accept loopback redirects on any port, so no redirect URI is
   entered. Record the client ID and the client secret.
4. Set `PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID` to the client ID (not a
   secret). Write the client secret, as a single line without a trailing
   newline, to an individual regular file with mode `0600` owned by
   `65532:65532`, mount it read-only, and name its in-container path in
   `PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_SECRET_FILE`. An inline
   `PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_SECRET` is rejected, and a
   secret file without a client ID stops startup. For example:
   `printf '%s' '<client secret>' > node-google-calendar-oauth-client-secret`
   followed by `chown 65532:65532` and `chmod 0600` on that leaf.

In `compose.unraid.yml` the client ID comes from `env.unraid`
(`PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID`) and the secret is the leaf
`node-google-calendar-oauth-client-secret` under `PLAINPOST_SECRET_ROOT`,
bind-mounted read-only at `/run/secrets/node-google-calendar-oauth-client-secret`
like every other private leaf; both are required by the release bundle. The
base `compose.yml` wires the same two variables through as optional,
defaulted-empty passthroughs, so CalDAV-only startup keeps working when
neither is set. To enable Google Calendar there, set the two commented
variables in `env.example`'s copy (`.env`) and uncomment the matching
`google_calendar_oauth_client_secret` bind mount in `compose.yml`.

The Node advertises Google Calendar in its calendar capability (`google:
{configured, clientID}`) only when both the client ID and a readable secret file
are configured; the app then offers **Connect Google Calendar** without asking
for a client ID, and otherwise says the Sync Node has no Google Calendar client
configured. CalDAV is unaffected. The Node accepts a Google authorization only
for its configured client ID and a redirect of exactly
`http://127.0.0.1:<port>/oauth/calendar/google` with a port from 1024 to 65535.

Upgrading from the earlier fixed-callback design: remove
`PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_REDIRECT_URI` from the environment (a Node
that still sets it starts and ignores it), replace a Web-application client
with a Desktop-app client and its secret, and stop publishing the calendar
`webcredentials` entry; the iOS Gmail `applinks` entry in
`apple-app-site-association.json` is unchanged.

## Calendar availability

There is no calendar switch. The Node advertises the calendar capability as
enabled whenever its assembled runtime has every read, setup, edit and response
owner, and then admits connection setup, calendar commands and invitation reads
(including invitation discovery). A runtime missing any owner hides the
capability and refuses that new work, while connection/window/event reads,
receipt polling (`operations/read`), exact retries of already-admitted
operations and the durable reconciliation worker keep running. The retired
`PLAINPOST_CALENDAR_ENABLED` variable is ignored if an old environment still
sets it. Rollback is deploying the previous Node and app: the calendar schema
is additive and admitted receipts are preserved, so never drop calendar
tables, replay mail or erase pending operations. A hard worker stop leaves
ambiguous phases `uncertain`; they are never re-dispatched automatically.
