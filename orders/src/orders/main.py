"""App factory and process entry point.

Shutdown order on SIGTERM, same as every ticketmesh service:
  1. readiness fails, so the load balancer stops sending traffic;
  2. keep serving for drain_delay_s;
  3. stop accepting, let in-flight requests finish (uvicorn);
  4. stop the consumers (they finish the batch in hand), the expiry sweeper,
     the refund worker and the outbox relay; close NATS, gRPC, the database, telemetry.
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
from fastapi import FastAPI, Request
from fastapi.responses import JSONResponse
from sqlalchemy import text
from sqlalchemy.ext.asyncio import AsyncEngine

from orders import db, pubsub
from orders.api import install_error_handlers, router
from orders.catalog import HttpCatalog
from orders.config import Settings, settings
from orders.consumer import Processors, Runner
from orders.deadline import DeadlineMiddleware
from orders.events import EVENT_CANCELLED_SUBJECT
from orders.inventory import GrpcInventory, open_channel
from orders.outbox import JetStreamPublisher, Relay, ensure_stream
from orders.promotions import HttpPromotions
from orders.refunds import EventCancellations, RefundWorker
from orders.saga import ExpirySweeper, Outcome, PaymentSaga
from orders.service import OrderService
from orders.telemetry import setup_logging, setup_tracing
from orders.tokens import ServiceTokenProvider

log = structlog.get_logger("orders")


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
    service: OrderService | None = None
    engine: AsyncEngine | None = None
    relay: Relay | None = None
    runner: Runner | None = None
    sweeper: ExpirySweeper | None = None
    refunds: RefundWorker | None = None
    processors: Processors | None = None
    nc: Any = None


def create_app(cfg: Settings, state: State | None = None) -> FastAPI:
    st = state or State()

    @asynccontextmanager
    async def lifespan(app: FastAPI) -> AsyncIterator[None]:
        st.engine = db.engine(cfg.database_url)
        sessions = db.sessions(st.engine)
        http = httpx.AsyncClient()
        tokens = ServiceTokenProvider(http, cfg.auth_token_url, cfg.client_id, cfg.client_secret.get_secret_value())
        channel = open_channel(cfg.inventory_grpc_target, tls=cfg.inventory_grpc_tls)
        inventory = GrpcInventory(channel, tokens, cfg.inventory_deadline_s)
        promotions = (
            HttpPromotions(http, tokens, cfg.promotions_url, cfg.promotions_deadline_s) if cfg.promotions_url else None
        )
        catalog = HttpCatalog(http, cfg.catalog_url, cfg.catalog_deadline_s) if cfg.catalog_url else None
        st.service = OrderService(sessions, inventory, promotions=promotions, catalog=catalog)

        # The payment saga: payments.payment.* -> paid / cancelled / refunding / refunded.
        # catalog.event.cancelled -> every paid order of the event refunded (C23).
        st.refunds = RefundWorker(sessions, interval_s=cfg.sweep_interval_s)
        st.processors = Processors(
            PaymentSaga(sessions, inventory), EventCancellations(sessions, on_cancelled=st.refunds.wake)
        )
        st.sweeper = ExpirySweeper(sessions, inventory, interval_s=cfg.sweep_interval_s, grace_s=cfg.expiry_grace_s)
        if cfg.bus == "pubsub":
            # Scale to zero: no connection, no loops. Pub/Sub pushes, the
            # scheduler ticks, and the relay drains inline (pubsub.py).
            assert cfg.pubsub_project
            publisher = pubsub.PubSubPublisher(http, cfg.pubsub_project, emulator_host=cfg.pubsub_emulator_host)
            st.relay = Relay(sessions, publisher)
        else:
            st.nc = await nats.connect(cfg.nats_url, name="orders", max_reconnect_attempts=-1)
            js = st.nc.jetstream()
            await ensure_stream(js)
            st.relay = Relay(sessions, JetStreamPublisher(js), idle_s=cfg.relay_interval_s)
            st.tasks.append(asyncio.create_task(st.relay.run(), name="outbox-relay"))
            st.runner = Runner(js, st.processors)
            st.tasks.append(asyncio.create_task(st.runner.run(), name="consumers"))
            st.tasks.append(asyncio.create_task(st.sweeper.run(), name="expiry-sweeper"))
            st.tasks.append(asyncio.create_task(st.refunds.run(), name="refund-worker"))
        log.info("started", inventory=cfg.inventory_grpc_target)
        try:
            yield
        finally:
            # In-flight requests are done by now; drain the background work.
            if st.runner is not None:
                st.runner.stop()
            st.sweeper.stop()
            st.refunds.stop()
            st.relay.stop()
            await asyncio.gather(*st.tasks, return_exceptions=True)
            if st.nc is not None:
                await st.nc.drain()
            await channel.close()
            await http.aclose()
            await st.engine.dispose()
            log.info("stopped")

    app = FastAPI(title="ticketmesh orders", lifespan=lifespan, docs_url=None, redoc_url=None, openapi_url=None)
    install_error_handlers(app)
    app.add_middleware(DeadlineMiddleware)

    def service() -> OrderService:
        assert st.service is not None
        return st.service

    async def drain_outbox() -> int:
        assert st.relay is not None
        return await pubsub.drain(st.relay.run_once)

    app.include_router(router(service, after_write=drain_outbox if cfg.bus == "pubsub" else None))
    if cfg.bus == "pubsub":

        async def request_refunds() -> int:
            assert st.refunds is not None
            return await pubsub.drain(st.refunds.run_once)

        async def process(subject: str, data: bytes, *, attempt: int = 1) -> Any:
            assert st.processors is not None
            res = await st.processors.process(subject, data, attempt=attempt)
            if subject == EVENT_CANCELLED_SUBJECT and res.outcome == Outcome.ACK:
                await request_refunds()  # no worker loop here; what is left waits for the tick
            return res

        async def tick() -> dict[str, int]:
            assert st.sweeper is not None
            expired = await st.sweeper.run_once()
            refunds = await request_refunds()
            return {"expired": expired, "refunds": refunds, "published": await drain_outbox()}

        app.include_router(pubsub.router(process, tick=tick, after_ack=drain_outbox))

    @app.get("/healthz")
    async def healthz() -> dict[str, str]:
        return {"status": "ok"}

    @app.get("/readyz")
    async def readyz(request: Request) -> JSONResponse:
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
                problems.append("consumers")
            if st.sweeper is None or not st.sweeper.running:
                problems.append("expiry sweeper")
            if st.refunds is None or not st.refunds.running:
                problems.append("refund worker")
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

    root = Path.cwd()  # /app in the image, orders/ locally: where alembic.ini lives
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
