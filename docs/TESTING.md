# Tests and compatibility claims

Run from the repository root. Tests create and remove only their own fixtures;
never point the live tests at somebody else's server.

## Local verification

Run `make doctor` to check prerequisites for the full workflow. It does not
install tools or start the stack. It checks GitHub REST access and the Docker
daemon, which are not needed for every target. Use an executable temporary
directory (`TMPDIR`) for Go tests and the commit guard's fake GitHub CLI.

| Command | Scope |
|---|---|
| `make verify` | Local lint, race and panel tests. No live stack, commit range or deployment checks. |
| `make lint` | Go vet, formatting, modules, script syntax, guard self-tests and consistency, including generated docs. |
| `make test` | Go race tests. Export `FSERVER_TEST_CADDY_BIN` as described below; install Brotli. |
| `make ui-test` | All panel and comment script browser tests with the Playwright and Chromium setup below. |
| `make docs-check` | Check generated tables and deployment defaults without writing the checkout. Requires Go and Python, not Docker. |
| `make docs` | Rewrite only the marked tables. Review the diff before staging. |
| `make rollback-test` | Released binaries against a key registry with admin keys and a release with comments, see [below](#rollback-test). No stack or Docker. |
| `make integration` | All live tests, including large uploads. Only on a disposable host with the test stack already running and `FSERVER_DISPOSABLE_HOST=1`. Never run on an installation host. |

### Documentation checks

`scripts/mcp_docs.py` runs `TestMCPDocumentation` without the Go test cache. The
fixture uses server defaults, not local configuration. It exports the tool
schemas and selected limits from `server_info` plus the list and download caps
to a temporary directory. The upload, extraction, entry, expiry and after-expiry defaults
must match both `compose.yaml` and `.env.example`. No deployment key is needed.

For a tool change, update the short summaries in `GUIDE`, then regenerate.
The tables check exact tool membership, top-level argument names, types and
required status, and the listed defaults. Review nested fields, conditional
rules, examples, descriptions and other prose separately. A tool name in a
test source is a reference, not proof of behaviour.

The same script compares `skills/publish-release/SKILL.md` with the exported
tools. It refuses a tool, or an argument of a tool the skill covers, that is
neither named in the skill nor listed for that tool, with a reason, in
`SKILL_OMITS`; any other name in the skill that is not in `SKILL_TERMS`, the
result fields and fixed values it uses; an outdated entry in either list; and a
wrong `download_release` limit. A name counts only as a whole code span or a JSON
key in one.

It compares names, not meaning. It does not notice a removed argument whose name
the Go code still uses, or a new argument that shares its name with something the
skill already mentions. Reread the skill for every change to how the app works. Run
`python3 -B scripts/test_mcp_docs.py` to test drift, repeatability, prose
preservation and malformed markers on temporary copies.

## Unit and static checks (no running stack needed)

```sh
python3 scripts/check_consistency.py
python3 scripts/check_commits.py --self-test
python3 scripts/check_commits.py --verify-issues -- origin/main..HEAD
go test -race .
go vet . && test -z "$(gofmt -l -- *.go)"
go mod verify                              # `.` not `./...`: data/ is a private bind mount
FSERVER_DOMAIN=files.example.com docker compose config -q
FSERVER_DOMAIN=files.example.com docker compose -f compose.yaml -f compose.direct.yaml config -q
FSERVER_DOMAIN=files.example.com docker compose --profile geoip config -q
python3 tests/geoip_fixture.py check       # testdata/country.mmdb is current
```

### Rollback test

`tests/registry_rollback.py` (`make rollback-test`) creates user and admin keys
with the new binary, then has the `v0.12.0` and `v0.13.0` binaries list,
authenticate, create and revoke keys in that data, and checks that admin levels
and revocations are right again with the new one. It also publishes a release
with comments on, has the `v0.15.0` binary serve it, and checks that this shows
the original page, leaves `data/comments` byte for byte, and that the comments
return with the new binary. It also repeats an identical publish with a
password, the same `idempotency_key` and no `comments` argument on the other
version, from `v0.15.0` to the new binary and back: the same token and no
second release. It uses a temporary data
directory and private Unix sockets, and needs Go and curl. Build the old
binaries outside the checkout:

```sh
dir=$(mktemp -d)
for tag in v0.12.0 v0.13.0 v0.15.0; do
  mkdir "$dir/$tag" && git archive "$tag" | tar -x -C "$dir/$tag"
  (cd "$dir/$tag" && go build -o "$dir/agent-fileserver-$tag" .)
done
FSERVER_TEST_V0_12_0="$dir/agent-fileserver-v0.12.0" \
FSERVER_TEST_V0_13_0="$dir/agent-fileserver-v0.13.0" \
FSERVER_TEST_V0_15_0="$dir/agent-fileserver-v0.15.0" make rollback-test
```

The temporary directory must allow executing files. `FSERVER_TEST_NEW` names a
prebuilt new binary; unset, the script builds this checkout.

`scripts/check_consistency.py` fails CI when code, docs, tests and CI drift apart
(missing MCP tool references in documentation or tests, test files missing here or from CI, removed
interfaces still mentioned, unpinned actions or images) or when the compose
hardening weakens (API network, read-only keys, non-root users, read-only root
filesystems, capabilities, restart policy), in proxy and direct mode, each
rendered with explicit `-f` files so a local `COMPOSE_FILE` changes nothing. It
fails if a file names another Caddy image than `compose.yaml` (the changelog and
upgrade notes excepted), if a workflow's `caddy:` tag is not exactly that
`X.Y.Z-alpine`, if another Compose file is tracked, or if the workflows' concurrency
grouping changes. It renders both modes with and without the `geoip` profile:
without it there is no `geoip` service; with it the updater has its exact user,
only its own network and volume, no ports and its own healthcheck, and `api` mounts the
volume read-only. Every edit in `deploy/caddy/` needs a new digest in the script:
check first that it adds no route. A Caddy update must change every file that
names the image tag. `python3 -B scripts/test_check_consistency.py` puts such
faults into temporary copies and requires each to be refused. It also fails if a secret, binary,
large file or git-ignored file is tracked, an issue form loses its
public-repository check, AGENTS.md does not link the idea workflow, a workflow
lacks a README badge, a
script, hook or workflow is not described in AGENTS.md, or a Markdown link points
to a missing file.

`scripts/check_commits.py` checks commits rather than files: each references an
issue (`Fixes #N`/`Refs #N`), has a well-formed message and GitHub noreply emails,
and changes docs whenever it changes code (including `ui/` and `skills/`),
deployment, scripts or CI (or says
`Docs: unchanged, <reason>`). A commit that changes how the app works (root `.go`
files except tests, `ui/`, `deploy/caddy/` or `compose*.yaml`) also changes
`skills/publish-release/SKILL.md`, or says `Skill: unchanged, <reason>`. Removing
or moving away docs or the skill does not count as updating them. With `--verify-issues` it also asks GitHub that each
issue exists, fills the required fields of the bug or change form and is not
still labelled `idea`. It needs `gh` with REST access
only: the repository comes from `GITHUB_REPOSITORY` or from
`gh api 'repos/{owner}/{repo}'` (not `gh repo view`, which needs GraphQL). The
`commit-msg` and `pre-push` hooks in `.githooks/` run it locally; `--self-test`
covers its rules, including the repository lookup against a fake `gh` that
refuses anything but that REST call.

Go tests cover safe publication, policies/credentials, replay/recovery,
tar/ZIP layout (flat, one wrapper, `./` prefix) and traversal/type/CRC/limits
(the size of a ZIP's file list included),
that archive errors name the entry and reason, that every error has a `hint`,
admission/privacy, stale-socket recovery and
MCP. MCP tests use the official SDK handler: initialization, discovery, the
sessionless 2026-07-28 protocol (`server/discover` with its supported versions
and the MCP Apps extension, `tools/list` and `tools/call` without `initialize`
or a session, `resultType`, and refusal of a 2026-07-28 request without its
`_meta` version or with the removed handshake), shared
CRUD/passwords/download, ZIP/tar, revocation, both key headers, that the release
core is unreachable as a public route, origin/body/concurrency gates,
duplicate/case-aliased arguments, whole-envelope structural allocation bombs and
secret-free audits. Fuzz seed/parser tests run in the default suite.

`replay_test.go` covers the idempotency record: staging and metadata failures,
cancellation and a removed update target before it is written leave the key usable; each of
the two record writes fails before and after its rename; records in the format
of earlier versions still work; and a ticket upload removes expired records
only under the publisher slot.

`sweep_test.go` covers the expiry sweeper beside a damaged and a missing
manifest: expired releases set to be deleted are deleted, each unreadable one is reported and
kept, the listing is marked incomplete, `migrate-policies` still fails, and an
unlistable `public/` fails the whole sweep.

`damaged_test.go` covers `list_releases` beside a truncated, invalid,
wrong-token, wrong-type, symlinked, missing and FIFO manifest, for two accounts
and their totals; missing, malformed, unreadable and symlinked access policies
(`"access": "unknown"`, refused visitors, delete still works); one log line per
damaged record; the unchanged error when `public/` cannot be read; idempotency
records that never hold the listing fields; and the hints and texts that say an
incomplete list proves nothing about a missing release. `tests/mcp_live.py`
only checks that a healthy stack's list carries no marker: the live tests do not
write to the data directory, so they cannot damage a record.

`recovery_test.go` covers the start of `serve`: every kind of crash leftover is
removed, including read-only trees; unknown names, wrong types and links are
kept and links are never followed; a failed removal is logged and the rest
still removed; and real processes show that a second service on the same data
is refused, that the admin commands and health check work beside the first, and
that the lock is free after a kill or a stop. It also checks that a live socket
of a service without the lock is refused before anything is removed.
`TestAPICleanupOnlyOwnedStaleFilesAndReplayExpiry` in `api_test.go` covers the
same names in the age-based cleanup.

`hint_test.go` checks that the upload hints name every argument and that
`publish_files` reports bad base64, cancellation and a staging failure apart.

`safeguards_test.go` covers limits that only show under stress: refusal for low
disk space when a ticket is minted, at its `PUT` and again by the publisher once
the upload is staged; at most four viewer password checks at once, with a fifth
new login refused and a cached one served; a stalled request body and an unread
response cut off on a real connection, with the management server's own timeouts
scaled down (the 60-minute upload receive window is scaled in the test's response
writer); and the audit line of an automatic expiry deletion, successful or failed.

`confirm_test.go` covers human confirmation over 2026-07-28 elicitation:
`delete_release`, `remove_password`, `publish_files` with `token` and
`begin_upload` with `token` return `input_required` with a form naming the
release, and change nothing until an acceptance with `confirm: true` and a
valid current `requestState`; every confirmed action binds the release's
content revision and access policy, and updates also bind every typed argument,
submitted bytes or ticket digest. `decline`, `cancel` and an unticked box
refuse with a hint; an empty, malformed, tampered, other release's, other
tool's, other key's, other update's or stale release state asks again. A later
winner under the write lock returns `release changed since confirmation`,
including a delayed ticket `PUT`. The state expires and does not survive a new
server key; labels are cleaned for the prompt; new releases and
`reset_password` are not asked; clients without the capability and 2025-06-18
clients behave as before; unknown and other accounts' tokens get `release not
found` without a prompt; and the official Go SDK client with an elicitation
handler completes (accept) or refuses (decline) the flow end to end. It also
checks that an owner can confirm deletion when the release's private access
policy is missing or malformed.

`arguments_test.go` covers the publishing arguments: every publish tool refuses
an empty `password`, `token` or `filename` and `null`, changing nothing; omitted
arguments and an empty `label` keep their meaning; an invalid update never
shows a confirmation prompt; and idempotency records written by 0.10.2 still
replay. `mcp_live.py` repeats the empty-value refusals through Caddy, and
`tests/ui_upload.test.mjs` checks that the panel leaves empty options out.

`retry_test.go` covers retries of an update in place: a completed one returns
its result without a prompt, and every other record state (different body or
password, pending, unreadable policy or record, deleted release, and a record
removed or expired before a ticket's `PUT`) is an error that leaves every file,
record and ticket as it was, for `publish_files`, `publish_archive` and
`begin_upload`. It also checks that a valid decline is still a decline, that no
argument or header requests replay-only mode, that clients without elicitation
behave as before, and what the prompt says. `mcp_live.py` repeats a completed
update through Caddy.

`revoke_test.go` covers keys that stop working after a publish was accepted:
revoked, expired or with an unreadable registry, before the publisher starts or
just before activation, for new releases and updates through all three publish
paths. Nothing is activated or recorded and the same idempotency key works once
the key does. `mcp_live.py` revokes a key while its ticket upload is running.

`expired_test.go` covers updates of expired releases: refused without
`expires_in_days` before any prompt or ticket by every publish tool and the
panel, revived with it, checked again at `PUT` and under the publish lock, with
retries of completed updates still answered. It is Go-only: no tool can make a
release expire sooner than a day, so the ordinary live tests cannot set one up.

`after_expiry_test.go` covers what happens after expiry: the sweeper deletes only
releases set to `delete` (any other stored value keeps), also when the choice
changes just before the deletion; the server default applies to new releases
only, and updates and `set_expiry` keep a release's choice; a kept release comes
back with the same URL, content and password; `set_expiry` and updates refuse to
revive one with an unreadable access policy, and report success only once the
change is durable, also when several run at once; an approval ends when the
release expires; every view carries the fields and no
idempotency record does; list totals, notices, invalid values, the upload panel
result, the confirmation of `set_expiry` with `delete`, and `serve` refusing an
unclear `FSERVER_AFTER_EXPIRY`. With `FSERVER_TEST_CADDY_BIN`,
`TestCaddyKeptExpiredRelease` checks through real Caddy that a kept release
survives the sweep after a restart, answers 404 and works again, while one set
to delete is gone.

`rate_test.go` covers what the per-client limits count: an IPv6 /64 as one
client, IPv4 and IPv4-mapped addresses singly, for failed keys, failed tickets
and visitor passwords. `mcp_live.py` shows the failed-key limit shared within a
/64; it needs proxy mode, where `X-Forwarded-For` from the frontend is trusted,
and is skipped otherwise.

`ui_test.go` covers the MCP Apps side: the three `ui://agent-fileserver/*`
resources (MIME type `text/html;profile=mcp-app`, `_meta.ui` with
`prefersBorder`, `clipboardWrite` and the upload panel's `csp.connectDomains`),
the `resources` capability, `_meta.ui.resourceUri` (and the deprecated flat key)
on exactly the linked tools, that only the read-only `list_releases` with no
required arguments declares a global entry point under both `ui` and
`openai/ui` on legacy and sessionless connections, that composing a panel
inlines the bridge and styles and injects the base URL JSON-encoded,
`upload_from_computer` (valid options, invalid ones refused with a hint,
nothing changed), and the CORS
behaviour of `/_upload`: the `OPTIONS` preflight, the headers on every response,
no `Access-Control-Allow-Credentials`, management keys still refused, and
`/mcp` still strict about `Origin`.

Visitor comments have five Go test files:

- `comments_test.go`: the store. Input validation, retries, replies and
  threads, concurrent writes, limits, damaged files and links, failed writes,
  screenshot claims and cleanup, and image re-encoding with metadata removed.
- `comments_view_test.go`: the commented copy and turning comments on and off.
  Publish and update choices, untouched originals and downloads, the reserved
  name, the disk reserve and builds that run at once, failures, races, restart
  cleanup and damaged copies.
- `comments_mcp_test.go`: the six tools and their refusals, the `comments`
  argument, `comments_status`, paging, confirmation of `delete_comment` and the
  update prompt, and that replay records hold no comment fields.
- `comments_http_test.go`: the public route. The password, cross-site
  refusals, state and free space checked again before a write, reads that leave
  the publisher lock free, refused bodies, rate limits, stalled bodies, disk
  space and audit lines.
- `comments_caddy_test.go`: the same route through real Caddy in both modes.

The last one and `TestCaddyServesCommentedCopy` need
`FSERVER_TEST_CADDY_BIN` (below).

`lifecycle_test.go` covers the release lifecycle: expiry (default and
`expires_in_days`, `set_expiry`, 404 from the instant of expiry before the
sweeper, the sweeper's re-check under the lock, legacy manifests that never expire), update in place (token and URL kept,
content replaced, policy, label and expiry kept or replaced, immutable content
revisions and failed revision activation, a missing or malformed token, idempotency with
`token`), the `disk` report in `server_info` and the `list_releases` totals.
The legacy-upgrade regression restarts on flat releases without a revision
field, including an older manifest without expiry. It compares every stored
file and permission, exact URLs, existing credentials and passwords, then
updates one release and verifies that all others survive unchanged across
another restart.
It also publishes a single file and a website under one base URL, restarts on
another and checks that `list_releases`, `release_info`, `set_expiry`, the
password tools, the internal release core and an update all report the new one
(issue #26); `publish_test.go` checks the same at the store level, including
manifests whose stored `url` is stale or missing. `tests/mcp_live.py` checks on
the running stack that every listed release reports the origin of a fresh
publish.

`authorization_revision_test.go` exercises the actual Caddy routes with an
authorization response deliberately delayed across a password-protected update,
for both legacy and previously revised releases. It also checks that forged
selection headers cannot override the authorized root. CI runs it on both Go
versions using the deployment's pinned Caddy binary. To include it locally:

```sh
cid=$(docker create caddy:2.11.9-alpine)
docker cp "$cid:/usr/bin/caddy" /tmp/fserver-test-caddy
docker rm "$cid"
FSERVER_TEST_CADDY_BIN=/tmp/fserver-test-caddy go test -race .
```

`caddy_log_test.go` uses the same binary with the repository's proxy and direct
Caddyfiles, addresses and paths replaced. It cuts an `/mcp` response from the
upstream and from the client, waits for Caddy's `aborting with incomplete
response` diagnostic, and checks that a synthetic `X-Auth-Token` key is in
neither Caddy's runtime log nor the access log.

`client_ip_test.go` runs the same two Caddyfiles and sends its own
`X-Fserver-Client-IP`, repeated and in several letter cases, to `/mcp`,
`PUT /_upload` and a release URL. The service must receive only the address
Caddy determined: from `X-Forwarded-For` in proxy mode, the peer in direct
mode.

`security_test.go` runs both Caddyfiles over stored files too: paths ending in
`.env`, also in mixed case or percent-encoded, answer 404, and ordinary files
and the SPA fallback are still served. `archive_test.go` makes tar and tar.gz
files with `git archive` and skips those cases without git.

`visits_test.go` covers what counts as a visit or a bot, the reduced values,
which paths are served, the retention limits, the files and their recovery, and
the one worker that owns them. `visits_api_test.go` covers `list_visits`
through MCP: the `limit` argument, account separation, that refused and expired
requests are not counted, that deletion (also at expiry) removes the records while
kept expired releases, updates and restarts keep them, recording off, that neither the answer nor the
file holds an IP address, `User-Agent` text or referrer path, that
authorization does not wait for a blocked worker, that a stop saves the records
and that `serve` refuses an unclear `FSERVER_RECORD_VISITS`.
`visits_caddy_test.go` runs both Caddyfiles over published releases and checks
which real requests are counted: pages with assets, redirects, missing files,
the SPA fallback, `HEAD`, forged forwarding headers, revalidation, ranges,
prefetches, bots and the Cloudflare country header.

Run that command on Linux; the image contains a Linux executable. Without the
variable only these external-binary tests skip. `download_snapshot_test.go`
checks deletion and replacement at the first response byte, cancelled downloads
and rechecking the current size limit. Browser tests cover cancellation before
sending, uncertain publication after sending, exact retries, and schema-valid
chat messages at desktop and phone widths.

The optional large test allocates hundreds of MiB on the test machine:

```sh
FSERVER_TEST_LARGE_MCP=1 go test -run '^TestMCPLargeArchive$' -v .
```

`geoip_test.go`, `geoip_reader_test.go` and `geoip_update_test.go` cover the country database: the lookup, reloading a changed
file, keeping the old one when a new one is bad, the two source settings, that no
address reaches events or files, and the updater against a local test server.
These tests never contact db-ip.com. They use `testdata/country.mmdb`, a tiny
synthetic database (documentation networks only, no DB-IP data) dated
2026-03-01. `tests/geoip_fixture.py` writes it; `make lint` checks that the
committed file is current. To regenerate it after changing the script:

```sh
python3 tests/geoip_fixture.py write testdata/country.mmdb 2026-03-01
python3 tests/geoip_fixture.py check
```

**Before a release**, check one real download by hand with the final image on a
disposable stack, as the updater runs it (UID 10003, hardened):

```sh
docker compose --profile geoip up -d geoip
docker compose logs geoip        # "result":"installed" and a database_date
docker compose --profile geoip rm -sf geoip
```

`key_levels_test.go` covers user and admin keys: the default, admin refused
outside account `owner`, a registry that keeps the 0.12.0 record format, a
damaged `admin-keys.json` (nobody is admin, keys still work), orphan and foreign
hashes, an interrupted or concurrent creation, a full registry and revoked or
expired admin keys. `domain_test.go` covers the two domain settings through MCP:
user keys and other accounts refused before any prompt, argument, address and
PNG limits, the mandatory confirmation (including clients that cannot show it,
cross-key and cross-tool states and changes while the user decides), the front
page release through updates, password, expiry and deletion, the public answers
and favicon revalidation, restarts, damaged settings and failed writes.
`domain_caddy_test.go` (needs `FSERVER_TEST_CADDY_BIN`) runs both Caddyfiles and
checks that only the exact `/` and `/favicon.ico` targets reach the service,
without credentials or forged headers, that writes get 405, aliases and
`/_internal` 404, and that a stopped service gives 503.

## Live tests against your running stack

`tests/geoip_live.py` is part of `make integration` and is only for a disposable
stack: it changes the stack and restores it. It seeds a synthetic database from
`tests/geoip_fixture.py` into the `geoip` volume, enables the profile and
`FSERVER_COUNTRY_SOURCE=dbip`, checks the country of visits and `server_info`,
and disables it again. It makes no request to db-ip.com. It skips the countries
of visits in direct mode or with recording off, but fails instead when `CI=true`.

`tests/domain_live.py` is also part of `make integration` and only for a
disposable stack: it changes what the whole domain serves, so it refuses to run
without `FSERVER_DISPOSABLE_HOST=1` or if either domain setting is already set,
and leaves both unset, also after a failure.

```sh
FSERVER_DISPOSABLE_HOST=1 python3 tests/domain_live.py
```

With one-day keys (an admin and a user in account `owner`, a user elsewhere) it
checks refusals, confirmations over 2026-07-28, the external and release
redirects (password, expiry notice, update, deletion), the favicon with its
ETag, aliases and writes at the edge, a restart of `api` and a damaged settings
file. A real expiry is left to the Go tests. `FSERVER_TEST_RESTART` (default
`docker compose restart api`) and `FSERVER_TEST_API_EXEC` (default
`docker compose exec -T api`) override the two commands it runs.

Start the stack (`docker compose up -d --build --wait`), then:

```sh
python3 tests/container_sandbox.py
python3 tests/http_acceptance.py
python3 tests/mcp_live.py
python3 tests/access_logging.py
```

All of them publish through MCP, exactly like agents, and are meant to be safe
beside existing releases; `domain_live.py` above is the exception. Each creates a one-day
fixture key with `docker compose run --rm -T admin` (override with
`FSERVER_TEST_ADMIN`) in an account of its own, so it never sees the
installation's other releases, deletes only its own releases and revokes only
its own key. `mcp_live.py` also checks that a key of a second account cannot
list, read, change or delete them. Shared helper: `tests/mcp_fixture.py`.

- `container_sandbox.py` inspects the running containers: non-root users,
  read-only root filesystems, dropped capabilities, no-new-privileges, the API
  has no network and a read-only key registry, Caddy mounts only public bytes
  read-only, both are healthy and restart automatically. It also publishes a
  release with a comment and a screenshot and checks that the stored files are
  private to the service and served only through the comment route. It also plants crash
  leftovers, shows that a second service on the same data is refused and
  removes nothing, and restarts `api` to see them removed. With visit
  recording on it also checks that a counted visit survives that restart.
  `FSERVER_TEST_BASE` and `FSERVER_TEST_RESOLVE` apply to this part.
  `FSERVER_TEST_COMPOSE`
  overrides the compose command (for example `docker compose -p NAME`).
- `mcp_live.py` checks the two domain tools only as far as is safe on a real
  installation: discovery, annotations, schemas, level `user`, the `domain`
  block, the `admin key required` refusal and that the internal domain paths are
  not reachable. It changes no setting.
- `mcp_live.py` opens a release as a browser, as a bot and with `HEAD`, then
  checks `list_visits`: one visit, one bot, the referrer reduced to its domain,
  no raw `User-Agent` or referrer path, limit refusals with a hint and
  `release not found` for another account. With recording off it checks only
  that the answer says so, then skips the counting.
- `mcp_live.py` publishes releases with comments and checks them through Caddy:
  untouched downloads, posting, replying, retries and screenshots, the password
  and same-origin checks, concurrent writes, the agent tools, account
  separation, update, off and on, password change and deletion. With
  `FSERVER_DISPOSABLE_HOST=1` it also checks that deletion removed the stored
  comments, and that they survive an `api` restart and return after expiry
  (`test_97`, which edits its own release's manifest).
- `access_logging.py` also publishes a release with comments under a fixture key
  (`FSERVER_TEST_ADMIN`), sends comment requests and checks that names, texts,
  the release password and key headers are not in the access log. It deletes the
  release and revokes the key.
- `http_acceptance.py` checks static MIME, compression, caching (public
  releases are `public, no-cache` with an ETag) and ranges, SPA/404,
  denial behaviour, that release URLs ignore query strings, and immutable
  publish/delete.
- `mcp_live.py` exercises every tool through Caddy with both key headers,
  visitor passwords with and without a query string, that a visitor without
  the password gets the Basic sign-in challenge and a plain HTML page (not
  JSON), as does an unknown release link,
  revocation, and that no non-MCP management route is reachable. It also tests
  upload tickets: an archive and a single-file upload through Caddy with the
  returned `curl` command, ticket reuse, refusal of management keys on
  `/_upload` and of tickets on `/mcp`. Flat tar.gz archives publish through
  `publish_archive` and `begin_upload`, an unsafe tar is refused with
  `entry`, `reason` and `hint`, an xz archive is refused as
  `unsupported archive format`, a ZIP with an oversized file list as
  `upload or archive limit exceeded`, and a single uploaded `index.html` is served
  inline as HTML at the release root, which is the reported URL. With
  `FSERVER_TEST_LARGE=1` it also streams a 100 MiB archive as base64 JSON and
  checks that its download is refused (inline limit 1 MiB), and uploads a
  256 MiB single file through `begin_upload` and checks the round trip.
  It also covers the lifecycle through Caddy: the default `expires_at` and
  `notice`, `expires_in_days` (including 0 and out-of-range values),
  `set_expiry`, an update in place that keeps the token and URL and shows the
  new bytes at once, the `disk` block of `server_info`, and the new
  `list_releases` object with its totals. `test_95` checks `after_expiry`: the
  default, an explicit choice, refused values, and that `set_expiry` with
  `delete` asks while `keep` does not. Waiting for a real expiry is left to
  the Go tests, which control the clock. With `FSERVER_DISPOSABLE_HOST=1`,
  `test_96` edits the manifests of two releases of its own to a past date
  through `docker compose exec` (`FSERVER_TEST_COMPOSE`), restarts `api`, and
  checks that the one set to `delete` is gone and the kept one is listed as
  expired, answers 404 and is restored. Without the flag it is skipped. These lifecycle tests (24 and up) use
  a second fixture key, because `publish_limit` (30 publishes per key per hour)
  is lower than the suite's total; `FSERVER_TEST_DEFAULT_EXPIRY_DAYS` (default
  90) and `FSERVER_TEST_DEFAULT_AFTER_EXPIRY` (default `keep`) are the
  `default_expiry_days` and `default_after_expiry` they expect from the stack.
  The comment tests (50 to 57) have a key of their own as well, and
  `FSERVER_TEST_DEFAULT_COMMENTS` (default `true`) is the `default_comments` the
  suite expects.
- `access_logging.py` checks unsampled logs, secret redaction (including
  `X-Auth-Token` and an upload ticket in `Authorization`) and, over public
  HTTPS, that a caller cannot forge its IP via `X-Forwarded-For`. It reads `logs/access.json` with sudo (`FSERVER_TEST_LOG`).

- `mcp_live.py` also checks the panels over Caddy: `resources/list` and
  `resources/read` for the three `ui://` resources with their metadata, the
  `_meta.ui.resourceUri` on the linked tools and both Releases entry point keys on
  both legacy and current MCP revisions, `upload_from_computer` (valid and
  invalid options), and CORS on `/_upload` through the real edge: a preflight
  `OPTIONS` answered without a ticket, and a cross-origin `PUT` with a ticket
  (`Origin` set to a foreign value) that publishes and returns
  `Access-Control-Allow-Origin: *`, while `/mcp` still sends no CORS headers.
- `mcp_live.py` also speaks MCP 2026-07-28 through Caddy, as new clients do:
  no `initialize`, the version and client capabilities in `_meta`, and the
  `Mcp-Method`/`Mcp-Name` headers. `server/discover` must offer 2026-07-28
  next to 2025-06-18 and advertise `io.modelcontextprotocol/ui`; `tools/list`
  keeps its panel links, `tools/call` works without a session (including opening
  Releases with `{}`), and a request without its `_meta` version or with the
  removed handshake is refused. Missing or mismatched method and name headers
  must return HTTP 400 and -32020. Tests check cache fields, stable tool and
  resource order, exactly three panels plus the skill, and integer arguments.
  Go race tests mix discovery with all four legacy handshakes on one server.
  Through the same edge it walks a confirmation: `delete_release` and
  `remove_password` ask and a decline or cancellation changes nothing, an update in place
  waits for acceptance, a policy change makes an accepted old form ask again,
  and an accepted delete removes the release. A delayed ticket cannot update
  a changed release. After fresh confirmation, the same idempotency key works
  with the replacement ticket.

Knobs: `FSERVER_TEST_BASE` (default `http://localhost:8000`) and
`FSERVER_TEST_RESOLVE=HOST:443:PUBLIC_IP`, which makes curl use the real public
edge when local DNS resolves an internal shortcut. TLS verification stays on;
never use `-k`.

The publishing skill tests also run in Go and in `tests/mcp_live.py`
through Caddy. They cover discovery, manifest and Markdown agreement, the
legacy method refusals and fallback instructions, authenticated access, and
a publish retried with identical inputs by a client declaring neither
Skills nor Apps. That retry must
return one release and retain its expiry. Go tests check LF and CRLF line
endings, rejected malformed skill headers and the digest and byte count of
the original Markdown. The upload panel tests check the 24-hour retry advice.

To check Claude's own launcher, connect a test server to an eligible Claude web
account. Follow [Refresh tools list](INSTALL.md#panels-in-the-chat), open
Artifacts, then open and pin **Releases**. Open the pinned tile and confirm the
dashboard lists only the test account's releases. This host-side check is
separate from the live protocol and mock browser suites.

## Panel browser tests (no running stack needed)

The three MCP Apps panels and the visitor comment script are tested in a real
browser. The panels run against a mock MCP Apps
host, `tests/ui_host.mjs`. The mock host opens a panel in a sandboxed iframe
(`allow-scripts allow-forms`, so an opaque origin like Claude's), answers the
`ui/initialize` handshake, delivers `tool-input` and `tool-result` notifications,
answers `tools/call` from the test, and records every message the panel sends.
HTTP to the server's base URL (`https://files.example.com`) is mocked with
Playwright routes.

```sh
npm install --no-save --prefix /tmp/pw playwright@1.63.0
npx --prefix /tmp/pw playwright install --with-deps chromium
export NODE_PATH=/tmp/pw/node_modules
node tests/ui_release.test.mjs      # release card
node tests/ui_releases.test.mjs     # releases dashboard
node tests/ui_upload.test.mjs       # upload panel
node tests/ui_comments.test.mjs     # visitor comment script
```

Each exits non-zero on failure. Playwright is not a project dependency: install
it outside the repository as above (CI uses `$RUNNER_TEMP/pw`). Use another
`--prefix` directory if you like, as long as `NODE_PATH` points at its
`node_modules`.

- `ui_release.test.mjs`: link, access, size and dates, copy and open (including
  the withheld link when a URL is not under the base URL), the Keep 30 days,
  1 year and forever buttons (only those that extend the expiry) calling
  `set_expiry`, the expired states with their *Restore* buttons, a refused *Open*, and errors shown with their `hint`.
- `ui_releases.test.mjs`: totals, filter, sort by newest, largest and expiring,
  open, copy, keep forever, expired releases (what happens to their files,
  *Restore 30 days* and the header totals), delete only after a deliberate second press (mouse,
  touch and keyboard; double click, double tap and held keys do not delete;
  focus, which a failed delete never takes from the host; a fake clock drives the 500 ms guard and 5 s timeout), the
  notice for an incomplete list (also with nothing listed), a release with
  unknown access (never "Public", only delete), and the
  phone-width card layout (375px frame: no sideways scroll, every cell and
  button inside the frame, the table back at 760px).
- `ui_comments.test.mjs`: `ui/comments.js` on sample pages served by a local
  mock of the comment route. Pinning without the page seeing the click, threads
  and markup shown as text, retries, polling, a changed password, server
  errors, pins on changed and scrolling pages, odd pages (fragments, hostile
  styles, a strict policy, a replaced body, hash routes), keyboard use,
  screenshots and both phone widths. `FSERVER_UI_SHOTS=<folder>` also writes
  screenshots.
- All three panel tests walk every state on a phone: `openPanel(file, { phone })` opens the
  panel with touch, a coarse pointer and a mobile viewport in a frame from
  `PHONES` (320 and 375px), and `expectPhoneFit` fails on a sideways scroll, an
  element or a line of text outside the frame, a control under 44×44px (`TOUCH`)
  or a form field under 16px (`INPUT_FONT`, below which iOS zooms). The card
  covers a long unbroken name, a failed and a successful action, the withheld
  link and an error; the dashboard its list, filter, the delete confirmation, a
  row error, empty and error; the upload panel picking by tap through the file
  chooser (no drag and drop on a phone), the archive checkbox, uploading,
  failed and done. Controls are tapped, not clicked. `check_consistency.py`
  fails if a panel's test skips this.
- `ui_upload.test.mjs`: pick or drop a file, SHA-256, the `begin_upload` call
  with the tool's options, the `PUT` with progress, the shown release, the
  message to the agent, archives as sites versus *Publish as one file*, the
  *Deleted when it expires* warning, and
  refused or failed uploads, the wording and button for an update, and a refused
  *Open*. At both phone widths, a changed release shows the
  server's retry hint and *Try again* asks for a fresh ticket with the same
  file and settings.
- The card and dashboard tests check that tool data is rendered as text (a
  label containing markup stays inert) and that an unlabelled flat archive is
  titled "Website"; the upload tests check that the password and the upload
  ticket never appear in the panel. Every test checks that the panel raises no
  script errors.
- All three panel tests check sizing in a frame taller than the panel (`FRAME` in
  `ui_host.mjs`, 760×900): the last `size-changed` equals the content box and is
  below the frame height, nothing is sent before `initialized`, an identical
  size is never sent twice, and repeated `resize()` calls with nothing changed
  send nothing. The card and dashboard tests also check that the reported height
  grows with the content and shrinks again.

## Reviewed delivery

Work from a trusted maintainer checkout. Do not execute code from a contributor
with write credentials. Review outside contributions as patches in isolation,
then put accepted changes on a same-repository branch. Use the independent
reviewer on the complete diff from main, not only the last commit. Obtain actual
owner consent for the scope listed in AGENTS.md before implementation.

1. Start a topic branch from current main. Commit with the issue reference,
   run the checks above and push the branch. Run
   `python3 -B scripts/pr_flow.py open --title 'Change summary' --body-file FILE`
   using a reviewed, public-safe PR description stored outside the checkout.
2. Compare the PR head with `git rev-parse HEAD`. Get an independent Opus review
   of that SHA. Check the latest Tests and Security runs for that head. Use the
   exact workflow run IDs when waiting, not a moving PR number.
3. Preview with `python3 -B scripts/pr_flow.py land NUMBER FULL_SHA`. Add
   `--owner-approved` for an explicitly approved consequential change, including
   sensitive paths: CI, guards, scripts, dependencies, deployment, the agent
   and security instructions (`.claude/` too), every root `.go` file (tests
   too), `ui/` and `skills/`, under either name of a renamed file.
   This is a minimum path check, not a substitute for scope review. Split PRs
   above 100 files. Do not use the flag just because the command stopped.
4. After the preview passes, repeat with `--opus-passed`. **This publishes a
   review record and merges.** It posts a short owner comment, creates the
   `agent-review` commit status linking it, then requests a merge commit with
   the reviewed head as a precondition. A changed head invalidates the review.
   If main moves, update the branch, rerun checks and review the new commit.
   On an ambiguous response, inspect the PR and main before retrying.
5. Fetch origin. Run `python3 scripts/check_release.py --repo ArtemD/agent-fileserver --sha MERGE_SHA`
   after both main runs finish. Report evidence for the issue. If a check fails,
   fix it through another reviewed PR before taking new work.

The review record is a maintainer attestation, not a second GitHub identity or
proof of which model ran. The helper does not launch a reviewer. Keep review
and merge credentials outside Actions. Prefer a repository-scoped maintainer
credential with read access to rules but no administration writes. The owner
manages rules separately.

`python3 -B scripts/pr_flow.py rules` prints the additional ruleset generated
from `REQUIRED` in `scripts/check_release.py`. GitHub requires an up-to-date PR,
resolved conversations, merge commits, all ten GitHub Actions jobs and the
review status. Zero GitHub approvals avoids self-approval in this one-owner
project. Keep the existing deletion, force-push and tag rules, with no bypass.
`python3 -B scripts/pr_flow.py check` reads the effective branch rules. It
requires a visible, empty delivery bypass list. When changing
job names, coordinate the matching rules update with the owner and check the
new names against the PR. If a rule blocks delivery, stop and escalate; do not
switch it off, override a failed check or push directly.

Run `python3 -B scripts/test_pr_flow.py` offline (also in `make lint`). Fake
GitHub responses cover exact-SHA merges, dry runs, missing rules, incomplete
or failed jobs, sensitive renames, wrong actors, forks and stale revisions.

## Release preparation

For a user-visible release, fetch tags with `git fetch origin --tags`. Choose
the next patch for fixes or the next minor for changed behaviour. Preview with
`python3 scripts/prepare_release.py --version X.Y.Z` (replace X.Y.Z, no leading
`v`). The default date is today in UTC. Use `--date YYYY-MM-DD` for a fixed date.
Check the diff, then repeat with `--write` to update only `CHANGELOG.md`. Inspect
the notes and run `make verify`. The script does not judge whether the changes
merit a release, fetch tags, commit, tag or publish. Tooling, CI and docs alone
wait for the next product release.

`python3 -B scripts/test_prepare_release.py` (included in `make lint`) exercises
preview and application on temporary files, preservation of notes, repeat
refusal, version and tag checks, malformed links, dates and upgrade note
mismatches. Use the same reviewed PR process for the release change. Tag the
verified merge commit, never the pre-merge branch. See [release steps](../AGENTS.md#git-every-change-has-an-issue).

## CI

`.github/workflows/test.yml` (push to `main`, pull requests, and called by
releases) runs a **workflows** job (actionlint, with shellcheck on `run:` blocks),
a **commits** job (`check_commits.py` on the pushed range), the
unit/static checks on Go 1.26 and 1.27 (with `make rollback-test` against
binaries built from the fetched `v0.12.0`, `v0.13.0` and `v0.15.0` tags), a **ui** job that installs Playwright
1.63.0 and Chromium outside the checkout
(`npm install --no-save --prefix "$RUNNER_TEMP/pw" playwright@1.63.0`, then that
install's `playwright install --with-deps chromium`, with `NODE_PATH` pointing
there) and runs every `tests/ui_*.test.mjs`, and an **integration** job that builds
and starts the real compose stack and runs every live test above against it,
including the 100 MiB MCP upload and the 256 MiB ticket upload. Before those
tests it runs the documented upgrade command on the running stack and checks
that the Caddy container was replaced. Superseded
pull-request runs are cancelled. Other runs, here and in `security.yml`, are
grouped by workflow, ref, event and commit, so a newer commit on `main` never
replaces an older commit's pending run, and a release's call of the tests does
not share a group with a direct run.

`.github/workflows/security.yml` runs on push, pull requests and weekly:
`govulncheck` against the Go version of the Dockerfile build image, and CodeQL
for Go, Python and the workflows themselves. After a builder patch, rebuild
the service and run `go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 .`
with the Go version pinned in `Dockerfile`, not just the newest local Go.

`.github/workflows/release.yml` runs on a `vX.Y.Z` tag, or manually on `main`
with a `version` input. Both paths rerun `test.yml`, then use a read-only job
to verify the main push and latest main run of Tests and Security for that
exact commit. A later failed scheduled scan blocks an earlier green push.
Missing, incomplete, skipped or failed jobs stop publication. Merge the release
PR first. Wait for both main workflows on the merge SHA before pushing the tag or
starting a manual release. If a tag run fails temporarily, fix the cause and
rerun the failed jobs of that same Release run. A manual dispatch will refuse
an existing tag. For a code fix, publish a new patch. Never move a tag.
When changing job names or matrices, update `REQUIRED` in `scripts/check_release.py`.
A successful CodeQL job does not mean that all alerts are resolved.

Run `python3 scripts/check_release.py --self-test` offline. To check a main
commit without publishing, run
`python3 scripts/check_release.py --repo ArtemD/agent-fileserver --sha "$(git rev-parse origin/main)"`
with GitHub CLI read access to Actions. Only after verification does Release publish a
GitHub release from the version's `CHANGELOG.md` section, listing the commits and
the issues they closed (a manual run creates the tag on the tested commit). Deployment stays a manual `git checkout vX.Y.Z` on the server
(docs/INSTALL.md); CI never connects to a server.

## What still needs a real environment

- Public DNS, ACME issuance/renewal, firewalls and your HTTPS frontend's limits.
- Your actual MCP client: connection, tool calls, and how large an argument it
  will really send (often far below the server's 100 MiB limit).
- The panels in the real host. The mock host follows the MCP Apps spec but is
  not Claude: whether Claude shows the app, its first-use prompt, the clipboard
  and open-link confirmation, and the origin it sends from must be tried in
  Claude by hand (publish, `list_releases`, then ask to upload a file).
- A full host reboot (Docker must start at boot for `unless-stopped` to apply).
- Restores from your own backups.

Record exactly what was tested. Never describe server tests as proof that a
particular client can transfer a given file size.

Generated release notes link to the tagged upgrade procedure, including backups
and version-specific steps; they do not replace it with a one-command rebuild.
