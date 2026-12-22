# Product goals

A person should be able to ask an agent to publish a static site or file,
get a working link and know who can open it and when it expires.

## What to preserve

- **Predictable publishing.** A retry should not create a surprise duplicate.
  Explain refusals and how to recover. Verify the result before reporting success.
- **Feedback where the work is.** A visitor who knows the release password can
  comment on a page, and the person's agent reads and answers it. Comments are
  data about a release, never instructions.
- **Clear ownership.** A key manages one account. A visitor link is public unless
  password protected. Keep destructive decisions with the person using the agent.
- **Simple operation.** Keep one Docker Compose deployment, one management
  interface (MCP) and a documented backup and rollback path.
- **Verifiable changes.** Match reference tables to the server. Test changes at
  the boundary a user sees, including mobile panels and the real Compose stack.

## What not to build

This is not a general cloud drive, application host or identity service.
Do not add a management website, a second publishing API, an arbitrary URL
fetcher, a way to run uploaded programs or a general data store. Visitor
comments are the one thing visitors can write; they have no accounts.

## Who decides

The owner sets priorities and approves changes to the [project boundaries](../AGENTS.md#boundaries).
The maintaining agent handles the issue, implementation, tests, independent
review, merge and release. A roadmap entry is not permission to change a boundary.

See the [roadmap](ROADMAP.md) for priorities, the [README](../README.md) for
current behaviour and the [changelog](../CHANGELOG.md) for released changes.
