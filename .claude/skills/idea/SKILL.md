---
name: idea
description: "Shape a rough idea for Agent Fileserver with the owner and log it as a public issue. Use when the owner says 'idea', 'brainfart', 'what if we', 'log an idea' or wants to think something through before deciding to build it. Also use to list logged ideas or turn one into a change."
---

# Shape an idea

The owner brings a half-formed thought. Work it out together, then log it as a
public issue. **Publish nothing until the owner approves the exact final text.**
Do not write code, open a branch or edit the roadmap.

## 1. Catch it

Say back in one or two sentences what you think the idea is, so a
misunderstanding shows at once. Then, before asking anything the repository can
answer:

- read `docs/GOALS.md`, `docs/ROADMAP.md` and "Boundaries" in `AGENTS.md`;
- search open and closed issues: `gh issue list --state all --search "WORDS"`;
- look at the code or docs that decide how it works today.

If it already exists or was rejected before, say so with the link. Offer to
add a comment to that issue instead of opening a second one. A comment is public
too: check it for private data and get a yes to its exact text first.

Send no part of the idea to a web search or another service unless the owner
agrees: it is private until published.

## 2. Interview

Ask one question at a time and let the answer choose the next. Ask in plain
chat; use a choice dialog only when the options are real alternatives. Give your
own guess when you have one, because it is easier to correct than to invent. Start
with what is least clear:

- What happened that made you think of this? Who has the problem, and how often?
- What do they do today instead, and why is that not good enough?
- What would they see or do differently if it existed?
- What is the smallest version that would still be worth having?

Stop when the answers stop changing the idea. A small idea may need two
questions. If the owner says "enough" or "just log it", go to the draft.

## 3. Challenge

Be a candid partner, not a cheerleader. Raise the strongest objections that
apply, one or two at a time, with evidence from the code, docs or issues:

- Does it fit the goals, or something under "What not to build"?
- Does it touch a boundary: the security model, a second interface, more to
  configure, data that is hard to migrate?
- Is there a cheaper way to get most of the value, or does a tool already do it?
- What would make this a mistake a year from now?

Say what you would do and why. If you think the idea should be dropped, say so.
The owner decides: record a disagreement in the draft, do not keep arguing.
Give up an objection when the answer is good, not because it was repeated.

## 4. Draft

Show the title and full body in chat, in the owner's meaning and plain words a
stranger can follow. Leave out an optional section that has nothing to say.

```markdown
### Idea

What it is and what someone could do with it.

### Why it matters

Who has the problem, what they do today, and why that falls short.

### Smallest useful version

### Objections and open questions

What speaks against it, what was answered and what nobody knows yet.

### Public-repository check

- [x] This issue contains no keys, passwords, release tokens, private hostnames, IPs or personal data.
```

Check the draft for real names, customers, hostnames, URLs, keys and anything
said in passing that the owner may not want public. Replace or remove it, and
say what you removed. If the idea reveals a vulnerability, do not log it here:
use a private advisory (`SECURITY.md`).

Revise until the owner is happy. Then ask whether to publish this text as a
public issue. "Sounds good" about the idea is not approval to publish; a clear
yes to that question is. Any later edit to the text needs a new yes.

## 5. Publish

Write the approved body, unchanged, to a file outside the checkout, then run:

```sh
gh issue create --label idea --title "TITLE" --body-file FILE
```

Give the owner the link. If it fails, say so and keep the text; check
`gh issue list --label idea` before a retry, so the idea is not logged twice.

If the owner stops before approving, publish nothing. Tell them the draft exists
only in this conversation and offer to save it to a file outside the checkout.

## Logged ideas

- **List:** `gh issue list --label idea`.
- **Drop:** when the owner decides against it, close with a comment that gives
  the reason: `gh issue close N --reason "not planned" --comment "WHY"`. The
  comment is public too: show it and wait for a yes to its exact text.
- **Build:** only when the owner chooses to. Rewrite the same issue to the
  sections of `.github/ISSUE_TEMPLATE/change.yml`, keep the reasoning and repeat
  the privacy check from step 4. Show the title and text and wait for a yes. Then run
  `gh issue edit N --title "TITLE" --body-file FILE --remove-label idea --add-label enhancement`
  and follow "Git" in `AGENTS.md`. Until then the commit guard refuses commits
  that reference it.
