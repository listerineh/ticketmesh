"""Outbox relay: Postgres outbox rows -> NATS JetStream.

Delivery is at-least-once: if we crash after JetStream acked but before our
commit, the row is published again on the next pass. JetStream drops that
repeat (same Nats-Msg-Id inside the duplicate window) and consumers keep an
inbox, so effects still happen once.
"""

import asyncio
import json
from collections.abc import Callable
from datetime import UTC, datetime
from typing import Protocol

import structlog
from opentelemetry import context, propagate, trace
from opentelemetry.trace import SpanKind
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from payments.models import OutboxMessage

log = structlog.get_logger("payments.outbox")
tracer = trace.get_tracer("payments-outbox")

PAYMENTS_STREAM = "PAYMENTS"


class Publisher(Protocol):
    async def publish(self, subject: str, payload: bytes, *, msg_id: str, headers: dict[str, str]) -> None: ...


class Relay:
    def __init__(
        self,
        sessions: async_sessionmaker[AsyncSession],
        publisher: Publisher,
        *,
        batch_size: int = 50,
        idle_s: float = 0.25,
        clock: Callable[[], datetime] = lambda: datetime.now(UTC),
    ) -> None:
        self._sessions = sessions
        self._publisher = publisher
        self._batch = batch_size
        self._idle = idle_s
        self._clock = clock
        self._stopping = asyncio.Event()
        self.running = False

    async def run_once(self) -> int:
        """Publishes one batch; returns how many rows were published."""
        async with self._sessions.begin() as s:
            # SKIP LOCKED: concurrent relays (one per replica) take disjoint rows.
            rows = (
                await s.execute(
                    select(OutboxMessage)
                    .where(OutboxMessage.published_at.is_(None))
                    .order_by(OutboxMessage.created_at)
                    .limit(self._batch)
                    .with_for_update(skip_locked=True)
                )
            ).scalars()
            sent = 0
            for row in rows:
                await self._publish(row)
                row.published_at = self._clock()
                sent += 1
            return sent

    async def _publish(self, row: OutboxMessage) -> None:
        # Continue the trace of the request that wrote the row.
        parent = propagate.extract({"traceparent": row.traceparent}) if row.traceparent else context.Context()
        with tracer.start_as_current_span(
            f"{row.subject} publish",
            context=parent,
            kind=SpanKind.PRODUCER,
            attributes={
                "messaging.system": "nats",
                "messaging.destination.name": row.subject,
                "messaging.message.id": str(row.id),
            },
        ):
            headers: dict[str, str] = {}
            propagate.inject(headers)
            await self._publisher.publish(
                row.subject, json.dumps(row.payload).encode(), msg_id=str(row.id), headers=headers
            )

    async def run(self) -> None:
        self.running = True
        backoff = 0.0
        try:
            while not self._stopping.is_set():
                try:
                    n = await self.run_once()
                    backoff = 0.0
                    if n == 0:
                        await self._sleep(self._idle)
                except Exception:
                    # The batch rolled back: rows stay unpublished and are retried.
                    backoff = min(backoff * 2 or 0.25, 5.0)
                    log.exception("outbox relay pass failed", backoff_s=backoff)
                    await self._sleep(backoff)
        finally:
            self.running = False

    async def _sleep(self, seconds: float) -> None:
        try:
            await asyncio.wait_for(self._stopping.wait(), timeout=seconds)
        except TimeoutError:
            pass

    def stop(self) -> None:
        self._stopping.set()


class JetStreamPublisher:
    """Publishes to JetStream and waits for the stream's ack."""

    def __init__(self, js: object) -> None:
        self._js = js

    async def publish(self, subject: str, payload: bytes, *, msg_id: str, headers: dict[str, str]) -> None:
        # Nats-Msg-Id: JetStream drops repeats of this id in its duplicate window.
        await self._js.publish(subject, payload, headers={**headers, "Nats-Msg-Id": msg_id}, timeout=5)  # type: ignore[attr-defined]


async def ensure_stream(js: object) -> None:
    """payments owns the PAYMENTS stream (every subject under payments.>)."""
    from nats.js.api import StorageType, StreamConfig  # local import keeps nats optional for unit tests

    config = StreamConfig(
        name=PAYMENTS_STREAM,
        subjects=["payments.>"],
        storage=StorageType.FILE,
        duplicate_window=120,
        max_age=7 * 24 * 3600,
    )
    try:
        await js.stream_info(PAYMENTS_STREAM)  # type: ignore[attr-defined]
        await js.update_stream(config)  # type: ignore[attr-defined]
    except Exception:
        await js.add_stream(config)  # type: ignore[attr-defined]
