"""One pass of the check, without a database: its limits and what stops it.
Which payments it claims, and that replicas never share one, is in test_integration.py."""

import asyncio
import uuid
from datetime import UTC, datetime
from typing import Any

from payments.checker import Checker, Waiting
from payments.providers import (
    ProviderRefusedError,
    ProviderUnavailableError,
    Refund,
    RefundStatus,
    SessionStatus,
    SessionView,
)

NOW = datetime(2027, 1, 1, 12, 0, tzinfo=UTC)


class Provider:
    def __init__(self, answers: dict[str, Any]) -> None:
        self.answers, self.asked = answers, list[str]()

    async def read_session(self, ref: str) -> SessionView:
        self.asked.append(ref)
        answer = self.answers.get(ref, SessionView(SessionStatus.OPEN))
        if isinstance(answer, Exception):
            raise answer
        assert isinstance(answer, SessionView)
        return answer

    async def read_refund(self, ref: str) -> Refund:
        self.asked.append(ref)
        return Refund(ref, "pi_1", 100, "USD", self.answers[ref])


class Pass(Checker):
    """Claims from a list instead of the database."""

    def __init__(self, provider: Provider, refs: list[str], **kw: Any) -> None:
        self.ended: list[SessionStatus] = []
        self.moved: list[Refund] = []

        async def conclude(_: uuid.UUID, view: SessionView) -> bool:
            self.ended.append(view.status)
            return True

        async def follow(_: uuid.UUID, refund: Refund) -> bool:
            self.moved.append(refund)
            return True

        super().__init__(None, provider, conclude, follow, clock=lambda: NOW, **{"pause_s": 0, **kw})  # type: ignore[arg-type]
        self._refs = refs

    async def _claim(self, started: datetime) -> Waiting | None:
        assert started == NOW
        if not self._refs:
            return None
        ref = self._refs.pop(0)
        return Waiting(uuid.uuid4(), ref, is_refund=ref.startswith("re_"))


async def test_asks_about_each_and_ends_only_what_ended() -> None:
    provider = Provider({"b": SessionView(SessionStatus.EXPIRED), "c": SessionView(SessionStatus.UNKNOWN)})
    check = Pass(provider, ["a", "b", "c"])
    assert await check.run_once() == 3
    assert provider.asked == ["a", "b", "c"] and check.ended == [SessionStatus.EXPIRED, SessionStatus.UNKNOWN]


async def test_a_refund_is_followed_only_when_it_moved() -> None:
    provider = Provider({"re_1": RefundStatus.PENDING, "re_2": RefundStatus.SUCCEEDED, "re_3": RefundStatus.FAILED})
    check = Pass(provider, ["re_1", "a", "re_2", "re_3"])
    assert await check.run_once() == 4 and provider.asked == ["re_1", "a", "re_2", "re_3"]
    assert [r.ref for r in check.moved] == ["re_2", "re_3"] and check.ended == []


async def test_a_provider_that_is_down_stops_the_pass() -> None:
    provider = Provider({"a": ProviderUnavailableError("503")})
    assert await Pass(provider, ["a", "b"]).run_once() == 1 and provider.asked == ["a"]


async def test_one_bad_answer_does_not_stop_the_others() -> None:
    provider = Provider({"a": ProviderRefusedError("400"), "b": SessionView(SessionStatus.EXPIRED)})
    check = Pass(provider, ["a", "b"])
    assert await check.run_once() == 2 and check.ended == [SessionStatus.EXPIRED]


async def test_a_pass_ends_when_its_time_does() -> None:
    ticks = iter(range(100))
    provider = Provider({})
    check = Pass(provider, ["a"] * 50, budget_s=5, monotonic=lambda: float(next(ticks)))
    assert await check.run_once() == 4, "a second a turn, five in all with the first look at the clock"


async def test_requests_are_spaced() -> None:
    loop = asyncio.get_running_loop()
    began = loop.time()
    assert await Pass(Provider({}), ["a", "b", "c"], pause_s=0.03).run_once() == 3
    assert loop.time() - began >= 0.085


async def test_the_loop_survives_a_failure_and_stops_when_told() -> None:
    class Failing(Pass):
        passes = 0

        async def run_once(self) -> int:
            self.passes += 1
            raise RuntimeError("database gone")

    check = Failing(Provider({}), [], every_s=0.005)
    task = asyncio.create_task(check.run())
    await asyncio.sleep(0.05)
    assert check.running and check.passes > 1
    check.stop()
    await asyncio.wait_for(task, 1)
    assert not check.running
