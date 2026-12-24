"""The Stripe adapter: what it sends, how it reads failures, and the webhook's signature."""

import hashlib
import hmac
import uuid
from datetime import UTC, datetime
from typing import Any
from urllib.parse import parse_qs

import httpx
import pytest

from payments.providers import (
    PaidSession,
    ProviderRefusedError,
    ProviderUnavailableError,
    Refund,
    RefundStatus,
    SessionRequest,
    SessionStatus,
)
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
        "payment_intent_data[metadata][payment_id]": str(PAYMENT),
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


def checkout_session(status: str, *, paid: bool = False) -> dict[str, object]:
    return {
        "id": "cs_1",
        "client_reference_id": str(PAYMENT),
        "payment_status": "paid" if paid else "unpaid",
        "payment_intent": "pi_1" if paid else None,
        "amount_total": 3500,
        "currency": "usd",
        "status": status,
    }


PAID = PaidSession(session_ref="cs_1", payment_id=str(PAYMENT), payment_ref="pi_1", amount_cents=3500, currency="USD")
NOT_OPEN = {"error": {"type": "invalid_request_error", "message": "Only open sessions can be expired: cs_1"}}


@pytest.mark.parametrize(
    ("body", "status", "paid"),
    [
        (checkout_session("open"), SessionStatus.OPEN, None),
        (checkout_session("expired"), SessionStatus.EXPIRED, None),
        (checkout_session("complete", paid=True), SessionStatus.PAID, PAID),
        # Finished, but the money is not here: not paid, and not over either.
        (checkout_session("complete"), SessionStatus.OPEN, None),
    ],
)
async def test_reads_a_session(body: object, status: SessionStatus, paid: PaidSession | None) -> None:
    seen: list[httpx.Request] = []
    view = await provider(200, body, seen).read_session("cs_1")
    assert (view.status, view.paid) == (status, paid)
    assert (seen[0].method, str(seen[0].url)) == ("GET", "http://psp.test/v1/checkout/sessions/cs_1")


async def test_closes_an_open_session() -> None:
    seen: list[httpx.Request] = []
    view = await provider(200, checkout_session("expired"), seen).close_session("cs_1")
    assert view.status == SessionStatus.EXPIRED
    [sent] = seen
    assert (sent.method, sent.url.path) == ("POST", "/v1/checkout/sessions/cs_1/expire")
    assert "idempotency-key" not in sent.headers, "a key would repeat a first failure for a day"


def refuses_to_close(session: dict[str, object]) -> StripeProvider:
    def answer(request: httpx.Request) -> httpx.Response:
        if request.method == "POST":
            return httpx.Response(400, json=NOT_OPEN)
        return httpx.Response(200, json=session)

    return StripeProvider(
        httpx.AsyncClient(transport=httpx.MockTransport(answer)), api_url="http://psp.test", secret_key=KEY
    )


async def test_closing_a_session_that_ended_says_how_it_ended() -> None:
    assert (await refuses_to_close(checkout_session("complete", paid=True)).close_session("cs_1")).paid == PAID
    assert (await refuses_to_close(checkout_session("expired")).close_session("cs_1")).status == SessionStatus.EXPIRED
    with pytest.raises(ProviderRefusedError):
        await refuses_to_close(checkout_session("open")).close_session("cs_1")


@pytest.mark.parametrize("status", [404, 503])
async def test_an_error_about_a_session_does_not_name_it(status: int) -> None:
    """With psp-sandbox the id is all it takes to open the payment page."""
    for call in ("read_session", "close_session"):
        with pytest.raises((ProviderRefusedError, ProviderUnavailableError)) as e:
            await getattr(provider(status, {"error": {"type": "x", "message": "No such session: cs_1"}}), call)("cs_1")
        assert "cs_1" not in str(e.value)


