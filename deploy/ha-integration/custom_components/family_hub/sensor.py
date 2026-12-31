"""Numbers and times of the dashboard. They are never added together."""

from __future__ import annotations

from homeassistant.components.sensor import SensorDeviceClass, SensorEntity, SensorStateClass
from homeassistant.core import callback

from . import mapping
from .const import DOMAIN, OPT_APPLIANCES
from .entity import HubEntity


def _number(section: str, field: str):
    return lambda data: (data["summary"].get(section) or {}).get(field)


def _time(section: str, field: str):
    def read(data):
        value = (data["summary"].get(section) or {}).get(field)
        return mapping.moment(value) if value else None
    return read


# key, object id, part of the summary it needs, value
SENSORS = (
    ("tasks_today", "hub_ukoly_dnes", "tasks", _number("tasks", "today")),
    ("tasks_overdue", "hub_po_terminu", "tasks", _number("tasks", "overdue")),
    ("next_due", "hub_dalsi_termin", "tasks", _time("tasks", "next_due")),
    ("service_due", "hub_servis_do_30_dnu", "service", _number("service", "due_30d")),
    ("expiries", "hub_platnosti_do_30_dnu", "service", _number("service", "expiries_30d")),
)

# Only for what was published when the entry was set up or later.
OPTIONAL = (
    ("payments", "hub_platby_do_30_dnu", "payments_30d", lambda d: d["summary"].get("payments_30d")),
    ("memories", "hub_vzpominky_dnes", "memories_today", lambda d: d["summary"].get("memories_today")),
)

TIMES = ("next_due", "energy_start")


async def async_setup_entry(hass, entry, async_add_entities) -> None:
    coordinator = hass.data[DOMAIN][entry.entry_id]
    async_add_entities([HubSensor(coordinator, *row) for row in SENSORS] + [LastSync(coordinator)])
    added: set[str] = set()

    @callback
    def add_optional() -> None:
        summary = (coordinator.data or {}).get("summary") or {}
        new = [HubSensor(coordinator, *row) for row in OPTIONAL
               if row[0] not in added and summary.get(row[2]) is not None]
        if "energy_start" not in added and summary.get("energy") and entry.options.get(OPT_APPLIANCES):
            new.append(EnergyStart(coordinator))
        if new:
            added.update(s.key for s in new)
            async_add_entities(new)

    add_optional()
    entry.async_on_unload(coordinator.async_add_listener(add_optional))


class HubSensor(HubEntity, SensorEntity):
    def __init__(self, coordinator, key: str, object_id: str, section: str, read) -> None:
        super().__init__(coordinator, "sensor", key, object_id)
        self.key, self.section, self._read = key, section, read
        if key in TIMES:
            self._attr_device_class = SensorDeviceClass.TIMESTAMP
        else:
            self._attr_state_class = SensorStateClass.MEASUREMENT

    @property
    def native_value(self):
        return self._read(self.coordinator.data) if self.available else None


class EnergyStart(HubSensor):
    """When to start the chosen appliances; unknown when nothing is recommended."""

    def __init__(self, coordinator) -> None:
        def read(data):
            advice = data.get("energy") or {}
            return mapping.moment(advice["start"]) if advice.get("available") else None
        super().__init__(coordinator, "energy_start", "hub_doporuceny_start", "energy", read)

    @property
    def available(self) -> bool:
        return super().available and self.coordinator.data.get("energy") is not None

    @property
    def extra_state_attributes(self):
        advice = (self.coordinator.data or {}).get("energy") or {}
        return {"data": advice.get("data"), "computed_at": advice.get("computed_at")}


class LastSync(HubEntity, SensorEntity):
    """Stays readable during an outage: it says how old the rest is."""

    _attr_device_class = SensorDeviceClass.TIMESTAMP

    def __init__(self, coordinator) -> None:
        super().__init__(coordinator, "sensor", "last_sync", "hub_posledni_sync")

    @property
    def available(self) -> bool:
        return True

    @property
    def native_value(self):
        return self.coordinator.last_sync
