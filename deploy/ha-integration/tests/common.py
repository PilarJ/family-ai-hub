"""Puts the stand-ins and the integration on the path."""

import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path[:0] = [str(HERE / "stubs"), str(HERE.parent)]

from custom_components.family_hub import binary_sensor, calendar, sensor, todo  # noqa: E402
from custom_components.family_hub.const import DOMAIN  # noqa: E402

PLATFORMS = (binary_sensor, calendar, sensor, todo)


async def entities(hass, entry) -> dict:
    """entity_id -> entity, as Home Assistant would add them (also later ones)."""
    found = {}

    def add(new):
        found.update({e.entity_id: e for e in new})

    for platform in PLATFORMS:
        await platform.async_setup_entry(hass, entry, add)
    return found
