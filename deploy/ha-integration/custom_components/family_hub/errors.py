"""Errors shown to the user, in the language of Home Assistant."""

from __future__ import annotations

from homeassistant.exceptions import HomeAssistantError

from .api import HubError
from .const import DOMAIN


def translated(key: str, kind: type = HomeAssistantError, **placeholders) -> Exception:
    return kind(
        translation_domain=DOMAIN,
        translation_placeholders=placeholders or None,
        translation_key=key,
    )


def from_hub(err: HubError, kind: type = HomeAssistantError) -> Exception:
    """The Hub's own text stays as the Hub wrote it."""
    if err.key:
        return translated(err.key, kind, **({"status": str(err.status)} if err.key == "refused" else {}))
    return kind(str(err))
