"""A database error is logged, so it must not carry the values: one may be a payment link (C27)."""

from payments.db import engine


def test_database_errors_hide_their_values() -> None:
    assert engine("postgresql+asyncpg://u:p@localhost/x").sync_engine.hide_parameters
