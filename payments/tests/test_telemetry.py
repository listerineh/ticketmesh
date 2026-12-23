"""What the service's own log setup lets through."""

import logging
from collections.abc import Iterator

import httpx
import pytest

from payments.providers.stripe import StripeProvider
from payments.telemetry import setup_logging


@pytest.fixture
def httpx_logger() -> Iterator[None]:
    logger = logging.getLogger("httpx")
    level = logger.level
    yield
    logger.setLevel(level)


async def test_a_sessions_id_stays_out_of_the_log(httpx_logger: None, caplog: pytest.LogCaptureFixture) -> None:
    """httpx logs each request's URL at INFO; with psp-sandbox the id opens the payment page."""
    caplog.set_level(logging.INFO)
    setup_logging("info")
    session = {
        "id": "cs_1",
        "client_reference_id": None,
        "payment_status": "unpaid",
        "payment_intent": None,
        "amount_total": 3500,
        "currency": "usd",
        "status": "expired",
    }
    http = httpx.AsyncClient(transport=httpx.MockTransport(lambda _: httpx.Response(200, json=session)))
    await StripeProvider(http, api_url="http://psp.test", secret_key="sk_test_unit").close_session("cs_1")
    assert "cs_1" not in caplog.text
