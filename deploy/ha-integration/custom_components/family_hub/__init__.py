"""Family AI Hub: the shared dashboard of a household."""

from __future__ import annotations

import logging

from homeassistant.config_entries import ConfigEntry
from homeassistant.core import Event, HomeAssistant
from homeassistant.helpers import entity_registry

from .api import HubClient, HubError
from .const import ACTION_EVENT, ACTION_PREFIX, CONF_FINGERPRINT, CONF_TOKEN, CONF_URL, DOMAIN
from .coordinator import HubCoordinator

_LOGGER = logging.getLogger(__name__)

PLATFORMS = ["binary_sensor", "calendar", "sensor", "todo"]


async def async_setup_entry(hass: HomeAssistant, entry: ConfigEntry) -> bool:
    _drop_removed_entities(hass, entry)
    client = HubClient(entry.data[CONF_URL], entry.data[CONF_TOKEN], entry.data.get(CONF_FINGERPRINT))
    coordinator = HubCoordinator(hass, entry, client)
    await coordinator.async_config_entry_first_refresh()
    hass.data.setdefault(DOMAIN, {})[entry.entry_id] = coordinator

    async def forward(event: Event) -> None:
        """A button of a Hub notification pressed on a phone."""
        action = event.data.get("action")
        if not isinstance(action, str) or not action.startswith(ACTION_PREFIX):
            return
        try:
            await hass.async_add_executor_job(client.act, action)
        except HubError as err:
            # The action carries a one-time token: it is never logged.
            _LOGGER.warning("The Hub did not take a notification action: %s", err)
        await coordinator.async_request_refresh()

    entry.async_on_unload(hass.bus.async_listen(ACTION_EVENT, forward))
    await hass.config_entries.async_forward_entry_setups(entry, PLATFORMS)
    return True


def _drop_removed_entities(hass: HomeAssistant, entry: ConfigEntry) -> None:
    """What an earlier version added and nothing provides any more."""
    registry = entity_registry.async_get(hass)
    entity_id = registry.async_get_entity_id("sensor", DOMAIN, f"{entry.entry_id}_energy_start")
    if entity_id:
        registry.async_remove(entity_id)


async def async_unload_entry(hass: HomeAssistant, entry: ConfigEntry) -> bool:
    if not await hass.config_entries.async_unload_platforms(entry, PLATFORMS):
        return False
    hass.data[DOMAIN].pop(entry.entry_id)
    return True
