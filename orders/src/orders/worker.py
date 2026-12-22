"""A background loop that works in batches: the expiry sweeper and the refund
worker. A full batch is followed by the next one at once; otherwise the loop
sleeps until the interval passes or someone wakes it."""

import asyncio
from abc import ABC, abstractmethod

import structlog

log = structlog.get_logger("orders.worker")


class PeriodicWorker(ABC):
    name: str

    def __init__(self, *, interval_s: float, batch_size: int) -> None:
        self._interval = interval_s
        self._batch = batch_size
        self._stopping = False
        self._woken = asyncio.Event()
        self.running = False

    @abstractmethod
    async def run_once(self) -> int:
        """One batch; returns how many it handled."""

    async def run(self) -> None:
        self.running = True
        backoff = 0.0
        try:
            while not self._stopping:
                self._woken.clear()  # a wake from here on is for the next pass
                try:
                    n = await self.run_once()
                    backoff = 0.0
                    if n < self._batch:
                        await self._sleep(self._interval)
                except Exception:
                    # The transaction in hand rolled back: it is retried next pass.
                    backoff = min(backoff * 2 or 0.5, 10.0)
                    log.exception("pass failed", worker=self.name, backoff_s=backoff)
                    await self._sleep(backoff)
        finally:
            self.running = False

    async def _sleep(self, seconds: float) -> None:
        try:
            await asyncio.wait_for(self._woken.wait(), timeout=seconds)
        except TimeoutError:
            pass

    def wake(self) -> None:
        """There is work now: do not wait for the interval."""
        self._woken.set()

    def stop(self) -> None:
        self._stopping = True
        self._woken.set()
