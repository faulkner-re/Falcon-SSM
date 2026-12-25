"""Caddy service control and managed Caddyfile editing.

Only blocks wrapped in ``# BEGIN falcon-ssm`` / ``# END falcon-ssm`` markers are ever
modified or removed; everything else in the Caddyfile is left untouched.

The manager assumes a single application process: Caddyfile edits are
serialized with an in-process lock.
"""

from __future__ import annotations

import logging
import re
import shutil
import subprocess
import threading
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path

from settings import Settings

LOGGER = logging.getLogger("ssm.caddy")

SERVICE_ACTIONS = ("start", "stop", "reload")
SITE_TYPES = ("static", "reverse_proxy")
MARKER_SITE_TYPES = (*SITE_TYPES, "redirect")
COMMAND_TIMEOUT_SECONDS = 30
MAX_CADDYFILE_BYTES = 1_000_000
MAX_ERROR_CHARS = 600

LABEL_PATTERN = r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"
TLD_PATTERN = r"[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?"
DOMAIN_RE = re.compile(rf"^(?:{LABEL_PATTERN}\.)+{TLD_PATTERN}$")
UPSTREAM_RE = re.compile(r"^[a-z0-9](?:[a-z0-9.-]{0,251}[a-z0-9])?:\d{1,5}$")
MARKER_RE = re.compile(r"^# (BEGIN|END) falcon-ssm id=([a-z0-9-]+)(?: type=([a-z_]+) domains=([a-z0-9.,-]+))?$")
SITE_ADDRESS_RE = re.compile(r"^[^\s#][^{]*\{\s*$")


class CaddyError(Exception):
    """Raised with a user-presentable message when a Caddy operation fails."""


@dataclass(frozen=True)
class ManagedSite:
    """A site block written by this application."""

    site_id: str
    site_type: str
    domains: tuple[str, ...]


@dataclass(frozen=True)
class SiteListing:
    """One dashboard row: a managed site, or an apex redirect paired with its ``www.`` site.

    Attributes:
        site_id: Id used to remove the row; for a pair, the apex redirect's id.
        site_type: ``static``, ``reverse_proxy`` or ``redirect``.
        domains: Domains to display; for a pair, only the apex domain.
        www_redirect: True when the apex redirects to a managed ``www.`` static site.
    """

    site_id: str
    site_type: str
    domains: tuple[str, ...]
    www_redirect: bool


def normalize_domain(raw_domain: str) -> str:
    """Lowercase and validate a single domain name.

    Args:
        raw_domain: User-supplied domain, e.g. ``grhost.net`` or ``blog.grhost.net``.

    Returns:
        The validated domain.

    Raises:
        CaddyError: If the domain is empty or invalid.
    """
    domain = raw_domain.strip().lower()
    if not domain:
        raise CaddyError("Enter a domain.")
    if len(domain) > 253 or not DOMAIN_RE.match(domain):
        raise CaddyError(f"Invalid domain: {domain[:80]}")
    return domain


def is_apex_domain(domain: str) -> bool:
    """Return True for a root (apex) domain such as ``grhost.net``.

    Only two-label names count as apex; multi-part public suffixes such as
    ``example.co.uk`` are treated as subdomains.

    Args:
        domain: A validated domain.
    """
    return domain.count(".") == 1


def site_id_for(domain: str) -> str:
    """Build the site id from a domain; also names the web root directory.

    Args:
        domain: A validated domain, e.g. ``blog.grhost.net``.

    Returns:
        The id, e.g. ``blog-grhost-net``.
    """
    return domain.replace(".", "-")


def validate_upstream(raw_upstream: str) -> str:
    """Validate a ``host:port`` reverse proxy target.

    Args:
        raw_upstream: User-supplied upstream.

    Returns:
        The normalized upstream.

    Raises:
        CaddyError: If the value is not a valid host:port.
    """
    upstream = raw_upstream.strip().lower()
    if not UPSTREAM_RE.match(upstream):
        raise CaddyError("Upstream must look like host:port, e.g. 127.0.0.1:8080.")
    port = int(upstream.rsplit(":", 1)[1])
    if not 1 <= port <= 65535:
        raise CaddyError("Upstream port must be between 1 and 65535.")
    return upstream


