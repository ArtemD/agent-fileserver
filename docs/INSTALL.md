# Installation and operations (Docker)

Docker Compose is the only supported installation. Read the README and the
[security model](ARCHITECTURE.md) first. One installation belongs to one owner.

## Requirements

- Docker Engine with the Compose v2 plugin (`docker compose version`).
- Either a domain whose A/AAAA records point at the host with TCP 80/443 (and
  UDP 443) open (**direct** mode), or an existing trusted HTTPS frontend that
  forwards plain HTTP to the host (**proxy** mode: exe.dev, Cloudflare Tunnel, nginx…).

## Configure

```sh
git clone https://github.com/ArtemD/agent-fileserver.git
cd agent-fileserver
cp .env.example .env    # then edit
```

| Variable | Meaning |
|---|---|
| `FSERVER_DOMAIN` | Public hostname (no scheme). Release URLs are `https://FSERVER_DOMAIN/…`, built at response time, so after a change every release reports the new domain |
| `FSERVER_MODE` | `proxy` (default) or `direct` |
| `FSERVER_LISTEN` | Proxy mode host address, default `127.0.0.1:8000` |
| `FSERVER_DATA_DIR` | Host directory for releases, policies and key hashes (`./data`) |
| `FSERVER_LOG_DIR` | Host directory for the access log (`./logs`) |
| `FSERVER_VERSION` | Build-time only, not needed in `.env`. Version stamped into the image, shown by `server_info` and MCP; defaults to `dev` |
| `FSERVER_NAMESPACE` | Optional label shown by `server_info` |
| `FSERVER_EDGE_SUBNET`, `FSERVER_EDGE_GATEWAY` | Only if `172.30.53.0/24` clashes on this host; the gateway (default `172.30.53.1`) must be inside the subnet. Caddy trusts that address as the proxy-mode frontend |
| `FSERVER_EDGE_SUBNET6` | Only if the IPv6 subnet `fd53:ac1e:3500::/64` clashes on this host |
| `FSERVER_MAX_UPLOAD_BYTES` | Optional. Largest `begin_upload` upload in bytes. Also Caddy's body cap on `/_upload` |
| `FSERVER_MAX_EXTRACT_BYTES` | Optional. Largest total unpacked size of an uploaded archive in bytes |
| `FSERVER_MAX_ENTRIES` | Optional. Most files and directories in an uploaded archive (ZIP is limited to 65,534 anyway) |
| `FSERVER_DEFAULT_EXPIRY_DAYS` | Optional. Days until a new release's link stops working; default `90`, `0` means new releases never expire. Range 0 to 3650. An agent can override it per release with `expires_in_days` or `set_expiry`; `server_info` shows it as `default_expiry_days` |
| `FSERVER_AFTER_EXPIRY` | Optional. What happens to a new release's files after it expires: `keep` (default) or `delete` (removed permanently). Any other value stops the service from starting. An agent can override it per release with `after_expiry`; `server_info` shows it as `default_after_expiry`. See [Expiry](#expiry) |
| `FSERVER_COMMENTS` | Optional. `true` (default) turns [visitor comments](MCP.md#comments) on for new releases that have a visitor password, unless the agent says otherwise; `false` leaves them off unless an agent asks. Existing releases keep their own choice. Any other value stops the service at start. `server_info` shows it as `default_comments` |
| `FSERVER_RECORD_VISITS` | Optional. `true` (default) records [visits](#visit-records) to releases; `false` records nothing new. Any other value stops the service at start. `server_info` shows it as `visits.recording` |
| `FSERVER_COUNTRY_SOURCE` | Optional. Where the [country](#country) of a new visit comes from: `header` (default, Cloudflare's) or `dbip` (the local database). Any other value stops the service at start |
| `COMPOSE_PROFILES` | Set to `geoip` to run the [country database](#country) updater |
| `COMPOSE_FILE` | Set to `compose.yaml:compose.direct.yaml` to make direct mode the default |

See [default limits and expiry](MCP.md#limits-and-real-client-testing). Lowering
any of the three upload limits below its inline cap also lowers the corresponding
inline limit. Raising the upload limits cannot raise the inline caps.
Raise them only if your disk can take it: above the 2 GiB free-space reserve, an
archive upload needs about its size plus four times `FSERVER_MAX_EXTRACT_BYTES`,
and a single-file upload needs about five times its size; otherwise the upload
fails with 507. After changing them, run `docker compose up -d --wait` again.

Large uploads go through your HTTPS frontend, so check your proxy's request size
and timeout limits: an upload can take up to an hour to send. exe.dev's proxy
streams request bodies and did not reject a 200 MB upload in testing. Other
frontends (nginx, Cloudflare Tunnel or proxy plans, load balancers) may cap the
body size or time, and then the upload fails before it reaches Caddy.

`.env` holds configuration only and is git-ignored. **Agent keys never go in
`.env`**: the server stores only SHA-256 hashes in the data directory.

## Start

**Proxy mode** (default):

```sh
FSERVER_VERSION=$(git describe --tags --always --dirty) docker compose up -d --build --wait --force-recreate
```

Caddy listens on `FSERVER_LISTEN` with plain HTTP. Every connection to that port
arrives from Docker's bridge gateway and is trusted for `X-Forwarded-For`, so
**only the trusted frontend may reach it** — keep it on `127.0.0.1` when the
frontend runs on the same host, or firewall it to the frontend's address.

**Direct mode** (Caddy obtains and renews certificates itself):

```sh
FSERVER_VERSION=$(git describe --tags --always --dirty) docker compose -f compose.yaml -f compose.direct.yaml up -d --build --wait --force-recreate
```

In direct mode every `docker compose up` needs both `-f` files, including the
commands on this page that show none. Without them Compose switches the stack
to proxy mode. Setting `COMPOSE_FILE` in `.env` adds them for you.

`--force-recreate` replaces the containers even if only a mounted Caddyfile
changed, which Caddy does not reload by itself. Recreating drops upload tickets
and confirmations that are still pending. Requests to the service get about 15
seconds to finish and visitors' downloads about 10; longer ones are cut off.

## exe.dev

On a fresh VM from the default `exeuntu` image (Docker preinstalled):

```sh
ssh exe.dev new --name files
ssh files.exe.xyz 'git clone https://github.com/ArtemD/agent-fileserver.git && agent-fileserver/scripts/exe-dev-up.sh'
ssh exe.dev share port files 8000
ssh exe.dev share set-public files
```

`scripts/exe-dev-up.sh` enables `docker.service` at boot (exeuntu otherwise only
socket-activates Docker, so containers would not come back after a reboot),
writes `.env` for `https://VMNAME.exe.xyz` from exe.dev's reflection metadata,
and starts the stack. It is safe to re-run after checking out a newer release
tag ([Upgrades](#upgrades)); it prints the first-key command only while no key
exists. The exe.dev proxy
terminates TLS and connects from the VM's loopback, which is proxy mode's default.
Inside the VM the hostname may resolve to an internal address; test the public
edge with `curl --resolve files.exe.xyz:443:PUBLIC_IP`. The README's **Deploy on
exe.dev** button does the same through exe.dev's agent, guided by AGENTS.md.

## Publishing skill

The image includes the optional `publish-release` skill. Connect a client
as usual and use its skill controls if it supports MCP Skills. The same
connector credentials and publishing tools work on clients without Skills.
See the [publishing skill](MCP.md#publishing-skill).

## Agent keys

```sh
umask 077; mkdir -p ~/.config/agent-fileserver
docker compose run --rm -T admin token create --label claude --account owner --days 0 > ~/.config/agent-fileserver/claude.key
docker compose run --rm -T admin token create --label maria --account maria --days 0 > ~/.config/agent-fileserver/maria.key
docker compose run --rm -T admin token list
docker compose run --rm -T admin token revoke claude
```

`--account` is required. A key manages only its account's releases; keys and
releases from before accounts existed (before 0.5.0) are in account `owner`.
Upgrading from an older version: see
[Upgrading to the release with accounts](#upgrades). A key cannot be moved to
another account: create a new key in the target account. Releases stay in the
account that published them, also after all its keys are revoked.

Revocation is effective on the next request; no restart. A publish in progress is
checked again just before it goes live and is refused if the key is no longer
valid. A release that is already live stays; delete it with another key of the
same account. The running API mounts
the key registry read-only, so a compromised service cannot mint keys.

### Admin keys

A key is a user key unless created with `--level admin`. An admin key can also
change the [front page and favicon](#front-page-and-favicon) of the whole
domain. It must be in account `owner`; no existing key can be promoted, so
create a new one, into its own private file:

```sh
umask 077; mkdir -p ~/.config/agent-fileserver
docker compose run --rm -T admin token create --label claude-admin --account owner --level admin --days 0 > ~/.config/agent-fileserver/admin.key
```

`token list` shows each key's `level`; revoke an admin key like any other. Keep
admin keys few, and give everyday agents user keys. Their hashes are listed in
`data/credentials/admin-keys.json`
([if it is damaged](#damaged-records)).

## Layout

| Item | Purpose |
|---|---|
| `api` container (`agent-fileserver:local`, UID 10001) | MCP service; **no network**, private Unix socket only. The MCP Apps panels (`ui/`) are embedded in its binary, so there is nothing extra to deploy or mount |
| `caddy` container (`caddy:2.11.9-alpine`, UID 10002) | Public edge; serves `data/public` read-only, sends the service only `/mcp`, the ticket-only `PUT /_upload`, [visitor comments](ARCHITECTURE.md#visitor-comments) and `GET`/`HEAD` of `/` and `/favicon.ico` |
| `admin` (profile, on demand) | Key administration; no network |
| `geoip` (profile `geoip`, optional; `agent-fileserver:local`, UID 10003) | Downloads the [country database](#country); its own network, no ports, mounts only the `geoip` volume |
| `init` (one-shot) | Creates host directories with the right owners, then exits |
| `data/public/` | Immutable public release bytes, and the commented copies of releases with comments on |
| `data/{policies,manifests,credentials,staging,incoming,trash,api-state}/` | Private state (`0700`, UID 10001) |
| `data/comments/` | Private visitor comments, names and screenshots (`0700`, UID 10001) |
| `data/domain/` | [Front page and favicon](#front-page-and-favicon), created at the first change (`0700`, UID 10001) |
| `data/visits/` | Private [visit records](#visit-records), one file per release (`0700`, UID 10001) |
| `logs/access.json` | Private rotated JSON access log (`0600`, UID 10002; read with `sudo`) |
| Volumes `socket`, `caddy-state`, `geoip` | API socket; Caddy certificates/state; country database (read-only in `api`, empty unless enabled) |

All long-running containers have a read-only root filesystem, drop all Linux
capabilities (Caddy keeps only the one its official binary needs to start), set
no-new-privileges and restart `unless-stopped`. All have health checks, but
`geoip` being healthy says only that its container runs, not that a download
worked: see its log and `server_info`. Docker logs rotate at 10 MB × 5 per
container.

## Panels in the chat

Claude (web and desktop; mobile shows them too) displays an interactive panel
for some tools: a release card, a releases dashboard and an upload panel
(`upload_from_computer`). There is nothing to enable: the panels ship inside the
`api` image (the Dockerfile copies `ui/` for the Go embed) and are served as MCP
resources, so a rebuild is the upgrade ([Upgrades](#upgrades)).
Each user is asked once in Claude to allow the app.

On an eligible Claude web account, the connected Fileserver's **Releases**
tile appears in [Artifacts](https://claude.ai/artifacts) and can be pinned to
the sidebar. This needs the unified Claude experience (chat and Cowork together)
and Claude's rollout of [app entry points](https://claude.com/docs/connectors/building/mcp-apps/entry-points).
After upgrading, open [your connectors](https://claude.ai/customize/connectors/yours),
select Fileserver, then choose **⋯ → Refresh tools list** and reload Artifacts.
If your account doesn't have the tile, ask Claude to list your releases in chat.
Other hosts may show Releases in their app list. This optional shortcut needs
no server setting.

Operator notes:

- The panels use the base URL from `FSERVER_DOMAIN` (`https://FSERVER_DOMAIN`).
  Buttons only open and copy links under it, and the upload panel may send
  data only to that origin. After you change the domain, restart so the panels
  pick it up.
- The upload panel sends the file straight to `PUT /_upload` from the chat
  host's origin (Claude: `*.claudemcpcontent.com`, other hosts maybe `null`), so
  `/_upload` answers CORS for any origin. The ticket, minted by an
  authenticated MCP call, is the only credential; `/mcp` stays strict. Details:
  [security model](ARCHITECTURE.md#cors-on-_upload).
- If an upload from the panel fails while `curl` with a ticket works, check that
  your HTTPS frontend forwards `OPTIONS /_upload` to Caddy and does not add its
  own CORS policy or body-size limit (see the note on upload limits above).
- No panel is shown by clients without MCP Apps; they use the text results and
  `begin_upload`, exactly as before.

## Expiry

A new release expires after `FSERVER_DEFAULT_EXPIRY_DAYS` days (90 unless you
change it). Visitors get 404 (a plain "Link not found" page) from that moment.
**The files stay on the server** unless the release is set to be deleted
(`after_expiry`). `set_expiry` makes a kept release work again.

`FSERVER_AFTER_EXPIRY` sets that choice for new releases: `keep` (default) or
`delete`. Each release stores its own, so changing either setting affects only
releases published afterwards. Run `docker compose up -d --wait` to apply a
change (direct mode: with both `-f` files).

**Disk space.** Kept releases use disk space until someone deletes them.
`list_releases` shows their number and size as `expired_count` and
`expired_bytes`, for one account. Ask an agent of that account to delete the ones
you no longer need with `delete_release`. To list expired releases of all
accounts on the server, see the command in
[Upgrades](#upgrades), in the note on keeping expired releases.

A sweeper in the `api` service deletes the expired releases that are set to
`delete`, at start and every 10 minutes. Deletion is permanent, so keep backups
if you may need such a release. Each deletion is one JSON line in the service
log:

```sh
docker compose logs api | grep '"operation":"expire"'
```

The line has `operation` `expire`, `status` 200 (or 500 when a deletion failed
and will be retried), the `release` token and a `request_id`. A 500 line with
`"error":"unreadable manifest"` names a release the sweeper skips; see
[Damaged records](#damaged-records).

## Front page and favicon

`https://FSERVER_DOMAIN/` and `/favicon.ico` answer 404 until an
[admin key](#admin-keys) sets them, from an MCP client that can show the
confirmation (tools [`set_front_page` and `set_favicon`](MCP.md#domain-settings)).
There is no `.env` setting or command for them. Check from outside:

```sh
curl -sI https://files.example.com/             # 302 with Location, or 404
curl -sI https://files.example.com/favicon.ico  # 200 image/png, or 404
```

Both are kept in `data/domain/settings.json`. Your HTTPS frontend must forward
`/` and `/favicon.ico` to Caddy. After a domain change, a front page release
follows the new domain; an external address that now names this server's host
is no longer followed (`server_info` says `unavailable`). The private access log
records the redirect target in `resp_headers.Location`.

## Visit records

The service records when releases are opened, for the `list_visits` MCP tool
([what counts and what is stored](MCP.md#visits)). It stores the time, browser
and system family, referring domain and country, without IP addresses or visitor
IDs. Visit times of a link sent to one person can still say something about that
person, so treat `data/visits/` and its backups as private. If your visitors need
to be told about this, that is yours to do.

**Turn it off:** set `FSERVER_RECORD_VISITS=false` in `.env` and run your
`docker compose ... up -d --wait` command again (direct mode: with both `-f`
files). Nothing new is recorded. Stored visits stay readable until they are 90
days old or their release is deleted (an expired release that is kept also keeps
them). `true` turns recording on again, and
`list_visits` reports the latest pause as `gap`.

**Not the access log.** `logs/access.json` is Caddy's own log, with IP addresses
and request headers, rotated and kept for up to 14 days. This setting and the
steps below do not change it.

**Erase stored visits.** Stop the service first, or it writes its copy back:

```sh
DATA=./data   # your FSERVER_DATA_DIR
docker compose stop api
sudo rm -rf "$DATA/visits"   # every release; totals and recorded_since start again
docker compose start api
```

For one release, remove only `"$DATA/visits/TOKEN.json"`. Its totals start again
from zero, but `recorded_since` still shows the earlier date. Backups made earlier
still hold the old records.

### Country

`FSERVER_COUNTRY_SOURCE` chooses where the country of a new visit comes from.
Visits already stored keep theirs.

**Cloudflare's header** (`header`, default). Country is recorded only when the
request carries `CF-IPCountry`, which Cloudflare adds when the server is behind
it: in the Cloudflare dashboard open the domain, then **Network**, and turn on
**IP Geolocation**. Without it the country is unknown. If visitors can also reach
the server without passing through Cloudflare, they can send any country they
like, so restrict the origin to Cloudflare (for example with a tunnel or a
firewall) before you rely on it.

**Local DB-IP Lite database** (`dbip`, opt-in). The `geoip` container downloads
the free database from `download.db-ip.com`, and the service looks up the
visitor's address itself. The address is used in memory only: it is not added to
visit records or sent to DB-IP. DB-IP sees the server's outbound address when it
downloads. `CF-IPCountry` is then ignored, and an address that cannot be looked
up gives an unknown country.
[IP Geolocation by DB-IP](https://db-ip.com), licensed under
[CC BY 4.0](https://creativecommons.org/licenses/by/4.0/). Keep this credit when
you show or share countries.

To enable it:

1. Add both lines to `.env`:

   ```sh
   COMPOSE_PROFILES=geoip
   FSERVER_COUNTRY_SOURCE=dbip
   ```

2. Run your usual `up` command:

   ```sh
   FSERVER_VERSION=$(git describe --tags --always --dirty) docker compose up -d --build --wait --force-recreate
   ```

   In direct mode give both files:

   ```sh
   FSERVER_VERSION=$(git describe --tags --always --dirty) docker compose -f compose.yaml -f compose.direct.yaml up -d --build --wait --force-recreate
   ```

   On exe.dev run `scripts/exe-dev-up.sh`.

The server needs DNS and outbound HTTPS to `download.db-ip.com`. The updater
does not use proxy variables and follows no redirects.

**Check it.** Within a few minutes `server_info` shows `visits.country` with
`"source": "dbip"` and a `database_date`. Then open a release in a browser and
ask an agent to `list_visits`. If `database_date` stays `null`, read
`docker compose logs geoip`.

**It stays current by itself.** The updater checks once a day and downloads one
file a month, about 4 MB (8 MB on disk). If a download fails it keeps the old
file and tries again later. With no file yet, it retries after 15 minutes, then
less often, up to every 6 hours. Each check writes one line to
`docker compose logs geoip`, with `result` `current`, `installed` or `failed` and
the `database_date`. A database older than 90 days still answers lookups, but
`server_info` shows `"database_old": true`.

On a first install, a `could not open the country database` line in
`docker compose logs api` is harmless until the updater has downloaded the file.

**Set both lines or neither:**

| Set | What happens |
|---|---|
| Only `FSERVER_COUNTRY_SOURCE=dbip` | Nothing downloads. Countries are unknown, or come from a database left in the volume, which grows old. `server_info` shows `database_date` `null` or `database_old` `true`. Cloudflare's header stays ignored |
| Only `COMPOSE_PROFILES=geoip` | The file is downloaded and not used. Countries still come from Cloudflare's header |

**Which address is looked up** depends on your deployment:

| Deployment | Looked up | What to do |
|---|---|---|
| Direct mode | The connecting address | Nothing |
| Proxy mode, frontend on the same host that sets or appends `X-Forwarded-For` (such as exe.dev) | The visitor | Nothing |
| Frontend that passes a visitor's own `X-Forwarded-For` through | Whatever the visitor sent: forgeable | Make the frontend set or append the header |
| Cloudflare in front of another proxy | Often the Cloudflare edge, not the visitor | Keep `header` |
| Frontend on another machine | Possibly the frontend itself | Check first: open a release from a known country and compare |

A visitor on a VPN shows the country of its exit. Tor is not reported. IPv6
addresses are less accurate than IPv4.

**Disable it.** Do this while the `geoip` service is still in your Compose files,
so before checking out an older version:

1. Remove the container:

   ```sh
   docker compose --profile geoip rm -sf geoip
   ```

2. Remove both lines from `.env`.
3. Run your usual `up` command again, so the service returns to the header.

In direct mode add both `-f` files to these commands.

The database may stay in the volume: nothing reads it in header mode. To delete
it, use a one-off container that mounts only that volume. `docker volume rm`
fails while the `api` and `init` containers refer to it.

```sh
docker run --rm --network none --user 10003:10003 -v agent-fileserver_geoip:/geoip \
  alpine:3.25.1 sh -c 'rm -f /geoip/country.mmdb /geoip/.country-*.tmp'
```

The volume is named `agent-fileserver_geoip` unless you changed the Compose
project name. **Never run `docker compose down -v`:** it also deletes Caddy's
certificates.

## Logs and status

```sh
docker compose ps                         # health of the containers
docker compose logs -f api                # MCP operations audit and deletions at expiry (never secrets)
docker compose logs geoip                 # country database checks, if enabled
docker compose logs -f caddy              # Caddy's own errors, keys redacted
sudo tail -F logs/access.json             # every request, keys redacted
```

## Restarts after a crash

At start the service removes what an interrupted publish, update, upload or
delete left in `data/staging/` and `data/incoming/` (see
[crash recovery](ARCHITECTURE.md#crash-recovery)). Other files there are kept.
If something cannot be removed, the service still starts and
`docker compose logs api` shows a line with `"operation":"recover"`; check the
ownership of those two directories (UID 10001).

Run one service per data directory. A second one exits with `another
agent-fileserver service is using this data directory`: stop the other stack
first.

## Upgrades

Do every upgrade, by hand or by an agent, in this order:

1. **Find the installed version:** `git describe --tags` in the checkout, or
   `version` in `server_info`.
2. **Read what changed, from the target release.** The files in your checkout are
   as old as the installed version and lack the newer notes. Get the tags, pick
   the target (the first command lists the newest) and read its files. This does
   not change the checkout:

   ```sh
   git fetch --tags && git tag --list 'v*' --sort=-v:refname | head -5
   git --no-pager show vX.Y.Z:docs/INSTALL.md   # this procedure, the notes, the backup steps
   git --no-pager show vX.Y.Z:CHANGELOG.md
   ```

   Follow that version of this page from here on. Read every changelog section
   after the installed version up to the target, and every **Upgrading to …**
   note for those versions. Notes are newest first and name their version. Do
   the steps of each note you pass, oldest first, also when you skip
   versions. Read them all before you start: some steps come before the
   upgrade. Coming from a version before 0.10.1, do steps 0 and 1 of its note
   before anything stops or recreates the containers, including a step of an
   older note.
3. **Back up** the data directory ([Backups and restore](#backups-and-restore)).
   **If the installed version is older than 0.15.0, do not run the last command
   there, `docker compose start api`:** older versions delete expired releases
   when they start. Leave the service stopped until step 4. When you pass several
   notes, one such backup serves them all; do not write over it.
4. **Upgrade** to a tested release tag (not `main`). If the checkout refuses, for
   example because of local changes, stop there: the next command would only
   rebuild the old version.

   ```sh
   git checkout vX.Y.Z
   FSERVER_VERSION=$(git describe --tags --always --dirty) docker compose up -d --build --wait --force-recreate
   ```

   In direct mode the last command is instead:

   ```sh
   FSERVER_VERSION=$(git describe --tags --always --dirty) docker compose -f compose.yaml -f compose.direct.yaml up -d --build --wait --force-recreate
   ```

   On exe.dev run `scripts/exe-dev-up.sh` instead of the last command.
   Recreating the containers drops pending upload tickets and confirmations:
   clients ask for new ones.
5. **Do the notes' steps** that come after the upgrade.
6. **Verify:** `docker compose ps` shows `api` and `caddy` healthy (and `geoip`,
   if you enabled it), `server_info`
   reports the new `version`, `token list` still lists your keys, and
   `python3 tests/mcp_live.py` passes. It works in an account of its own with a
   one-day key it revokes, so it never sees or touches your releases.
7. **Roll back** if something is wrong: `git checkout` the previous tag and run
   the same `docker compose ... up` command, with `--force-recreate` and, in
   direct mode, both `-f` files. Use that command on exe.dev too: the script in
   an older tag may lack these safeguards. **Read the 0.15.0 note first if you go
   back past it: older versions delete expired releases.** Read the 0.10.1 note
   first if you go back past it, and the 0.13.0 note if you enabled the country
   database. If a note says the new version changed data, restore
   the step 3 backup as that note describes.

`FSERVER_VERSION` is a build-time variable that stamps the version shown by
`server_info` and MCP; without it the build reports `dev`.

For both tag and manual releases, the release workflow reruns the full test
suite and checks that Tests and Security passed on the same commit on `main`.
A manual release creates the tag on that commit. Each release lists its
commits and the issues they closed.

Data, keys and passwords live in the data directory and survive rebuilds.

**Changing the domain:** set the new `FSERVER_DOMAIN` in `.env` and run
`docker compose up -d --wait`. Every release, old and new, reports links on the
new domain from the first response; no migration runs and no manifest is
rewritten. Links already handed out on the old domain keep working only while
that hostname still reaches this server, so keep it pointed here (or redirect
it) until those links have aged out.

**Upgrading to the release with visitor comments (0.17.0):** people who know a
release password can comment on its HTML pages. No data is migrated, and keys and
links do not change.

What changes:

- Existing releases stay **without** comments until an agent calls
  `set_comments`, or updates one with `comments: true`.
- New password-protected releases get comments unless `FSERVER_COMMENTS=false`.
- A release with comments on takes more disk space: a second copy of its pages,
  plus visitors' comments and screenshots.
- `_fserver-comments` is now a reserved name. New publishes with a top-level file
  or folder of that name, in any letter case, are refused. An existing release
  that has one cannot turn comments on, and that path is no longer served as a
  file.
- Agents get six new [comment tools](MCP.md#comments).
- `remove_password` is refused while a release has comments on. Clients call
  `set_comments` with `enabled: false` first; the stored comments are kept.

1. **If you do not want comments on new releases,** add this line to `.env`
   **before** upgrading:

   ```ini
   FSERVER_COMMENTS=false
   ```

2. Find releases that use the reserved name. This prints only release tokens,
   which are part of their links: keep them private.

   ```sh
   DATA=./data   # your FSERVER_DATA_DIR
   sudo find "$DATA/public" -iname _fserver-comments -printf '%P\n' |
     awk -F/ 'NF == 2 || (NF == 5 && $2 == ".revisions") {print $1}' | sort -u
   ```

   No output means none. If a listed file must keep working, rename it in the
   source and publish the update before upgrading.
3. Upgrade with the steps above (`--force-recreate` matters: Caddy needs the new
   route).
4. Check: `server_info` shows the new version, `default_comments` as you chose it
   and a `comments` object; `release_info` of an older release shows
   `comments_status` with `enabled: false`; `python3 tests/mcp_live.py` passes.
5. Include `data/comments` in your [backups](#backups-and-restore) and treat it as
   private.

**Rolling back.** Check out the previous release tag and recreate the containers.
The older version ignores comments and serves the original pages; `data/comments`
stays untouched. An update or `set_expiry` made by the older version drops the
release's choice (stored comments remain; `set_comments` turns them on again
after upgrading). If the older version removed the password of a commented
release and did not change it otherwise, that release answers 404 after you
upgrade again, until an agent sets a password (`set_password`) or turns its
comments off (`set_comments`).

**Upgrading to the release with expired releases kept (0.15.0):** expiry now
ends a link without deleting the files. No data is migrated, and keys and links
do not change.

What changes:

- Existing releases keep their expiry dates and are **kept** after them. Releases
  that the old version has already deleted stay deleted.
- A new release is also kept by default, and expires after 90 days instead of 60.
  If your `.env` sets `FSERVER_DEFAULT_EXPIRY_DAYS`, that value still applies.
- Kept releases use disk space until someone deletes them.
- Agents can choose per release with `after_expiry`. `set_expiry` choosing
  `delete` asks the user to confirm.

1. **If you want the old behaviour for new releases,** add these lines to `.env`
   (either or both):

   ```sh
   FSERVER_AFTER_EXPIRY=delete       # remove the files at expiry
   FSERVER_DEFAULT_EXPIRY_DAYS=60    # expire after 60 days
   ```

   They do not change existing releases.
2. **Back up, and leave the old service stopped.** The old version permanently
   deletes expired releases when it starts. Follow
   [Backups and restore](#backups-and-restore), but **do not run its last
   command**, `docker compose start api`.
3. Upgrade as usual. The `up` command starts the new version directly. Releases
   are unavailable from the stop until it finishes. If it fails, fix the cause
   and run it again rather than starting the old version.
4. Check: `server_info` shows the new `version`, `default_after_expiry` (`keep`,
   or `delete` if you set it) and `default_expiry_days`; `release_info` of an
   existing release shows `"after_expiry": "keep"`. `python3 tests/mcp_live.py`
   expects the defaults: if you changed them, run it with
   `FSERVER_TEST_DEFAULT_AFTER_EXPIRY=delete` and/or
   `FSERVER_TEST_DEFAULT_EXPIRY_DAYS=60`.

**Releases that must still be removed.** For an existing release, `set_expiry`
with `after_expiry: "delete"` also sets a **new date counted from now**. On an
expired release that reopens the link until that date. To remove an expired
release, use `delete_release` instead.

`list_releases` shows at most the newest 1,000 releases of one account. To list
every release on the server that has an expiry date, earliest first, run this
there. It only reads the manifests:

```sh
DATA=./data   # your FSERVER_DATA_DIR
sudo python3 -I - "$DATA/manifests" <<'EOF'
import json, pathlib, sys, time

now = time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime())
rows = []
for path in sorted(pathlib.Path(sys.argv[1]).iterdir()):
    if path.suffix != ".json":
        continue
    try:
        m = json.loads(path.read_text())
        at = m.get("expires_at")
        if at:
            state = "expired" if at[:19] <= now else "live"
            after = "delete" if m.get("after_expiry") == "delete" else "keep"
            rows.append((at, state, after, path.stem, m.get("owner") or "owner", json.dumps(m.get("label", ""))))
    except (OSError, ValueError, TypeError, AttributeError) as error:
        print(path.stem, "unreadable:", type(error).__name__)
for row in sorted(rows):
    print(*row)
EOF
```

Each line is the expiry time (UTC), `expired` or `live`, `keep` or `delete`, the
token, the account and the label. The token is part of the link, so keep the output private. An
agent of that account can pass the token to `delete_release`.

**Rolling back.** Every older version with expiry **permanently deletes all
expired releases when it starts**, and later ones as they expire, whatever their
`after_expiry`. It cannot keep the files and answer 404.

1. Pause publishing and expiry changes by every account. Then run the command
   above. The old version will delete **every** release it lists:
   the expired ones at once, the live ones on their date. For each one you want to
   keep on the server, call `set_expiry` in the new version with a later date, or
   `0` for none. On an expired release this makes the link work again (a password
   still applies), with `0` for good. The others survive only in the backup.
2. Stop the service and run the command again: it must list only releases you
   accept to lose on the server. Look into every `unreadable` line first
   ([Damaged records](#damaged-records)).
3. Take a backup as in step 2 above, under a new file name, and leave the service
   stopped. Check that `sudo tar -tzf` lists the archive without an error, and
   keep it offline.
4. Check out the previous tag and run the `up` command. Do not restore expired
   releases into the old version: it deletes them. An older version also forgets
   `after_expiry` on a release it updates.

**Upgrading to the release with a front page and admin keys (0.14.0):** nothing
changes until you act. Existing keys become user keys, and `/` and
`/favicon.ico` stay 404. The key registry keeps its format. New clients see two
more tools, `set_front_page` and `set_favicon`.

1. Back up and upgrade as usual. The routes are new, so Caddy must be recreated
   (`--force-recreate`, as in step 4).
2. Check: `server_info` shows the new `version`, `"level": "user"` and both
   settings off under `domain`, `token list` shows your keys with level `user`,
   and `curl -sI https://files.example.com/` answers 404.
3. Optional: create an [admin key](#admin-keys), connect it in a client that can
   show confirmations (refresh a cached tool list), set the
   [front page or favicon](#front-page-and-favicon) and check with the two
   `curl` commands there.
4. To roll back: check out the previous tag and run the `up` command with
   `--force-recreate`. No key changes are needed and nothing is deleted.

| When | Keys | Front page and favicon |
|---|---|---|
| Upgrade | All existing keys are user keys | Off |
| Rollback | Every key works, admin keys as ordinary keys of account `owner`; `token list` shows no level | Both off (404). `data/domain/` and `admin-keys.json` are ignored and kept |
| Upgrade again | Admin keys are admin again; keys created while rolled back are user keys | Both return. The front page release is checked anew: if it was deleted or has expired, `/` stays 404 |
| Key revoked while rolled back | Stays revoked, admin or not | No change |
| Restore of a backup | Keys and admin levels of the backup: revoke again what was revoked since ([Backups and restore](#backups-and-restore)) | Those of the backup; off for a backup from before 0.14.0 |

**Upgrading to the release with local country lookup (0.13.0):** nothing changes
unless you enable it. Countries still come from Cloudflare's header. A new, empty
volume `geoip` is created. Releases, keys, links and stored visits do not change.

1. Back up and upgrade as usual.
2. Optional: to look up countries in a local DB-IP Lite database, add the two
   `.env` lines and run your `up` command again, as in [Country](#country). First
   check in its table which address your deployment looks up.
3. Check: `server_info` shows `"country": {"source": "header", …}` inside
   `visits`, or `dbip` with a `database_date` within a few minutes if you enabled
   it.
4. To roll back: if you enabled it, [disable it](#country) first, while the
   `geoip` service is still defined. Then check out the previous tag and run the
   `up` command. 0.12.0 reads the stored visits but shows no DB-IP credit, so
   credit DB-IP when you share those countries, or
   [erase the stored visits](#visit-records).

**Upgrading to the release with visit records (0.12.0):** the service starts
recording [visits](#visit-records) to all releases, existing ones included, as
soon as the new version runs. Releases, keys and links do not change. New data
goes to `data/visits/`.

1. **To keep recording off**, add this line to `.env` before you upgrade (the old
   version ignores it):

   ```sh
   FSERVER_RECORD_VISITS=false
   ```

2. Back up and upgrade as usual.
3. Check: `server_info` shows `"visits": {"recording": true, …}`, or `false` if
   you turned it off. With recording on, open a release in a browser and ask an
   agent to `list_visits` for it: it counts one visit. `recorded_since` starts at
   the upgrade, so earlier opens are not in the numbers.
4. Optional, behind Cloudflare: turn on the country header
   ([Visit records](#visit-records)).

Clients that cache the tool list must refresh it to see `list_visits`. To roll
back, check out the previous tag and rebuild as usual. An older version ignores
`data/visits/` and never removes old entries from it, so delete it with the
service stopped (`sudo rm -rf "$DATA/visits"`), also if you plan to upgrade again
later: the time on the older version is not reported as a pause.

**Upgrading to the release with stricter publishing (0.11.0):** data and keys
keep their format. Back up and upgrade as usual, and tell the owners of
publishing clients what changes.

- **Empty arguments.** An empty `password`, `token` or `filename` is refused; it
  used to count as omitted. Make scripts and prompts leave the argument out.
  Before that, look in `list_releases` for releases that an unset variable
  published without a password or twice. To check: `publish_files` with
  `"password": ""` answers `password is empty; omit it instead`.

- **Names ending in `.env`.** Files and directories such as `production.env`, in
  any letter case, can no longer be published, and existing ones answer 404.
  They stay on disk and in `download_release`. Before upgrading, list them; this
  prints only paths:

  ```sh
  DATA=./data   # your FSERVER_DATA_DIR
  sudo find "$DATA/public" -iname '*.env'
  ```

  The directory after `public/` is the release token, part of the link, so keep
  the output private. Treat a real secret in such a file as exposed and replace
  the secret. Then update the release with clean content or delete it. After the
  upgrade, check that one of the listed URLs answers 404.

- **One service per data directory.** The service locks its data directory and
  removes crash leftovers from `data/staging/` and `data/incoming/` at start.
  Older versions do not take the lock, so stop any other stack or `serve` process
  on the same data first; the upgrade command stops the old containers itself. To
  check: `docker compose ps` shows both services healthy, and `docker compose logs
  api` has no line with `"operation":"recover"`. The lock leaves nothing on disk,
  and removed leftovers were never part of a release.

- **Updates of expired releases.** They answer `release not found` unless the
  update gives `expires_in_days` (`0` = never). Clients that update releases past
  their expiry must pass it.

- **Incomplete lists.** `list_releases` may say `"incomplete": true`, or show
  `"access": "unknown"` without `protected`. Clients must not publish a release
  again only because such a list lacks it, or treat a missing `protected` as
  public. See [Damaged records](#damaged-records).

To roll back, check out the previous tag and rebuild as usual. An older version
serves stored `.env` names again: first repeat the `find` command and delete,
replace or password-protect those releases.

**Upgrading to the release with redacted container logs (0.10.1):** before
this release, Caddy's container log (`docker compose logs caddy`) could record
a key sent in the `X-Auth-Token` header. The access log in `logs/` and keys sent
as `Authorization: Bearer` were redacted. Do these steps in order:

0. Pause publishing clients and close `/mcp` to them until step 3 is done, for
   example at your HTTPS frontend. Closing the port also takes published releases
   offline; if you cannot close only `/mcp`, pausing the clients is the minimum.
1. Before any `docker compose down` or recreation, including steps of older
   notes, count the affected log lines. This prints only a number:

   ```sh
   docker compose logs caddy 2>&1 | grep -c '"X-Auth-Token"'
   ```

2. Zero is not proof: Docker logs rotate, and recreating a container discards
   its log. If any client used `X-Auth-Token`, plan to replace its key whatever
   the count. If unsure which header a client used, replace its key. If you
   copy or ship container logs elsewhere, treat those copies as holding keys.
3. Back up, then upgrade (steps 3 and 4 above). Then, for each key to replace:
   1. Create a new key with a new label in the same account (`token list` shows
      labels and accounts):

      ```sh
      umask 077; mkdir -p ~/.config/agent-fileserver
      docker compose run --rm -T admin token create --label claude-2 --account owner --days 0 > ~/.config/agent-fileserver/claude-2.key
      ```

   2. Switch the client to the new key.
   3. Revoke the old one: `docker compose run --rm -T admin token revoke claude`.
   4. Check that the old key is refused. Set `OLD` to the file with the
      old key; no output means the file is missing. It must print `401`. The URL
      is your `FSERVER_LISTEN`, or `https://FSERVER_DOMAIN/mcp` in direct mode. The key is passed on standard
      input, so it does not show in the process list:

      ```sh
      OLD=~/.config/agent-fileserver/claude.key
      test -s "$OLD" && printf 'X-Auth-Token: %s\n' "$(cat "$OLD")" |
        curl -sS -o /dev/null -w '%{http_code}\n' -H @- http://127.0.0.1:8000/mcp
      ```

   Then reopen `/mcp`.
4. To roll back, keep the new logging settings, or stop using `X-Auth-Token`
   before you start the old version. To keep them, check out the previous tag,
   then take only the two Caddyfiles from this release:

   ```sh
   git checkout v0.10.0
   git checkout v0.10.1 -- deploy/caddy/Caddyfile.proxy deploy/caddy/Caddyfile.direct
   ```

   Run the `docker compose ... up` command of the upgrade steps, on exe.dev too
   (not the older script). Before a later `git checkout`, undo the two
   copied files with
   `git restore --source=HEAD --staged --worktree deploy/caddy`. Do not restore
   an older key registry over newer revocations
   ([Backups and restore](#backups-and-restore)).

**Upgrading to the release with confirmations (0.7.0):** nothing changes on the
server; rebuild and restart as usual, no data or key changes. For clients:

1. Clients that declare form elicitation on MCP 2026-07-28 requests (Claude)
   now ask the user before `delete_release`, `remove_password` and an update in
   place (`token` set). Unattended automation should use a client that does
   not declare elicitation; it keeps the earlier behaviour.
2. Check it worked: in Claude, ask it to delete a test release. A form names
   the release and its link; *decline* leaves it in `list_releases`.
3. Roll back by checking out the previous release tag and rebuilding; nothing
   is stored, so there is nothing to undo.

**Upgrading to the release with immutable content versions (0.6.0):**
updates use a new on-disk layout while release links stay the same. Existing
releases remain readable without migration. Upgrade both containers together:

1. Pause publishing clients and privately record the current release count,
   tokens, exact URLs and file hashes for comparison. Stop both containers
   with `docker compose down`, then back up the whole data directory
   ([Backups and restore](#backups-and-restore)). Keep publishing paused until
   verification finishes, and keep the backup until the upgrade is accepted.
2. Check out `v0.6.0` and rebuild using the upgrade command above. Direct mode
   uses the same compose override as before. Do not run old Caddy routes with
   the new service or run an older service against updated content.
3. Check `server_info`, `token list`, and `python3 tests/mcp_live.py`. The live
   suite updates synthetic releases and verifies their links and downloads.
   Keep `FSERVER_DOMAIN`, `FSERVER_BASE_URL` (where explicitly configured),
   data mounts and credentials unchanged. Compare the release count, tokens,
   exact URLs and file hashes with the pre-upgrade inventory, including a
   protected release and a filename containing spaces. Existing releases are
   not moved or rewritten during startup; only an explicit content update
   creates a revision. Existing expiry dates still apply. Resume publishing
   only after these checks pass.
4. To roll back, stop both containers and preserve a second full backup of
   the current data. If real publishing occurred since the pre-upgrade backup,
   reconcile those writes before restoring; never discard them blindly. Once
   they are safe, restore the pre-upgrade backup, check out the previous tag,
   then rebuild and repeat the checks. Older versions cannot serve the new
   revision layout, so a code-only downgrade after an update is not sufficient.

**Upgrading to the release with accounts (0.5.0):** every key now belongs to
an account and manages only that account's releases. Existing keys and releases
are put in account `owner` automatically: nothing is rewritten, clients keep
their URL and key, and nobody has to reconnect. Step by step:

1. Back up the data directory ([Backups and restore](#backups-and-restore)).
   You need it only to roll back (step 7).
2. Upgrade as above (`git checkout v0.5.0`, then the `up` command).
3. Check that nothing moved:

   ```sh
   docker compose run --rm -T admin token list    # every existing key shows "account": "owner"
   ```

   In a chat, `server_info` reports `"account": "owner"` and `list_releases`
   shows the same releases as before.
4. Update anything that creates keys: `token create` now refuses to run without
   `--account`. For your own keys add `--account owner`.
5. Add a teammate: create a key in an account of their own and give it to them
   privately. They add their own connector with it, exactly as in the README.

   ```sh
   umask 077
   docker compose run --rm -T admin token create --label maria-claude --account maria --days 0 > ~/.config/agent-fileserver/maria.key
   ```

6. **If someone else already has a key**, it is in account `owner` and still
   sees and manages all of your releases. Close that:
   1. Create them a new key in their own account (step 5).
   2. They replace the key in their connector and check that `server_info`
      shows their account.
   3. Revoke the old key: `docker compose run --rm -T admin token revoke OLD_LABEL`.

   Releases they published with the old key stay in `owner`, where you keep
   managing them. A release cannot be moved to another account. If they should
   own one, they publish it again with their new key (it gets a new link) and
   you delete the old copy with `delete_release`.
7. Rolling back to 0.4.x works while every key is in `owner`. Once a key in
   another account exists, the older version cannot read the key registry and
   the service does not start (it fails closed). Rolling back anyway needs the
   key registry from the step 1 backup, which predates later revocations, so a
   revoked key would work again. Reconcile them before the old version starts:
   1. Note the revoked keys (`token list`), then stop the stack.
   2. Keep a second backup, then restore `data/credentials/` from the step 1
      backup, keeping ownership.
   3. Check out the old tag, run `docker compose build`, and revoke again every
      key revoked since that backup:
      `docker compose run --rm -T admin token revoke LABEL`.
   4. Start the stack.

   Keys created since then are gone, and releases of other accounts become
   manageable by every key again, as before accounts.

**Upgrading to the release with panels (0.4.0):** a new tool, `upload_from_computer`,
and three `ui://` resources appear; the server now also declares the
`resources` capability. `/_upload` now answers CORS preflights and no longer
refuses a foreign `Origin` (the ticket is still required). Rebuild the image;
no data or configuration changes are needed.

**Upgrading to the release with expiry (0.3.0):** existing releases have no expiry and
keep living; nothing is deleted on upgrade. Only releases published afterwards
get the default expiry. To give an old release an expiry, an agent calls
`set_expiry`. Two changes may need action: `list_releases` now returns an object
(clients read `.releases`), and public releases are served with
`Cache-Control: public, no-cache` instead of `max-age=3600`, so browsers and
caches revalidate on each visit. Set `FSERVER_DEFAULT_EXPIRY_DAYS=0` before
upgrading if you want new releases to stay forever as before.

## Backups and restore

The data directory (`FSERVER_DATA_DIR`, default `./data`) is the whole state.
For a consistent copy, stop publishing briefly:

```sh
DATA=./data   # your FSERVER_DATA_DIR
docker compose stop api
sudo tar -C "$(dirname "$DATA")" --numeric-owner -czf ../agent-fileserver-backup.tgz "$(basename "$DATA")"
docker compose start api
```

Keep backups private (they contain key hashes, policies, visit records and
visitors' comments, names and screenshots); never commit them. A restore brings back the visit records of that time; entries older
than 90 days are removed again. It also brings back the front page, favicon and
list of admin keys of that time, and the comments of that time.

Releases with comments on keep a commented copy under hidden `.views`
directories, mostly as hard links. `tar` as above and `cp -a` keep both. A tool
that does not keep hard links (`rsync -a` without `-H`) stores the linked files
twice. A copy without the hidden directories leaves commented releases without
their commented copy: they stay listed, but their pages answer 404 until
`set_comments` with `enabled: true` rebuilds it. `release_info` says so in
`comments_status`, and the service logs `damaged commented copy` at start.

The `geoip` volume need not be backed up: the updater downloads the database
again.

To restore, keep publishing clients and `/mcp` closed until the checks pass:

1. Note which keys are revoked now:
   `docker compose run --rm -T admin token list`.
2. Stop everything with `docker compose down`, and take a second backup of the
   current data under another file name.
3. Restore into a clean destination, keeping ownership. Do not extract over the
   old directory, or files deleted since the backup come back mixed with newer
   state:

   ```sh
   DATA=./data   # your FSERVER_DATA_DIR, without a trailing slash
   sudo mv "$DATA" "$DATA.old" &&
   sudo tar -C "$(dirname "$DATA")" --numeric-owner -xpzf ../agent-fileserver-backup.tgz
   ```

   If the move fails, for example because the directory is a mount point, nothing
   is extracted: move its contents elsewhere, then run only the `tar` command. The
   archive holds a directory named like the one backed up; rename it to your
   `FSERVER_DATA_DIR` if they differ.
4. A restored key registry can bring back revoked keys and lacks newer ones.
   Before starting the service, compare `token list` with step 1 and revoke
   again every key that was revoked since the backup:
   `docker compose run --rm -T admin token revoke LABEL`.
5. Start with the upgrade command ([Upgrades](#upgrades)), then check that `api` and
   `caddy` are healthy, `server_info` answers, `token list` shows the expected
   keys, your releases are listed and a protected release still asks for its
   password, and that `domain` in `server_info` is what you want (a backup from
   before 0.14.0 has both settings off). Then reopen, and delete `$DATA.old` once you no longer need it.

Missing or malformed policies deny access by design: **never** restore releases
without their policies, and never serve the public directory with a different
web server that skips the policy check, or protected releases would become
public.

To move an existing installation, copy the data directory with ownership
preserved (`sudo rsync -aH`) or re-own it to UID 10001 afterwards. To set up
another person, install fresh and create independent keys instead of copying.

## Damaged records

`list_releases` says `"incomplete": true` when the server cannot read a release's
manifest, and `"access": "unknown"` when it cannot read its access policy. The log
names the release:

```sh
docker compose logs api | grep -E 'unreadable (manifest|access policy)'
```

`release` is the token, which is part of the link: keep it private. A policy is
logged once per service start, when its account lists its releases.

**Access policy.** Ask an agent of that account to set a new password. This writes
a new policy; remove the password afterwards if the release should be public.
**Never** run `migrate-policies` for this: it makes a release without a policy
public. An old policy from a backup may also be public or hold an old password.

**Visit records.** A file in `data/visits/` that is damaged is deleted by the
service, which logs one line and starts counting again; `list_visits` then shows
the later time in `recorded_since`. If the file cannot be read (for example wrong
ownership or mode, or written by a newer version), it is left alone, nothing is recorded
for that release and `list_visits` answers `could not read visit records`. Check
`docker compose logs api` and that the files belong to UID 10001 with mode `0600`. Visitors are
not affected.

**Comments.** A damaged file in `data/comments/` is left in place. Visitors and
`list_comments` get `could not read comments` for that release, its pages keep
working and `docker compose logs api` shows `damaged comment file left in place`
at start. Restore that release's `TOKEN.json` from a backup, or move it aside to
start with no comments.

**Domain settings.** `server_info` shows `"status": "damaged"`, both addresses
answer 404, changes are refused and `docker compose logs api` shows
`unreadable domain settings` once a visitor asks for one. The file must belong
to UID 10001 with mode `0600`; if it does, restore `data/domain/settings.json`
from a backup, or move it aside and set both again:

```sh
DATA=./data   # your FSERVER_DATA_DIR
sudo mv "$DATA/domain/settings.json" ../damaged-domain-settings.json
```

**Admin key file.** `token list` and `token create --level admin` fail with
`invalid admin key file`, and no key is admin; all keys still work as user keys.
Check that `data/credentials/admin-keys.json` belongs to UID 10001 with mode
`0600`, or restore it from a backup. Otherwise move it aside: every admin key
then stays a user key, so revoke those and create new ones.

```sh
DATA=./data   # your FSERVER_DATA_DIR
sudo mv "$DATA/credentials/admin-keys.json" ../damaged-admin-keys.json
```

Neither repair needs a restart.

**Manifest.** First make a [backup](#backups-and-restore) under a new file name.
Then take the one file from an older backup:

```sh
DATA=./data   # your FSERVER_DATA_DIR
T=TOKEN       # the 22 characters from the log
OLD=$(mktemp)
sudo tar -xzOf ../OLDER-BACKUP.tgz "$(basename "$DATA")/manifests/$T.json" > "$OLD"
cat "$OLD"
```

If `expires_at` is in the past and `after_expiry` is `delete`, the service deletes
the release for good soon after the next step: change `expires_at` in `$OLD`
first (`null` = never). A release without `"after_expiry":"delete"` is kept: its
link answers 404 until an agent calls `set_expiry`. Then:

```sh
docker compose stop api
mkdir -m 700 "../damaged-$T"
sudo mv "$DATA/manifests/$T.json" "../damaged-$T/"   # fails if it is missing: go on
sudo install -o 10001 -g 10001 -m 600 "$OLD" "$DATA/manifests/$T.json"
docker compose start api
```

Then list the releases and open the link. If the content was updated after that
backup, the old manifest does not fit it: the list stays incomplete, or the
release is listed but its link does not work. If it is listed, ask an agent of
its account to update it with its content. Otherwise, or without a usable backup,
take the release out of service. This keeps a copy:

```sh
docker compose stop api
mkdir -p -m 700 "../damaged-$T"
[ "${#T}" -eq 22 ] && sudo mv "$DATA/public/$T" "../damaged-$T/content"
sudo mv "$DATA/manifests/$T.json" "../damaged-$T/manifest.json"   # may be missing
sudo mv "$DATA/policies/$T.json" "../damaged-$T/policy.json"      # may be missing
docker compose start api
```

Afterwards list the releases again: `incomplete` is gone, unless another record
is damaged.

## Remove

```sh
docker compose down            # stops and removes containers; data/ and logs/ stay
```

Delete `data/` and `logs/` yourself only after reviewing what you want to keep.
