from dataclasses import dataclass
from datetime import date, datetime


@dataclass
class CalendarEvent:
    start: date | datetime
    end: date | datetime
    summary: str
    uid: str | None = None
    location: str | None = None
    description: str | None = None


class CalendarEntity:
    pass
