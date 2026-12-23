"""The Stripe adapter: what it sends, how it reads failures, and the webhook's signature."""

import hashlib
import hmac
import uuid
from datetime import UTC, datetime
from urllib.parse import parse_qs

import httpx
import pytest

from payments.providers import ProviderRefusedError, ProviderUnavailableError, SessionRequest
from payments.providers.stripe import StripeProvider, signed_by_stripe

KEY = "sk_test_unit"
SECRET = "whsec_unit"
NOW = 1_800_000_000
PAYMENT = uuid.UUID("2b6a1f8e-6a55-5b5e-8a55-111111111111")
REQUEST = SessionRequest(
    payment_id=PAYMENT,
    amount_cents=3500,
    currency="USD",
    description="Noche de jazz",
    locale="es",
    success_url="http://localhost:5173/es/orders/1?payment=done",
    cancel_url="http://localhost:5173/es/orders/1",
    expires_at=datetime(2027, 1, 1, 12, 41, tzinfo=UTC),
)


def provider(status: int, body: object, seen: list[httpx.Request] | None = None) -> StripeProvider:
    def answer(request: httpx.Request) -> httpx.Response:
        if seen is not None:
            seen.append(request)
        return httpx.Response(status, json=body)

    http = httpx.AsyncClient(transport=httpx.MockTransport(answer))
    return StripeProvider(http, api_url="http://psp.test/", secret_key=KEY)


async def test_opens_one_session_per_payment() -> None:
    seen: list[httpx.Request] = []
    session = await provider(200, {"id": "cs_1", "url": "http://psp.test/pay/cs_1"}, seen).open_session(REQUEST)
    assert (session.ref, session.url) == ("cs_1", "http://psp.test/pay/cs_1")
    assert "pay/cs_1" not in repr(session), "the link must not reach a log through repr"
    [sent] = seen
    assert str(sent.url) == "http://psp.test/v1/checkout/sessions"
    assert sent.headers["authorization"] == f"Bearer {KEY}" and sent.headers["idempotency-key"] == str(PAYMENT)
    assert sent.headers["stripe-version"] == "2026-12-16.endive"
    form = {k: v[0] for k, v in parse_qs(sent.content.decode()).items()}
    assert form == {
        "mode": "payment",
        "payment_method_types[0]": "card",
        "line_items[0][quantity]": "1",
        "line_items[0][price_data][currency]": "usd",
        "line_items[0][price_data][unit_amount]": "3500",
        "line_items[0][price_data][product_data][name]": "Noche de jazz",
        "success_url": REQUEST.success_url,
        "cancel_url": REQUEST.cancel_url,
        "client_reference_id": str(PAYMENT),
        "locale": "es",
        "expires_at": "1798807260",
    }


@pytest.mark.parametrize("status", [409, 429, 500, 503])
async def test_what_may_pass_is_retried(status: int) -> None:
    with pytest.raises(ProviderUnavailableError):
        await provider(status, {"error": {"type": "api_error"}}).open_session(REQUEST)


async def test_no_answer_is_retried() -> None:
    def down(_: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("refused")

    http = httpx.AsyncClient(transport=httpx.MockTransport(down))
    with pytest.raises(ProviderUnavailableError):
        await StripeProvider(http, api_url="http://psp.test", secret_key=KEY).open_session(REQUEST)


async def test_a_refusal_says_why_without_the_providers_own_words() -> None:
    error = {
        "type": "invalid_request_error",
        "code": "amount_too_small",
        "message": f"Invalid API Key provided: {KEY}",
    }
    with pytest.raises(ProviderRefusedError) as e:
        await provider(400, {"error": error}).open_session(REQUEST)
    assert "amount_too_small" in str(e.value) and KEY not in str(e.value)


async def test_a_session_without_a_page_is_refused() -> None:
    with pytest.raises(ProviderRefusedError):
        await provider(200, {"id": "cs_1", "url": None, "status": "expired"}).open_session(REQUEST)


async def test_refunds_the_payment_behind_the_session() -> None:
    seen: list[httpx.Request] = []
    p = provider(200, {"id": "re_1", "status": "succeeded"}, seen)
    assert await p.refund(idempotency_key="refund-1", charge_ref="pi_1", amount_cents=3500) == "re_1"
    assert parse_qs(seen[0].content.decode()) == {"payment_intent": ["pi_1"], "amount": ["3500"]}
    assert seen[0].headers["idempotency-key"] == "refund-1"


async def test_a_refund_already_made_is_done_and_a_failed_one_is_not() -> None:
    done = provider(400, {"error": {"type": "invalid_request_error", "code": "charge_already_refunded"}})
    assert await done.refund(idempotency_key="refund-1", charge_ref="pi_1", amount_cents=3500)
    with pytest.raises(ProviderUnavailableError):
        await provider(200, {"id": "re_1", "status": "failed"}).refund(
            idempotency_key="refund-1", charge_ref="pi_1", amount_cents=3500
        )


def sign(body: bytes, at: int = NOW, secret: str = SECRET) -> str:
    return hmac.new(secret.encode(), f"{at}.".encode() + body, hashlib.sha256).hexdigest()


BODY = b'{"id":"evt_1"}'


@pytest.mark.parametrize(
    ("header", "body", "good"),
    [
        (f"t={NOW},v1={sign(BODY)}", BODY, True),
        (f"t={NOW},v1={sign(BODY)},v0=00,destination=we_1", BODY, True),
        (f"t={NOW},v1={sign(BODY, secret='whsec_old')},v1={sign(BODY)}", BODY, True),
        (f"t={NOW - 299},v1={sign(BODY, NOW - 299)}", BODY, True),
        (f"t={NOW},v1={sign(BODY)}", BODY + b" ", False),
        (f"t={NOW},v1={sign(BODY, secret='whsec_other')}", BODY, False),
        (f"t={NOW - 301},v1={sign(BODY, NOW - 301)}", BODY, False),
        (f"t={NOW + 301},v1={sign(BODY, NOW + 301)}", BODY, False),
        (f"t={NOW},v1={sign(BODY, NOW - 400)}", BODY, False),  # an old signature under a new time
        (f"t={NOW},v0={sign(BODY)}", BODY, False),
        (f"v1={sign(BODY)}", BODY, False),
        (f"t=²,v1={sign(BODY)}", BODY, False),
        (f"t={NOW},v1=ñ", BODY, False),
        ("", BODY, False),
    ],
)
def test_signature(header: str, body: bytes, good: bool) -> None:
    assert signed_by_stripe(header, body, secret=SECRET, now=NOW) is good
