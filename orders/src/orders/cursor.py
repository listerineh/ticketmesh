"""The opaque cursor of the buyer's order list (C6): base64url of
["<createdAt ISO>", "<order id>"], the last order of the page before.

Opaque to clients, not secret: the query is always scoped to the caller, so
a hand-made cursor can only skip ahead in the caller's own orders."""

import base64
import binascii
import json
import uuid
from datetime import datetime

from orders.errors import InvalidCursorError

MAX_LENGTH = 200


def encode(created_at: datetime, order_id: uuid.UUID) -> str:
    raw = json.dumps([created_at.isoformat(), str(order_id)], separators=(",", ":"))
    return base64.urlsafe_b64encode(raw.encode()).decode().rstrip("=")


def decode(cursor: str) -> tuple[datetime, uuid.UUID]:
    if not cursor or len(cursor) > MAX_LENGTH:
        raise InvalidCursorError(cursor)
    try:
        raw = base64.urlsafe_b64decode(cursor + "=" * (-len(cursor) % 4))
        created, order_id = json.loads(raw)
        at = datetime.fromisoformat(created)
        if at.tzinfo is None:
            raise ValueError("naive time")
        return at, uuid.UUID(order_id)
    except (binascii.Error, UnicodeDecodeError, ValueError, TypeError) as exc:
        raise InvalidCursorError(cursor) from exc
