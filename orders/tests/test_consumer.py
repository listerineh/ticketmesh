"""Ack / retry / dead-letter decisions of the consumer, with NATS faked."""

import asyncio
from dataclasses import dataclass, field
from types import SimpleNamespace
from typing import Any

import pytest

from orders.consumer import BACKOFF, MAX_DELIVER, SUBSCRIPTIONS, Processors, Runner, backoff, decide, lower_keys
from orders.saga import Outcome, Result

SUB = SUBSCRIPTIONS[0]


@dataclass
class FakeMsg:
    delivered: int = 1
    subject: str = "payments.payment.succeeded"
    data: bytes = b"{}"
    headers: dict[str, str] | None = field(default_factory=lambda: {"Nats-Msg-Id": "m-1", "traceparent": "x"})
    acts: list[Any] = field(default_factory=list)

    @property
    def metadata(self) -> Any:
        return SimpleNamespace(num_delivered=self.delivered)

    async def ack(self) -> None:
        self.acts.append("ack")

    async def nak(self, delay: float | None = None) -> None:
        self.acts.append(("nak", delay))

    async def term(self) -> None:
        self.acts.append("term")


class FakeJS:
    def __init__(self, fail: bool = False) -> None:
        self.fail = fail
        self.published: list[tuple[str, dict[str, str]]] = []

    async def publish(self, subject: str, data: bytes, *, headers: dict[str, str], timeout: float) -> None:  # noqa: ASYNC109 - mirrors nats-py
        if self.fail:
            raise ConnectionError("nats down")
        self.published.append((subject, headers))


class FakeProcessor:
    def __init__(self, result: Result) -> None:
        self.result = result
        self.attempts: list[int] = []

    async def process(self, subject: str, data: bytes, *, attempt: int = 1) -> Result:
        self.attempts.append(attempt)
        return self.result


def runner(result: Result, js: FakeJS | None = None) -> tuple[Runner, FakeJS, FakeProcessor]:
    js = js or FakeJS()
    proc = FakeProcessor(result)
    return Runner(js, proc), js, proc


def test_decide_and_backoff() -> None:
    assert decide(Outcome.RETRY, MAX_DELIVER - 1) == Outcome.RETRY
    assert decide(Outcome.RETRY, MAX_DELIVER) == Outcome.POISON
    assert decide(Outcome.ACK, MAX_DELIVER) == Outcome.ACK
    assert [backoff(n) for n in (1, 2, 4, 9)] == [BACKOFF[0], BACKOFF[1], BACKOFF[3], BACKOFF[-1]]


def test_lower_keys() -> None:
    assert lower_keys({"TraceParent": "a"}) == {"traceparent": "a"} and lower_keys(None) == {}


async def test_ack() -> None:
    r, js, proc = runner(Result(Outcome.ACK, "m-1"))
    msg = FakeMsg(delivered=2)
    assert await r.handle(SUB, msg) == Outcome.ACK
    assert msg.acts == ["ack"] and proc.attempts == [2] and js.published == []


async def test_retry_naks_with_backoff() -> None:
    r, _, _ = runner(Result(Outcome.RETRY, "m-1", err=TimeoutError("psp")))
    msg = FakeMsg(delivered=2)
    assert await r.handle(SUB, msg) == Outcome.RETRY
    assert msg.acts == [("nak", BACKOFF[1])]


@pytest.mark.parametrize(
    "result", [Result(Outcome.POISON, "m-1", err=ValueError("bad")), Result(Outcome.RETRY, "m-1", err=TimeoutError())]
)
async def test_poison_and_exhausted_retries_are_dead_lettered(result: Result) -> None:
    r, js, _ = runner(result)
    msg = FakeMsg(delivered=MAX_DELIVER)
    assert await r.handle(SUB, msg) == Outcome.POISON
    assert msg.acts == ["term"]
    [(subject, headers)] = js.published
    assert subject == f"dlq.{SUB.durable}.payments.payment.succeeded"
    assert "Nats-Msg-Id" not in headers, "the DLQ copy must not be dropped as a duplicate"
    assert headers["Ticketmesh-Original-Subject"] == "payments.payment.succeeded" and headers["traceparent"] == "x"


async def test_dead_letter_failure_keeps_the_message() -> None:
    r, _, _ = runner(Result(Outcome.POISON, "m-1", err=ValueError("bad")), FakeJS(fail=True))
    msg = FakeMsg()
    assert await r.handle(SUB, msg) == Outcome.RETRY
    assert msg.acts == [("nak", BACKOFF[-1])]


async def test_each_subject_reaches_its_own_processor() -> None:
    saga, cancels = FakeProcessor(Result(Outcome.ACK, "s")), FakeProcessor(Result(Outcome.ACK, "c"))
    both = Processors(saga, cancels)
    assert (await both.process("catalog.event.cancelled", b"{}", attempt=3)).message_id == "c"
    assert (await both.process("payments.payment.succeeded", b"{}")).message_id == "s"
    assert (await both.process("catalog.event.published", b"{}")).message_id == "s", "the saga refuses the unknown"
    assert cancels.attempts == [3] and saga.attempts == [1, 1]


class WaitingJS:
    """JetStream where the peer's stream does not exist yet."""

    def __init__(self) -> None:
        self.asked: list[str] = []
        self.waiting = asyncio.Event()  # set once the peer's stream was asked for

    async def stream_info(self, name: str) -> Any:
        from nats.js.errors import NotFoundError

        self.asked.append(name)
        if {"PAYMENTS", "CATALOG"} <= set(self.asked):  # both consumers wait, each for its own
            self.waiting.set()
        raise NotFoundError

    async def add_stream(self, config: Any) -> None:
        pass

    async def pull_subscribe(self, *a: Any, **kw: Any) -> Any:
        raise AssertionError("must not subscribe before the stream exists")


async def test_ready_while_waiting_for_the_peer_stream_and_stops_cleanly() -> None:
    js = WaitingJS()
    r = Runner(js, FakeProcessor(Result(Outcome.ACK, "m")))
    task = asyncio.create_task(r.run())
    await js.waiting.wait()
    assert r.running, "waiting for another service's stream must not make us unready"
    r.stop()
    await asyncio.wait_for(task, timeout=1)
    assert not r.running
