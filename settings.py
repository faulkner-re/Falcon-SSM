"""Typed application settings loaded from config.ini."""

from __future__ import annotations

import configparser
from dataclasses import dataclass
from pathlib import Path

AUTH_METHODS = ("pam", "env")


@dataclass(frozen=True)
class Settings:
    """Immutable application settings."""

    host: str
    port: int
    manager_domain: str
    secure_cookies: bool
    session_minutes: int
    auth_method: str
    admin_groups: tuple[str, ...]
    max_attempts: int
    lockout_seconds: int
    caddyfile: Path
    caddy_binary: str
    systemctl_binary: str
    sudo_binary: str
    service_name: str
    caddy_user: str
    backup_dir: Path
    max_backups: int
    web_root: Path
    site_log_dir: Path
    log_file: Path
    log_lines: int
    refresh_seconds: int
    turnstile_site_key: str
    turnstile_hostnames: tuple[str, ...]


def load_settings(config_path: Path) -> Settings:
    """Load and validate settings from an ini file.

    Args:
        config_path: Path to config.ini.

    Returns:
        The parsed settings.

    Raises:
        FileNotFoundError: If the file does not exist.
        ValueError: If a value is missing or invalid.
    """
    parser = configparser.ConfigParser()
    if not parser.read(config_path):
        raise FileNotFoundError(f"Config file not found: {config_path}")

    try:
        server = parser["server"]
        auth = parser["auth"]
        caddy = parser["caddy"]
        dashboard = parser["dashboard"]
        turnstile = parser["turnstile"] if parser.has_section("turnstile") else {}
        settings = Settings(
            host=server.get("host", "127.0.0.1"),
            port=server.getint("port", 5210),
            manager_domain=server.get("manager_domain", ""),
            secure_cookies=server.getboolean("secure_cookies", True),
            session_minutes=server.getint("session_minutes", 30),
            auth_method=auth.get("method", "pam").strip().lower(),
            admin_groups=tuple(
                group.strip() for group in auth.get("admin_groups", "sudo, wheel").split(",") if group.strip()
            ),
            max_attempts=auth.getint("max_attempts", 5),
            lockout_seconds=auth.getint("lockout_seconds", 300),
            caddyfile=Path(caddy["caddyfile"]),
            caddy_binary=caddy["caddy_binary"],
            systemctl_binary=caddy["systemctl_binary"],
            sudo_binary=caddy["sudo_binary"],
            service_name=caddy.get("service_name", "caddy"),
            caddy_user=caddy.get("caddy_user", "caddy").strip(),
            backup_dir=Path(caddy["backup_dir"]),
            max_backups=caddy.getint("max_backups", 20),
            web_root=Path(caddy["web_root"]),
            site_log_dir=Path(caddy["site_log_dir"]),
            log_file=Path(dashboard["log_file"]),
            log_lines=dashboard.getint("log_lines", 10),
            refresh_seconds=dashboard.getint("refresh_seconds", 300),
            turnstile_site_key=turnstile.get("site_key", "").strip(),
            turnstile_hostnames=tuple(
                hostname.strip().lower() for hostname in turnstile.get("hostnames", "").split(",") if hostname.strip()
            ),
        )
    except KeyError as error:
        raise ValueError(f"Missing config entry: {error}") from error

    if settings.auth_method not in AUTH_METHODS:
        raise ValueError(f"[auth] method must be one of {AUTH_METHODS}")
    if settings.turnstile_site_key and not settings.turnstile_hostnames:
        raise ValueError("[turnstile] hostnames must be set when site_key is configured")
    return settings