def render_static_block(site_id: str, domains: tuple[str, ...], site_root: Path) -> str:
    """Render the static site template.

    Args:
        site_id: Site identifier.
        domains: Validated domains.
        site_root: Directory the site is served from.

    Returns:
        Caddyfile text including begin/end markers.
    """
    return (
        f"# BEGIN falcon-ssm id={site_id} type=static domains={','.join(domains)}\n"
        f"{', '.join(domains)} {{\n"
        f"\troot * {site_root}\n"
        "\tfile_server\n"
        "\n"
        "\tencode zstd gzip\n"
        "\n"
        "\ttry_files {path} {path}.html {path}/index.html\n"
        "\n"
        "\theader {\n"
        '\t\tStrict-Transport-Security "max-age=31536000; includeSubDomains; preload"\n'
        '\t\tX-Content-Type-Options "nosniff"\n'
        '\t\tX-Frame-Options "DENY"\n'
        '\t\tReferrer-Policy "strict-origin-when-cross-origin"\n'
        "\t}\n"
        "\n"
        "\t@static {\n"
        "\t\tpath *.css *.js *.png *.jpg *.jpeg *.gif *.svg *.ico *.woff *.woff2\n"
        "\t}\n"
        '\theader @static Cache-Control "public, max-age=31536000"\n'
        "\n"
        "\t@html {\n"
        "\t\tpath *.html\n"
        "\t}\n"
        '\theader @html Cache-Control "public, max-age=300, must-revalidate"\n'
        "}\n"
        f"# END falcon-ssm id={site_id}\n"
    )


def render_redirect_block(site_id: str, domain: str) -> str:
    """Render a permanent redirect from an apex domain to its www counterpart.

    Args:
        site_id: Site identifier.
        domain: Validated apex domain.

    Returns:
        Caddyfile text including begin/end markers.
    """
    return (
        f"# BEGIN falcon-ssm id={site_id} type=redirect domains={domain}\n"
        f"{domain} {{\n"
        f"\tredir https://www.{domain}{{uri}} permanent\n"
        "}\n"
        f"# END falcon-ssm id={site_id}\n"
    )


def render_reverse_proxy_block(site_id: str, domains: tuple[str, ...], upstream: str, log_dir: Path) -> str:
    """Render the reverse proxy template.

    Args:
        site_id: Site identifier.
        domains: Validated domains.
        upstream: Validated ``host:port`` target.
        log_dir: Directory for the per-site access log.

    Returns:
        Caddyfile text including begin/end markers.
    """
    return (
        f"# BEGIN falcon-ssm id={site_id} type=reverse_proxy domains={','.join(domains)}\n"
        f"{', '.join(domains)} {{\n"
        "\tencode zstd gzip\n"
        "\n"
        "\t@blocked {\n"
        "\t\tpath /.git* /.env*\n"
        "\t}\n"
        "\trespond @blocked 403\n"
        "\n"
        "\theader {\n"
        '\t\tStrict-Transport-Security "max-age=31536000; includeSubDomains"\n'
        '\t\tX-Content-Type-Options "nosniff"\n'
        '\t\tX-Frame-Options "SAMEORIGIN"\n'
        '\t\tReferrer-Policy "strict-origin-when-cross-origin"\n'
        '\t\tPermissions-Policy "camera=(), microphone=(), geolocation=()"\n'
        "\t\t-Server\n"
        "\t\t-X-Powered-By\n"
        "\t}\n"
        "\n"
        "\trequest_body {\n"
        "\t\tmax_size 64MB\n"
        "\t}\n"
        "\n"
        f"\treverse_proxy {upstream} {{\n"
        "\t\ttransport http {\n"
        "\t\t\tdial_timeout 5s\n"
        "\t\t\tresponse_header_timeout 60s\n"
        "\t\t}\n"
        "\t}\n"
        "\n"
        "\tlog {\n"
        f"\t\toutput file {log_dir / (site_id + '.log')}\n"
        "\t}\n"
        "}\n"
        f"# END falcon-ssm id={site_id}\n"
    )


