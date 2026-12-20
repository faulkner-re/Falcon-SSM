"""Cloudflare Turnstile server-side verification."""

from __future__ import annotations

import json
import logging
import urllib.parse
import urllib.request
from dataclasses import dataclass

LOGGER = logging.getLogger("ssm.turnstile")
SITEVERIFY_URL = "https://challenges.cloudflare.com/turnstile/v0/siteverify"
MAX_TOKEN_LENGTH = 2048
TIMEOUT_SECONDS = 10
MAX_RESPONSE_BYTES = 16 * 1024


@dataclass(frozen=True)
class TurnstileVerifier:
    """Verifies Turnstile tokens through Cloudflare's siteverify endpoint."""

    secret: str
    action: str = "login"

    def verify(self, token: str | None, client_ip: str, hostname: str) -> bool:
        """Check a widget token.

        Args:
            token: The cf-turnstile-response form value.
            client_ip: The visitor's IP address.
            hostname: The hostname the widget must have been solved on.

        Returns:
            True only if Cloudflare accepts the token for this action and hostname.
        """
        if not token or len(token) > MAX_TOKEN_LENGTH:
            return False
        body = urllib.parse.urlencode({"secret": self.secret, "response": token, "remoteip": client_ip}).encode()
        request = urllib.request.Request(SITEVERIFY_URL, data=body, method="POST")  # noqa: S310 - fixed https URL
        try:
            with urllib.request.urlopen(request, timeout=TIMEOUT_SECONDS) as response:  # noqa: S310
                result = json.loads(response.read(MAX_RESPONSE_BYTES))
        except (OSError, ValueError) as error:
            LOGGER.warning("turnstile_unreachable error=%s", type(error).__name__)
            return False
        if not isinstance(result, dict) or result.get("success") is not True:
            LOGGER.warning("turnstile_rejected codes=%s", result.get("error-codes") if isinstance(result, dict) else None)
            return False
        if result.get("action") != self.action or result.get("hostname") != hostname:
            LOGGER.warning("turnstile_mismatch action=%s hostname=%s", result.get("action"), result.get("hostname"))
            return False
        return True
