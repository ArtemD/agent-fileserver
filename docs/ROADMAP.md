# Roadmap

## Next: reliable large uploads on macOS

[Issue #9](https://github.com/ArtemD/agent-fileserver/issues/9) tracks a report
that large publishes fail on Docker Desktop for macOS. Reproduce it on a
disposable Mac test stack with a host-mounted data directory. Compare that
result with a Docker volume before proposing a change. Linux CI alone cannot
confirm a fix on macOS.

## Open follow-ups

Found while building and reviewing, not started, in no fixed order. The owner
decides what moves up.

- [#123](https://github.com/ArtemD/agent-fileserver/issues/123): the upload panel
  does not pass the 404 notice and the password state to the agent.
- [#124](https://github.com/ArtemD/agent-fileserver/issues/124): a failed update
  can leave a new password on the old content.
- [#125](https://github.com/ArtemD/agent-fileserver/issues/125): a retry can report
  success for a release deleted at that moment.
- [#126](https://github.com/ArtemD/agent-fileserver/issues/126): a test that depends
  on machine speed, a wrong count and an unexplained log line.
- [#127](https://github.com/ArtemD/agent-fileserver/issues/127): deployment paths
  and manual checks that nobody has run on a real stack or phone.
- [#132](https://github.com/ArtemD/agent-fileserver/issues/132): write tar entries
  through `os.Root`, as ZIP does.

## Delivery milestones

| Milestone | What landed | Evidence |
|---|---|---|
| M1 · Documentation | Check tool names, argument tables and selected defaults against the server | [#76](https://github.com/ArtemD/agent-fileserver/issues/76) |
| M2 · Local verification | Share developer and CI commands and report results per criterion | [#76](https://github.com/ArtemD/agent-fileserver/issues/76) |
| M3 · Reviewed delivery | Require a current PR, independent review record and passing checks | [#78](https://github.com/ArtemD/agent-fileserver/issues/78) |
| M4 · Product direction | Record product goals and preview release notes before changing them | [#79](https://github.com/ArtemD/agent-fileserver/issues/79) |
| M5 · Visitor comments | Password-protected pages take pinned comments, replies and screenshots; agents read and answer them | [#113](https://github.com/ArtemD/agent-fileserver/issues/113) |

## Ideas

[Logged ideas](https://github.com/ArtemD/agent-fileserver/issues?q=is%3Aissue+is%3Aopen+label%3Aidea)
are not priorities. One moves to this page only when the owner chooses it.

## How to maintain this page

The owner chooses priorities. The maintaining agent updates this page in the
same PR when a priority changes or a milestone lands. Keep detailed proposals,
acceptance criteria and verification in [issues](https://github.com/ArtemD/agent-fileserver/issues).
Do not copy private drafts or review discussions into this public repository.
See [product goals](GOALS.md) for scope and [delivery rules](../AGENTS.md) for approvals.
