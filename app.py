"""Falcon Static Site Manager - Flask entry point."""

from __future__ import annotations

import hmac
import logging
import os
import secrets
from datetime import timedelta
from functools import wraps
from pathlib import Path
from typing import Any, Callable

from dotenv import load_dotenv
from flask import Flask, Response, abort, jsonify, redirect, render_template, request, session, url_for
from waitress import serve
from werkzeug.middleware.proxy_fix import ProxyFix

from auth import LoginThrottle, build_authenticator, is_valid_credential_shape
from caddy import SERVICE_ACTIONS, CaddyError, CaddyManager
from settings import Settings, load_settings
from system_info import collect_stats, tail_lines
from turnstile import TurnstileVerifier

LOGGER = logging.getLogger("ssm.app")
BASE_DIR = Path(__file__).resolve().parent
MIN_SECRET_KEY_LENGTH = 32
MAX_FORM_BYTES = 16 * 1024
TURNSTILE_ORIGIN = "https://challenges.cloudflare.com"
CSP = f"default-src 'self'; style-src 'self'; script-src 'self' {TURNSTILE_ORIGIN}; frame-src {TURNSTILE_ORIGIN}; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"


def create_app(settings: Settings | None = None) -> Flask:
    """Build the Flask application.

    Args:
        settings: Optional pre-built settings; loaded from config.ini when omitted.

    Returns:
        The configured Flask app.

    Raises:
        RuntimeError: If SSM_SECRET_KEY is missing or too short, or Turnstile is
            configured without TURNSTILE_SECRET.
    """
    settings = settings or load_settings(Path(os.environ.get("SSM_CONFIG", BASE_DIR / "config.ini")))
    secret_key = os.environ.get("SSM_SECRET_KEY", "")
    if len(secret_key) < MIN_SECRET_KEY_LENGTH:
        raise RuntimeError(f"SSM_SECRET_KEY must be set to at least {MIN_SECRET_KEY_LENGTH} characters")

    app = Flask(__name__, static_folder="static", template_folder="templates")
    app.config.update(
        SECRET_KEY=secret_key,
        SESSION_COOKIE_HTTPONLY=True,
        SESSION_COOKIE_SAMESITE="Strict",
        SESSION_COOKIE_SECURE=settings.secure_cookies,
        PERMANENT_SESSION_LIFETIME=timedelta(minutes=settings.session_minutes),
        MAX_CONTENT_LENGTH=MAX_FORM_BYTES,
    )
    # Bound to loopback behind Caddy, so one proxy hop is trusted for the client IP.
    app.wsgi_app = ProxyFix(app.wsgi_app, x_for=1, x_proto=1, x_host=1)  # type: ignore[method-assign]

    authenticator = build_authenticator(settings)
    throttle = LoginThrottle(settings.max_attempts, settings.lockout_seconds)
    caddy = CaddyManager(settings)
    verifier = _build_turnstile(settings)

    _register_hooks(app)
    _register_auth_routes(app, settings, authenticator, throttle, verifier)
    _register_dashboard_routes(app, settings, caddy)
    return app


def _build_turnstile(settings: Settings) -> TurnstileVerifier | None:
    if not settings.turnstile_site_key:
        return None
    secret = os.environ.get("TURNSTILE_SECRET", "")
    if not secret:
        raise RuntimeError("TURNSTILE_SECRET must be set when [turnstile] site_key is configured")
    return TurnstileVerifier(secret, settings.turnstile_hostnames)


def _csrf_token() -> str:
    if "csrf_token" not in session:
        session["csrf_token"] = secrets.token_hex(32)
    return session["csrf_token"]


def _csrf_is_valid(submitted: str | None) -> bool:
    expected = session.get("csrf_token", "")
    return bool(expected and submitted) and hmac.compare_digest(expected, submitted or "")


def _login_required(view: Callable[..., Any]) -> Callable[..., Any]:
    @wraps(view)
    def wrapper(*args: Any, **kwargs: Any) -> Any:
        if "user" not in session:
            if request.path.startswith("/api/"):
                return jsonify(error="Authentication required."), 401
            return redirect(url_for("login"))
        return view(*args, **kwargs)

    return wrapper


def _register_hooks(app: Flask) -> None:
    @app.before_request
    def enforce_csrf() -> None:
        if request.method in ("GET", "HEAD", "OPTIONS"):
            return
        submitted = request.headers.get("X-CSRF-Token") or request.form.get("csrf_token")
        if not _csrf_is_valid(submitted):
            LOGGER.warning("csrf_rejected path=%s client=%s", request.path, request.remote_addr)
            abort(400)

    @app.after_request
    def add_security_headers(response: Response) -> Response:
        response.headers["Content-Security-Policy"] = CSP
        response.headers["X-Content-Type-Options"] = "nosniff"
        response.headers["X-Frame-Options"] = "DENY"
        response.headers["Referrer-Policy"] = "same-origin"
        response.headers["Cache-Control"] = "no-store"
        return response

    app.jinja_env.globals["csrf_token"] = _csrf_token


