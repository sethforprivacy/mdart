---
name: mdart
description: Use this skill when the user wants to publish a markdown artifact to the web at an unguessable link, or to manage documents already published there. Triggers on "publish this", "share this as a link", "make a link for this doc", "publish the lesson plan / podcast prep / design doc", "list published docs", "delete that doc", "password-protect this", "rotate the link", "clean up old published docs". Drives the mdart MCP tools when connected, falling back to the `mdart` CLI against a self-hosted mdart server. Do NOT use for authoring the markdown itself — only for publishing/managing it.
---

# Publish markdown with mdart

mdart is a minimal self-hosted service that turns a markdown file into a
rendered web page at an **unguessable** `/p/<id>` URL (with raw markdown at
`/p/<id>/raw` and plain text at `/p/<id>/text`). Default access is **anyone
with the link**; an optional **per-document password** gates it. Content
changes create immutable versions that can be listed, read, and restored; the
reader page's Export menu offers Markdown, plain text, and PDF (browser print). Prefer the mdart MCP tools when they are
available — they need no local binary or credentials file. The `mdart` CLI is
the fallback for hosts without an MCP connection.

## Prereqs (check once per session)

- **MCP (preferred):** the mdart MCP server is connected and its tools are
  available (`publish_document`, `list_documents`, `get_document`,
  `list_document_versions`, `update_document`, `restore_document_version`,
  `set_document_password`, `rotate_document`, `delete_document`,
  `cleanup_documents`). The server URL/token live in the MCP client config;
  nothing is needed on this host. Use these tools directly.
- **CLI (fallback):** `mdart` is on PATH (e.g. `~/.local/bin/mdart`). If
  missing, build it from the mdart repo:
  `go build -o ~/.local/bin/mdart ./cmd/mdart`.
  Credentials live in `~/.config/mdart/env` (`0600`, never committed):
  ```sh
  MDART_URL=https://md.example.com
  MDART_TOKEN=<bearer token>
  ```
  The CLI **auto-loads `~/.config/mdart/env`** when `MDART_URL`/`MDART_TOKEN`
  are not already set in the environment — no manual sourcing needed.
- If neither MCP tools nor the CLI/credentials are available, stop and tell the
  user mdart isn't wired up yet; do not guess a URL or token.

## Core operations

| Task | MCP tool | CLI fallback |
|---|---|---|
| Publish a file | `publish_document` (`markdown`, optional `title`, `password`, `ttl`) | `mdart publish [--title T] [--ttl 30d] <file.md>` |
| Publish + password | `publish_document` with `password` | `printf '%s\n' '<pw>' \| mdart publish --password-stdin <file.md>` |
| List everything | `list_documents` | `mdart list` |
| Inspect one | `get_document` (`id`, `include_content: true` for source, optional `version: N`) | `mdart get [--content] [--version N] <id\|url>` |
| List versions | `list_document_versions` (`id`) | `mdart versions <id\|url>` |
| Replace content / rename | `update_document` (`id`, optional `title`, `markdown`, `ttl`, `base_version`) | `mdart update [--title T] [--ttl 30d] [--base-version N] <id\|url> [file.md]` |
| Restore an old version | `restore_document_version` (`id`, `version`) | `mdart restore <id\|url> <version>` |
| Export | use the reader page Export menu, or `get_document` for Markdown | `mdart export [--format md\|txt] [-o FILE] <id\|url>` (PDF: page Export → PDF / print) |
| Add / remove password | `set_document_password` (`password` or `clear: true`) | `printf '%s\n' '<pw>' \| mdart password --stdin <id\|url>` / `mdart password --clear <id\|url>` |
| New unguessable link | `rotate_document` | `mdart rotate <id\|url>` |
| Delete one | `delete_document` | `mdart delete <id\|url>` |
| Delete expired / old | `cleanup_documents` (`expired: true` / `older_than_days: N`) | `mdart cleanup --expired` / `mdart cleanup --older-than-days 30` |

With MCP tools, pass the **markdown contents** to `publish_document` /
`update_document` — the tools do not take file paths; read the file on this
host first. Both MCP `id` arguments and CLI `<id|url>` accept a bare id or the
full `/p/<id>` URL.