def find_managed_blocks(lines: list[str]) -> list[tuple[ManagedSite, int, int]]:
    """Locate managed blocks in Caddyfile lines.

    Args:
        lines: Caddyfile content split into lines (no newlines).

    Returns:
        Tuples of (site, start_index, end_index_inclusive). Malformed or
        unterminated blocks are ignored so they are never modified.
    """
    blocks: list[tuple[ManagedSite, int, int]] = []
    open_site: ManagedSite | None = None
    open_index = 0
    for index, line in enumerate(lines):
        match = MARKER_RE.match(line)
        if match is None:
            continue
        kind, site_id, site_type, domain_text = match.groups()
        if kind == "BEGIN" and site_type in MARKER_SITE_TYPES and domain_text:
            open_site = ManagedSite(site_id, site_type, tuple(domain_text.split(",")))
            open_index = index
        elif kind == "END" and open_site is not None and open_site.site_id == site_id:
            blocks.append((open_site, open_index, index))
            open_site = None
    return blocks


def find_www_partner(site: ManagedSite, sites: list[ManagedSite]) -> ManagedSite | None:
    """Find the static ``www.`` site that an apex redirect points at.

    Args:
        site: Any managed site; only ``redirect`` sites can have a partner.
        sites: Every managed site in the Caddyfile.

    Returns:
        The managed static site for ``www.<apex>``, or None if there is none.
    """
    if site.site_type != "redirect" or len(site.domains) != 1:
        return None
    www_domains = (f"www.{site.domains[0]}",)
    for candidate in sites:
        if candidate.site_type == "static" and candidate.domains == www_domains:
            return candidate
    return None


def group_www_redirects(sites: list[ManagedSite]) -> list[SiteListing]:
    """Merge each apex redirect and its ``www.`` static site into one listing.

    Args:
        sites: Every managed site in the Caddyfile, in file order.

    Returns:
        One listing per site, except that a paired redirect and ``www.`` site
        become a single static listing for the apex domain with ``www_redirect`` set.
    """
    # Partners are matched by whole site (id, type and domains), not by id alone:
    # a www site can share its id with the apex redirect.
    partners: set[ManagedSite] = set()
    for site in sites:
        partner = find_www_partner(site, sites)
        if partner is not None:
            partners.add(partner)

    listings: list[SiteListing] = []
    for site in sites:
        if site in partners:
            continue
        if find_www_partner(site, sites) is None:
            listings.append(SiteListing(site.site_id, site.site_type, site.domains, False))
        else:
            listings.append(SiteListing(site.site_id, "static", site.domains, True))
    return listings


def _remove_line_range(lines: list[str], start: int, end: int) -> list[str]:
    """Drop lines ``start..end`` inclusive and collapse the blank lines left behind."""
    remaining = lines[:start] + lines[end + 1 :]
    while start < len(remaining) and start > 0 and remaining[start - 1] == "" and remaining[start] == "":
        del remaining[start]
    return remaining


def find_site_addresses(lines: list[str]) -> set[str]:
    """Collect every site address declared at the top level of the Caddyfile.

    Args:
        lines: Caddyfile content split into lines.

    Returns:
        Lowercased site addresses (scheme and port left as written).
    """
    addresses: set[str] = set()
    for line in lines:
        if not SITE_ADDRESS_RE.match(line):
            continue
        header = line.rsplit("{", 1)[0]
        addresses.update(item.strip().lower() for item in re.split(r"[,\s]+", header) if item.strip())
    return addresses


