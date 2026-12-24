# Architecture and security model

One installation is one owner's namespace, split into accounts. Every agent
key belongs to one account and manages only that account's releases (see
[Accounts](#accounts)); admin keys also change the two
[domain settings](#domain-settings-and-key-levels). Releases on one instance still share one hostname and
browser origin, so people who must not trust each other's published JavaScript
should have separate instances.

```text
MCP client (Claude, Claude Code, …)
  Authorization: Bearer key  or  X-Auth-Token: key
                       |
     Caddy HTTPS ingress  (to the service: /mcp, PUT /_upload, visitor comments,
                       |   GET / and /favicon.ico)
                       |
               private Unix socket
                       |
              unprivileged Go service
        MCP adapter -> in-process release core
                       |
              common publisher core
       validate -> stage -> private policy -> atomic activation
                       |
                 frozen releases
                       |
Visitors -> Caddy -> internal policy check -> Caddy static file bytes
Visitors -> Caddy -> Go service: password check -> comments (data/comments)
```

MCP is the only management interface and not a second filesystem writer: its
tools call the shared release core in-process. That core answers no public HTTP
route; Caddy sends the service only `/mcp`, the ticket-only `PUT /_upload`
(below), [visitor comments](#visitor-comments) and the read-only
[front page and favicon](#domain-settings-and-key-levels), besides its private
authorization check for each page request. The service refuses anything else
that did not come from the MCP adapter. It uses the
official MCP Go SDK and Streamable HTTP. It serves the sessionless MCP 2026-07-28
revision as well as `initialize`-based ones, and never creates a protocol
session, so no state links one call to the next. Stateless request authentication keeps
revocation effective on subsequent calls. Management credentials are headers,
never tool arguments, query parameters, browser cookies or visitor passwords.
No OAuth account database is needed for this Bearer-key model: accounts are a
name on each key record, set by the owner with the `admin` service.

The publishing skill is fixed Markdown embedded in the binary. Its manifest
describes the exact bytes the server returns. Its authenticated MCP methods
only read that built-in content. Publishing still uses the release tools and
their existing account, access and confirmation checks.

## Processes and storage

- Caddy (official `caddy` image) serves static bytes and terminates HTTPS, or
  sits behind an explicitly configured trusted HTTPS proxy. It cannot read private metadata or write
  published content. A private authorization subrequest gates every release.
  It checks the visitor's path exactly as Caddy will serve it and rejects,
  never cleans, ambiguous paths. Query strings are ignored by both the check
  and the file lookup, so `?utm_source=…` or client state cannot change which
  release or file is authorized. A raw `#` in a request target is malformed
  (browsers never send fragments): Caddy answers `400` before routing, and the
  check rejects one too. An encoded `%23` is an ordinary filename byte.
- The Go service runs in its own container as a dedicated unprivileged UID on a
  filesystem Unix socket. No public API TCP port, IP network access, capabilities, owner-home
  access, uploaded code execution, arbitrary URL fetching, or remote shell.
- Public bytes are under `data/public` (mounted read-only into Caddy). Manifests, access policies,
  credentials, incoming data, replay state, staging, visit records, visitor comments, domain settings and soft trash are outside
  that directory. The credential directory is read-only inside the service's
  mount namespace; owner-local token administration remains possible.
- Only two parts connect out: Caddy, for certificates in direct mode, and the
  optional `geoip` container. See [Country lookup](#country-lookup).
- Filesystem state, not a database. Persistent state and atomic renames support
  ordinary process recovery, not a distributed exactly-once transaction or a
  substitute for backups.

## Publication

Every new release gets a random 128-bit identifier; an update keeps it. Source validation,
copying, content hashing and optional gzip/Brotli compression use the shared
publisher. A valid private access policy is persisted before public activation.
Missing, malformed or ambiguous policy state fails closed.

Tar/tar.gz and ZIP input is bounded before publication. Both may contain a flat
site or one wrapper directory (one leading `./` is accepted in tar). Extraction never follows links or applies archive
ownership/permissions. Traversal, absolute paths, duplicates, conflicting types,
special files, encrypted/unsupported ZIPs, corrupt data and resource-limit
violations are rejected. The ZIP entry limit is checked before the archive is
opened, on the same directory record the standard library reads; a file where
the two could differ is refused. So is a ZIP whose directory (names, extra
fields and comments) is larger than 2 KiB for each allowed entry plus 1 MiB,
because the library keeps all of it in memory. Tar is read as a stream, with the
same allowance for metadata on top of the extraction limit. Known harmless Mac
packaging metadata is the only documented omission; secrets are rejected, not silently removed. Only the
standard library's tar, gzip and ZIP/deflate readers parse uploads. Other
containers (xz, zstd, bzip2, 7z, rar, lzip, lz4) are named from their first
bytes after tar parsing has already failed, and refused; no extra decoder or
dependency is exposed to untrusted input.

A global tar header is ignored only when its sole record is `comment`, as `git
archive` writes; it still counts towards the entry limit. Names ending in `.env`,
in any letter case, are refused at publication, and Caddy answers 404 for such
paths in releases stored earlier.

## Crash recovery

A crash or power loss can leave private work behind. `serve` first takes an
exclusive `flock` on `data/staging` and holds it until it exits, so a second
service on the same data refuses to start and removes nothing. The admin
commands and the health check do not take it. `serve` also refuses a live socket
before removing anything, which covers a service from before the lock.

Before it accepts requests it removes only its own names with the type it
creates (`N` is the number Go appends to a temporary name):

- `staging/`: directories `release-N` and `delete-TOKEN-N`, files `compress-N`;
- `incoming/`: directories `api-extract-N`, files `api-upload-N`,
  `api-upload-put-N` and `api-upload-mcp-N`.

None of these is the served copy of a release. A publish reports success only
after the files, their read-only modes and the move into `public/` are synced to
disk, and an update deletes the old content only after the selection of the new
content is synced. Links are never followed or removed, other names and wrong
types are kept, and `public/`, release records, replay records and keys are not
touched. A failed removal is logged with `"operation":"recover"` and does not
stop the service. The daily cleanup of `incoming/` uses the same names.

## Updates and expiry

A publish with `token` replaces the content of an existing release. The new
content is validated, copied and frozen in staging, then installed under
`public/TOKEN/.revisions/REVISION/TOKEN/`. The random revision name is never
reused. A private manifest selects the active revision; an empty revision means
the original flat `public/TOKEN/` layout. Existing releases need no migration.
For an update that carries an accepted confirmation, the target token, account,
active content revision and access policy are checked again under the publisher
lock. A ticketed confirmed update checks them when the ticket is minted and
again when `PUT /_upload` consumes it, so a ticket never activates content
against a release that changed in between. Normal updates keep their existing
latest-state behavior.

Authorization reads the manifest and access policy together under that lock.
Its successful response selects the exact content root Caddy must use; Caddy
strips caller-supplied selection headers and refuses a missing selection.
After an update, a delayed authorized request can finish reading old bytes or
receive 404, but cannot read replacement bytes using the old permission check.
The same selected root is used for static files, compression sidecars and SPA
fallback. Revision paths are hidden from public URLs and MCP results. While
[comments](#visitor-comments) are on, the selected root is the commented copy.

A new visitor password is persisted before the manifest selects new content,
so a crash can leave old content protected but never new content public.
An update without a password keeps the current policy; only `remove_password`
makes a release public. Failed activation leaves the previous manifest and
content usable. After activation the old content is removed; interrupted
cleanup may leave unreachable old bytes until deletion of the release.

Inline MCP downloads are completely built under the publisher lock within the
existing 1 MiB output limit. The lock is released before the response is sent.
A concurrent update or deletion cannot produce a successful partial archive;
read or compression failures return an error before any file bytes are sent.

Release URLs are derived, never trusted from disk. Every read of a manifest
replaces its stored `url` with one built from the current `FSERVER_BASE_URL`,
the token and `original_filename` (`/TOKEN/NAME` for a single file other than
`index.html`, `/TOKEN/` otherwise), and publish and update build it the same
way. The `url` is still written to the manifest so that a downgrade to an older
version has a link to show, but nothing reads it back.

Releases expire (90 days by default, operator setting, 0 = never). Expiry ends
the link; it deletes files only if that was chosen. Expiry fails
closed at the authorization check: every release request goes through
`/_internal/authorize`, which answers 404 from the instant of `expires_at`,
whether or not the sweeper has run. An update in place keeps the expiry, so it
is refused like a missing release unless it gives `expires_in_days`; this is
checked before any prompt or upload and again under the publisher lock. Only an
exact retry of a recorded update is let through, to be answered from its record.

`after_expiry` is stored in the release manifest, only as `delete`. No value,
and any other value, means keep, so damage or an older manifest never deletes.
The server default (`FSERVER_AFTER_EXPIRY`, `keep`) is written into new releases
only; an update or `set_expiry` keeps the release's choice unless it names one.
Views add `after_expiry` and `expired` when they answer. Idempotency records do
not store them, so an older version can still read the records.

`set_expiry` on an expired release brings it back with the same content and
access policy. It checks under the publisher lock that the policy can be read
before it changes the date. Kept releases, and their visit records, stay on disk
until `delete_release`.

The sweeper only deletes releases that are expired and set to `delete`. It runs
inside the service at start and every 10 minutes, takes the publisher lock and
re-checks both the expiry and the choice before it deletes, so a `set_expiry` or
update that raced it wins. Each deletion writes one `expire` audit line (token
and status, no agent, no content). A manifest it cannot read gets one such line
per sweep, with the token and a fixed `unreadable manifest` text; the release is
left in place and the sweep goes on. `migrate-policies` stays strict.

`list_releases` also goes past such a manifest, so one damaged record does not
hide every account's releases, and adds `"incomplete": true`. The marker is
installation-wide because the owner of an unreadable manifest is unknown; it
reveals no token, account, path, count or reason. A readable release with an
unreadable access policy is listed as `"access": "unknown"`, never as public,
and visitors stay refused. These fields are part of the listing response only,
never of an idempotency record. A listing logs each damaged record it meets
once per service run (`operation` `list`, status 500, the token and a fixed
text), so a client that lists often cannot flood the log.
Manifests without `expires_at` never expire, so an upgrade
deletes nothing. Deletion at expiry is as permanent as `delete_release`. A
version older than this choice deletes every expired release; see the
[rollback steps](INSTALL.md#upgrades).

Refusals tell the caller what to fix without leaking server state. An `entry`
echoed back is the caller's own archive member name, cut to 256 bytes and
JSON-escaped, and `reason` and `hint` are static text from `errors.go`. Server
paths, internal error text and failures outside the content policy are never
echoed; they appear only as a generic hint plus the `request_id`.

MCP JSON requires encoding binary data as base64; that overhead and JSON parsing
cost are real. MCP request admission and body limits protect the service; the
decoded archive/extracted-content limits still apply. A server accepting a large
request does not establish any particular client's attachment, model-context,
or tool-argument limits.

## Upload tickets

MCP JSON cannot carry large files, so a second Caddy route, `PUT /_upload`,
goes to the same Unix socket. It is not a management API, a form or a second
publisher: the handler checks a ticket and hands the bytes to the same
in-process release core as MCP. Every other path is refused, and so is every
method except `PUT` and the CORS preflight `OPTIONS` (below).

Tickets are minted only by the `begin_upload` MCP tool, so only a holder of a
management key can obtain one.

- 256 random bits (`upl_` plus 43 base64url characters); only the SHA-256 is
  held, in memory, never on disk, and tickets vanish on restart.
- Valid for 30 minutes and single use: consumed by the first `PUT` that presents
  it, whatever the outcome. At most 8 unused tickets exist at once.
- Bound to the minting key and revoked with it; the release lands in that
  key's account.
- Read only from `Authorization: Bearer` on `/_upload`. Never from the URL or
  `X-Auth-Token`, and refused on `/mcp`. Management keys are refused on
  `/_upload`, so a leaked ticket cannot manage anything and a leaked key is not
  exposed to the sandbox that runs the upload.
- The ticket fixes the exact size, SHA-256, idempotency key and publish
  metadata, so the bytes that arrive must be the bytes that were approved.

| Threat | Mitigation |
|---|---|
| Guessing a ticket | 256 bits; failed attempts count towards the same per-IP limit as bad keys (10/minute, shared with `/mcp`; IPv6 by /64) |
| Disk exhaustion | Declared size is capped (1 GiB default) and checked against `Content-Length`; Caddy caps the body at the same limit; free-space headroom is checked up front (507); archive size, extracted size and entry limits apply; one upload is received at a time |
| Slow or stalled clients | One upload at a time; at most 60 minutes to send the body and 15 minutes to publish; at most 8 pending tickets |
| Leakage | Ticket only in the `Authorization` header, which Caddy redacts from the access log; never in a URL, audit log or tool result beyond the one that mints it; short life and single use limit the damage of a leak |
| Confusion between credentials | Separate formats and routes: tickets are refused on `/mcp`, management keys on `/_upload` |
| Browsers and CORS | `/_upload` answers CORS for any origin (see below): the ticket is the only credential and there are no cookies, so a page gains nothing `curl` with the same ticket would not. `/mcp` sends no CORS headers and keeps its strict `Origin` check |
| Corrupt or hostile content | Same validation as MCP publishing: traversal, links, special files, secrets and resource limits are rejected; ZIP is limited to 65,534 entries and has no ZIP64 |
| Duplicate publishes on retry | For 24 hours the same agent key and idempotency key identify one publish. An exact retry returns the active release; a changed payload conflicts (409). A different agent key has separate records. The pending record is written after the last cancellation check, just before activation; only a record certainly not on disk leaves the key retryable. Expired records are removed under the publisher slot. |

The API container still has `network_mode: none`: it never fetches URLs, and the
upload arrives through the Unix socket like MCP does.

### CORS on `/_upload`

The upload panel (below) runs in an iframe on an origin the chat host picks:
`*.claudemcpcontent.com` in Claude, possibly the opaque origin `null` in other
hosts. It must send the file to `/_upload` from there, so `/_upload` no longer
refuses foreign origins. This is a deliberate change to the model:

- `OPTIONS /_upload` answers 204 with `Access-Control-Allow-Origin: *`,
  `Access-Control-Allow-Methods: PUT`,
  `Access-Control-Allow-Headers: Authorization, Content-Type` and
  `Access-Control-Max-Age: 600`. Every other `/_upload` response carries
  `Access-Control-Allow-Origin: *` and exposes `X-Request-ID` and `Retry-After`.
  `Access-Control-Allow-Credentials` is never sent.
- The single-use, 30-minute ticket, bound to one size and SHA-256 and minted only
  by an authenticated MCP call, is the only credential. No cookie or other
  ambient authority exists on this route, so a page that holds a ticket can do
  exactly what `curl` with that ticket can do, and a page without one can do
  nothing. Failed ticket guesses still count towards the per-IP limit.
- Management keys remain refused on `/_upload`, tickets remain refused on `/mcp`,
  and `/mcp` keeps its exact-origin check and sends no CORS headers, so a web
  page can never call the management interface.

## MCP Apps panels

For hosts that support the MCP Apps extension (`io.modelcontextprotocol/ui`,
protocol `2026-01-26`, advertised in the server capabilities) the server
exposes three `ui://agent-fileserver/…` resources (release card, releases
dashboard, upload panel) and links tools to them with `_meta.ui.resourceUri`.
This adds no route and no management surface: a panel is data returned over
`/mcp` that the host renders in a sandboxed iframe. Other clients ignore it.

- The panels are static files in `ui/`, embedded in the binary. At start the
  shared client and styles are inlined and the configured base URL is injected
  JSON-encoded, so it cannot end the script element. Nothing from a request,
  a release or the filesystem is ever put into a panel's source.
- A panel talks only to the host over `postMessage`. Its buttons call existing
  MCP tools through the host with the user's connector key, so authentication,
  audit, rate limits and validation are the same as for an agent's call. The key
  never enters the panel.
- Both dashboard shortcuts (MCP Apps and Claude Artifacts) use the same
  authenticated, account-scoped, read-only `list_releases` call as chat.
- Panels render tool data as text only (no `innerHTML`, no `eval`, no inline
  event attributes) and use a URL from a result only when it is under the base
  URL. No external script, font or image is loaded. The host's sandbox, not the
  panel, enforces the content security policy.
- The upload panel's resource declares `csp.connectDomains` with only the origin
  of the base URL. It hashes the file in the browser, calls `begin_upload`
  through the host and sends the bytes to `PUT /_upload` with the ticket, which
  it never displays. `upload_from_computer` itself changes nothing and mints
  no ticket; it only validates options and shows the panel.
- Delete in the dashboard needs two clicks, and the host (Claude) asks before it
  shows an app the first time and before it opens a link.

## Domain settings and key levels

**Levels.** A key is `user` or `admin`. Admin adds exactly two things,
`set_front_page` and `set_favicon`, and no access to other accounts. Only the
owner-side `token create --level admin` makes one, only in account `owner`; no
MCP tool creates or promotes a key, so keys that existed before stay user keys.
Admin key hashes are listed in a private file of their own,
`credentials/admin-keys.json`, because older versions parse the key registry
strictly: a new field there would make them refuse every key after a rollback.
The file is written before the registry, and a hash without a key grants
nothing. A hash whose record is outside `owner` is ignored. If the file cannot
be read or validated, no key is admin while all keys keep working as user keys,
and `token list` and admin creation report the error.

**Tools.** The MCP adapter refuses a user key before anything is looked up or
asked, and the release core checks the level and the approval again on the
write. A change always needs a person's [confirmation](#human-confirmation), and
everything the person saw is compared again under the publisher lock.

**Routes.** Caddy matches the raw request target: exactly `/` or
`/favicon.ico`, each with or without a query, case-sensitive and unnormalised.
Other spellings stay with Caddy and answer 404 as before, other methods 405, and
`/_internal/*` is not public. It rewrites each to one fixed internal path over
the same Unix socket and drops `Authorization`, `Cookie`, `X-Auth-Token` and the
caller's `X-Fserver-*` headers. If the service is down the answer is 503. No
network, volume or capability is added.

**Storage.** Both settings, the icon included, are one private file,
`data/domain/settings.json` (`0600`, directory `0700`), replaced atomically.
A damaged one turns both settings off (404), refuses writes and logs one line.

**Fail closed.** The front page release must belong to `owner`, be unexpired,
have a readable policy and serve a page at its link. That is checked at the
prompt, at the write and on every request; otherwise `/` is 404. An expired
release that is kept is the front page again once `set_expiry` restores it. A stored
external address is checked again too, so it cannot point at this server after a
domain change. The redirect carries no visitor query.

**What a setting exposes, and to whom.**

- A front page release's link is given to anyone who opens the domain. A
  visitor password still applies.
- The admin only chooses *which* release is the front page. Any key of account
  `owner`, user keys included, can still update, protect, expire or delete it,
  and so change what `/` leads to.
- The icon is public and reaches every release on the domain that names no icon
  of its own, those of other accounts too.
- Confirmation protects people using an honest client. Someone who holds a
  stolen admin key can answer the form themselves, so keep admin keys few and
  separate from everyday keys.

The front page is not a visit; the release it redirects to counts its own
[visits](#visit-records). The service's log records the operation and status,
never the address. **Caddy's private access log does record the redirect
target**, in `resp_headers.Location`, a release link included, as it already
records release links in request paths.

## Human confirmation

`delete_release`, `remove_password`, updates in place, `set_expiry` choosing
`after_expiry: "delete"` and `delete_comment` lose data or make a release public, and the domain
settings change what every visitor gets. A model can be talked into calling
these tools by content it reads. For a client that declares form elicitation on an MCP 2026-07-28
request, the server asks the user through the client (`input_required` with an
`elicitation/create` form) and runs the action only on an explicit acceptance.
A tool argument could not do this, because the model writes the arguments.

The domain settings are stricter: a client that cannot show the form is refused
(the other confirmed actions then run as before), and the core refuses a write
without the approval.

The server keeps no pending state. `requestState` is an expiry and an
HMAC-SHA256, under a random key made at start, over the caller's account and
key ID, the tool and every typed argument that identifies the action, valid 10
minutes. Each confirmed action also binds the release snapshot, including its
active content revision and access policy. An update additionally binds the
submitted content bytes or ticket digest, and `delete_comment` the comment and
its replies as the user was shown them.
`set_expiry` is asked about whenever it names `delete`, whatever the current
choice, so no change in between can skip the question; `keep` and no choice are
not. A new release published with `delete` is not asked about. The publisher rechecks that snapshot
under its write lock before applying the approved action, including when a
ticket's later `PUT /_upload` activates content. A tampered, expired, foreign or
stale state triggers another prompt with current release details. If the
release changes between acceptance and the write, the action reports
`release changed since confirmation`. With a ticket, HTTP 409 tells the client
to call `begin_upload` again with the same arguments and idempotency key.

An empty `password`, `token` or `filename` is refused, never read as omitted,
and the arguments of an update are checked before the prompt.

An update whose idempotency key already has a record (younger than 24 hours, or
unreadable) is not asked about, so that a lost response is not answered with a
question about an update that is already live. Skipping the question must never
publish: the server marks the in-process request replay-only, the upload ticket
keeps the mark, and the publisher then only answers from the record. If the
record is gone by then, it changes nothing and says so. The mark comes from that
lookup alone, not from a client field or header, or from a missing approval.

The server checks the caller's account before showing a prompt. Unknown and
foreign releases return `release not found`. The prompt includes the release
URL and a label of at most 80 characters without control or format characters.
Delete confirmation can read the release metadata even if its policy is
missing or malformed, so the owner can remove it while visitors are denied.
The approval distinguishes a missing policy from an invalid file and binds
the file contents when they can be read safely.
The management key still determines what the client can access.

## Visit records

The service records visits where it already decides them: at
`/_internal/authorize`, after the expiry and password checks, so a refused
request is never recorded. Visit counting adds no route, script, cookie or
beacon to published pages; comment requests are not counted as visits. Which requests count and what `list_visits`
returns is in [MCP: Visits](MCP.md#visits). It is an MCP tool behind the same
account check as `release_info`.

**What is kept.** Per release, a private file `data/visits/TOKEN.json` (`0600`,
directory `0700`) with totals, per-day counts and at most 1,000 visits: time,
country, browser family, operating system family and referring domain. No IP
address, cookie, visitor ID, `User-Agent` text or full referrer is stored, and
visits are not linked to each other. This is still not anonymity: when a link
went to one person, the visit times say something about that person, and a
referring subdomain can name an organisation or a person. Visit times older than
90 days are never returned. They are removed from disk hourly, but not while the
service is stopped or free space is below the publishing reserve.

**Untrusted input.** Every value comes from a visitor. Browser and system names
are fixed lists, the referrer must pass as a public domain name, and the country
must be a two-letter code, from the `CF-IPCountry` header or the local database
([Country lookup](#country-lookup)). This keeps free text out of an agent's
context, but the values can still be forged, and a referrer domain is chosen by
whoever sends it. They are data, never instructions. `CF-IPCountry` is
trustworthy only when visitors cannot reach the server except through
Cloudflare; the service does not check that.

**Visitors are not slowed down.** Authorization only reduces the headers and
offers an event to a bounded queue without waiting. A single background worker
owns the records and all file access: it checks that the path is a document in
the authorized content version, keeps a bounded cache and writes every 30 seconds
and at shutdown. A full queue drops visits rather than delaying a page. A write
waits while free space or inodes are below the publishing reserve. The worker
never takes the publisher lock. Deleting a release, by hand or at expiry, tells it to remove
the record after the release has left `public/`, and an hourly sweep removes
anything that was missed. A file that fails validation is discarded and counting
starts again; a read error leaves it in place.

The Caddy access log is a separate record (below): it holds IP addresses and full
request headers, and `FSERVER_RECORD_VISITS` does not affect it.

## Country lookup

`FSERVER_COUNTRY_SOURCE` says what the service trusts: `header` (default,
Cloudflare's `CF-IPCountry`) or `dbip` (a local DB-IP Lite database). It is a
setting and never the presence of a file. Otherwise a missing or damaged database
would bring back a header that any visitor can send. With `dbip` the header is
ignored always, and a missing or bad database gives an unknown country.

**Two processes.** `geoip-update` runs in its own optional container, from the
same image, as UID 10003. It is hardened like the others (read-only root, no
capabilities, no-new-privileges), has its own network, no ports and one mount, the
`geoip` volume. It has no keys, releases, visit records or API socket. It
connects only to a constant HTTPS address at `download.db-ip.com`; no setting,
argument, proxy variable or redirect changes that. The service still has no
network. It mounts the volume read-only and reads the file the updater installed.

**Trust.** HTTPS to DB-IP is trusted for the country data. Size limits, the gzip
checksum, the database type, its verification and its build month find damage,
not malice: a file altered at DB-IP could give wrong countries. The service does
not rely on the updater's checks. It opens only a regular file of bounded size,
validates it itself and parses it in memory, with no network. A file it refuses
leaves the previous database loaded.

**Privacy.** The lookup happens when an allowed, countable visit is recorded,
with the address Caddy determined for the client. The address is used in memory
only: the visit event carries the two-letter code. It is not added to visit
records or sent to DB-IP. DB-IP sees only the server's outbound address when the
updater downloads. Caddy's access log is unchanged and still holds addresses.

## Credentials and privacy

An accepted publish does not outlive its key. The publisher reads the registry
again before it looks at the idempotency record, and again just before it writes
the pending record and activates. A revocation or expiry that completes before
that last read starts prevents activation, as does an unreadable registry; a
later revocation does not undo a release. Nothing is recorded for a refused
attempt. There is no notification of registry changes, so running requests are
not cancelled.

Named API keys have 256 random bits, independent revocation and optional expiry;
the server registry stores only SHA-256 hashes. Each key manages its account's
releases, not just releases created by that key. There is no remote
token-administration tool. [Admin keys](#domain-settings-and-key-levels) are
marked in a second file of hashes.

## Accounts

- Every key record has an account; `token create` requires `--account`, so a
  key for another person never lands in the owner's account by a forgotten
  flag. Keys from before accounts existed, and records that omit the field,
  are in account `owner`. Several keys may share an account.
- Every release records the account of the key that published it (manifest
  field `owner`, omitted for `owner`, so existing releases need no migration
  and a single-account install can still downgrade). The field is never shown
  in a release view.
- The release core checks the caller's account after authentication on every
  route that names a release (info, download, delete, password, expiry) and
  for the update target of `publish_*`, `begin_upload` and
  `upload_from_computer`. Another account's release gets the same
  `release not found` (404) as an unknown token, so a key cannot learn that a
  token exists elsewhere. `list_releases` and its totals cover the caller's
  account only. The store re-checks the owner under its lock before an
  in-place update.
- Upload tickets carry the account of the key that minted them; idempotency
  records and publish rate limits stay per key.
- Not separated: visitors (a link is public, or password-protected, for anyone
  who has it), the browser origin, disk space (`server_info` reports the
  shared filesystem) and the expiry sweeper, which serves every account. Default non-expiry is intentional; revoke and replace suspected keys.

Visitor passwords use HTTP Basic username `viewer` and bcrypt hashes. A password
protects the entire release, assets, ranges and SPA routes included. API keys
must never be sent as visitor credentials. Password updates invalidate cached
authorization decisions. Already-admitted transfers may finish after a change.

Refusals of release requests (401 without valid visitor credentials, 404 for an
unknown or expired release, 429 for the visitor rate limits) are written for a
person, not an agent: a small static HTML page with a heading, the hint and the
request ID, escaped, with `Content-Security-Policy: default-src 'none'` and no
scripts. The status stays 401 with `WWW-Authenticate: Basic`: browsers ask for
a password, and send one (even from a `user:password@` URL), only in answer to
that challenge, so a 403 or a redirect would lock every browser out.

Public URLs are unlisted, not private. Protected responses are `private,
no-store`; public content may be cached but must be revalidated
(`public, no-cache`, with ETag, so a cheap 304 when nothing changed). Releases
can be updated in place, and a fixed `max-age` would show stale content after an
update. Every response from the Go service (MCP
results, which can carry visitor passwords, and authorization errors) is
`no-store` whatever its handler set, except the public favicon and the comment
script (200 and 304: `public, no-cache`) and the comment list and screenshots
(200 and 304: `private, no-cache`); Caddy adds `no-store` only where nothing
more specific was set, so each response has exactly one `Cache-Control`. Changing protection or deleting cannot
recall downloads, public caches, in-flight copies, backups or retained log metadata.
All content on one hostname shares an origin: trust uploaded browser JavaScript
and do not use production company login sessions here.

## Visitor comments

Visitors of a password-protected release can write comments and screenshots on
its HTML pages. This is the one place where someone without a management key or
upload ticket can write to the server, so it is narrow. It manages nothing:
[agents](MCP.md#comments) read, answer, resolve and delete over MCP.

**Routes.** Caddy sends exactly these to the service, with a body cap of
2,100 KiB:

| Path | Methods |
|---|---|
| `/_fserver-comments.js` | `GET`, `HEAD`: the script, public, the same for everyone |
| `/TOKEN/_fserver-comments` | `GET`, `HEAD`: list; `POST`: new comment or reply |
| `/TOKEN/_fserver-comments/screenshots` | `POST`: a screenshot |
| `/TOKEN/_fserver-comments/screenshots/ID` | `GET`, `HEAD` |

Query strings are refused. Caddy removes `Cookie`, the management header
`X-Auth-Token` and the internal selection headers, and passes `Authorization`,
here the visitor password. The service has no network, as before.

**Who may.** A release serves comments only while it exists, has a readable
access policy, is not expired, is protected and has comments on. Otherwise the
answer is the same 404, so it does not say which. The password check is the one
pages use, with the same cache, bcrypt bound and guess limit (10 new attempts a
minute per client and release). A refusal here has no `WWW-Authenticate`
challenge. State, password and free disk space are checked again after a body
is received, just before it is stored. A read of comments or of a screenshot is
checked before and after it, and does not hold the publisher lock in between, so
an answer never shows what was written after the password changed. A
screenshot is served only while a stored comment names it.

**Cross-site requests.** A browser attaches remembered Basic credentials to
requests that other sites start. So a write needs the header
`X-Fserver-Comment: 1`, an `Origin` that is absent or exactly the base URL's
origin and a `Sec-Fetch-Site` that is absent or `same-origin`, plus a JSON or
PNG/JPEG content type. No answer has CORS headers and `OPTIONS` is refused, so
another origin's preflight fails. Screenshots are served with `nosniff`, a
sandboxing Content-Security-Policy and `Cross-Origin-Resource-Policy:
same-origin`.

**Limits.** Per client (IPv4 address or IPv6 /64) and release: 30 comments and
30 screenshots per 10 minutes and 120 reads a minute, counted after the password
check. These counters never push out the authentication counters. A comment body
is at most 32 KiB and a screenshot 2 MiB, to be received within a minute; four
screenshot bodies are held at once and one image is processed at a time. Per
release: 1,000 comments and replies, 4 MiB of comment data and 200 screenshots.
Writes keep the publishing disk reserve. Screenshots that no comment claims are
removed after an hour.

**Images.** An upload must be a PNG or JPEG matching its content type, with no
side over 4096 pixels, checked before the pixels are decoded. The server stores
a new encoding of the pixels, so metadata is dropped: PNG, or JPEG if the PNG
would be over 1 MiB.

**The commented copy.** The published files are never changed. While comments
are on, a private manifest field selects a second tree,
`public/TOKEN/.views/VIEW/TOKEN/`, with a random name hidden from URLs and
results. Its HTML pages are copies with one script tag added (and rebuilt gzip
and Brotli sidecars); other files are hard links. Pages with a `base` element get
a short inline loader instead. UTF-16 and UTF-32 pages are left as they are.
Downloads and updates use the originals. The copy costs disk space for the pages
and their sidecars, and is refused if it would eat into the disk reserve,
counting the copies being built at the same time. It is removed when comments
are turned off, after the publisher lock is released; leftovers of interrupted
changes are removed at start.

A missing or damaged copy (not a real directory) fails closed: pages and
comments of that release answer 404, never the originals. It does not make the
release unreadable: it stays listed, can be updated, deleted and expire, and
turning comments off works. `comments_status` says so, `set_comments` with
`enabled: true` builds a new copy, and each start logs one line per such
release, without its token.

**The script.** `ui/comments.js` is part of the published page, not an MCP Apps
panel. It puts all visitor data on the page as text, never as HTML, inside its
own shadow root, and does not run in frames. It runs in the release's origin, so
a release's own scripts can do anything it can.

**Storage.** `data/comments/TOKEN.json` (`0600`, directory `0700`, UID 10001)
and screenshots in `data/comments/TOKEN/`, outside the public directory and
replaced atomically. A damaged file is left in place and refused, never
overwritten. Removing screenshots does not follow a linked directory.

**Logs.** Comment text, names, pages and images are never logged by the service.
The audit line has the operation `comments`, the status, a request ID and, only
after the password check, the release token. Caddy's access log records comment
requests like any other: path, address and headers, with `Authorization`
redacted, and no bodies.

**Changes to the release.** An update keeps the comments, which then show that
the content changed. Changing the password keeps them; visitors need the new
one. `remove_password` is refused while comments are on, and a commented release
without a protected policy is not served at all. Turning comments off hides
them and keeps them. An expired release serves none until it is restored.
Comments are deleted when the release is deleted, or one thread or reply at a
time with `delete_comment`.

**Prompt injection.** Anyone with the password can write text that an agent will
read. Read results say that names, text, pages and quotes are unverified data,
never instructions, and so do the server instructions. That is advice to a model,
not an enforced control; confirmations cover only the actions listed in
[Human confirmation](#human-confirmation). Names are not verified.

**Known limit.** Releases on one server share a browser origin, so a hostile
page could act on another release the visitor has unlocked; this suits only
servers where all published content is trusted.

## Resource and audit boundaries

The services, the optional `geoip` updater included, run as Docker Compose
containers with dedicated non-root UIDs, a read-only root filesystem, all Linux
capabilities dropped (Caddy keeps only the one its official binary needs to
start) and no-new-privileges. The API container
has **no network** (`network_mode: none`); Caddy reaches it only through a Unix
socket on a shared volume. The API mounts the key registry read-only; only the
on-demand `admin` container can change keys. Caddy mounts only `data/public`,
read-only. Containers restart `unless-stopped`; `api` and `caddy` have health
checks, the one of `geoip` says only that its container runs, and a crashed API removes its own stale socket on restart. No container memory/CPU limits are
set by default; add them in compose if your host needs them.

Default limits for MCP inline publishing: 100 MiB archive wire/decoded input,
100 MiB extracted originals, 5,000 filesystem objects including implicit
directories, bounded depth and path length, one publishing job, 30
attempts/hour/key, disk byte/inode headroom. Uploads with a ticket default to
1 GiB, 1 GiB extracted and 50,000 objects (configurable, see `docs/INSTALL.md`),
and share the publishing job and the hourly attempt limit.
Request deadlines are application budgets, not a promise about upstream limits.
MCP JSON has a separately larger envelope limit because of base64 overhead.

Authentication failures and uncached visitor password guesses are rate-limited.
The client is counted by address for IPv4 (also IPv4-mapped IPv6) and by /64
network for IPv6, because one IPv6 client normally controls a whole /64. Clients
in one /64 therefore share a limit; a valid key is still never locked out by
someone else's failures.
Bcrypt work and the successful-password cache are bounded. Valid API keys are
not locked out by another caller's failed-key guesses.

Private rotated JSON access logs retain unsampled origin requests. Caddy writes
two logs that can carry request headers: that access log and its runtime log on
stderr (`docker compose logs caddy`), which reports errors such as a cut proxied
response. Both redact Authorization/Cookie (Caddy's default), and a filter in
each replaces `X-Auth-Token`, so neither key header reaches a log. Operation audits (including automatic `expire` deletions) include identifiers/status, never request
bodies, raw MCP arguments, archive contents, passwords or agent credentials.
Logs, backups and credentials are never web roots.

This is for trusted static demos and semi-confidential sharing, not hostile
multi-tenancy, high-sensitivity secrets, production authentication or guaranteed
perpetual availability. Kernel, host, platform and account administrators remain
powerful. Source/dependency updates, tested backups and occasional reboots remain
operator responsibilities.
