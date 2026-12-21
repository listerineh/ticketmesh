"""The event an order names, from catalog (phase 13 task b5a, TicketStudio F6 decision 7).

An unpublished event is a draft again, and catalog's public read answers 404
for it; a buyer's paid order must still say what it was for. So at placement
orders reads the event once, through catalog's sidecar (the read is public:
no token), and keeps a snapshot on the order: its name, date, venue and city.

Like promotions, catalog never blocks a sale: a slow, failing or absent
catalog (CATALOG_URL unset), or an answer that does not read, leaves the
order without a snapshot, and TicketStudio shows the order without them.
"""

import uuid
from dataclasses import dataclass
from datetime import datetime
from typing import Any, Protocol

import httpx
import structlog

log = structlog.get_logger("orders.catalog")


@dataclass(frozen=True)
class EventSnapshot:
    name: str
    starts_at: datetime
    venue_name: str
    city: str

    def as_json(self) -> dict[str, Any]:
        """As stored in orders.event and answered in C6's `event`."""
        return {
            "name": self.name,
            "startsAt": self.starts_at.isoformat().replace("+00:00", "Z"),
            "venue": {"name": self.venue_name, "city": self.city},
        }


class Catalog(Protocol):
    async def snapshot(self, event_id: uuid.UUID) -> EventSnapshot | None: ...


class NoCatalog:
    """No catalog to ask: orders carry no snapshot."""

    async def snapshot(self, event_id: uuid.UUID) -> EventSnapshot | None:
        return None


def snapshot_of(body: dict[str, Any]) -> EventSnapshot:
    """C1's event, read for the four fields kept; anything else is ignored."""
    venue = body["venue"]
    name, venue_name, city = str(body["name"]), str(venue["name"]), str(venue["city"])
    if not (name and venue_name and city):
        raise ValueError("an event without a name, venue or city")
    starts_at = datetime.fromisoformat(str(body["startsAt"]).replace("Z", "+00:00"))
    if starts_at.tzinfo is None:
        raise ValueError("startsAt without an offset")
    return EventSnapshot(name, starts_at, venue_name, city)


class HttpCatalog:
    def __init__(self, http: httpx.AsyncClient, base_url: str, deadline_s: float) -> None:
        self._http = http
        self._base = base_url.rstrip("/")
        self._deadline = deadline_s

    async def snapshot(self, event_id: uuid.UUID) -> EventSnapshot | None:
        try:
            resp = await self._http.get(f"{self._base}/v1/events/{event_id}", timeout=self._deadline)
            resp.raise_for_status()
            return snapshot_of(resp.json())
        except Exception as exc:
            # Slow, down, 404 (unpublished in between) or nonsense: no snapshot.
            log.warning("catalog unavailable, the order keeps no event snapshot", event_id=str(event_id), err=repr(exc))
            return None
