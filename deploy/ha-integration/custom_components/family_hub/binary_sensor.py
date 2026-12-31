"""binary_sensor.hub_online."""

from __future__ import annotations

from homeassistant.components.binary_sensor import BinarySensorDeviceClass, BinarySensorEntity

from .const import DOMAIN
from .entity import HubEntity


async def async_setup_entry(hass, entry, async_add_entities) -> None:
    async_add_entities([Online(hass.data[DOMAIN][entry.entry_id])])


class Online(HubEntity, BinarySensorEntity):
    _attr_device_class = BinarySensorDeviceClass.CONNECTIVITY

    def __init__(self, coordinator) -> None:
        super().__init__(coordinator, "binary_sensor", "online", "hub_online")

    @property
    def available(self) -> bool:
        return True

    @property
    def is_on(self) -> bool:
        return self.coordinator.last_update_success
