"""The batch loop shared by the expiry sweeper and the refund worker."""

import asyncio

from orders.worker import PeriodicWorker


class Batches(PeriodicWorker):
    name = "test"

    def __init__(self, results: list[int | Exception]) -> None:
        super().__init__(interval_s=60, batch_size=2)
        self.results = results
        self.calls = 0
        self.idle = asyncio.Event()

    async def run_once(self) -> int:
        self.calls += 1
        r = self.results.pop(0) if self.results else 0
        if isinstance(r, Exception):
            raise r
        if r < 2:
            self.idle.set()
        return r


async def test_full_batches_run_on_a_wake_skips_the_interval_and_stop_ends() -> None:
    w = Batches([2, 2, 1, 0])
    task = asyncio.create_task(w.run())
    await asyncio.wait_for(w.idle.wait(), 1)
    assert w.calls == 3 and w.running, "a full batch is followed at once; a short one sleeps"
    w.idle.clear()
    w.wake()
    await asyncio.wait_for(w.idle.wait(), 1)
    assert w.calls == 4
    w.stop()
    await asyncio.wait_for(task, 1)
    assert not w.running


async def test_a_failed_pass_is_retried() -> None:
    w = Batches([ConnectionError("db"), 0])
    task = asyncio.create_task(w.run())
    await asyncio.wait_for(w.idle.wait(), 2)
    assert w.calls == 2 and w.running
    w.stop()
    await asyncio.wait_for(task, 1)
