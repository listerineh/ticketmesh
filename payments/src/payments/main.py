"""App factory and process entry point.

Shutdown order on SIGTERM, same as every ticketmesh service:
  1. readiness fails, so the load balancer stops sending traffic;
  2. keep serving for drain_delay_s;
  3. stop accepting, let in-flight requests finish (uvicorn);
  4. stop the consumer (it finishes the batch in hand) and the outbox relay,
     then close NATS, the database and telemetry.
"""

import asyncio
import signal
from collections.abc import AsyncIterator, Generator
from contextlib import asynccontextmanager, contextmanager
from dataclasses import dataclass, field
from typing import Any

import httpx
import nats
import structlog
import uvicorn
from fastapi import FastAPI
from fastapi.responses import JSONResponse
from sqlalchemy import text
from sqlalchemy.ext.asyncio import AsyncEngine

from payments import db, pubsub, webhooks
from payments.checker import Checker
from payments.config import Settings, settings
from payments.consumer import Runner
from payments.outbox import JetStreamPublisher, Relay, ensure_stream
from payments.processor import PaidEvent, Processor, RefundEvent, RefusedEvent
from payments.providers.stripe import StripeProvider
from payments.providers.tokens import SimulatedProvider
from payments.telemetry import setup_logging, setup_tracing

log = structlog.get_logger("payments")


class DrainingServer(uvicorn.Server):
    """uvicorn installs its own SIGTERM handler inside serve(), which would
    stop the server before readiness has a chance to fail. Disable that; the
    handler in serve() below drains first, then sets should_exit."""

    @contextmanager
    def capture_signals(self) -> Generator[None]:
        yield


@dataclass
class State:
    draining: bool = False
    tasks: list[asyncio.Task[Any]] = field(default_factory=list)
    runner: Runner | None = None
    engine: AsyncEngine | None = None
    relay: Relay | None = None
    nc: Any = None
    processor: Processor | None = None
    checker: Checker | None = None
    http: httpx.AsyncClient | None = None


def create_app(cfg: Settings, state: State | None = None) -> FastAPI:
    st = state or State()

    @asynccontextmanager
    async def lifespan(app: FastAPI) -> AsyncIterator[None]:
        st.engine = db.engine(cfg.database_url)
        sessions = db.sessions(st.engine)
        st.http = httpx.AsyncClient()
        hosted = None
        if cfg.stripe_secret_key is not None:
            hosted = StripeProvider(
                st.http, api_url=cfg.stripe_api_url, secret_key=cfg.stripe_secret_key.get_secret_value()
            )
        st.processor = Processor(
            sessions,
            SimulatedProvider() if cfg.allow_tokens else None,
            hosted=hosted,
            return_origins=cfg.allowed_return_origins,
        )
        if hosted is not None:
            st.checker = Checker(
                sessions,
                hosted,
                st.processor.conclude,
                st.processor.follow,
                after_s=cfg.check_after_s,
                every_s=cfg.check_interval_s,
            )
        if cfg.bus == "pubsub":
            # Scale to zero: no connection, no loops. Pub/Sub pushes, the
            # scheduler ticks, and the relay drains inline (pubsub.py).
            assert cfg.pubsub_project
            publisher = pubsub.PubSubPublisher(st.http, cfg.pubsub_project, emulator_host=cfg.pubsub_emulator_host)
            st.relay = Relay(sessions, publisher)
        else:
            st.nc = await nats.connect(cfg.nats_url, name="payments", max_reconnect_attempts=-1)
            js = st.nc.jetstream()
            await ensure_stream(js)
            st.relay = Relay(sessions, JetStreamPublisher(js), idle_s=cfg.relay_interval_s)
            st.tasks.append(asyncio.create_task(st.relay.run(), name="outbox-relay"))
            st.runner = Runner(js, st.processor)
            st.tasks.append(asyncio.create_task(st.runner.run(), name="consumer"))
            if st.checker is not None:
                st.tasks.append(asyncio.create_task(st.checker.run(), name="checker"))
        log.info("started", bus=cfg.bus, hosted=hosted is not None, tokens=cfg.allow_tokens)
        try:
            yield
        finally:
            # In-flight requests are done by now; drain the background work.
            if st.runner is not None:
                st.runner.stop()
            if st.checker is not None:
                st.checker.stop()
            st.relay.stop()
            await asyncio.gather(*st.tasks, return_exceptions=True)
            if st.nc is not None:
                await st.nc.drain()
            if st.http is not None:
                await st.http.aclose()
            await st.engine.dispose()
            log.info("stopped")

    app = FastAPI(title="ticketmesh payments", lifespan=lifespan, docs_url=None, redoc_url=None, openapi_url=None)

    async def drain_outbox() -> int:
        assert st.relay is not None
        return await pubsub.drain(st.relay.run_once)

    if cfg.stripe_webhook_secret is not None:

        async def settle(paid: PaidEvent) -> bool:
            assert st.processor is not None
            return await st.processor.settle(paid)

        async def follow(refund: RefundEvent) -> bool:
            assert st.processor is not None
            return await st.processor.follow_event(refund)

        async def refuse(refused: RefusedEvent) -> bool:
            assert st.processor is not None
            return await st.processor.refuse(refused)

        app.include_router(
            webhooks.router(
                settle,
                follow,
                refuse,
                secret=cfg.stripe_webhook_secret.get_secret_value(),
                # NATS has a relay running; scaled to zero, nothing else would publish it.
                after=drain_outbox if cfg.bus == "pubsub" else None,
            )
        )

    if cfg.bus == "pubsub":

        async def process(subject: str, data: bytes, *, attempt: int = 1) -> Any:
            assert st.processor is not None
            return await st.processor.process(subject, data, attempt=attempt)

        async def tick() -> dict[str, int]:
            # First the payments, so what they emit goes out in this same tick.
            checked = await st.checker.run_once() if st.checker is not None else 0
            return {"checked": checked, "published": await drain_outbox()}

        app.include_router(pubsub.router(process, tick=tick, after_ack=drain_outbox))

    @app.get("/healthz")
    async def healthz() -> dict[str, str]:
        return {"status": "ok"}

    @app.get("/readyz")
    async def readyz() -> JSONResponse:
        if st.draining:
            return JSONResponse({"status": "draining"}, status_code=503)
        problems = []
        try:
            assert st.engine is not None
            async with st.engine.connect() as conn:
                await asyncio.wait_for(conn.execute(text("SELECT 1")), timeout=1)
        except Exception:
            problems.append("database")
        if cfg.bus == "nats":
            if st.nc is None or not st.nc.is_connected:
                problems.append("nats")
            if st.relay is None or not st.relay.running:
                problems.append("outbox relay")
            if st.runner is None or not st.runner.running:
                problems.append("consumer")
            if st.checker is not None and not st.checker.running:
                problems.append("checker")
        if problems:
            return JSONResponse({"status": "unavailable", "errors": problems}, status_code=503)
        return JSONResponse({"status": "ok"})

    return app