class CaddyManager:
    """Controls the Caddy service and edits managed Caddyfile blocks."""

    def __init__(self, settings: Settings) -> None:
        self._settings = settings
        self._edit_lock = threading.Lock()

    def _run(self, command: list[str]) -> subprocess.CompletedProcess[str]:
        try:
            return subprocess.run(
                command,
                capture_output=True,
                text=True,
                timeout=COMMAND_TIMEOUT_SECONDS,
                check=False,
                shell=False,
            )
        except (OSError, subprocess.TimeoutExpired) as error:
            LOGGER.error("command_failed command=%s error=%s", command[0], error)
            raise CaddyError("Could not run the requested system command.") from error

    def service_status(self) -> str:
        """Return the systemd active state (e.g. ``active``, ``inactive``, ``failed``)."""
        try:
            result = self._run([self._settings.systemctl_binary, "is-active", self._settings.service_name])
        except CaddyError:
            return "unknown"
        return result.stdout.strip() or "unknown"

    def validate(self) -> None:
        """Validate the live Caddyfile as the Caddy service user.

        ``caddy validate`` opens (and creates) the configured log files, so running
        it as the app's user fails on Caddy's logs, or leaves behind log files that
        Caddy itself cannot write.

        Raises:
            CaddyError: If ``caddy validate`` fails.
        """
        command = [
            self._settings.caddy_binary,
            "validate",
            "--config",
            str(self._settings.caddyfile),
            "--adapter",
            "caddyfile",
        ]
        if self._settings.caddy_user:
            command = [self._settings.sudo_binary, "-n", "-u", self._settings.caddy_user, *command]
        result = self._run(command)
        if result.returncode != 0:
            detail = (result.stderr or result.stdout).strip()[-MAX_ERROR_CHARS:]
            raise CaddyError(f"Caddyfile validation failed: {detail}")

    def service_action(self, action: str) -> str:
        """Start, stop, or reload Caddy through sudo systemctl.

        Reload validates the Caddyfile first so a bad config is never applied.

        Args:
            action: One of ``start``, ``stop``, ``reload``.

        Returns:
            A short success message.

        Raises:
            CaddyError: If the action is unknown or the command fails.
        """
        if action not in SERVICE_ACTIONS:
            raise CaddyError("Unknown service action.")
        if action != "stop":
            self.validate()
        result = self._run(
            [self._settings.sudo_binary, "-n", self._settings.systemctl_binary, action, self._settings.service_name]
        )
        if result.returncode != 0:
            detail = result.stderr.strip()[-MAX_ERROR_CHARS:]
            raise CaddyError(f"Caddy {action} failed: {detail}")
        return f"Caddy {action} succeeded."

    def read_caddyfile(self) -> str:
        """Return the Caddyfile text.

        Raises:
            CaddyError: If the file cannot be read.
        """
        try:
            return self._settings.caddyfile.read_text(encoding="utf-8")
        except OSError as error:
            LOGGER.error("caddyfile_read_failed path=%s error=%s", self._settings.caddyfile, error)
            raise CaddyError("Could not read the Caddyfile.") from error

    def list_sites(self) -> list[ManagedSite]:
        """Return the sites managed by this application."""
        lines = self.read_caddyfile().splitlines()
        return [site for site, _start, _end in find_managed_blocks(lines)]

    def list_site_listings(self) -> list[SiteListing]:
        """Return the managed sites as dashboard rows, with www redirect pairs merged."""
        return group_www_redirects(self.list_sites())

    def add_site(
        self, raw_domain: str, site_type: str, raw_upstream: str = "", redirect_to_www: bool = False
    ) -> list[ManagedSite]:
        """Append managed site blocks, validate them, and roll back on failure.

        Static sites get a web root named after the domain (``grhost.net`` ->
        ``grhost-net``). With ``redirect_to_www`` on a static apex domain, only
        the ``www.`` site is built and the apex domain permanently redirects to
        it; the web root is still named after the apex domain.

        Args:
            raw_domain: A single domain.
            site_type: ``static`` or ``reverse_proxy``.
            raw_upstream: ``host:port`` target, required for reverse proxies.
            redirect_to_www: Serve from ``www.`` and redirect the apex to it (static apex domains only).

        Returns:
            The created sites.

        Raises:
            CaddyError: On invalid input, conflicts, or validation failure.
        """
        if site_type not in SITE_TYPES:
            raise CaddyError("Unknown site type.")
        domain = normalize_domain(raw_domain)
        if redirect_to_www and not (site_type == "static" and is_apex_domain(domain)):
            raise CaddyError("The www redirect is only available for static root domains.")
        upstream = validate_upstream(raw_upstream) if site_type == "reverse_proxy" else ""
        if redirect_to_www:
            sites = [
                ManagedSite(site_id_for(domain), "redirect", (domain,)),
                ManagedSite(site_id_for(f"www.{domain}"), "static", (f"www.{domain}",)),
            ]
        else:
            sites = [ManagedSite(site_id_for(domain), site_type, (domain,))]
        site_root = self._settings.web_root / site_id_for(domain)
        blocks = [self._render_block(site, upstream, site_root) for site in sites]

        with self._edit_lock:
            original = self.read_caddyfile()
            lines = original.splitlines()
            taken = find_site_addresses(lines)
            existing_ids = {site.site_id for site, _s, _e in find_managed_blocks(lines)}
            conflicts = [site.domains[0] for site in sites if site.domains[0] in taken or site.site_id in existing_ids]
            if conflicts:
                raise CaddyError(f"Already configured: {', '.join(conflicts)}")
            if site_type == "static":
                self._create_site_root(site_root)
            separator = "" if original.endswith("\n") or not original else "\n"
            self._apply(original, original + separator + "".join(f"\n{block}" for block in blocks))
        for site in sites:
            LOGGER.info("site_added id=%s type=%s domain=%s", site.site_id, site.site_type, site.domains[0])
        return sites

    def _render_block(self, site: ManagedSite, upstream: str, site_root: Path) -> str:
        if site.site_type == "redirect":
            return render_redirect_block(site.site_id, site.domains[0])
        if site.site_type == "static":
            return render_static_block(site.site_id, site.domains, site_root)
        return render_reverse_proxy_block(site.site_id, site.domains, upstream, self._settings.site_log_dir)

    def remove_site(self, site_id: str) -> None:
        """Remove a managed block by id, validating and rolling back on failure.

        Removing an apex redirect also removes the ``www.`` static site it points
        at, because the dashboard shows the two as one site.

        Args:
            site_id: Id of a block written by this application.

        Raises:
            CaddyError: If the block is not found or validation fails.
        """
        with self._edit_lock:
            original = self.read_caddyfile()
            lines = original.splitlines()
            blocks = find_managed_blocks(lines)
            target = [(site, start, end) for site, start, end in blocks if site.site_id == site_id]
            if not target:
                raise CaddyError("No managed site with that id.")
            # A redirect can share its id with its www site; pick the redirect so both go.
            target.sort(key=lambda item: item[0].site_type != "redirect")
            target_site, target_start, target_end = target[0]
            ranges = [(target_start, target_end)]
            partner = find_www_partner(target_site, [site for site, _start, _end in blocks])
            if partner is not None:
                ranges.extend((start, end) for site, start, end in blocks if site == partner)
            # Remove from the bottom up so earlier line numbers stay valid.
            for start, end in sorted(ranges, reverse=True):
                lines = _remove_line_range(lines, start, end)
            self._apply(original, "\n".join(lines) + "\n")
        partner_id = partner.site_id if partner is not None else "none"
        LOGGER.info("site_removed id=%s www_partner=%s", site_id, partner_id)

    def _create_site_root(self, site_root: Path) -> None:
        try:
            site_root.mkdir(mode=0o755, parents=False, exist_ok=True)
        except OSError as error:
            LOGGER.error("web_root_create_failed path=%s error=%s", site_root, error)
            raise CaddyError(f"Could not create {site_root}.") from error

    def _apply(self, original: str, updated: str) -> None:
        """Back up, write, validate; restore the original if validation fails."""
        if len(updated.encode("utf-8")) > MAX_CADDYFILE_BYTES:
            raise CaddyError("Caddyfile would exceed the maximum size.")
        self._backup_caddyfile()
        try:
            self._settings.caddyfile.write_text(updated, encoding="utf-8")
        except OSError as error:
            LOGGER.error("caddyfile_write_failed error=%s", error)
            raise CaddyError("Could not write the Caddyfile.") from error
        try:
            self.validate()
        except CaddyError:
            self._settings.caddyfile.write_text(original, encoding="utf-8")
            LOGGER.warning("caddyfile_rolled_back reason=validation_failed")
            raise

    def _backup_caddyfile(self) -> None:
        backup_dir = self._settings.backup_dir
        stamp = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%S%fZ")
        try:
            backup_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
            shutil.copy2(self._settings.caddyfile, backup_dir / f"Caddyfile.{stamp}")
            backups = sorted(backup_dir.glob("Caddyfile.*"))
            for stale in backups[: max(0, len(backups) - self._settings.max_backups)]:
                stale.unlink()
        except OSError as error:
            LOGGER.error("backup_failed dir=%s error=%s", backup_dir, error)
            raise CaddyError("Could not back up the Caddyfile; no changes were made.") from error
