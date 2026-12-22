"""JetStream consumers: every payments.payment.* event for the payment saga
(durable orders-payments), and catalog.event.cancelled for the refunds of a
cancelled event (durable orders-catalog, C23). Each waits for its own stream,
so a catalog that has not started never holds payments back.

Same policy as every ticketmesh consumer: explicit acks, MaxDeliver 5 with
backoff between attempts, and anything that cannot succeed goes to the DLQ
stream (dlq.<durable>.<subject>) and is terminated, so it never blocks the
messages behind it."""

import asyncio
from collections.abc import Mapping
from dataclasses import dataclass
from typing import Any, Protocol

import structlog
from opentelemetry import metrics, propagate, trace
from opentelemetry.trace import SpanKind, StatusCode

from orders.events import EVENT_CANCELLED_SUBJECT
from orders.saga import Outcome, Result

log = structlog.get_logger("orders.consumer")
tracer = trace.get_tracer("orders-consumer")
messages = metrics.get_meter("orders-consumer").create_counter(
    "orders.messages", description="messages handled, by outcome"
)

DLQ_STREAM = "DLQ"
MAX_DELIVER = 5
# Delay before redelivery after the n-th failed attempt (seconds).
BACKOFF = [1.0, 5.0, 15.0, 30.0]


@dataclass(frozen=True)
class Subscription:
    durable: str
    subject: str
    stream: str


SUBSCRIPTIONS = [
    Subscription("orders-payments", "payments.payment.>", "PAYMENTS"),
    Subscription("orders-catalog", EVENT_CANCELLED_SUBJECT, "CATALOG"),
]


class MessageProcessor(Protocol):
    async def process(self, subject: str, data: bytes, *, attempt: int = 1) -> Result: ...


def decide(outcome: Outcome, delivered: int) -> Outcome:
    """A transient failure on the last allowed delivery is poison."""
    if outcome == Outcome.RETRY and delivered >= MAX_DELIVER:
        return Outcome.POISON
    return outcome


def backoff(delivered: int) -> float:
    return BACKOFF[min(max(delivered, 1) - 1, len(BACKOFF) - 1)]


def lower_keys(headers: Mapping[str, str] | None) -> dict[str, str]:
    """NATS header names are case-sensitive; trace headers may arrive in any case."""
    return {k.lower(): v for k, v in (headers or {}).items()}


class Processors:
    """One processor per subject; the payment saga takes the rest (and refuses what it does not know)."""

    def __init__(self, saga: MessageProcessor, cancellations: MessageProcessor) -> None:
        self._saga = saga
        self._cancellations = cancellations

    async def process(self, subject: str, data: bytes, *, attempt: int = 1) -> Result:
        chosen = self._cancellations if subject == EVENT_CANCELLED_SUBJECT else self._saga
        return await chosen.process(subject, data, attempt=attempt)


