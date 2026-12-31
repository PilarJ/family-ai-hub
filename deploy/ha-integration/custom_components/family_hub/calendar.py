"""calendar.hub_rodina (events) and calendar.hub_terminy (terms)."""

from __future__ import annotations

from datetime import datetime

from homeassistant.components.calendar import CalendarEntity, CalendarEvent
from homeassistant.util import dt as dt_util

from . import mapping
from .api import HubError
from .const import DOMAIN
from .entity import HubEntity
from .errors import from_hub, translated

# Never an empty answer instead: it would read as "nothing planned".
UNAVAILABLE = "calendar_unavailable"


async def async_setup_entry(hass, entry, async_add_entities) -> None:
    coordinator = hass.data[DOMAIN][entry.entry_id]
    async_add_entities([FamilyEvents(coordinator), Terms(coordinator)])


def _event(row: dict) -> CalendarEvent:
    return CalendarEvent(uid=row["uid"], summary=row["summary"], start=row["start"], end=row["end"],
                         location=row["location"])


class _HubCalendar(HubEntity, CalendarEntity):
    def _rows(self) -> list[dict] | None:
        raise NotImplementedError

    @property
    def published(self) -> bool:
        """The Hub answers and lets this account ask, whatever was read last."""
        return super().available

    @property
    def available(self) -> bool:
        return self.published and self._rows() is not None

    @property
    def event(self) -> CalendarEvent | None:
        rows = self._rows() if self.summary else None
        row = mapping.upcoming(rows or [], dt_util.now(), mapping.zone(self.summary))
        return _event(row) if row else None


class FamilyEvents(_HubCalendar):
    section = "calendar"

    def __init__(self, coordinator) -> None:
        super().__init__(coordinator, "calendar", "events", "hub_rodina")

    def _rows(self):
        return (self.coordinator.data or {}).get("events")

    async def async_get_events(self, hass, start_date: datetime, end_date: datetime) -> list[CalendarEvent]:
        # Asked even when the last reading did not fit: the question may.
        if not self.published:
            raise translated(UNAVAILABLE)
        tz = mapping.zone(self.summary)
        first = start_date.astimezone(tz).date()
        days = (end_date.astimezone(tz).date() - first).days + 1
        try:
            rows = await hass.async_add_executor_job(self.coordinator.client.events, first.isoformat(), days)
            rows = list(map(mapping.event, rows))
        except HubError as err:
            raise from_hub(err) from err
        except (AttributeError, KeyError, TypeError, ValueError) as err:
            raise translated(UNAVAILABLE) from err
        return [_event(r) for r in mapping.between(rows, start_date, end_date, tz)]


class Terms(_HubCalendar):
    def __init__(self, coordinator) -> None:
        super().__init__(coordinator, "calendar", "terms", "hub_terminy")

    def _rows(self):
        return mapping.deadlines(self.summary) if self.summary else None

    async def async_get_events(self, hass, start_date: datetime, end_date: datetime) -> list[CalendarEvent]:
        if not self.available:
            raise translated(UNAVAILABLE)
        if mapping.cut_off(self.summary, end_date):
            raise translated("too_many_terms")
        return [_event(r) for r in mapping.between(self._rows(), start_date, end_date, mapping.zone(self.summary))]
