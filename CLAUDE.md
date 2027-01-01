# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

Falcon Static Site Manager: a small Go web app that runs on shared web hosts to start/stop/reload Caddy and add/remove site blocks in the Caddyfile through a single-page dashboard. `README.md` holds the product requirements and the reference Caddyfile snippets the templates in `caddyfile.go` are based on.

## Commands

```shell
go test -race ./...                       # all tests
go test -run TestEditsMatchPython ./...   # one test
gofmt -l . && go vet ./...
CGO_ENABLED=0 go build -trimpath -o falcon-ssm .
./falcon-ssm [serve|check|hash-password]  # serve is the default: [server] host/port, 127.0.0.1:5210
```

- `first_time_install.sh` also installs `deploy/falcon-ssm.service` and `deploy/falcon-ssm-build.service` (templates with `@PLACEHOLDER@` paths) via sudo; `--no-systemd` skips it, and it is skipped if the paths contain whitespace or special characters. The unit pins `SSM_CONFIG`. The unit must not set `NoNewPrivileges=true`, because the app uses `sudo -n systemctl`.
- `config.ini` and `.env` are read from the working directory; `SSM_CONFIG` and `SSM_ENV_FILE` override the paths. For local dev, point `SSM_CONFIG` at a copy with `secure_cookies = false`, an empty `caddy_user`, and writable temp paths for `caddyfile`, `backup_dir`, `web_root`, `site_log_dir`, `log_file`.
- `.env` needs `SSM_SECRET_KEY` (>= 32 chars), `ADMIN_USERNAME` and `ADMIN_PASSWORD_HASH` (bcrypt, from `falcon-ssm hash-password`). The hash must stay in single quotes, or the `.env` parser expands its `$` signs.
- Stats in `system_info.go` read `/proc`, so CPU/memory/uptime show as unavailable on macOS; that is expected.
- There is no deploy workflow or CI. Hosts are updated by hand (see "Updating" in the README).

## Architecture

One flat `package main`, no cgo (the binary must stay static). `main.go` is the entry point; `loadServer()` wires everything together. Run a single process only: the edit lock and login throttle are in memory.

- `settings.go` — `LoadSettings()` parses `config.ini` into a `Settings` struct and reports every problem at once. Every new config key must be added to both the ini and the struct. Settings are passed explicitly; there is no global config. `[auth] method = pam` from the old Python version is refused.
- `auth.go` — `Authenticator` checks the single env account with bcrypt (72-byte password limit). `LoginThrottle` is an in-memory, lock-guarded failure tracker keyed by (username, client IP). The TOTP MFA listed in the README is not implemented.
- `turnstile.go` — `TurnstileVerifier` checks the login widget token with Cloudflare siteverify (success, `login` action, hostname in `[turnstile] hostnames`) and fails closed. It runs after the lockout check and before authentication. Disabled when `site_key` is empty; otherwise `hostnames` and the `TURNSTILE_SECRET` env var are required at startup.
- `caddyfile.go` — pure text functions: domain/upstream validation, block templates, marker parsing.
- `caddy.go` — `CaddyManager` does all system interaction. Service actions run `sudo -n systemctl <action> caddy` (no shell, 30s timeout); `start`/`reload` run `caddy validate` first. Validation runs as `[caddy] caddy_user` via `sudo -n -u` because it opens the site log files; an empty value runs it directly.
- `sites.go` — `LoadSiteSources()` reads the optional, untracked `sites.ini` next to `config.ini`: one section per site id with `repo`, `branch`, `build`, `output`. These settings must never be editable from the browser.
- `deploy.go` — `Deployer` runs one deployment at a time in the background: fetch with `git` (credentials from `gh auth git-credential`), `git archive` to a tar, build in `falcon-ssm-build.service`, publish. Records and logs are in `[deploy] work_dir`. `Recover()` repairs state after a crash and must only run in `serve`, not `check`.
- `publish.go` — unpacks the untrusted build output and swaps it into the web root by renaming.
- `deploy/build_site.sh` — embedded; runs inside the sandbox of `deploy/falcon-ssm-build.service`. The build gets a source tar only, never git data or tokens, and can only write `output.tar` and `build.log`. `deploy/check_sandbox.sh` proves the isolation on a host; it needs the real unit, because unprivileged systemd silently skips most of the sandbox.
- `system_info.go` — CPU/memory/disk stats, pending apt update count (`null` without apt) and a bounded log tail for the dashboard.
- `server.go` — routes, middleware (security headers, 16 KiB body limit, CSRF, login) and signed-cookie sessions. Templates and static files are embedded, so changes to them need a rebuild.
- `testdata/python_behavior.json` — results recorded from the original Python version. It is the specification for validation and Caddyfile edits; only change it for an intended behavior change.
- Frontend: `templates/{login,dashboard}.html`, shared head metadata in `templates/_meta.html`, all JS in `static/main.js`, all CSS in `static/style.css`. The dashboard polls `GET /api/status` every `refresh_seconds` and calls the JSON API (`/api/caddy/<action>`, `/api/caddyfile`, `/api/sites`, `DELETE /api/sites/<id>`, `/api/sites/<id>/deploy`).

