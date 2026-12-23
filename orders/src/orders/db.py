"""Async engine and session factory."""

from sqlalchemy.ext.asyncio import AsyncEngine, AsyncSession, async_sessionmaker, create_async_engine


def engine(url: str) -> AsyncEngine:
    # pool_pre_ping: drop connections Postgres closed (restarts, idle timeouts).
    # hide_parameters: a database error is logged, and its values may hold a payment link (C27).
    return create_async_engine(url, pool_size=10, max_overflow=10, pool_pre_ping=True, hide_parameters=True)


def sessions(e: AsyncEngine) -> async_sessionmaker[AsyncSession]:
    # expire_on_commit=False: objects returned from a transaction stay
    # readable after it commits (the API serialises them afterwards).
    return async_sessionmaker(e, expire_on_commit=False)
