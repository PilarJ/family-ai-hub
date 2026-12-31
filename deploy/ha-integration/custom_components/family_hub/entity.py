"""What every entity of a Hub shares."""

from __future__ import annotations

from homeassistant.helpers.device_registry import DeviceInfo
from homeassistant.helpers.update_coordinator import CoordinatorEntity

from .const import CONF_URL, DOMAIN


class HubEntity(CoordinatorEntity):
    _attr_has_entity_name = True
    section: str | None = None  # part of the summary the entity needs

    def __init__(self, coordinator, platform: str, key: str, object_id: str) -> None:
        super().__init__(coordinator)
        entry = coordinator.entry
        self._attr_unique_id = f"{entry.entry_id}_{key}"
        self._attr_translation_key = key
        self.entity_id = f"{platform}.{object_id}"
        self._attr_device_info = DeviceInfo(identifiers={(DOMAIN, entry.entry_id)}, name="Family Hub",
                                            manufacturer="Family AI Hub", configuration_url=entry.data[CONF_URL])

    @property
    def summary(self) -> dict:
        return (self.coordinator.data or {}).get("summary") or {}

    @property
    def available(self) -> bool:
        """An outage or an unpublished part is "unavailable", never a zero."""
        if not super().available or not self.coordinator.data:
            return False
        return self.section is None or self.summary.get(self.section) not in (None, False)
