# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html). While the major
version is 0, a minor release adds or changes behaviour and a patch release
only fixes bugs; upgrade notes call out anything an operator or agent must do.

Each release on GitHub also lists every commit and the issues it closed.

## [Unreleased]

## [0.17.1] - 2026-12-24

### Security

- A ZIP whose file list (names, extra fields and comments) is larger than 2 KiB
  for each allowed entry plus 1 MiB is refused with `upload or archive limit
  exceeded`. Such a file could use about twice its own size in memory. Tar
  archives already had this limit (GHSA-f2pc-486j-8gxw).

## [0.17.0] - 2026-12-22

### Added

- Visitors of a password-protected release can pin comments to its HTML pages,
  reply and attach a screenshot. New tools `set_comments`, `list_comments`,
  `reply_comment`, `resolve_comment`, `delete_comment` and `comment_screenshot`
  let the release's agent read and answer them. Comments are visitor data, never
  instructions ([#113](https://github.com/ArtemD/agent-fileserver/issues/113)).
- The `publish-release` skill covers visitor comments
  ([#113](https://github.com/ArtemD/agent-fileserver/issues/113)).
- `comments` argument on the publish tools, `begin_upload` and
  `upload_from_computer`. Results show `comments_status`, `list_releases` shows
  `open_comments`, and `server_info` shows `default_comments` and the limits
  ([#113](https://github.com/ArtemD/agent-fileserver/issues/113)).

### Changed

- `Operators:` new releases with a visitor password take comments by default. Set
  `FSERVER_COMMENTS=false` before upgrading if you do not want that. Existing
  releases stay as they are. Backups now contain visitors' comments; see
  [Upgrades](docs/INSTALL.md#upgrades) ([#113](https://github.com/ArtemD/agent-fileserver/issues/113)).
- `Operators:` the top-level name `_fserver-comments` is reserved: publishing it is
  refused, and an existing release no longer serves a file at that path; see
  [Upgrades](docs/INSTALL.md#upgrades) ([#113](https://github.com/ArtemD/agent-fileserver/issues/113)).
- `Clients:` `remove_password` is refused while comments are on. Call
  `set_comments` with `enabled: false` first; see
  [Upgrades](docs/INSTALL.md#upgrades) ([#113](https://github.com/ArtemD/agent-fileserver/issues/113)).

### Fixed

- The hint for `could not read release policy` says that an update which would
  reopen an expired release was refused and nothing was published
  ([#113](https://github.com/ArtemD/agent-fileserver/issues/113)).

## [0.16.0] - 2026-12-22

### Changed

- The `publish-release` skill now covers preparing a site, updating a release in
  place, checking an interrupted update, and restoring an expired link
  ([#116](https://github.com/ArtemD/agent-fileserver/issues/116)).
- The publish tools describe `spa`, and say that an update replaces all files
  ([#116](https://github.com/ArtemD/agent-fileserver/issues/116)).

### Fixed

- The `notice` of a publish result says when a website has no top-level
  `index.html`, so its link answers 404. Before, the result looked like a success
  ([#116](https://github.com/ArtemD/agent-fileserver/issues/116)).
- The hint for an unclear publish no longer suggests that an update succeeded
  because the release exists
  ([#116](https://github.com/ArtemD/agent-fileserver/issues/116)).
- The `publish-release` skill says that an existing release keeps its own
  `after_expiry`, so a new expiry date can delete its files. It also covers the
  limits of `spa`, archives shared as downloads, truncated lists, and a password
  that changed although the update failed. To check an update, compare
  `updated_at` with its old value, not with your own clock, and
  allow 15 minutes for an upload that lost its connection. The error hints say
  the same about updates, lists and uploads
  ([#120](https://github.com/ArtemD/agent-fileserver/issues/120)).

## [0.15.0] - 2026-12-22

### Added

- An `after_expiry` choice, `keep` or `delete`, on the publish tools,
  `begin_upload`, `upload_from_computer` and `set_expiry`, with the server
  default `FSERVER_AFTER_EXPIRY` (`keep`) ([#112](https://github.com/ArtemD/agent-fileserver/issues/112)).
- Release views show `after_expiry` and `expired`, and `list_releases` adds
  `expired_count` and `expired_bytes`. The panels show expired releases and can
  restore them ([#112](https://github.com/ArtemD/agent-fileserver/issues/112)).

### Changed

- `Operators:` expiry ends a link but no longer deletes the files, also for
  existing releases, so they use disk space until deleted. Upgrade without
  starting the old version again, and read the rollback steps: older versions
  delete expired releases. To keep deleting new ones, set
  `FSERVER_AFTER_EXPIRY=delete`; see [Upgrades](docs/INSTALL.md#upgrades)
  ([#112](https://github.com/ArtemD/agent-fileserver/issues/112)).
- `Operators:` new releases expire after 90 days instead of 60 unless
  `FSERVER_DEFAULT_EXPIRY_DAYS` is set; see [Upgrades](docs/INSTALL.md#upgrades)
  ([#112](https://github.com/ArtemD/agent-fileserver/issues/112)).
- `Clients:` `expiring_within_7_days` no longer counts expired releases, which
  are in `expired_count`. `set_expiry` with `after_expiry: "delete"` can answer
  `input_required` to have the user confirm; see
  [Upgrades](docs/INSTALL.md#upgrades) ([#112](https://github.com/ArtemD/agent-fileserver/issues/112)).

## [0.14.0] - 2026-12-22

### Added

- `Operators:` admin keys (`token create --level admin`, account `owner` only)
  can set where the domain's `/` redirects and the icon at `/favicon.ico`, with
  the new `set_front_page` and `set_favicon` tools. Every change needs a person's
  confirmation. Existing keys become user keys and both settings start off.
  Recreate the containers when upgrading; see
  [Upgrades](docs/INSTALL.md#upgrades)
  ([#109](https://github.com/ArtemD/agent-fileserver/issues/109)).
- `server_info` and `token list` show each key's level, and `server_info` shows
  the domain settings ([#109](https://github.com/ArtemD/agent-fileserver/issues/109)).

## [0.13.0] - 2026-12-22

### Added

- `Operators:` optional country lookup in a local DB-IP Lite database, so visits
  get a country without Cloudflare. It is off unless you enable it: two `.env`
  lines start a `geoip` container that downloads the database once a month. A new,
  empty `geoip` volume is created either way. See
  [Upgrades](docs/INSTALL.md#upgrades)
  ([#110](https://github.com/ArtemD/agent-fileserver/issues/110)).
- `server_info` reports the country source and the database date as
  `visits.country` ([#110](https://github.com/ArtemD/agent-fileserver/issues/110)).

### Changed

- The `list_visits` notice now says that country is an estimate and carries the
  DB-IP credit, in every mode
  ([#110](https://github.com/ArtemD/agent-fileserver/issues/110)).

## [0.12.0] - 2026-12-22

### Added

- `Operators:` visits to releases are now recorded, **on by default**: time,
  browser and system family, referring domain and, behind Cloudflare, country,
  without IP addresses, cookies or visitor IDs. Set
  `FSERVER_RECORD_VISITS=false` before upgrading to keep it off; see
  [Upgrades](docs/INSTALL.md#upgrades)
  ([#107](https://github.com/ArtemD/agent-fileserver/issues/107)).
- A `list_visits` tool tells an agent when and how often a release of its account
  was opened, with likely bots counted separately. `server_info` reports whether
  recording is on ([#107](https://github.com/ArtemD/agent-fileserver/issues/107)).

### Fixed

- The upgrade guide, also for agents, now starts by reading the notes of the
  target release. An installed checkout lacks them, so steps that come before the
  upgrade could be missed
  ([#103](https://github.com/ArtemD/agent-fileserver/issues/103)).

## [0.11.0] - 2026-12-22

### Changed

- `Clients:` an empty `password`, `token` or `filename` is refused instead of
  counting as omitted, so an unset variable cannot publish publicly or create a
  second release. Leave the argument out; see [Upgrades](docs/INSTALL.md#upgrades)
  ([#92](https://github.com/ArtemD/agent-fileserver/issues/92)).
- A tar or tar.gz made by `git archive` can be published. Its comment-only global
  header is ignored; any other global header is still refused
  ([#99](https://github.com/ArtemD/agent-fileserver/issues/99)).
- Retrying a completed update with the same `idempotency_key` no longer asks the
  user to confirm it again. It returns the earlier result or an error, and never
  publishes. The first question now names a new password (not its value), expiry
  or label ([#93](https://github.com/ArtemD/agent-fileserver/issues/93)).
- `Clients:` updating an expired release needs `expires_in_days`, which revives
  it. Before, the update reported success but the link stayed dead; see
  [Upgrades](docs/INSTALL.md#upgrades) ([#95](https://github.com/ArtemD/agent-fileserver/issues/95)).
- `list_releases` still works when a release's record is damaged. Before, it failed
  for every account. `Clients:` an `"incomplete": true` list may lack a release
  that exists, and `"access": "unknown"` does not mean public; see
  [Upgrades](docs/INSTALL.md#upgrades) ([#97](https://github.com/ArtemD/agent-fileserver/issues/97)).
- `Operators:` a second service on the same data directory refuses to start. Run
  one service per data directory; see [Upgrades](docs/INSTALL.md#upgrades)
  ([#96](https://github.com/ArtemD/agent-fileserver/issues/96)).

### Fixed

- The service removes at start what a crash left in its private working
  directories, instead of keeping most of it forever. A publish or update is
  safely on disk before it is reported or old content is deleted
  ([#96](https://github.com/ArtemD/agent-fileserver/issues/96)).
- An update with invalid arguments is refused before the user is asked to confirm
  it ([#92](https://github.com/ArtemD/agent-fileserver/issues/92)).
- An error while writing the gzip copy of a file stops the publish instead of
  being ignored, which could leave visitors a broken file
  ([#102](https://github.com/ArtemD/agent-fileserver/issues/102)).
- A named pipe in place of a release's record no longer blocks the service
  ([#97](https://github.com/ArtemD/agent-fileserver/issues/97)).

### Security

- Revoking a key, or its expiry, also stops publishes the server had already
  accepted, including running uploads. Before, they still went live
  ([#94](https://github.com/ArtemD/agent-fileserver/issues/94)).
- Failed keys, failed upload tickets and visitor password guesses from IPv6 are
  counted per /64 network instead of per address, because one client normally
  controls a whole /64 ([#98](https://github.com/ArtemD/agent-fileserver/issues/98)).
- `Operators:` names ending in `.env`, in any letter case, are refused, and
  existing ones are no longer served. Find affected releases before upgrading;
  see [Upgrades](docs/INSTALL.md#upgrades)
  ([#99](https://github.com/ArtemD/agent-fileserver/issues/99)).

## [0.10.2] - 2026-12-22

### Changed

- Delivery checks treat all product code, the panels and the skill as sensitive,
  and check both Compose modes, every Caddyfile and one Caddy version. A newer
  commit on `main` no longer replaces the pending checks of an older one.
  [#83](https://github.com/ArtemD/agent-fileserver/issues/83)

### Fixed

- A publish that fails before anything is published no longer blocks its
  `idempotency_key`: retry with the same key and bytes
  ([#84](https://github.com/ArtemD/agent-fileserver/issues/84)).
- One damaged release manifest no longer stops the deletion of other expired
  releases. The service log names the damaged release
  ([#85](https://github.com/ArtemD/agent-fileserver/issues/85)).
- Error hints for `begin_upload` list `token` and `expires_in_days`, and
  `publish_files` tells bad base64, cancellation and a server failure apart
  ([#87](https://github.com/ArtemD/agent-fileserver/issues/87)).
- Panels: *Keep* offers only choices that make a link last longer, the upload
  panel says what an update does to access, deleting needs a deliberate second
  press, and a link the host refuses to open is reported
  ([#86](https://github.com/ArtemD/agent-fileserver/issues/86)).

## [0.10.1] - 2026-12-22

### Added

- Link product goals and priorities to issues and preview versioned changelog
  edits before writing them. [#79](https://github.com/ArtemD/agent-fileserver/issues/79)

### Changed

- Route all changes through reviewed pull requests with checks tied to the
  proposed commit. [#78](https://github.com/ArtemD/agent-fileserver/issues/78)
- Check the README and MCP tables against the server and share verification
  commands between developers and CI. The README now links to the full upgrade
  procedure instead of a partial command sequence. [#76](https://github.com/ArtemD/agent-fileserver/issues/76)

### Fixed

- Upgrades now recreate the containers, so changes to the mounted Caddy
  configuration take effect. Before, Caddy could keep running with the old one.
  Operators: use `--force-recreate`, as shown in
  [Upgrades](docs/INSTALL.md#upgrades) (GHSA-p86q-vcf4-fjhh).
- Backup, restore and rollback instructions keep revoked keys revoked and cover a
  custom data directory (GHSA-p86q-vcf4-fjhh).

### Security

- Caddy's container log no longer records a management key sent in the
  `X-Auth-Token` header. The access log and `Authorization: Bearer` keys were
  already redacted. Operators: pause clients, check the old log before the
  containers are recreated, and replace keys that were sent in `X-Auth-Token`;
  follow [Upgrades](docs/INSTALL.md#upgrades) (GHSA-p86q-vcf4-fjhh).
- ZIP uploads are refused when the directory the entry limit was checked against
  is not the one the archive reader would use. Such a file could use far more
  memory than the limit allows before it was refused
  (GHSA-7hp5-gf3w-m27w).

## [0.10.0] - 2026-12-21

### Added

- Hosts that read MCP Apps global entry points can offer the Releases dashboard
  directly. The Claude Artifacts shortcut still works
  ([#72](https://github.com/ArtemD/agent-fileserver/issues/72)).

### Changed

- Update the MCP Go SDK to 1.9.1, x/crypto to 0.62.0, Caddy to 2.11.9
  and the runtime and init images to Alpine 3.25.1
  ([#69](https://github.com/ArtemD/agent-fileserver/issues/69)).

### Fixed

- Start correctly with Windows line endings in the publishing skill. Explain
  how to publish without Skills and when retries can create duplicate releases
  ([#70](https://github.com/ArtemD/agent-fileserver/issues/70)).

### Security

- Require successful Tests and Security on the exact main commit before publishing
  a GitHub release ([#73](https://github.com/ArtemD/agent-fileserver/issues/73)).
- Build the Go service with Go 1.27.5 for standard library security fixes
  ([#62](https://github.com/ArtemD/agent-fileserver/issues/62)).

## [0.9.0] - 2026-11-29

### Added

- Open the Releases dashboard from Claude's Artifacts page and pin it to the
  sidebar on eligible accounts ([#52](https://github.com/ArtemD/agent-fileserver/issues/52)).

## [0.8.0] - 2026-11-27

### Added

- Clients with MCP Skills can load the optional `publish-release` skill to
  choose an upload method, recover an interrupted publish, and report the
  link's access and expiry. Clients can also publish directly with the
  existing tools ([#51](https://github.com/ArtemD/agent-fileserver/issues/51)).

## [0.7.1] - 2026-11-27

### Fixed

- Release confirmations cover the full update and expire when the release
  changes. Owners can confirm deletion even if the access policy is damaged.
  ([GHSA-pm6w-f9pv-cpx7](https://github.com/ArtemD/agent-fileserver/security/advisories/GHSA-pm6w-f9pv-cpx7))

## [0.7.0] - 2026-11-27

### Added

- Deleting a release, removing its password and updating it in place now ask
  the user to confirm first, through MCP 2026-07-28 elicitation, so a model
  talked into it by content it read cannot do it alone. Clients: Claude shows a
  form; clients without elicitation, and earlier protocol versions, behave as
  before; see the [upgrade note](docs/INSTALL.md#upgrades)
  ([#49](https://github.com/ArtemD/agent-fileserver/issues/49)).

## [0.6.1] - 2026-11-27

### Fixed

- `server/discover` and `initialize` now advertise the MCP Apps extension
  (`io.modelcontextprotocol/ui`). From MCP 2026-07-28 a client treats an
  extension the server does not list as unsupported, so clients that follow that
  rule may not have shown the release, releases and upload panels. The
  sessionless 2026-07-28 protocol is now tested in Go and live through Caddy.
  No client changes are required
  ([#47](https://github.com/ArtemD/agent-fileserver/issues/47)).

### Security

- The Go service image is built with Go 1.27.4, which fixes an HTTP/1 server
  crash in `net/http` (GO-2026-6859) that a crafted request could trigger. The
  normal rebuild during an upgrade picks it up; nothing else changes
  ([#46](https://github.com/ArtemD/agent-fileserver/issues/46)).

## [0.6.0] - 2026-11-06

### Security

- Operators: stop both containers and keep a full data backup before upgrading.
  Release updates use immutable content versions selected during authorization;
  existing URLs remain unchanged. Follow the
  [upgrade and rollback steps](docs/INSTALL.md#upgrades)
  ([GHSA-2qfg-m2gw-79hp](https://github.com/ArtemD/agent-fileserver/security/advisories/GHSA-2qfg-m2gw-79hp)).

### Fixed

- Downloads finish building before returning success, so concurrent updates or
  deletions cannot produce an incomplete successful archive. Upload cancellation
  accurately describes uncertain publication and preserves the complete request
  for retry. Upload completion messages use the MCP Apps content array expected
  by hosts. No client changes are required
  ([#35](https://github.com/ArtemD/agent-fileserver/issues/35)).
- Release notes point to the full upgrade procedure and required backups
  instead of a standalone rebuild command
  ([#36](https://github.com/ArtemD/agent-fileserver/issues/36)).

## [0.5.2] - 2026-11-05

### Fixed

- Visitors who cancel the password prompt of a protected release, open an
  unknown or expired link, or hit the visitor sign-in limits now get a short,
  readable HTML page instead of a raw JSON API error. Status codes and the
  browser's password prompt are unchanged; nothing to do on upgrade
  ([#34](https://github.com/ArtemD/agent-fileserver/issues/34)).

## [0.5.1] - 2026-11-03

### Changed

- The service image and the one-shot `init` container run on Alpine 3.24.3
  (was 3.24.2). The upgrade is the usual rebuild; nothing else to do
  ([#14](https://github.com/ArtemD/agent-fileserver/pull/14),
  [#15](https://github.com/ArtemD/agent-fileserver/pull/15),
  [#33](https://github.com/ArtemD/agent-fileserver/issues/33)).

## [0.5.0] - 2026-11-03

### Added

- Accounts. Every key belongs to an account, and a key sees and manages only
  its account's releases: `list_releases` and its totals show only them, and
  `release_info`, `download_release`, `delete_release`, the password tools,
  `set_expiry` and updates with `token` (also through `begin_upload` and
  `upload_from_computer`) answer `release not found` for another account's
  release, the same as for an unknown token. Give a teammate a key in their own
  account so they can publish without seeing or touching yours.
  `server_info` reports `account`, and `token list` shows each key's account.
  Release links themselves are unchanged and stay public (or
  password-protected) for anyone who has them
  ([#32](https://github.com/ArtemD/agent-fileserver/issues/32)).

### Changed

- `token create` requires `--account NAME`. Operators: add `--account owner`
  to scripts that create your own keys, and use a new account name for anyone
  else. Existing keys and releases are in account `owner` and keep working
  with no migration; nothing changes for clients. If someone else already has
  a key, it is in `owner` and still manages your releases: give them a key in
  their own account and revoke the old one. Steps, checks and rollback:
  [Upgrading to the release with accounts](docs/INSTALL.md#upgrades)
  ([#32](https://github.com/ArtemD/agent-fileserver/issues/32)).

## [0.4.2] - 2026-11-03

### Fixed

- Panels are usable by touch. On phones and tablets every button, field and
  menu in the release card, the releases dashboard and the upload panel is now
  at least 44px (they were 25 to 32px, the dashboard's row buttons the
  smallest), the dashboard's row buttons sit further apart, and the filter and
  sort fields use 16px text so iOS no longer zooms the page when they are
  tapped. Desktop sizes are unchanged. Nothing to do for clients or operators
  ([#31](https://github.com/ArtemD/agent-fileserver/issues/31)).

## [0.4.1] - 2026-11-02

### Fixed

- Release URLs follow the current domain. Every `url` in MCP results is now
  built from `FSERVER_BASE_URL` (that is, `FSERVER_DOMAIN`) when the result is
  sent, not taken from the value stored at publish time, so after a domain
  change old releases stop reporting the old host (and the panels, which
  open only links on the current domain, show them again). The `url` field and the
  manifest format are unchanged and no migration runs; operators who change the
  domain should keep the old hostname pointed at the server while old links are
  still in use ([#26](https://github.com/ArtemD/agent-fileserver/issues/26)).
- Panels report their content height. They sent the iframe's own height
  (`scrollHeight` of the root, which is never below the viewport), so a host
  could grow a panel but never shrink it, and they resent the same size on
  every layout change. They now measure the content like the ext-apps SDK and
  send `ui/notifications/size-changed` only when the size changed and only after
  the handshake. Nothing to do for clients or operators
  ([#28](https://github.com/ArtemD/agent-fileserver/issues/28)).
- The releases dashboard fits a phone. Below 700px each release is a card
  (name and token, then size, access, date and expiry, then the buttons)
  instead of a six-column table that hid Expires and the buttons behind a
  sideways scroll in the Claude mobile app. Nothing to do for clients or
  operators ([#30](https://github.com/ArtemD/agent-fileserver/issues/30)).

## [0.4.0] - 2026-11-02

### Added

- Panels in the chat (MCP Apps). Claude and other hosts that support MCP Apps
  show an interactive panel next to some results; other clients get the same
  text results as before. A release card for `publish_files`,
  `publish_archive`, `release_info`, `set_expiry`, `set_password` and
  `remove_password` shows the link with copy and open buttons, access, size
  and expiry, with buttons to keep the release 30 days, 1 year or forever
  ([#23](https://github.com/ArtemD/agent-fileserver/issues/23)). A dashboard for `list_releases` shows totals and every release,
  sorts and filters them, and keeps or deletes a release (delete needs a
  second click) ([#24](https://github.com/ArtemD/agent-fileserver/issues/24)).
- `upload_from_computer`: opens a drop zone in the chat where you pick a file
  from your own computer. The panel hashes it, gets a one-time ticket from
  `begin_upload`, uploads it with a progress bar and tells the agent the URL
  ([#25](https://github.com/ArtemD/agent-fileserver/issues/25)).

### Changed

- `PUT /_upload` answers CORS (`OPTIONS` preflight, `Access-Control-Allow-Origin: *`,
  no credentials) and no longer refuses requests with a foreign `Origin`, so
  the upload panel can send the file from the host's sandbox. The one-time
  ticket stays the only credential, management keys stay refused there, and
  `/mcp` keeps its strict origin check ([#25](https://github.com/ArtemD/agent-fileserver/issues/25)).
- The service image embeds the panels from `ui/`; rebuild the image when you
  upgrade, as usual ([#23](https://github.com/ArtemD/agent-fileserver/issues/23)).

## [0.3.0] - 2026-11-02

### Added

- Releases expire. New releases are deleted automatically after 60 days
  unless the agent passes `expires_in_days` (1 to 3650, or 0 for never) to
  `publish_files`, `publish_archive` or `begin_upload`. The new `set_expiry`
  tool changes or removes the expiry later. Every release view shows
  `expires_at` (`null` for never), publish results carry a `notice` that says
  when the release goes and how to keep it, and `server_info` reports
  `default_expiry_days`. Visitors get 404 from the moment a release expires; a
  sweeper deletes it within 10 minutes. Operators set the default with
  `FSERVER_DEFAULT_EXPIRY_DAYS` (0 turns the default expiry off). Releases
  published before this version have no expiry: upgrading deletes nothing
  ([#19](https://github.com/ArtemD/agent-fileserver/issues/19)).
- Update a release in place: pass `token` of an existing release to
  `publish_files`, `publish_archive` or `begin_upload` and the new content
  replaces the old atomically under the same URL. The visitor password,
  label and expiry are kept unless the call sets new ones; `updated_at` shows
  when ([#20](https://github.com/ArtemD/agent-fileserver/issues/20)).
- `server_info` has a `disk` block: free and total bytes, free inodes, the
  reserve, and the largest file and archive upload that fit right now
  ([#21](https://github.com/ArtemD/agent-fileserver/issues/21)).
- `list_releases` reports `count`, `total_bytes`, `truncated` and
  `expiring_within_7_days` over all releases ([#22](https://github.com/ArtemD/agent-fileserver/issues/22)).

### Changed

- `list_releases` returns an object instead of an array; the releases are in
  its `releases` field. Clients that read the array must read `.releases`
  ([#22](https://github.com/ArtemD/agent-fileserver/issues/22)).
- Public releases are served with `Cache-Control: public, no-cache` instead
  of `public, max-age=3600`, so browsers and caches revalidate and show an
  update at once ([#20](https://github.com/ArtemD/agent-fileserver/issues/20)).
- `publish_files`, `publish_archive` and `begin_upload` are annotated as
  destructive, because with `token` they replace content ([#20](https://github.com/ArtemD/agent-fileserver/issues/20)).

## [0.2.0] - 2026-11-01

### Added

- `begin_upload` MCP tool and ticket-only `PUT /_upload`: publish files and
  site archives up to 1 GiB (configurable) by sending raw bytes from a shell
  with a one-time, 30-minute ticket, so the management key never leaves the
  MCP connector ([#10](https://github.com/ArtemD/agent-fileserver/issues/10)).
- Builds are stamped with their version. Compose passes `FSERVER_VERSION` (set
  by `scripts/exe-dev-up.sh` and the documented upgrade command from
  `git describe`) into the image, and `server_info` returns `version`
  ([#16](https://github.com/ArtemD/agent-fileserver/issues/16)).
- This changelog, and release notes taken from it
  ([#16](https://github.com/ArtemD/agent-fileserver/issues/16)). A release can
  also be cut by running the Release workflow on `main` with a version, which
  creates the tag after the tests pass
  ([#17](https://github.com/ArtemD/agent-fileserver/issues/17)).
- Every error response, over HTTP and MCP, carries a `hint` with the next step
  for the agent, and archive and publisher refusals name the offending `entry`
  and the `reason` ([#11](https://github.com/ArtemD/agent-fileserver/issues/11)).
- xz, zstd, bzip2, 7z, rar, lzip and lz4 uploads are recognised and refused as
  `unsupported archive format`, naming the detected format
  ([#12](https://github.com/ArtemD/agent-fileserver/issues/12)).

### Changed

- A release made from a single `index.html` reports the release root
  (`/TOKEN/`) as its `url`. Tool descriptions and docs now say that single
  files are served with their content type and that a lone `index.html` is a
  one-page website ([#13](https://github.com/ArtemD/agent-fileserver/issues/13)).
- Archive refusals are typed: `unsafe archive entry`, `malformed archive` and
  `unsupported archive format` replace `malformed or unsafe upload archive`.
  Clients matching the old string must switch to the new ones
  ([#11](https://github.com/ArtemD/agent-fileserver/issues/11)).
- Tool descriptions say which archive format to use: tar.gz or ZIP for text,
  plain tar or `zip -0` for already-compressed media
  ([#12](https://github.com/ArtemD/agent-fileserver/issues/12)).

### Fixed

- Flat tar and tar.gz archives (files at the top level, or `./` entries as
  written by `tar -C dir .`) were always refused; they now publish like ZIP
  archives ([#11](https://github.com/ArtemD/agent-fileserver/issues/11)).

## [0.1.0] - 2026-10-30

### Added

- First release: a single-owner static file publisher managed only through
  remote MCP, running as Docker Compose with Caddy in front of a networkless
  Go service. Publishing of files and ZIP/tar/tar.gz sites, optional visitor
  passwords, per-agent keys administered from the host, and hardened
  containers.

[Unreleased]: https://github.com/ArtemD/agent-fileserver/compare/v0.17.1...HEAD
[0.17.1]: https://github.com/ArtemD/agent-fileserver/compare/v0.17.0...v0.17.1
[0.17.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.16.0...v0.17.0
[0.16.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.15.0...v0.16.0
[0.15.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.14.0...v0.15.0
[0.14.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.13.0...v0.14.0
[0.13.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.12.0...v0.13.0
[0.12.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.11.0...v0.12.0
[0.11.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.10.2...v0.11.0
[0.10.2]: https://github.com/ArtemD/agent-fileserver/compare/v0.10.1...v0.10.2
[0.10.1]: https://github.com/ArtemD/agent-fileserver/compare/v0.10.0...v0.10.1
[0.10.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.7.1...v0.8.0
[0.7.1]: https://github.com/ArtemD/agent-fileserver/compare/v0.7.0...v0.7.1
[0.7.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.6.1...v0.7.0
[0.6.1]: https://github.com/ArtemD/agent-fileserver/compare/v0.6.0...v0.6.1
[0.6.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.5.2...v0.6.0
[0.5.2]: https://github.com/ArtemD/agent-fileserver/compare/v0.5.1...v0.5.2
[0.5.1]: https://github.com/ArtemD/agent-fileserver/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.4.2...v0.5.0
[0.4.2]: https://github.com/ArtemD/agent-fileserver/compare/v0.4.1...v0.4.2
[0.4.1]: https://github.com/ArtemD/agent-fileserver/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/ArtemD/agent-fileserver/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/ArtemD/agent-fileserver/releases/tag/v0.1.0
