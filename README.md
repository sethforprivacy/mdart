# mdart

Minimal. Lightweight. Open source. Self-hosted.

`mdart` makes markdown publishing agentic and easy: one small Go binary turns a Markdown
file into a rendered web page at an **unguessable** `/p/<id>` link (with raw
markdown at `/p/<id>/raw` and plain text at `/p/<id>/text`). Anyone with the link
can read it by default; an optional **per-document password** gates it. Every
content change creates an immutable version that can be inspected or restored,
and the reader page has an Export menu for Markdown, plain text, and PDF (via the
browser's print dialog — no PDF renderer on the server).

Driven by an agent (MCP server + CLI + REST API + [skill](skills/mdart/SKILL.md)), not an editor UI.

## Set it up with an AI agent

Paste the block below to your coding agent (Pi, Hermes, Claude Code, Cursor, …) and it will
deploy mdart on your own server:

> Deploy [mdart](https://github.com/sethforprivacy/mdart) for me. It
> is a single static Go binary (image `ghcr.io/sethforprivacy/mdart`) that
> publishes Markdown as web pages at unguessable `/p/<id>` links with an optional
> per-document password. On my server: (1) run the container with
> `MDART_API_TOKEN` and `MDART_COOKIE_SECRET` set to fresh
> `openssl rand -hex 32` values, `MDART_BASE_URL` set to the public URL
> (`https://<my-domain>`), and `/data` on a persistent volume; (2) put it
> behind an HTTPS reverse proxy (Caddy/Traefik/nginx) on my domain and point DNS
> at it; (3) confirm `https://<my-domain>/healthz` returns `{"ok":true}` and
> `https://<my-domain>/readyz` returns `{"ok":true}` with the database
> reachable;
> (4) connect the agent to the mdart MCP server at
> `https://<my-domain>/mcp` with `Authorization: Bearer <MDART_API_TOKEN>` and
> install the agent skill from `skills/mdart/SKILL.md` (optionally also install
> the `mdart` CLI and write `MDART_URL` + `MDART_TOKEN` to
> `~/.config/mdart/env`, chmod 600, as a fallback); (5) publish a test file
> through the MCP server and confirm the link renders. Never commit secrets.

## Quick start

```sh
docker run -d --name mdart \
  -e MDART_API_TOKEN="$(openssl rand -hex 32)" \
  -e MDART_COOKIE_SECRET="$(openssl rand -hex 32)" \
  -e MDART_BASE_URL="https://md.example.com" \
  -v mdart-data:/data \
  -p 127.0.0.1:8080:8080 \
  ghcr.io/sethforprivacy/mdart:latest
```

Put it behind an HTTPS reverse proxy on your domain, save `MDART_URL` and
`MDART_TOKEN` to `~/.config/mdart/env` (chmod `600`, auto-loaded by the CLI),
then publish:

```sh
mdart publish lesson.md                 # -> https://md.example.com/p/<id>
mdart publish --title "Notes" lesson.md # override inferred H1/filename title
mdart list
```

`mdart` is the server (`serve`), container healthcheck (`health`), and
management CLI (`publish` / `list` / `get` / `versions` / `restore` / `export` /
`update` / `delete` / `password` / `rotate` / `cleanup`). Run `mdart -h` or
`mdart <cmd> -h` for the full surface.
Configuration is via the `MDART_*` environment variables shown in
[docker-compose.yaml](docker-compose.yaml). `MDART_BASE_URL` is required:
without it the URLs mdart prints and returns are relative, which agents and
`mdart get` cannot use, so `serve` refuses to start.

## Versions, restore, and exports

An update that changes a document's title or Markdown appends an immutable
revision (`version` 1, 2, 3, …); metadata-only changes such as password or TTL
do not create a version. `docs` holds the current head, and restoring an old
version copies it into a new head revision — history is never rewritten, and
password/expiry stay as they are now. Existing databases are migrated
automatically on startup with the current document backfilled as version 1.

```sh
mdart versions <id>                     # list revisions, newest first
mdart get --version 2 --content <id>    # read a historical snapshot
mdart restore <id> 1                    # restore version 1 as a new head version
mdart update --base-version 2 <id> file.md  # fail with 409 if the head moved
```

Management API routes: `GET /api/v1/docs/{id}/versions`,
`GET /api/v1/docs/{id}/versions/{version}`, `POST /api/v1/docs/{id}/restore`,
and `GET /api/v1/docs/{id}/text`. `PUT /api/v1/docs/{id}` accepts an optional
`baseVersion` and returns `409` when it is stale. `mdart export --format md|txt
[-o FILE] <id>` downloads Markdown or plain text; Markdown is also at
`/p/<id>/raw`, plain text at `/p/<id>/text` (both honor the password gate and
take `?download=1` for an attachment). PDF export is the **Export → PDF (print)**
button on the reader page, which opens the browser's print/save-as-PDF dialog
with print CSS — intentionally no server-side PDF engine.

## Connect an agent over MCP

mdart serves an [MCP](https://modelcontextprotocol.io) endpoint at
`https://md.example.com/mcp` (Streamable HTTP, stateless JSON responses), so
agents can publish and manage documents without installing a client binary on
the host. It uses the same `Authorization: Bearer` token as the management API
(`MDART_API_TOKEN`). Make sure your HTTPS reverse proxy forwards `/mcp`.

### OIDC sign-in (optional)

Set `MDART_OIDC_ISSUER` to an OIDC issuer URL and `/mcp` also accepts JWT access
tokens from that provider, so browser-based MCP clients can sign in instead of
pasting `MDART_API_TOKEN`. The static token keeps working. `MDART_OIDC_AUDIENCE`
is a comma-separated list of accepted `aud` values; it defaults to
`<MDART_BASE_URL>/mcp`, which is also the resource advertised in the metadata.

mdart serves `/.well-known/oauth-protected-resource/mcp` (and the bare prefix),
names the issuer, and verifies tokens with the issuer's JWKS: signature, `iss`,
`aud`, `exp`, and a non-empty `sub`. Tokens must be RFC 9068 access tokens
(`typ: at+jwt`); an ID token is rejected, so the client-id fallback below only
works with IdPs that mint access tokens. Every valid token has full management
access — there is no per-user ownership yet.

With `MDART_OIDC_ISSUER` set the static token is optional: leave it unset and
`/mcp` is JWT-only, while the REST API and CLI (which need the static token)
answer that no API token is configured. The issuer must be reachable at startup
— mdart exits if discovery fails, so an IdP outage also stops document reads
until it recovers.

Pocket ID: enable **APIs** and **Client ID metadata documents**, add an API whose
resource URI is `https://md.example.com/mcp`, allow the clients' metadata URLs,
and grant them access to that API. Other IdPs work if they can put a resource
URI in `aud`; if they only emit the client id, list it in `MDART_OIDC_AUDIENCE`.

Forward `/.well-known/oauth-protected-resource*` through the reverse proxy, or
clients cannot discover the issuer.

### Open-source harnesses

These examples assume `MDART_API_TOKEN` is available in the harness's
environment or secret store.

Pi (`~/.pi/agent/mcp.json`):

```json
{
  "mcpServers": {
    "mdart": {
      "url": "https://md.example.com/mcp",
      "headers": { "Authorization": "Bearer ${MDART_API_TOKEN}" }
    }
  }
}
```

Hermes (`~/.hermes/config.yaml`):

```yaml
mcp_servers:
  mdart:
    url: "https://md.example.com/mcp"
    headers:
      Authorization: "Bearer ${MDART_API_TOKEN}"
```

OpenCode (`~/.config/opencode/opencode.json` or project `opencode.json`):

```json
{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "servers": {
      "mdart": {
        "type": "remote",
        "url": "https://md.example.com/mcp",
        "oauth": false,
        "headers": { "Authorization": "Bearer {env:MDART_API_TOKEN}" }
      }
    }
  }
}
```

### Other clients

Claude Code:

```sh
claude mcp add --transport http mdart https://md.example.com/mcp \
  --header "Authorization: Bearer $MDART_API_TOKEN"
```

Cursor (`~/.cursor/mcp.json`):

```json
{
  "mcpServers": {
    "mdart": {
      "url": "https://md.example.com/mcp",
      "headers": { "Authorization": "Bearer <MDART_API_TOKEN>" }
    }
  }
}
```

Codex (`~/.codex/config.toml`):

```toml
[mcp_servers.mdart]
url = "https://md.example.com/mcp"
bearer_token_env_var = "MDART_API_TOKEN"
```

Any client that speaks Streamable HTTP and sends an `Authorization` header works
the same way. Tools mirror the management API and CLI: `publish_document`,
`list_documents`, `get_document` (optional `version`), `list_document_versions`,
`update_document` (optional `base_version`), `restore_document_version`,
`set_document_password`, `rotate_document`, `delete_document`, and
`cleanup_documents`. Markdown is passed as text (the agent reads files locally),
and the server's instructions and tool descriptions carry the publishing
conventions. Clients that cannot
send custom headers (such as claude.ai custom connectors) are not supported
yet; they need OAuth/OIDC.

## Storage

mdart stores documents and their immutable `revisions` in SQLite at `MDART_DB`
(WAL, one writer) unless `MDART_DB_BACKEND=postgres` and
`MDART_DATABASE_URL` are set. The Postgres schema is created on startup; there
is no migration from an existing SQLite file. Existing SQLite/Postgres
databases get the `revisions` table and `docs.version` column automatically,
with current documents backfilled as version 1. Rotating or deleting a document
moves/removes its revisions; metadata-only updates do not add versions. Either
backend stores markdown in cleartext.

The Postgres contract test runs only when `MDART_TEST_DATABASE_URL` is set and
the database name ends in `_test` (it refuses otherwise); it truncates the
`docs` table, so point it at a throwaway database.

`/healthz` answers as long as the process is up; `/readyz` returns 503 when the
store is unreachable, so wire that (or `mdart health -ready`) to readiness
probes. `/metrics` serves Prometheus text with request, view, unlock-attempt and
document counters; it is public and never contains document ids. `mdart_documents`
counts table rows, so it includes expired documents until the next sweep.

## Security model & caveats

- **Not end-to-end encrypted:** the server stores markdown in cleartext in
  SQLite (file mode `0600`) or Postgres, including every historical revision.
  The optional password gate hides documents (and their exports) from casual
  readers, not from the host. This is intended as this is meant to be
  self-hosted where you trust the data store.
- **Capability URLs:** unguessable `/p/<id>` links can still end up in
  reverse-proxy access logs, browser history, or chat unfurlers. Use
  `mdart rotate <id>` if a link leaks.
- **HTTPS required:** unlock cookies default to `Secure`
  (`MDART_COOKIE_SECURE=true`); only disable that for local HTTP testing.
- **MCP endpoint:** `/mcp` uses the same management bearer token as `/api/v1`
  and exposes the full management surface, including destructive delete/rotate/
  cleanup tools. Keep it behind HTTPS, give the token only to trusted agents,
  and forward `/mcp` through the reverse proxy.
- **Session & brute-force limits:** unlock cookies expire server-side after 24h
  and are immediately invalidated when a document's password changes. `mdart`
  caps Argon2id concurrency and rate-limits `/unlock` in-memory; reverse-proxy
  rate limiting is still recommended on public deployments. Behind a reverse
  proxy set `MDART_TRUST_PROXY=true` (or `-trust-proxy`) so the limiter keys on
  the client IP from `X-Forwarded-For` (rightmost entry, as appended by Traefik,
  Caddy, nginx, HAProxy) or `X-Real-IP`; leave it off when mdart is reachable
  directly so those headers cannot be spoofed.
- **Expiry:** expired documents return 404 immediately and are purged by a
  background hourly sweeper (`MDART_SWEEP_INTERVAL`, `0` disables) or on demand
  via `mdart cleanup --expired`.

## Releases

Releases use SemVer tags (`v0.1.0`, `v0.2.0`, ...). Tagged builds publish
`ghcr.io/sethforprivacy/mdart:<version>` and `ghcr.io/sethforprivacy/mdart:v<version>`
images, and attach Linux/macOS (amd64/arm64) `mdart` binaries plus
`checksums.txt` to the GitHub release. `latest` tracks `main`.

CLI users can also install a tagged release with Go:

```sh
go install github.com/sethforprivacy/mdart/cmd/mdart@v0.1.0
```

## Development

The Postgres backend is exercised only when `MDART_TEST_DATABASE_URL` is set
and names a `_test` database (it refuses otherwise); the suite truncates its
`docs` table, so use a throwaway database:

```sh
docker run -d --rm --name mdart-pg -p 5432:5432 \
  -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=mdart_test postgres:17-alpine
export MDART_TEST_DATABASE_URL=postgres://postgres:postgres@127.0.0.1:5432/mdart_test?sslmode=disable
```

Without it those tests skip and coverage drops by a few points.

Run `sh scripts/ci-test.sh` to vet the code, run the full test suite with
cross-package coverage, and enforce the CI coverage floor (80%). The same
script runs in the PR and image-publish workflows.

## License

GPL-3.0 — see [LICENSE](LICENSE).