def _register_auth_routes(
    app: Flask,
    settings: Settings,
    authenticator: Any,
    throttle: LoginThrottle,
    verifier: TurnstileVerifier | None,
) -> None:
    site_key = settings.turnstile_site_key if verifier else ""

    @app.route("/login", methods=["GET", "POST"])
    def login() -> Any:
        if request.method == "GET":
            return render_template("login.html", error=None, site_key=site_key)

        username = request.form.get("username", "").strip()
        password = request.form.get("password", "")
        client = request.remote_addr or "unknown"
        if throttle.is_locked(username, client):
            LOGGER.warning("login_locked user=%s client=%s", username[:64], client)
            return render_template("login.html", error="Too many attempts. Try again later.", site_key=site_key), 429
        if verifier and not verifier.verify(request.form.get("cf-turnstile-response"), client):
            LOGGER.warning("login_turnstile_failed user=%s client=%s", username[:64], client)
            return render_template("login.html", error="Bot check failed. Try again.", site_key=site_key), 400
        if not is_valid_credential_shape(username, password) or not authenticator.authenticate(username, password):
            throttle.record_failure(username, client)
            LOGGER.warning("login_failed user=%s client=%s", username[:64], client)
            return render_template("login.html", error="Invalid username or password.", site_key=site_key), 401

        throttle.reset(username, client)
        session.clear()
        session.permanent = True
        session["user"] = username
        LOGGER.info("login_succeeded user=%s client=%s", username, client)
        return redirect(url_for("dashboard"))

    @app.post("/logout")
    def logout() -> Any:
        LOGGER.info("logout user=%s", session.get("user", "unknown"))
        session.clear()
        return redirect(url_for("login"))


def _register_dashboard_routes(app: Flask, settings: Settings, caddy: CaddyManager) -> None:
    def caddy_error_response(error: CaddyError, status_code: int = 400) -> Any:
        return jsonify(error=str(error)), status_code

    @app.get("/")
    @_login_required
    def dashboard() -> Any:
        return render_template(
            "dashboard.html",
            user=session["user"],
            refresh_seconds=settings.refresh_seconds,
            manager_domain=settings.manager_domain,
        )

    @app.get("/api/status")
    @_login_required
    def status() -> Any:
        return jsonify(
            caddy_status=caddy.service_status(),
            stats=collect_stats(settings.web_root if settings.web_root.exists() else Path("/")),
            log_lines=tail_lines(settings.log_file, settings.log_lines),
            sites=[
                {
                    "id": site.site_id,
                    "type": site.site_type,
                    "domains": list(site.domains),
                    "www_redirect": site.www_redirect,
                }
                for site in _safe_list_sites(caddy)
            ],
        )

    @app.post("/api/caddy/<action>")
    @_login_required
    def caddy_action(action: str) -> Any:
        if action not in SERVICE_ACTIONS:
            abort(404)
        try:
            message = caddy.service_action(action)
        except CaddyError as error:
            LOGGER.warning("caddy_action_failed action=%s user=%s error=%s", action, session["user"], error)
            return caddy_error_response(error, 502)
        LOGGER.info("caddy_action action=%s user=%s", action, session["user"])
        return jsonify(message=message, caddy_status=caddy.service_status())

    @app.get("/api/caddyfile")
    @_login_required
    def caddyfile() -> Any:
        try:
            return jsonify(content=caddy.read_caddyfile())
        except CaddyError as error:
            return caddy_error_response(error, 500)

    @app.post("/api/sites")
    @_login_required
    def add_site() -> Any:
        payload = request.get_json(silent=True) or {}
        try:
            sites = caddy.add_site(
                str(payload.get("domain", "")),
                str(payload.get("site_type", "")),
                str(payload.get("upstream", "")),
                payload.get("redirect_to_www") is True,
            )
        except CaddyError as error:
            LOGGER.warning("site_add_rejected user=%s error=%s", session["user"], error)
            return caddy_error_response(error)
        site_ids = ", ".join(site.site_id for site in sites)
        LOGGER.info("site_add user=%s ids=%s", session["user"], site_ids)
        return jsonify(message=f"Added {site_ids}. Reload Caddy to apply."), 201

    @app.delete("/api/sites/<site_id>")
    @_login_required
    def remove_site(site_id: str) -> Any:
        try:
            caddy.remove_site(site_id)
        except CaddyError as error:
            LOGGER.warning("site_remove_rejected user=%s id=%s error=%s", session["user"], site_id[:64], error)
            return caddy_error_response(error)
        LOGGER.info("site_remove user=%s id=%s", session["user"], site_id)
        return jsonify(message=f"Removed {site_id}. Reload Caddy to apply.")


def _safe_list_sites(caddy: CaddyManager) -> list[Any]:
    try:
        return caddy.list_site_listings()
    except CaddyError:
        return []


def main() -> None:
    """Serve the manager with waitress on the host and port from config.ini."""
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s %(message)s")
    load_dotenv(Path(os.environ.get("SSM_ENV_FILE", BASE_DIR / ".env")), override=False)
    settings = load_settings(Path(os.environ.get("SSM_CONFIG", BASE_DIR / "config.ini")))
    app = create_app(settings)
    # Waitress strips X-Forwarded-* headers by default; ProxyFix needs them for the client IP.
    serve(app, host=settings.host, port=settings.port, clear_untrusted_proxy_headers=False)


if __name__ == "__main__":
    main()
