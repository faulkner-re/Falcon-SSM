"""System statistics, uptime, package updates, server time and log tailing."""

from __future__ import annotations

import logging
import shutil
import subprocess
import time
from datetime import datetime
from pathlib import Path

LOGGER = logging.getLogger("ssm.system")
CPU_SAMPLE_SECONDS = 0.2
LOG_READ_BYTES = 64 * 1024
BYTES_PER_GB = 1024**3
SECONDS_PER_MINUTE = 60
SECONDS_PER_HOUR = 60 * SECONDS_PER_MINUTE
SECONDS_PER_DAY = 24 * SECONDS_PER_HOUR
APT_BINARY = "/usr/bin/apt"
APT_TIMEOUT_SECONDS = 10
# A fixed environment keeps the output in English and app secrets out of the child process.
APT_ENVIRONMENT = {"LC_ALL": "C", "PATH": "/usr/sbin:/usr/bin:/sbin:/bin"}
APT_UPGRADABLE_MARKER = "[upgradable from:"
SERVER_TIME_FORMAT = "%Y-%m-%d %H:%M:%S %Z"


def _read_cpu_times() -> tuple[int, int]:
    """Return (idle, total) jiffies from the aggregate /proc/stat line."""
    with open("/proc/stat", encoding="ascii") as stat_file:
        fields = [int(value) for value in stat_file.readline().split()[1:]]
    idle = fields[3] + (fields[4] if len(fields) > 4 else 0)
    return idle, sum(fields)


def cpu_percent() -> int | None:
    """Sample CPU utilization over a short interval.

    Returns:
        Percent busy as a whole number, or None if /proc is unavailable.
    """
    try:
        idle_before, total_before = _read_cpu_times()
        time.sleep(CPU_SAMPLE_SECONDS)
        idle_after, total_after = _read_cpu_times()
    except (OSError, ValueError, IndexError):
        return None
    total_delta = total_after - total_before
    if total_delta <= 0:
        return None
    return round(100.0 * (1 - (idle_after - idle_before) / total_delta))


def memory_percent() -> int | None:
    """Return used memory as a whole percent based on MemAvailable, or None on failure."""
    values: dict[str, int] = {}
    try:
        with open("/proc/meminfo", encoding="ascii") as meminfo:
            for line in meminfo:
                name, _, rest = line.partition(":")
                if name in ("MemTotal", "MemAvailable"):
                    values[name] = int(rest.split()[0])
    except (OSError, ValueError, IndexError):
        return None
    total = values.get("MemTotal", 0)
    if total <= 0 or "MemAvailable" not in values:
        return None
    return round(100.0 * (1 - values["MemAvailable"] / total))


def disk_free_gb(path: Path) -> float | None:
    """Return available disk space in GB for the filesystem holding ``path``.

    Args:
        path: Any path on the filesystem to check.
    """
    try:
        return round(shutil.disk_usage(path).free / BYTES_PER_GB, 1)
    except OSError:
        return None


def uptime_seconds() -> int | None:
    """Return whole seconds since the server booted, or None if /proc is unavailable."""
    try:
        with open("/proc/uptime", encoding="ascii") as uptime_file:
            return int(float(uptime_file.read().split()[0]))
    except (OSError, ValueError, IndexError):
        return None


def format_duration(total_seconds: int) -> str:
    """Format a duration as days, hours and minutes.

    Args:
        total_seconds: A non-negative number of seconds.

    Returns:
        Text such as ``3 days, 4 hours, 12 minutes``; zero parts are left out,
        except that a duration under a minute reads ``0 minutes``.
    """
    days, remainder = divmod(max(total_seconds, 0), SECONDS_PER_DAY)
    hours, remainder = divmod(remainder, SECONDS_PER_HOUR)
    minutes = remainder // SECONDS_PER_MINUTE
    parts = [
        f"{count} {unit}{'' if count == 1 else 's'}"
        for count, unit in ((days, "day"), (hours, "hour"), (minutes, "minute"))
        if count > 0
    ]
    return ", ".join(parts) or "0 minutes"


def package_updates() -> int | None:
    """Count packages with an update available, using apt's local package lists.

    The lists are not refreshed here, so the count is as current as the server's
    last ``apt update``.

    Returns:
        Number of upgradable packages, or None if apt is unavailable or fails.
    """
    if not Path(APT_BINARY).exists():
        return None
    try:
        result = subprocess.run(
            [APT_BINARY, "list", "--upgradable"],
            capture_output=True,
            text=True,
            timeout=APT_TIMEOUT_SECONDS,
            check=True,
            env=APT_ENVIRONMENT,
        )
    except (OSError, subprocess.SubprocessError) as error:
        LOGGER.warning("package_updates_failed error=%s", error)
        return None
    return sum(APT_UPGRADABLE_MARKER in line for line in result.stdout.splitlines())


def server_time() -> str:
    """Return the server's current local time with its time zone."""
    return datetime.now().astimezone().strftime(SERVER_TIME_FORMAT)


def collect_stats(disk_path: Path) -> dict[str, float | str | None]:
    """Gather CPU, memory, disk, uptime, package update and clock figures.

    Args:
        disk_path: Path whose filesystem free space is reported.

    Returns:
        Mapping with ``cpu_percent``, ``memory_percent``, ``disk_free_gb``,
        ``uptime`` (formatted text or None), ``package_updates`` and ``server_time``.
    """
    seconds_up = uptime_seconds()
    return {
        "cpu_percent": cpu_percent(),
        "memory_percent": memory_percent(),
        "disk_free_gb": disk_free_gb(disk_path),
        "uptime": None if seconds_up is None else format_duration(seconds_up),
        "package_updates": package_updates(),
        "server_time": server_time(),
    }


def tail_lines(log_file: Path, line_count: int) -> list[str]:
    """Return the last lines of a log file without reading it whole.

    Args:
        log_file: File to read.
        line_count: Number of trailing lines wanted.

    Returns:
        Up to ``line_count`` lines; empty if unreadable.
    """
    try:
        with open(log_file, "rb") as handle:
            handle.seek(0, 2)
            size = handle.tell()
            handle.seek(max(0, size - LOG_READ_BYTES))
            data = handle.read()
    except OSError as error:
        LOGGER.warning("log_read_failed path=%s error=%s", log_file, error)
        return []
    text = data.decode("utf-8", errors="replace")
    return text.splitlines()[-line_count:]