async def serve(cfg: Settings) -> None:
    shutdown_tracing = setup_tracing()
    st = State()
    app = create_app(cfg, st)
    if shutdown_tracing is not None:
        from opentelemetry.instrumentation.fastapi import FastAPIInstrumentor

        FastAPIInstrumentor.instrument_app(app, excluded_urls="healthz,readyz")
    server = DrainingServer(
        uvicorn.Config(app, host=cfg.host, port=cfg.port, log_config=None, timeout_graceful_shutdown=15, lifespan="on")
    )
    loop = asyncio.get_running_loop()

    async def drain(sig: signal.Signals) -> None:
        if st.draining:
            server.force_exit = True  # second signal: stop now
            return
        log.info("draining", signal=sig.name, delay_s=cfg.drain_delay_s)
        st.draining = True
        await asyncio.sleep(cfg.drain_delay_s)
        server.should_exit = True

    def on_signal(sig: signal.Signals) -> None:
        st.tasks.append(asyncio.ensure_future(drain(sig)))

    for sig in (signal.SIGTERM, signal.SIGINT):
        loop.add_signal_handler(sig, on_signal, sig)
    try:
        await server.serve()
    finally:
        if shutdown_tracing is not None:
            shutdown_tracing()


def migrate(cfg: Settings) -> None:
    """Applies Alembic migrations. Safe with many replicas: env.py takes a
    transaction-scoped advisory lock."""
    from pathlib import Path

    from alembic import command
    from alembic.config import Config

    root = Path.cwd()  # /app in the image, payments/ locally: where alembic.ini lives
    alembic_cfg = Config(str(root / "alembic.ini"))
    alembic_cfg.set_main_option("script_location", str(root / "migrations"))
    alembic_cfg.attributes["url"] = cfg.database_url
    command.upgrade(alembic_cfg, "head")


def run() -> None:
    cfg = settings()
    setup_logging(cfg.log_level)
    migrate(cfg)
    log.info("migrations applied")
    asyncio.run(serve(cfg))


if __name__ == "__main__":
    run()