async def test_a_session_the_provider_does_not_know() -> None:
    missing = {"error": {"type": "invalid_request_error", "code": "resource_missing", "param": "checkout.session"}}
    assert (await provider(404, missing).read_session("cs_1")).status == SessionStatus.UNKNOWN
    assert (await provider(404, missing).close_session("cs_1")).status == SessionStatus.UNKNOWN
    # Any other 404 may be a wrong address: it says nothing about the session.
    with pytest.raises(ProviderRefusedError):
        await provider(404, {"error": {"type": "invalid_request_error"}}).read_session("cs_1")


async def test_a_session_we_cannot_read_is_asked_for_again() -> None:
    with pytest.raises(ProviderUnavailableError):
        await provider(200, {"id": "cs_1"}).read_session("cs_1")


def refund_object(status: str, ref: str = "re_1") -> dict[str, Any]:
    return {
        "id": ref,
        "object": "refund",
        "amount": 3500,
        "currency": "usd",
        "payment_intent": "pi_1",
        "status": status,
    }


REFUND = Refund(ref="re_1", payment_ref="pi_1", amount_cents=3500, currency="USD", status=RefundStatus.SUCCEEDED)


async def test_refunds_the_payment_behind_the_session() -> None:
    seen: list[httpx.Request] = []
    p = provider(200, refund_object("succeeded"), seen)
    assert await p.refund(idempotency_key="refund-1", charge_ref="pi_1", amount_cents=3500) == REFUND
    assert parse_qs(seen[0].content.decode()) == {"payment_intent": ["pi_1"], "amount": ["3500"]}
    assert seen[0].headers["idempotency-key"] == "refund-1"


@pytest.mark.parametrize(
    ("said", "status"),
    [
        ("succeeded", RefundStatus.SUCCEEDED),
        ("pending", RefundStatus.PENDING),
        ("requires_action", RefundStatus.PENDING),
        ("failed", RefundStatus.FAILED),
        ("canceled", RefundStatus.FAILED),
    ],
)
async def test_a_refund_is_what_the_provider_says_it_is(said: str, status: RefundStatus) -> None:
    seen: list[httpx.Request] = []
    p = provider(200, refund_object(said), seen)
    assert (await p.refund(idempotency_key="refund-1", charge_ref="pi_1", amount_cents=3500)).status == status
    assert (await p.read_refund("re_1")).status == status
    assert seen[1].method == "GET" and seen[1].url.path == "/v1/refunds/re_1"


async def test_a_refund_we_cannot_read_is_asked_for_again() -> None:
    for body in (refund_object("lost"), {"id": "re_1"}):
        with pytest.raises(ProviderUnavailableError):
            await provider(200, body).read_refund("re_1")


def already_refunded(refunds: list[dict[str, Any]], seen: list[httpx.Request]) -> StripeProvider:
    def answer(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        if request.method == "GET":
            return httpx.Response(200, json={"object": "list", "data": refunds})
        return httpx.Response(400, json={"error": {"type": "invalid_request_error", "code": "charge_already_refunded"}})

    return StripeProvider(
        httpx.AsyncClient(transport=httpx.MockTransport(answer)), api_url="http://psp.test", secret_key=KEY
    )


async def test_a_refund_already_made_is_read_not_assumed() -> None:
    """The provider forgets a key after a day, and that first refund may still be waiting."""
    seen: list[httpx.Request] = []
    p = already_refunded([refund_object("pending", "re_0")], seen)
    made = await p.refund(idempotency_key="refund-1", charge_ref="pi_1", amount_cents=3500)
    assert (made.ref, made.status) == ("re_0", RefundStatus.PENDING)
    assert seen[1].url.path == "/v1/refunds" and dict(seen[1].url.params) == {"payment_intent": "pi_1", "limit": "1"}
    with pytest.raises(ProviderUnavailableError):
        await already_refunded([], []).refund(idempotency_key="refund-1", charge_ref="pi_1", amount_cents=3500)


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
