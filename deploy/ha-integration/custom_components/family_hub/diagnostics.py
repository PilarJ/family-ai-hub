"""Diagnostics without secrets and without any text of a record."""

from __future__ import annotations

from .const import CONF_ALLOW_INSECURE, CONF_FINGERPRINT, CONF_URL, DOMAIN


async def async_get_config_entry_diagnostics(hass, entry) -> dict:
    coordinator = hass.data[DOMAIN][entry.entry_id]
    data = coordinator.data or {}
    summary = data.get("summary") or {}
    parts = {}
    for name in ("tasks", "shopping", "service"):
        part = summary.get(name)
        parts[name] = None if part is None else {k: v for k, v in part.items() if isinstance(v, (int, bool))}
        if part is not None:
            parts[name]["items"] = len(part.get("items", []))
    events = data.get("events")
    return {
        "connection": {
            "scheme": entry.data[CONF_URL].split("://")[0],
            "pinned_certificate": bool(entry.data.get(CONF_FINGERPRINT)),
            "allow_insecure": bool(entry.data.get(CONF_ALLOW_INSECURE)),
        },
        "online": coordinator.last_update_success,
        "last_sync": coordinator.last_sync.isoformat() if coordinator.last_sync else None,
        "parts": parts,
        "events": None if events is None else len(events),
        "energy": (data.get("energy") or {}).get("data"),
    }
