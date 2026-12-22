"""Shared fixtures. Database tests need ORDERS_TEST_DATABASE_URL; each
module skips itself when it is missing (and CI fails on any skip)."""

import asyncio
import os
from collections.abc import AsyncIterator
from pathlib import Path

import pytest
from alembic import command
from alembic.config import Config
from sqlalchemy import text
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from orders import db

URL = os.environ.get("ORDERS_TEST_DATABASE_URL")
ROOT = Path(__file__).resolve().parents[1]


@pytest.fixture
async def sessions() -> AsyncIterator[async_sessionmaker[AsyncSession]]:
    assert URL
    engine = db.engine(URL)
    async with engine.begin() as conn:
        await conn.execute(
            text("DROP TABLE IF EXISTS orders, outbox, inbox, cancelled_events, alembic_version CASCADE")
        )
    cfg = Config(str(ROOT / "alembic.ini"))
    cfg.set_main_option("script_location", str(ROOT / "migrations"))
    cfg.attributes["url"] = URL
    # Alembic's env.py runs its own event loop; keep it off ours.
    await asyncio.to_thread(command.upgrade, cfg, "head")
    await asyncio.to_thread(command.upgrade, cfg, "head")  # idempotent: second run is a no-op
    yield db.sessions(engine)
    await engine.dispose()
