# mdart

Minimal, self-hosted markdown publishing: one small Go binary turns a Markdown
file into a rendered web page at an **unguessable** `/p/<id>` link (with raw
markdown at `/p/<id>/raw`). Anyone with the link can read it by default; an
optional **per-document password** gates it. Driven by an agent (CLI + REST API
+ [skill](skills/mdart/SKILL.md)), not a UI. GPL-3.0.

## Set it up with an AI agent

Paste the block below to your coding agent (Claude Code, Cursor, …) and it will
deploy mdart on your own server:

> Deploy [mdart](https://github.com/sethforprivacy/mdart) for me. It
> is a single static Go binary (image `ghcr.io/sethforprivacy/mdart`) that
> publishes Markdown as web pages at unguessable `/p/<id>` links with an optional
> per-document password. On my server: (1) run the container with
> `MDART_API_TOKEN` and `MDART_COOKIE_SECRET` set to fresh
> `openssl rand -hex 32` values and `/data` on a persistent volume; (2) put it
> behind an HTTPS reverse proxy (Caddy/Traefik/nginx) on my domain and point DNS
> at it; (3) confirm `https://<my-domain>/healthz` returns `{"ok":true}`;
> (4) install the `mdart` CLI, write `MDART_URL` + `MDART_TOKEN` to
> `~/.config/mdart/env` (chmod 600), and install the agent skill from
> `skills/mdart/SKILL.md`; (5) publish a test file and confirm the link renders.
> Never commit secrets.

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
management CLI (`publish` / `list` / `get` / `update` / `delete` / `password` /
`rotate` / `cleanup`). Run `mdart -h` or `mdart <cmd> -h` for the full surface.
Configuration is via the `MDART_*` environment variables shown in
[docker-compose.yaml](docker-compose.yaml).

## Security model & caveats

- **Not end-to-end encrypted:** the server stores markdown in cleartext in
  SQLite (`0600`). The optional password gate hides documents from casual
  readers, not from the host.
- **Capability URLs:** unguessable `/p/<id>` links can still end up in
  reverse-proxy access logs, browser history, or chat unfurlers. Use
  `mdart rotate <id>` if a link leaks.
- **HTTPS required:** unlock cookies default to `Secure`
  (`MDART_COOKIE_SECURE=true`); only disable that for local HTTP testing.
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

## License

GPL-3.0 — see [LICENSE](LICENSE).