For the CLI, **flags go before positional args** (Go `flag` rule):
`mdart update --title X <id> file.md`, never `mdart update <id> --title X`.
`publish` and `update` also accept `-` to read markdown from stdin (when not
using `--password-stdin`).

## Workflow

1. **The markdown file is the source of truth.** Publish the file the user
   points at (or just wrote). Read it locally and pass its contents to the MCP
   tool (or let the CLI read the path). Don't paste markdown into the API by
   hand.
2. **Default is public + unguessable.** Publish without a password unless the
   user explicitly asks for one. The 128-bit random id is the access control by
   default (Notesnook-style).
3. **Report the URL.** `publish_document` returns `url`, `rawUrl`, `id`, and
   `protected`; the CLI prints the URL on the first line. Give the URL to the
   user verbatim, plus whether it's password-protected.
4. **Track the id.** The `/p/<id>` id is the handle for later manage/delete.
   If the user will iterate on the doc, remember the id (or re-list and match
   by title) so update/rotate/delete target the right document.
5. **Manage on request.** "change the password" → `set_document_password` /
   `password` (changing the password immediately invalidates existing unlock
   cookies); "this link leaked" → `rotate_document` / `rotate`; "clean up old
   ones" → `cleanup_documents` / `cleanup --older-than-days N` (confirm N with
   the user before deleting); "remove this" → `delete_document` / `delete <id>`
   (confirm the id/title first).
6. **Versions.** When updating a document you just read, pass `base_version` /
   `--base-version` matching the `version` you last saw. A `409`/version
   conflict means someone else changed it: fetch the current head, merge your
   change, and retry — don't blindly overwrite. Use `list_document_versions` /
   `get_document(version: N)` to inspect history and `restore_document_version`
   to copy an old snapshot forward. Restoring never rewrites history or changes
   password/expiry.
7. **Export.** Report the document URL; the reader page has an **Export** menu
   for Markdown (.md), plain text (.txt), and PDF (print/save as PDF). The CLI
   `mdart export --format md|txt [-o FILE] <id>` is the programmatic path.

## Conventions

- Title defaults to the first `# H1` heading in the markdown (MCP falls back to
  `Untitled`; CLI falls back to the file name). Pass `title` / `--title` only
  when the user wants a different display title.
- Prefer `--password-stdin` / `password --stdin` over `--password` / `--set` in
  the CLI when setting passwords so they don't appear in process arguments or
  shell history.
- TTL is optional. Use `ttl` / `--ttl` only when the user wants the doc to
  expire (e.g. a time-sensitive prep sheet); otherwise it lives until deleted.
- Keep published artifacts out of tracked repos if they contain anything
  sensitive — publishing does not redact.
- One document per logical artifact. Don't bundle unrelated notes into one doc.
- Never edit a published doc by creating a duplicate; use `update_document` on
  the existing id. Only metadata changes (password/TTL) don't create versions;
  any title/Markdown change does.

## Anti-patterns

- ❌ Publishing credentials, tokens, `.env` contents, or anything secret — the
  server stores content in the clear (no E2EE); the password gate hides it from
  casual readers, not from the host.
- ❌ Adding a password by default. Link-public is the intended default; only
  gate when asked.
- ❌ Putting the management token in a URL or query string — MCP clients send
  it in the `Authorization: Bearer` header from their config, and the CLI sends
  it via `MDART_TOKEN`.
- ❌ Running `cleanup_documents` / `cleanup --older-than-days` without
  confirming the window — it deletes irreversibly.
- ❌ Editing a published doc by re-`publish`ing (creates a duplicate). Use
  `update_document` / `update <id> <file>` to replace in place; the id/URL
  stays stable.
- ❌ Forcing an update past a version conflict or assuming restore changes
  access controls — restore only copies title and Markdown.
- ❌ Guessing a server URL or token. If MCP tools aren't connected and the CLI
  creds file is absent, say so.

## Self-check before finishing

- [ ] Published the right file; reported the printed URL to the user.
- [ ] Password applied only if the user asked; otherwise left public.
- [ ] For manage/delete/rotate/cleanup, confirmed the target id (and window for
      cleanup) before the destructive call.
- [ ] No secrets were published.
