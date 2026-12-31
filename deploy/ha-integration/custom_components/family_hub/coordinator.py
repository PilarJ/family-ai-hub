"""One poll for all entities of an entry."""

from __future__ import annotations

import logging
from datetime import date, timedelta

from homeassistant.config_entries import ConfigEntry
from homeassistant.core import HomeAssistant
from homeassistant.exceptions import ConfigEntryAuthFailed
from homeassistant.helpers.update_coordinator import DataUpdateCoordinator, UpdateFailed
from homeassistant.util import dt as dt_util

from . import mapping
from .api import AuthError, CertificateError, HubClient, HubError
from .const import DOMAIN, ENERGY_SECONDS, EVENT_DAYS, OPT_APPLIANCES, SCAN_SECONDS
from .errors import from_hub, translated

_LOGGER = logging.getLogger(__name__)


class HubCoordinator(DataUpdateCoordinator):
    """data: {"summary", "events": list|None, "energy": dict|None}."""

    def __init__(self, hass: HomeAssistant, entry: ConfigEntry, client: HubClient) -> None:
        super().__init__(hass, _LOGGER, config_entry=entry, name=DOMAIN, update_interval=timedelta(seconds=SCAN_SECONDS))
        self.entry = entry
        self.client = client
        self.last_sync = None
        self._energy = None
        self._energy_at = None
        self._energy_for = None
        self._failing: set[str] = set()  # parts already warned about

    def _fetch(self, now):
        # Only the overview, the login and the certificate take everything
        # down. A part asked for on its own fails on its own.
        summary = self.client.summary()
        events = energy = None
        if summary.get("calendar"):
            events = self._part("events", lambda: [
                mapping.event(e) for e in self.client.events(summary["today"], EVENT_DAYS)])
        appliances = [a.strip() for a in self.entry.options.get(OPT_APPLIANCES, "").split(",") if a.strip()]
        if summary.get("energy") and appliances:
            stale = self._energy_at is None or now - self._energy_at >= timedelta(seconds=ENERGY_SECONDS)
            if stale or self._energy_for != appliances:
                self._energy = self._part("energy", lambda: self._advice(appliances))
                self._energy_at, self._energy_for = now, appliances
            energy = self._energy
        return {"summary": summary, "events": events, "energy": energy}

    def _advice(self, appliances) -> dict:
        advice = self.client.recommendation(appliances)
        if advice.get("available"):
            mapping.moment(advice["start"])  # the sensor must be able to read it
        return advice

    def _part(self, name, read):
        """What an optional part answered, or None: it alone is unavailable."""
        try:
            out = read()
        except (AuthError, CertificateError):
            raise
        except HubError as err:
            # A calendar too big to read whole is unavailable, not partial.
            why = str(err)
        except (AttributeError, KeyError, TypeError, ValueError):
            why = "unexpected answer"
        else:
            self._failing.discard(name)
            return out
        if name not in self._failing:  # once until it works again
            self._failing.add(name)
            _LOGGER.warning("The Hub did not give %s: %s", name, why)
        return None

    async def _async_update_data(self):
        now = dt_util.utcnow()
        try:
            data = await self.hass.async_add_executor_job(self._fetch, now)
        except (AuthError, CertificateError) as err:
            raise from_hub(err, ConfigEntryAuthFailed) from err
        except (HubError, KeyError, TypeError, ValueError) as err:
            # The message of the Hub carries no record text.
            if isinstance(err, HubError):
                raise from_hub(err, UpdateFailed) from err
            raise translated("unexpected_answer", UpdateFailed) from err
        self.last_sync = now
        return data

    async def async_write(self, call, *args):
        """Writes, then reads again, so that a refused change is put back."""
        try:
            await self.hass.async_add_executor_job(call, *args)
        except HubError as err:
            raise from_hub(err) from err
        finally:
            await self.async_refresh()