class Runner:
    def __init__(self, js: Any, processor: MessageProcessor, *, fetch_timeout_s: float = 1.0) -> None:
        self._js = js
        self._processor = processor
        self._fetch_timeout = fetch_timeout_s
        self._stopping = asyncio.Event()
        self.running = False

    async def _ensure_dlq(self) -> None:
        from nats.js.api import StorageType, StreamConfig
        from nats.js.errors import NotFoundError

        dlq = StreamConfig(name=DLQ_STREAM, subjects=["dlq.>"], storage=StorageType.FILE, max_age=14 * 24 * 3600)
        try:
            await self._js.stream_info(DLQ_STREAM)
            await self._js.update_stream(dlq)
        except NotFoundError:
            await self._js.add_stream(dlq)

    async def _wait_for(self, stream: str) -> bool:
        """Its producer creates it; wait instead of racing it. False when stopped meanwhile."""
        from nats.js.errors import NotFoundError

        while not self._stopping.is_set():
            try:
                await self._js.stream_info(stream)
                return True
            except NotFoundError:
                log.warning("waiting for stream", stream=stream)
                await self._sleep(2)
        return False

    async def run(self) -> None:
        """Readiness counts the consumers as running from here on, including
        while they wait for a peer's stream: a service must not be unready
        just because another one has not started yet (start order is free).
        It stops counting when either ends."""
        self.running = True
        try:
            await self._ensure_dlq()
            async with asyncio.TaskGroup() as tasks:
                for sub in SUBSCRIPTIONS:
                    tasks.create_task(self._consume(sub), name=sub.durable)
        finally:
            self.running = False
            log.info("consumer stopped")

    async def _consume(self, sub: Subscription) -> None:
        from nats.js.api import AckPolicy, ConsumerConfig, DeliverPolicy

        if not await self._wait_for(sub.stream):
            return
        config = ConsumerConfig(
            durable_name=sub.durable,
            filter_subject=sub.subject,
            ack_policy=AckPolicy.EXPLICIT,
            deliver_policy=DeliverPolicy.ALL,
            ack_wait=30,
            max_deliver=MAX_DELIVER,
            max_ack_pending=64,
        )
        psub = await self._js.pull_subscribe(sub.subject, durable=sub.durable, stream=sub.stream, config=config)
        log.info("consuming", stream=sub.stream, durable=sub.durable)
        try:
            await self._loop(sub, psub)
        finally:
            await psub.unsubscribe()

    async def _loop(self, sub: Subscription, psub: Any) -> None:
        from nats.errors import TimeoutError as FetchTimeout

        while not self._stopping.is_set():
            try:
                batch = await psub.fetch(16, timeout=self._fetch_timeout)
            except FetchTimeout:
                continue
            except Exception:
                log.exception("fetch failed", durable=sub.durable)
                await self._sleep(1)
                continue
            for msg in batch:
                # Finish what was fetched even when stopping: un-acked messages
                # would only be redelivered after AckWait.
                await self.handle(sub, msg)

    async def handle(self, sub: Subscription, msg: Any) -> Outcome:
        parent = propagate.extract(lower_keys(msg.headers))
        delivered = int(msg.metadata.num_delivered) if msg.metadata else 1
        with tracer.start_as_current_span(
            f"{msg.subject} process",
            context=parent,
            kind=SpanKind.CONSUMER,
            attributes={
                "messaging.system": "nats",
                "messaging.destination.name": msg.subject,
                "messaging.nats.delivered": delivered,
            },
        ) as span:
            res = await self._processor.process(msg.subject, msg.data, attempt=delivered)
            outcome = decide(res.outcome, delivered)
            span.set_attribute("messaging.message.id", res.message_id)
            span.set_attribute("ticketmesh.outcome", str(outcome))
            span.set_attribute("ticketmesh.duplicate", res.duplicate)
            messages.add(1, {"outcome": str(outcome), "duplicate": res.duplicate, "subject": msg.subject})
            bound = log.bind(message_id=res.message_id, delivered=delivered, subject=msg.subject)

            if outcome == Outcome.ACK:
                bound.info("duplicate delivery ignored" if res.duplicate else "message processed")
                await msg.ack()
            elif outcome == Outcome.RETRY:
                if res.err:
                    span.record_exception(res.err)
                delay = backoff(delivered)
                bound.warning("transient failure, will retry", err=str(res.err), in_s=delay)
                await msg.nak(delay=delay)
            else:
                if res.err:
                    span.record_exception(res.err)
                span.set_status(StatusCode.ERROR, "dead-lettered")
                try:
                    await self._dead_letter(sub, msg, res)
                except Exception:
                    # Could not park it: leave it for redelivery rather than lose it.
                    bound.exception("dead-letter publish failed")
                    await msg.nak(delay=BACKOFF[-1])
                    return Outcome.RETRY
                bound.error("message dead-lettered", err=str(res.err))
                await msg.term()
            return outcome

    async def _dead_letter(self, sub: Subscription, msg: Any, res: Result) -> None:
        headers = {k: v for k, v in (msg.headers or {}).items() if k.lower() != "nats-msg-id"}
        headers["Ticketmesh-Error"] = str(res.err)[:512]
        headers["Ticketmesh-Original-Subject"] = msg.subject
        await self._js.publish(f"dlq.{sub.durable}.{msg.subject}", msg.data, headers=headers, timeout=5)

    async def _sleep(self, seconds: float) -> None:
        try:
            await asyncio.wait_for(self._stopping.wait(), timeout=seconds)
        except TimeoutError:
            pass

    def stop(self) -> None:
        self._stopping.set()
