---
name: publish-release
description: "Publish or update a static site, archive, or file with Agent Fileserver. Choose an upload method, recover an interrupted publish, and share the link with its access and expiry."
---

# Publish with Agent Fileserver

Use this workflow when the user asks to publish a file or site, update a shared
release, or recover an interrupted publish.

## Choose the publishing method

- For a few small files whose contents you have, use `publish_files`. A single
  `index.html` gives the user a site at the release root.
- For a small ZIP, tar, or tar.gz site whose actual bytes fit in the tool call,
  use `publish_archive`.
- For a file only the user can access, offer `upload_from_computer` when the
  client can show the upload panel. Ask the user to choose the file there. The
  panel opens before anything is published.
- For a large file with an approved way to transfer its bytes, use
  `begin_upload`. The ticket starts the transfer workflow. If the client has
  neither the file bytes nor an upload panel, explain what the user needs to
  supply or suggest a client with the upload panel.

Leave out any option you do not want to set: an empty `password`, `token` or
`filename` is refused.

New releases are public unless the publish includes a visitor password. If
the intended audience is unclear, ask before publishing. Keep management
keys and upload tickets out of chat. When updating a shared release, use its
existing token. For a single-file release, use the same filename to keep
the exact link.

## Recover an interrupted publish

Retry within 24 hours of the first attempt using the same agent key,
`idempotency_key`, file bytes, and publish options. After 24 hours or with
another agent key, even in the same account, a retry can create a duplicate.
Check `list_releases` and, if needed, `release_info` first. Do the same if
the outcome is unclear. A list marked `"incomplete": true` does not prove
that a release is absent: if `release_info` with its token does not show it,
ask the server owner before publishing again. For a ticket upload, call `begin_upload`
again for a fresh ticket using those same inputs. In the upload panel, use
**Try again** to keep the original file and settings.

Retrying an update with the same inputs does not ask the user again and never
publishes a second time. If it reports that the earlier result is not
available, check `list_releases` and `release_info`, and use a new
`idempotency_key` only if the update is still needed.

## Share the result

Wait for the release result. Use its `url`, `protected`, and `expires_at`
fields to tell the user the link, whether it needs a visitor password, and
when it expires. A null `expires_at` means the link has no scheduled expiry.
Use the returned date even when the user never set an expiry. For a change
to an existing link's expiry, use `set_expiry` when the user asks for it.

## Expiry and deletion

Expiry stops the link: visitors get 404. It does not delete anything unless
the release's `after_expiry` is `delete`. A kept release shows `expired: true`
and `set_expiry` with `after_expiry` `keep` makes it work again with the same
URL, content and password. If `after_expiry` is `delete`, tell the user that
the files are removed permanently at `expires_at`.

Only choose `after_expiry` `delete`, or call `delete_release`, when the user
explicitly asks for it. Never delete expired releases as cleanup or to free
space on your own.
