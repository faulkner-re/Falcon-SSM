# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

Falcon Static Site Manager: a small Flask app that runs on shared web hosts to start/stop/reload Caddy and add/remove site blocks in the Caddyfile through a single-page dashboard. `README.md` holds the product requirements and the reference Caddyfile snippets the templates in `caddy.py` are based on.

## Commands

```shell
python3 -m venv venv && venv/bin/pip install -r requirements.txt
cp .env.example .env                      # set SSM_SECRET_KEY (>= 32 chars)
SSM_SECRET_KEY=... venv/bin/python app.py # serves on [server] host/port from config.ini (127.0.0.1:5210)
```

- `first_time_install.sh` also installs `deploy/falcon-ssm.service` (a template with `@APP_DIR@`/`@CONFIG_PATH@`/`@SERVICE_USER@`/`@SERVICE_GROUP@` placeholders) via sudo; `--no-systemd` skips it, and it is skipped if the paths contain whitespace or special characters. The unit pins `SSM_CONFIG`. The unit must not set `NoNewPrivileges=true`, because the app uses `sudo -n systemctl`.
- `SSM_CONFIG` overrides the config path (default `./config.ini`). For local dev, point it at a copy with `secure_cookies = false`, `method = env`, an empty `caddy_user`, and writable temp paths for `caddyfile`, `backup_dir`, `web_root`, `site_log_dir`, `log_file`.
- `[auth] method = env` needs `ADMIN_USERNAME` and `ADMIN_PASSWORD_HASH` (a werkzeug hash; generation one-liner in `.env.example`).
- There is no test suite, linter config, or build step yet. Stats in `system_info.py` read `/proc`, so CPU/memory show as unavailable on macOS; that is expected.

## Architecture

Flat modules, no packages. `app.py` is the entry point and wires everything in `create_app()`; `main()` serves it with waitress (single process, which the in-memory lock and login throttle rely on):

- `settings.py` — `load_settings()` parses `config.ini` into a frozen `Settings` dataclass. Every new config key must be added to both the ini and the dataclass. Settings are passed explicitly into objects; there is no global config.
- `auth.py` — `Authenticator` protocol with `PamAuthenticator` (non-root members of `admin_groups` only) and `EnvAuthenticator`; `build_authenticator()` picks one from config. `LoginThrottle` is an in-memory, lock-guarded failure tracker keyed by (username, client IP). The TOTP MFA listed in the README is not implemented.
- `turnstile.py` — `TurnstileVerifier` checks the login widget token with Cloudflare siteverify (success, `login` action, hostname in `[turnstile] hostnames`) and fails closed. It runs after the lockout check and before authentication. Disabled when `site_key` is empty; otherwise `hostnames` and the `TURNSTILE_SECRET` env var are required at startup.
- `caddy.py` — `CaddyManager` does all system interaction. Service actions run `sudo -n systemctl <action> caddy` (no `shell=True`, 30s timeout); `start`/`reload` run `caddy validate` first. Validation runs as `[caddy] caddy_user` via `sudo -n -u` because it opens the site log files; an empty value runs it directly. Pure helper functions (domain/upstream validation, block renderers, marker parsing) sit at module level.
- `system_info.py` — CPU/memory/disk stats, pending apt update count (`n/a` without apt) and a bounded log tail for the dashboard.
- Frontend: `templates/{login,dashboard}.html`, shared head metadata in `templates/_meta.html`, all JS in `static/main.js`, all CSS in `static/style.css`. The dashboard polls `GET /api/status` every `refresh_seconds` and calls the JSON API (`/api/caddy/<action>`, `/api/caddyfile`, `/api/sites`, `DELETE /api/sites/<id>`).

### Caddyfile editing model (the core invariant)

- The app only ever touches blocks wrapped in `# BEGIN falcon-ssm id=<id> type=<type> domains=<a,b>` … `# END falcon-ssm id=<id>`. `find_managed_blocks()` parses these; malformed/unterminated markers are ignored so they are never modified. Anything outside markers is user-owned and must stay untouched.
- Site id = domain with dots → dashes (`blog.example.net` → `blog-example-net`); it is also the static site's directory under `web_root` (except `www.` redirect targets, below).
- Adding a static apex domain with `redirect_to_www` produces two blocks: a `redirect` block for the apex and a `static` block for `www.` (site id `www-<domain>`, but the web root keeps the apex name, e.g. `example-net`). Only two-label names count as apex.
- Every edit goes through `_apply()` under `_edit_lock`: back up to `backup_dir` (pruned to `max_backups`), write, `caddy validate`, restore the original on failure. Edits do not reload Caddy; the user reloads separately. The lock is in-process, so the app assumes a single process.
- Conflicts are checked against every top-level site address in the file (`find_site_addresses()`), not just managed ones.

### Security conventions already in place

- CSRF: `before_request` hook rejects any non-GET/HEAD/OPTIONS without a matching token from the `X-CSRF-Token` header or `csrf_token` form field. New mutating routes get this automatically; the JS sends the header from the `csrf-token` meta tag.
- Strict CSP (`'self'` only, plus `https://challenges.cloudflare.com` for Turnstile scripts and frames), so no inline scripts or styles in templates.
- Routes use `@_login_required`; `/api/*` returns 401 JSON instead of redirecting.
- `CaddyError` messages are shown to the user, so keep them safe to display; log details server-side with `key=value` style messages (`LOGGER.warning("site_add_rejected user=%s error=%s", ...)`).
- `ProxyFix` trusts exactly one proxy hop (Caddy in front, app bound to loopback).

## Project rules (from `.github/copilot-instructions.md`)

- Prefer simplicity, maintainability, security, readability. Dependencies are fine when they make the code simpler: prefer a small, established library over hand-rolled code, list it in `requirements.txt` without version pins, and avoid heavy frameworks. Ask rather than invent behavior.
- Frontend stays vanilla HTML/CSS/JS, single `main.js` and single `style.css`. Square corners, compact spacing, colors only from the tokens at the top of `style.css`. Color always backs up text, never replaces it.
- No single-character variable names. `snake_case` functions/variables, `PascalCase` classes, `UPPER_CASE` constants, `_leading_underscore` for internals.
- Google-style docstrings (`Args:`, `Returns:`, `Raises:`) on public functions, classes, and modules; type hints throughout.
- Max nesting depth 4; use early returns and guard clauses. No recursion. Every loop needs a deterministic upper bound; no unbounded `while True`.
- Avoid global/module-level mutable state; favor composition over inheritance. Async only if it clearly helps.
- No secrets in code (env vars only), validate all input, never `shell=True`, log security-relevant events, never log credentials.
