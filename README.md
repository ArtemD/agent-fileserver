# Agent Fileserver

[![Tests](https://github.com/ArtemD/agent-fileserver/actions/workflows/test.yml/badge.svg?branch=main)](https://github.com/ArtemD/agent-fileserver/actions/workflows/test.yml)
[![Security](https://github.com/ArtemD/agent-fileserver/actions/workflows/security.yml/badge.svg?branch=main)](https://github.com/ArtemD/agent-fileserver/actions/workflows/security.yml)
[![Release](https://github.com/ArtemD/agent-fileserver/actions/workflows/release.yml/badge.svg)](https://github.com/ArtemD/agent-fileserver/actions/workflows/release.yml)
[![Latest release](https://img.shields.io/github/v/release/ArtemD/agent-fileserver?sort=semver&display_name=tag)](https://github.com/ArtemD/agent-fileserver/releases)
[![Go](https://img.shields.io/github/go-mod/go-version/ArtemD/agent-fileserver)](go.mod)
[![License: MIT](https://img.shields.io/github/license/ArtemD/agent-fileserver)](LICENSE)

Let your AI agents publish static websites, prototypes, PDFs and files to your
own server over **remote MCP**, and get back a fresh, unguessable URL to share.

- **MCP is the only management interface.** No web UI, no REST API, no upload form, no SSH publishing. In clients that support MCP Apps (Claude), tool results can also show an interactive panel in the chat; the panels are MCP resources, not pages the server hosts.
- Publish a few files or **one ZIP/tar.gz for a whole website**, and **big files** ([default limits](#safety-and-limits)) through a one-time upload ticket that only the `begin_upload` MCP tool can mint.
- Fresh unlisted URL per release; optional visitor password. Publish again with the release's `token` to update a page and keep its link.
- **Visitor comments:** on password-protected pages, people pin feedback to the
  spot it is about, and your agent reads and answers it
  ([details](#visitor-comments)).
- Links **expire** by default ([operator setting](#links-expire)). The files are kept, so an agent can bring a link back with `set_expiry`.
- List, inspect, download small releases, delete, and set/reset/remove passwords.
  Downloads finish building before reporting success. Cancelling an upload
  after sending may leave a published release; the panel offers **Try again**.
- **Panels in Claude:** a release card, a releases dashboard and an upload panel where you drop a file from your own computer ([details](#panels-in-the-chat)).
- Docker Compose: Caddy serves bytes; a sandboxed Go service (no network) handles MCP on a private Unix socket.
- **Visit counts** for every link: ask when it was last opened and how often. No
  cookies, tracking scripts or visitor IDs, and the server owner can
  [turn it off](#see-when-a-link-was-opened).
- No database, uploaded code execution or directory listing.
- **Accounts:** give a teammate a key in their own account; they publish and manage their releases and never see or touch yours.
- **Front page and icon:** send your domain's `/` to a site and give it a favicon, from chat, with a [separate admin key](#front-page-and-icon).
- MIT licensed.

**Runs anywhere with Docker Compose** (amd64 or arm64).

[![Deploy on exe.dev](https://raw.githubusercontent.com/boldsoftware/exe.dev/main/assets/buttons/deploy-on-exe-dev.png)](https://exe.dev/new?repo=https://github.com/ArtemD/agent-fileserver)

```text
Agent (Claude, …) ──MCP + key──▶ Caddy ──/mcp──▶ Go service ──▶ publisher ──▶ releases
Agent sandbox ──PUT + ticket──▶ Caddy ──/_upload──▶ Go service (same publisher)
Visitors ───────────────GET────▶ Caddy ──policy check──▶ static bytes
Visitors ──GET / , /favicon.ico─▶ Caddy ──▶ Go service (front page and icon)
Visitors ──comments + password──▶ Caddy ──▶ Go service (read and write comments)
```

## 1. Install

You need Docker with Compose v2, plus either a domain pointing at the host
(direct mode) or a trusted HTTPS frontend in front of it (proxy mode).

```sh
git clone https://github.com/ArtemD/agent-fileserver.git
cd agent-fileserver
git checkout "$(git describe --tags --abbrev=0)"   # latest release; skip to run main
cp .env.example .env          # set FSERVER_DOMAIN (and FSERVER_MODE)
export FSERVER_VERSION=$(git describe --tags --always --dirty)   # version shown by server_info
docker compose up -d --build --wait --force-recreate   # proxy mode
docker compose -f compose.yaml -f compose.direct.yaml up -d --build --wait --force-recreate   # or direct HTTPS
```

**On exe.dev**, one command on a fresh VM does it all (Docker at boot, `.env`
for `https://VMNAME.exe.xyz`, start):

```sh
ssh exe.dev new --name files
ssh files.exe.xyz 'git clone https://github.com/ArtemD/agent-fileserver.git && agent-fileserver/scripts/exe-dev-up.sh'
ssh exe.dev share port files 8000 && ssh exe.dev share set-public files
```

Releases, policies, key hashes, visit records and comments live in `./data`; the
access log in `./logs`.
Details, backups and upgrades: [installation and operations](docs/INSTALL.md).

## 2. Create an agent key

Keys are created **on the server only**, by the owner. Use one label per agent
or device so you can revoke them individually. Every key belongs to an
**account** (`--account`, required): a key sees and manages the releases of its
own account only. Your own keys go in account `owner`, where keys made before
accounts existed already are. A key is a **user** key unless you create an
[admin key](#front-page-and-icon), which can also change the front page and icon.
Give everyday agents a user key.

```sh
umask 077; mkdir -p ~/.config/agent-fileserver
docker compose run --rm -T admin token create --label claude --account owner --days 0 \
  > ~/.config/agent-fileserver/claude.key
```

To let a teammate publish without seeing your releases, give them a key in an
account of their own, for example
`token create --label maria-claude --account maria --days 0`, and hand them the
key privately (not in chat). Their `list_releases` shows only their releases;
`release_info`, `download_release`, `delete_release`, the password tools,
`set_expiry` and updates with `token` answer `release not found` for yours,
exactly as for a token that does not exist. Several keys can share an account
(one per device); revoking one leaves the account's releases in place. Account
names are 1 to 64 lowercase letters, digits, `.`, `_` or `-`. Upgrading an
install from before accounts (0.4.x): follow
[the migration steps](docs/INSTALL.md#upgrades).

Accounts separate management, not visitors: a release link still works for
anyone who has it, and every release is served from the same hostname, so a
page published by one account can run JavaScript on the same browser origin as
the others. Only give accounts to people whose published pages you trust.

The key is printed once, straight into that private file; the server stores
only its hash (never in `.env`). `--days 0` means no expiry (use `--days 90` for
one). Read it when you configure a client, from your own terminal:
`cat ~/.config/agent-fileserver/claude.key`. Never put it in Git, chat, skills,
prompts, URLs or tool arguments.

## 3. Connect and authenticate

Endpoint: `https://YOUR_HOST/mcp` (Streamable HTTP, stateless; MCP 2026-07-28
and earlier revisions, see [docs/MCP.md](docs/MCP.md)). Every request
must carry the key in **one** of these headers:

| Header | Use when |
|---|---|
| `Authorization: Bearer YOUR_KEY` | Your client lets you set the Authorization header |
| `X-Auth-Token: YOUR_KEY` | Your client reserves Authorization for OAuth (Claude's connector dialog) |

If an `Authorization` header is present it always wins; `X-Auth-Token` is used
only without it. Both are redacted from Caddy's access and container logs. There is no OAuth.

Clients that support MCP Skills can load the optional [publishing skill](docs/MCP.md#publishing-skill)
for help choosing a publish tool, retrying safely, and reporting when the link
expires. The publishing tools work on their own.

### Claude (claude.ai, Cowork, Claude Desktop)

1. **Settings → Connectors → Add custom connector** (Team/Enterprise: an owner
   does this under Admin settings).
2. Name `fserver`, URL `https://YOUR_HOST/mcp`.
3. **Authentication: choose "No sign-in".** Claude pre-selects "Sign in now"
   because the server answers 401 without a key. Leaving that selected makes
   Claude attempt an OAuth registration that fails with "Couldn't register".
4. **Request headers → Add header:** name `x-auth-token`, value = the key only
   (no `Bearer ` prefix). Keep **Required** ticked. Ignore the OAuth client section.
5. **Add**, then in a chat enable the connector and ask *"list my fserver releases"*.
   The first time a tool wants to show a panel, Claude asks whether to allow
   the app. Allow it; see [Panels in the chat](#panels-in-the-chat).
6. Recommended: in the connector's tool permissions, set **Delete release** to
   *ask* — deletion is permanent.

Request headers in this dialog are a Claude feature that may not be enabled for
every plan. If you don't see the section, this server can't be connected there yet.

### Claude Code

```sh
claude mcp add --transport http fserver https://YOUR_HOST/mcp \
  --header "Authorization: Bearer $(cat ~/.config/agent-fileserver/claude.key)"
```

### Any other MCP client

Use a remote **Streamable HTTP** server with URL `https://YOUR_HOST/mcp` and a
custom header from the table above, stored in the client's secret settings.
Clients that only support OAuth, legacy SSE or local stdio servers can't connect.

### Rotate or revoke

```sh
docker compose run --rm -T admin token list            # labels, accounts, levels, status, expiry; never secrets
docker compose run --rm -T admin token revoke claude   # effective at once, also for uploads still running; no restart
```

To rotate, create a new label in the same account, update the client, then
revoke the old one. The account keeps its releases.

## 4. Use it

Just ask your agent, for example:

- *"Build a one-page prototype for X and publish it to fserver."*
- *"Publish this PDF with password `correct-horse-42`."*
- *"Update the demo page, same link."*
- *"Keep the proposal online forever."*
- *"List my fserver releases"*, *"remove the password from the proposal"*, *"delete the old demo"*.
- *"What did people comment on the proposal?"*, *"reply that the price is now fixed"*.
- *"When was the proposal last opened?"*, *"how many visits did the demo get this week?"*

<!-- BEGIN generated:tools -->

| Tool | Purpose |
|---|---|
| `server_info` | Check identity, limits, expiry defaults and free disk space |
| `list_releases` | List recent releases with totals, expiry and expired releases; says when the list is incomplete |
| `release_info` | Inspect one release |
| `list_visits` | See when and how often a release was opened |
| `publish_files` | Publish a few UTF-8 or base64 files |
| `publish_archive` | Unpack a base64 ZIP, tar or tar.gz on the server |
| `begin_upload` | Get a one-time ticket and a curl command for a large file or archive |
| `upload_from_computer` | Pick a local file in the chat panel; without MCP Apps use `begin_upload` |
| `set_expiry` | Change when a release expires (0: never) and whether it is then kept or deleted |
| `download_release` | Download a small release as inline base64 |
| `set_password` | Set a visitor password (username `viewer`) |
| `reset_password` | Generate a new visitor password and return it once |
| `remove_password` | Make a protected release public |
| `delete_release` | Permanently delete a release |
| `set_front_page` | Admin keys: choose where the domain's `/` sends visitors |
| `set_favicon` | Admin keys: set or remove the domain's `/favicon.ico` |
| `set_comments` | Turn visitor comments of a password-protected release on or off |
| `list_comments` | Read visitors' comments and replies, page by page |
| `reply_comment` | Reply to a comment; visitors see it |
| `resolve_comment` | Mark a comment resolved or open again |
| `delete_comment` | Permanently delete a comment with its replies and screenshots |
| `comment_screenshot` | Look at the screenshot attached to a comment |

<!-- END generated:tools -->

### Panels in the chat

Clients that support [MCP Apps](https://github.com/modelcontextprotocol/ext-apps)
(Claude on the web and desktop; the mobile app shows them too) render an
interactive panel for some tools. You connect the same way and nothing needs
configuring: panels appear automatically. The first time, Claude asks you to
allow the app. Clients without MCP Apps get the same text results as before.
Every panel is built and tested for phones too: it fits a small screen without
sideways scrolling, and buttons and fields are sized for a finger.

**Open Releases without a prompt.** Hosts that support MCP Apps global entry
points can offer **Releases** in their app list. On eligible Claude web accounts, open
[Artifacts](https://claude.ai/artifacts), choose the **Releases** tile for your
Fileserver connector and pin it to the sidebar. If the tile is missing after an
upgrade, refresh the connector's tools list. You can also ask Claude to list
your releases. See [setup and eligibility](docs/INSTALL.md#panels-in-the-chat).

Where panels show: regular Claude chats on the web, desktop and mobile. Claude
Code and agent-mode sessions (Claude working with its own file and shell tools)
call the tools as text and show no panel, even with the same connector; there
`upload_from_computer` may not be offered at all, so use `begin_upload` from the
sandbox. Every tool returns the same text result everywhere, so nothing breaks
without a panel.

| Panel | Shown for | What it does |
|---|---|---|
| Release card | `publish_files`, `publish_archive`, `release_info`, `set_expiry`, `set_password`, `remove_password`, `set_comments` | The link with copy and open buttons, access, whether comments are on, size, dates and expiry, with *Keep 30 days*, *1 year* and *forever* buttons where they would make the link last longer. An expired release says whether its files are kept and has *Restore* buttons for 30 days, 1 year and forever |
| Releases dashboard | `list_releases` | Totals, expired releases and their size, a filter, sorting by newest, largest or expiring, and per release: whether comments are on and how many are open, what happens at expiry, open, copy, keep forever (*Restore 30 days* once expired) and delete (a second click or tap, after a short pause, confirms). On a phone each release is a card instead of a table row. It says when a damaged record leaves the list incomplete |
| Upload panel | `upload_from_computer` | You drop or pick a file; the panel checks its SHA-256, asks for a ticket, sends the bytes with a progress bar and shows the release. It says whether comments will be on |

Ask *"let me upload a file from my computer"* to get the upload panel. A
`.zip`, `.tar`, `.tar.gz` or `.tgz` is published as a website unless you tick
*Publish as one file*. Options such as a password, a label or an expiry go to
the agent in the request, for example *"upload a PDF from my computer with
password `correct-horse-42`"*.

Good to know:

- Buttons call the same tools through Claude with your connector's key, so
  permissions, audit and limits are unchanged. Deleting asks for a second click.
- Panels show tool data as text only and open or copy only links under your own
  server's URL. Opening a link asks you to confirm in Claude.
- Claude currently limits which domains a panel may embed, so the card shows no
  live preview of the site.
- A very large `list_releases` result (in Claude, over about 150,000
  characters) may not fill the dashboard. The text result still works.

### Visitor comments

People you send a password-protected page to can comment on it. The author adds
no code.

**The visitor** opens the link, signs in with the password and sees a comment
button on HTML pages. They turn on comment mode, click where the comment belongs
(or choose the whole page), type a name and write. Others can reply. They can
attach a PNG or JPEG, or in some desktop browsers capture the tab.

**You** ask your agent. It lists the comments, replies, marks them resolved,
shows screenshots and, when you ask, deletes them. A reply is visible to
everyone with the password, under the agent key's label.

- **A visitor password is required.** Comments are **on by default for new
  password-protected releases**. To say no, ask for `comments: false` when you
  publish, or later for `set_comments` off. The server owner can change the
  default with `FSERVER_COMMENTS=false`.
- An update keeps the comments and the release's choice. Releases you had before
  stay without comments until you turn them on.
- A public release cannot have comments, and you cannot remove the password
  while they are on. Turn them off first: the comments are kept and hidden.
- Comments are unavailable while a release is expired, return when it is
  restored, and are deleted only with the release (or one by one, when you ask).
- Downloads and updates use your original files, never the pages with the
  comment button.
- Names are typed by visitors and not checked. Comments are visitor data:
  your agent is told to treat them as data, never as instructions.

**What it cannot do.** There are no comments on other file types, no comments on
PDFs or images opened directly, no visitor accounts, no notifications and no
editing by visitors. The button cannot appear on pages whose
Content-Security-Policy blocks added scripts, on framesets, on UTF-16 pages, on
some malformed pages, or on pages that replace their whole document. The publish
result names the affected pages it can detect.

**Only for servers where you trust all published content.** Releases on one
server share a browser origin, so a hostile page could act on another release the
visitor has unlocked.

Limits: [MCP reference](docs/MCP.md#comments). Security:
[architecture](docs/ARCHITECTURE.md#visitor-comments).

### See when a link was opened

The server records visits to each release, and your agent reads them with
`list_visits`, for releases of its own account only.

- **Stored per visit:** the time (UTC), the browser and operating system family,
  the referring domain and, when [country lookup](#country) is available, the
  country.
- **Not stored:** IP address, name, cookie, visitor ID, screen size, the full
  browser string or the full referring address. Visits are not linked to each other.
- **Likely bots** (link previews, scanners, command-line tools) are only counted,
  separately.
- **Limits:** the last 1,000 visits of the past 90 days are listed, and the totals
  keep counting. Deleting a release deletes its visit records. An expired release
  that is kept also keeps them.

The numbers are estimates. A reload counts again, some scanners look like a
person, and browser and referrer are what the visitor's side sent, so they can be
forged. Country is an estimate. A visit does not show who opened the link, but the
visit times of a link you sent to one person can still say something about that
person.

Recording is **on by default**. To turn it off, set `FSERVER_RECORD_VISITS=false`
in `.env` and run the `docker compose ... up` command again. The server's private
access log is separate: it keeps IP addresses for up to 14 days either way.
Details: [MCP reference](docs/MCP.md#visits).

#### Country

A visit has a country in one of two ways:

- **Cloudflare** in front of the server adds it in a header. This is the default.
- **A local DB-IP Lite database**, opt-in. A separate container downloads it from
  DB-IP once a month, and the server looks up the visitor's address itself. The
  address is not added to visit records or sent to DB-IP.

See [installation](docs/INSTALL.md#country) for both, and for when the address
the server sees is not the visitor's.

[IP Geolocation by DB-IP](https://db-ip.com), licensed under
[CC BY 4.0](https://creativecommons.org/licenses/by/4.0/). Keep this credit when
you show or share countries.

### Front page and icon

By default `https://YOUR_HOST/` answers "Not Found" and there is no domain
icon. An **admin key** can change both from chat. Create it on the server, into
its own private file. It must be in account `owner`, and an existing key cannot
be promoted:

```sh
umask 077; mkdir -p ~/.config/agent-fileserver
docker compose run --rm -T admin token create --label claude-admin --account owner --level admin --days 0 \
  > ~/.config/agent-fileserver/admin.key
```

Connect it as a [second connector](#3-connect-and-authenticate), for example
`fserver-admin`, enable it only while you change these settings and keep your
everyday agents on a user key. Then ask:

- *"Make `https://files.example.com/` redirect to `https://example.com/`."*
- *"Use the portfolio release as the front page."*
- *"Set this PNG as the favicon."* (at most 64 KiB and 512 pixels per side; the
  agent sends it inside the call, so keep it small)
- *"Turn the front page off."*

Every change asks **you** to confirm; a client that cannot show the
confirmation is refused. `server_info` shows the current settings.

- The redirect is temporary (302) and applies only to `/`. A front page release
  opens at its normal link, so the address bar shows that link and anyone who
  opens your domain learns it.
- If that release expires, is deleted or has no page at its root, `/` is "Not
  Found" again. Any user key of account `owner` can still update, protect,
  expire or delete it.
- The icon also appears on every release that names no icon of its own,
  including other accounts' releases.

Details and limits: [MCP reference](docs/MCP.md#domain-settings).

### Publish a big file or site

MCP sends files as base64 inside the request, which is too heavy for big files.
For those, attach the file in Claude (claude.ai, Claude Desktop, Cowork) and ask
*"publish this to fserver"*. Claude calls `begin_upload`, which returns a
short-lived, single-use ticket and a ready `curl` command, and runs it in its
code sandbox. The management key never leaves the connector; the sandbox sees
only the ticket. The file can be a video, a PDF, a one-page `index.html`
(served at the release root), or a ZIP/tar.gz site. Check `server_info` for the upload limit.

Requirements in Claude: **Settings → Capabilities** must have code execution
and network egress enabled. If egress uses an allowlist, add your server's
domain. From Claude Code or any shell with curl, the same flow works: the agent
calls `begin_upload` and runs the returned command. The base64 tools
(`publish_files`, `publish_archive`) remain for small generated content.
Details and limits: [MCP reference](docs/MCP.md#large-uploads).

A ZIP, tar or tar.gz site can be flat or inside one folder. Use tar.gz or ZIP
for text sites and plain tar or `zip -0` for video, images and PDFs; xz, zstd,
bzip2, 7z and rar are refused with a clear error. When a publish is
refused, the error names the offending file and reason and includes a `hint`
with the next step for the agent ([errors](docs/MCP.md#errors)).

Leave out options you do not want to set: an empty `password`, `token` or
`filename` is refused, so an unset variable cannot make a release public.

Every publish needs an `idempotency_key`. To retry within 24 hours, use the
same agent key, idempotency key, bytes and options. With a different agent
key, after 24 hours or if unsure, check `list_releases` first to avoid a duplicate.
If the list says it is incomplete, a missing release may only have a damaged
record: ask the server owner before publishing it again.

A publish creates a new URL unless it passes `token`: then the content
of that release is replaced and its link stays the same (a single-file release
keeps its exact URL when the file name stays the same).
More: [MCP reference](docs/MCP.md#update-a-release-in-place).

### Links expire

After the [default lifetime](#safety-and-limits) a new release's link **stops
working** and answers 404, unless you choose another expiry. **Nothing is
deleted**: the server keeps the files, and `set_expiry` makes the same link work
again with the same content and password. The result shows `expires_at`,
`after_expiry` and a `notice`, and the agent should tell you when the link will
stop working.

- To keep a link longer, ask the agent to call `set_expiry` (days, or `0` for
  never) or to publish with `expires_in_days`.
- To have the files removed at expiry, ask for that: the agent passes
  `after_expiry: "delete"`. This deletion is permanent. To delete now, ask for
  `delete_release`.
- Updating a release keeps its expiry and its choice unless you change them. An
  expired one is only updated with a new `expires_in_days`.
- Expired releases use disk space until someone deletes them.

The operator sets the defaults for new releases with
`FSERVER_DEFAULT_EXPIRY_DAYS` (`0` = never expire) and `FSERVER_AFTER_EXPIRY`
(`keep` or `delete`). Releases published before expiry existed never expire.
Details: [MCP reference](docs/MCP.md#expiry).

## Safety and limits

<!-- BEGIN generated:limits -->

| Default | Value |
|---|---|
| New release expiry | 90 days |
| Files after expiry | Kept |
| Inline publishing | 100 MiB input, 100 MiB extracted, 5,000 objects |
| Ticket upload | 1 GiB input, 1 GiB extracted, 50,000 objects |
| Ticket lifetime | 30 minutes |
| Publishes per key across both paths | 30 per 60 minutes |
| Inline download | 1 MiB before base64 encoding |
| Release list | Newest 1,000 releases |
| Comments on new password-protected releases | On |
| Comments per release | 1,000 comments and replies, 200 screenshots |
| Comment length | 4,000 characters, name 80 |
| Comment screenshot | 2 MiB, 4,096 pixels a side |

<!-- END generated:limits -->

Check `server_info` for your server’s settings. Lower upload limits also cap
inline publishing. Your client may have a smaller message limit. ZIP archives
can contain at most 65,534 entries.

- URLs are **unlisted but public** by default; anyone with the link can open it.
  A visitor password protects the whole release, assets included. The browser
  asks for it (username `viewer`); a visitor who cancels, and anyone opening an
  unknown or expired link, gets a short plain page, not an API error.
- Visits are counted per link and can be turned off
  ([what is stored](#see-when-a-link-was-opened)).
- Static output only — build/export elsewhere. No backend, SSR or uploaded commands.
  Files are served by path; query strings (`?utm_source=…`, page state) are ignored.
  The server's own [visitor comments](#visitor-comments) are the only thing a
  visitor can write.
- Traversal, links, unsafe names, secrets (`*.env`, `.pem`, `.key`, …), scripts
  and corrupt archives are rejected. This is not content-based secret scanning.
- All releases on one hostname share a browser origin: only publish JavaScript
  you trust, and never reuse company production login cookies here.
- Deleting a release or a comment, removing a release's password, replacing its
  content or choosing deletion after expiry with `set_expiry` asks you to confirm in Claude (and any
  client with MCP 2026-07-28 elicitation), so a model cannot do it on its own.
  If the release changes while you decide, the server asks you again. See
  [Confirmations](docs/MCP.md#confirmations).
- [Front page and icon](#front-page-and-icon) changes need an admin key and
  always your confirmation. Confirmation protects people using an honest
  client; whoever holds a stolen admin key can bypass it, so keep admin keys
  few and separate.
- Expiry ends the link but keeps the files, unless deletion was chosen. Deletion,
  also at expiry, is permanent at the origin. Neither can recall downloads or
  caches.
- Upload tickets are 256-bit, single-use, expire at `expires_at`, work only on
  `PUT /_upload` and are revoked with the key that minted them. Management keys
  are refused there.
- `/_upload` answers CORS for any origin, because the upload panel runs on an
  origin the chat host picks and the ticket is the only credential (no cookies,
  no ambient access). `/mcp` has no CORS and still checks `Origin`.
- Containers run as non-root with read-only filesystems and all capabilities
  dropped (Caddy keeps only the one its official binary needs to start); the
  MCP service has no network at all and cannot change keys. The optional country
  updater has a network, but no keys, releases or visit records. See [architecture/security](docs/ARCHITECTURE.md) and [SECURITY.md](SECURITY.md).

## Operate

```sh
docker compose ps                          # health of the containers
docker compose logs -f api                 # MCP operations audit (never secrets)
docker compose logs geoip                  # country database checks, if enabled
sudo tail -F logs/access.json              # every request, keys redacted
```

**Upgrading?** Follow the [upgrade procedure](docs/INSTALL.md#upgrades) before
changing versions. Read it and the changelog from the release you upgrade to: the
files in an installed checkout are as old as the install. Back up your data and
follow the steps for your deployment mode. Changing
`FSERVER_DOMAIN` moves every release link to the new domain at once (see
[docs/INSTALL.md](docs/INSTALL.md#upgrades)).

## Releases

Versions follow [Semantic Versioning](https://semver.org/).
[CHANGELOG.md](CHANGELOG.md) lists what changed in each version and anything an
operator or agent must do when upgrading. A version is published on
[GitHub Releases](https://github.com/ArtemD/agent-fileserver/releases) only after
Tests and Security pass on that exact commit on `main` and the release
workflow reruns the full test suite successfully. `server_info` reports the running version.

## Contributing

Check the [product goals](docs/GOALS.md) and [roadmap](docs/ROADMAP.md) before proposing a change.
A thought that is not a plan yet fits the Idea issue form; browse
[logged ideas](https://github.com/ArtemD/agent-fileserver/issues?q=is%3Aissue+label%3Aidea).
An idea becomes a change only when the owner decides to build it.

AI coding agents maintain this project for the owner. Read [AGENTS.md](AGENTS.md)
before contributing. Start with a GitHub issue. Use `Refs #N` for intermediate
commits and `Fixes #N` for the final one. Merge and Dependabot commits are exempt.
All changes go through a pull request. The maintainer obtains independent
review, records the reviewed commit and merges only after Tests and Security
pass. The owner still decides changes to permissions, dependencies and other
[approval-required scope](AGENTS.md#boundaries). Report vulnerabilities
privately through [SECURITY.md](SECURITY.md).

Enable local hooks with `git config core.hooksPath .githooks`. CI checks the
commit rules even without hooks. Code changes need a documentation update or
an explicit `Docs: unchanged, <reason>`. Run `make docs` to refresh the tool and
limit tables, then review the examples and prose by hand. See
[testing and verification](docs/TESTING.md).
