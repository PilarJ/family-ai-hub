"""From what the Hub answers to what the entities show, and from a change in a
to-do list to the one write the Hub allows. No Home Assistant imports."""

from __future__ import annotations

from datetime import date, datetime, timedelta, timezone, tzinfo
from zoneinfo import ZoneInfo

NEEDS_ACTION = "needs_action"
COMPLETED = "completed"


class Refused(Exception):
    """A change the Hub does not allow from a shared panel. The message is the
    key of its translation."""


def moment(value: str) -> datetime:
    # The Hub writes RFC 3339 with up to nine decimals; Python takes six.
    text = value.replace("Z", "+00:00")
    if "." in text:
        head, _, tail = text.partition(".")
        digits = len(tail) - len(tail.lstrip("0123456789"))
        text = f"{head}.{tail[:digits][:6].ljust(6, '0')}{tail[digits:]}"
    return datetime.fromisoformat(text)


def zone(summary: dict) -> tzinfo:
    try:
        return ZoneInfo(summary["time_zone"])
    except (KeyError, ValueError, OSError):
        return timezone.utc


def _due(task: dict, tz: tzinfo) -> date | datetime | None:
    if task.get("due_at"):
        return moment(task["due_at"]).astimezone(tz)
    if task.get("due_date"):
        return date.fromisoformat(task["due_date"])
    return None


def task_items(summary: dict) -> list[dict] | None:
    tasks = summary.get("tasks")
    if tasks is None:
        return None
    tz = zone(summary)
    return [
        {"uid": t["id"], "summary": t["title"], "status": NEEDS_ACTION, "due": _due(t, tz),
         "version": t["version"], "everyone": t.get("everyone", False)}
        for t in tasks["items"]
    ]


def shopping_items(summary: dict) -> list[dict] | None:
    shopping = summary.get("shopping")
    if shopping is None:
        return None
    return [
        {"uid": i["id"], "summary": i["summary"], "due": None, "version": i["version"],
         "status": COMPLETED if i["state"] == "bought" else NEEDS_ACTION}
        for i in shopping["items"]
    ]


def due_text(due: date | datetime | None, tz: tzinfo) -> str | None:
    """The way the Hub takes a term: a day, or a local time of the household."""
    if due is None:
        return None
    if isinstance(due, datetime):
        if due.tzinfo is not None:
            due = due.astimezone(tz)
        return due.strftime("%Y-%m-%dT%H:%M")
    return due.isoformat()


def plan_change(current: dict, summary: str | None, status: str | None, due, shared_panel_list: str) -> str | None:
    """What to write for an edited item: complete, check, uncheck or nothing."""
    if summary is not None and summary != current["summary"]:
        raise Refused("item_changed")
    if due != current["due"]:
        raise Refused("due_changed")
    if status is None or str(status) == current["status"]:
        return None
    done = str(status) == COMPLETED
    if shared_panel_list == "shopping":
        return "check" if done else "uncheck"
    if not done:
        raise Refused("cannot_reopen")
    if current.get("everyone"):
        raise Refused("each_ticks_own")
    return "complete"


def event(row: dict) -> dict:
    """One occurrence from event_list. The end of whole days is exclusive here."""
    if row["all_day"]:
        start: date | datetime = date.fromisoformat(row["start"])
        end: date | datetime = date.fromisoformat(row["end"]) + timedelta(days=1)
    else:
        start, end = moment(row["start_at"]), moment(row["end_at"])
        if end <= start:
            end = start + timedelta(minutes=1)
    return {"uid": row["id"] + ("/" + row["occurrence"] if row.get("occurrence") else ""),
            "summary": row["title"], "start": start, "end": end, "location": row.get("place") or None}


def deadlines(summary: dict) -> list[dict] | None:
    """Terms of open tasks, of maintenance and of expirations."""
    tasks, service = summary.get("tasks"), summary.get("service")
    if tasks is None and service is None:
        return None
    out = []
    # Every occurrence for the calendar; a Hub without them sends only the list.
    if tasks is not None and tasks.get("terms") is not None:
        tz = zone(summary)
        items = [{"uid": t["id"], "summary": t["title"], "due": _due(t, tz)} for t in tasks["terms"]]
    else:
        items = task_items(summary) or []
    for item in items:
        due = item["due"]
        if due is None:
            continue
        end = due + (timedelta(minutes=30) if isinstance(due, datetime) else timedelta(days=1))
        out.append({"uid": item["uid"], "summary": item["summary"], "start": due, "end": end, "location": None})
    shown = {e["uid"]: e["start"].date() if isinstance(e["start"], datetime) else e["start"] for e in out}
    today = date.fromisoformat(summary["today"]) if summary.get("today") else None
    for row in (service or {}).get("items", []):
        day = date.fromisoformat(row["date"])
        task = shown.get(row.get("task_id"))
        # One line only for one term: the same day, or both waiting.
        if task is not None and (task == day or today is not None and task <= today and day <= today):
            continue
        out.append({"uid": row["id"], "summary": row["title"], "start": day, "end": day + timedelta(days=1),
                    "location": None})
    return out


def cut_off(summary: dict, end: datetime) -> bool:
    """Whether a range reaches days of which the Hub sent only a part."""
    until = (summary.get("tasks") or {}).get("terms_until")
    return bool(until) and end > _instant(date.fromisoformat(until), zone(summary))


def _instant(value: date | datetime, tz: tzinfo) -> datetime:
    if isinstance(value, datetime):
        return value
    return datetime(value.year, value.month, value.day, tzinfo=tz)


def between(events: list[dict], start: datetime, end: datetime, tz: tzinfo) -> list[dict]:
    found = [e for e in events if _instant(e["start"], tz) < end and _instant(e["end"], tz) > start]
    return sorted(found, key=lambda e: (_instant(e["start"], tz), e["summary"]))


def upcoming(events: list[dict], now: datetime, tz: tzinfo) -> dict | None:
    """The event that runs now or comes next."""
    live = [e for e in events if _instant(e["end"], tz) > now]
    return min(live, key=lambda e: (_instant(e["start"], tz), e["summary"]), default=None)