### Caddyfile editing model (the core invariant)

- The app only ever touches blocks wrapped in `# BEGIN falcon-ssm id=<id> type=<type> domains=<a,b>` … `# END falcon-ssm id=<id>`. `findManagedBlocks()` parses these; malformed/unterminated markers are ignored so they are never modified. Anything outside markers is user-owned and must stay untouched.
- Site id = domain with dots → dashes (`blog.example.net` → `blog-example-net`); it is also the static site's directory under `web_root` (except `www.` redirect targets, below).
- Adding a static apex domain with `redirect_to_www` produces two blocks: a `redirect` block for the apex and a `static` block for `www.` (site id `www-<domain>`, but the web root keeps the apex name, e.g. `example-net`). Only two-label names count as apex.
- Every edit goes through `apply()` under `editLock`: back up to `backup_dir` (pruned to `max_backups`), write, `caddy validate`, restore the original on failure. Edits do not reload Caddy; the user reloads separately. The lock is in-process, so the app assumes a single process.
- Conflicts are checked against every top-level site address in the file (`findSiteAddresses()`), not just managed ones.

### Security conventions already in place

- CSRF: the `enforceCSRF` middleware rejects any non-GET/HEAD/OPTIONS without a matching token from the `X-CSRF-Token` header or `csrf_token` form field. New mutating routes get this automatically; the JS sends the header from the `csrf-token` meta tag.
- Strict CSP (`'self'` only, plus `https://challenges.cloudflare.com` for Turnstile scripts and frames), so no inline scripts or styles in templates.
- Routes use `requireLogin`; `/api/*` returns 401 JSON instead of redirecting.
- `CaddyError` messages are shown to the user, so keep them safe to display; log details server-side with `key=value` style messages (`slog.Warn("site_add_rejected", "user", user, "error", err)`).
- `clientAddress()` trusts exactly one proxy hop (Tailscale Serve, or Caddy). `LoadSettings()` refuses a non-loopback `host`, because direct clients could fake `X-Forwarded-For`.
- The supported setup is Tailscale only, on port 8443. Port 443 would make `tailscaled` compete with Caddy for the port at boot.

## Project rules (from `.github/copilot-instructions.md`)

- Prefer simplicity, maintainability, security, readability. Dependencies are fine when they make the code simpler: prefer the standard library, then a small, established module over hand-rolled code, and avoid heavy frameworks. Ask rather than invent behavior.
- Frontend stays vanilla HTML/CSS/JS, single `main.js` and single `style.css`. Square corners, compact spacing, colors only from the tokens at the top of `style.css`. Color always backs up text, never replaces it.
- No single-character variable names, including receivers and `*testing.T`. Standard Go naming otherwise, `gofmt` formatting.
- Doc comments on exported and non-obvious functions, types and the package.
- Max nesting depth 4; use early returns and guard clauses. No recursion. Every loop needs a deterministic upper bound.
- Avoid package-level mutable state; favor composition. Goroutines only if they clearly help.
- No secrets in code (env vars only), validate all input, never run a shell, log security-relevant events, never log credentials.
