"""The webhook endpoint in front of a fake payment store: what gets through to it, and each answer."""

import hashlib
import hmac
import json
import uuid
from pathlib import Path
from typing import Any

import httpx
import pytest
from fastapi import FastAPI

from payments.processor import PaidEvent, RefundEvent, RefusedEvent, WebhookMismatchError
from payments.providers import RefundStatus
from payments.webhooks import MAX_BODY, router

SECRET = "whsec_unit"
NOW = 1_800_000_000
PATH = "/v1/payments/webhooks/stripe"
FIXTURE = Path(__file__).parent / "fixtures" / "checkout.session.completed.json"


class Store:
    def __init__(self, answer: bool | Exception = True) -> None:
        self.answer, self.seen, self.drained = answer, list[PaidEvent](), 0
        self.refunds: list[RefundEvent] = []
        self.refusals: list[RefusedEvent] = []

    async def settle(self, paid: PaidEvent) -> bool:
        self.seen.append(paid)
        if isinstance(self.answer, Exception):
            raise self.answer
        return self.answer

    async def follow(self, refund: RefundEvent) -> bool:
        self.refunds.append(refund)
        if isinstance(self.answer, Exception):
            raise self.answer
        return self.answer

    async def refuse(self, refused: RefusedEvent) -> bool:
        self.refusals.append(refused)
        if isinstance(self.answer, Exception):
            raise self.answer
        return self.answer

    async def drain(self) -> None:
        self.drained += 1


def event(**session: Any) -> dict[str, Any]:
    ev: dict[str, Any] = json.loads(FIXTURE.read_text())
    ev["data"]["object"].update(session)
    return ev


async def post(store: Store, ev: Any, *, secret: str = SECRET, at: int = NOW, tail: bytes = b"") -> int:
    body = ev if isinstance(ev, bytes) else json.dumps(ev).encode()
    signature = hmac.new(secret.encode(), f"{at}.".encode() + body, hashlib.sha256).hexdigest()
    app = FastAPI()
    app.include_router(
        router(store.settle, store.follow, store.refuse, secret=SECRET, after=store.drain, clock=lambda: NOW)
    )
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app), base_url="http://payments") as http:
        resp = await http.post(PATH, content=body + tail, headers={"Stripe-Signature": f"t={at},v1={signature}"})
    return resp.status_code


async def test_a_paid_session_is_settled() -> None:
    store, ev = Store(), event()
    assert await post(store, ev) == 200
    session = ev["data"]["object"]
    assert store.seen == [
        PaidEvent(
            event_id=ev["id"],
            event_type="checkout.session.completed",
            session_ref=session["id"],
            payment_id=session["client_reference_id"],
            payment_ref=session["payment_intent"],
            amount_cents=3500,
            currency="USD",
        )
    ]
    assert store.drained == 1


async def test_nothing_left_to_do_is_a_200() -> None:
    store = Store(False)
    assert await post(store, event()) == 200 and store.drained == 0


async def test_a_payment_we_do_not_know_is_sent_again() -> None:
    assert await post(Store(WebhookMismatchError("no payment")), event()) == 500


async def test_an_altered_body_a_wrong_secret_and_an_old_time_go_nowhere() -> None:
    store = Store()
    assert await post(store, event(), tail=b" ") == 400
    assert await post(store, event(), secret="whsec_other") == 400
    assert await post(store, event(), at=NOW - 301) == 400
    async with httpx.AsyncClient(transport=httpx.ASGITransport(_app(store)), base_url="http://payments") as http:
        assert (await http.post(PATH, content=b"{}")).status_code == 400
        assert (await http.post(PATH, content=b"x" * (MAX_BODY + 1))).status_code == 413
    assert store.seen == []


def _app(store: Store) -> FastAPI:
    app = FastAPI()
    app.include_router(router(store.settle, store.follow, store.refuse, secret=SECRET))
    return app


@pytest.mark.parametrize("ev", [b"not json", b"[]", {**event(), "livemode": True}, event(amount_total="3500")])
async def test_a_signed_body_we_cannot_use_is_a_400(ev: Any) -> None:
    store = Store()
    assert await post(store, ev) == 400 and store.seen == []


@pytest.mark.parametrize(
    "ev",
    [
        {**event(), "type": "checkout.session.expired"},
        {**event(), "type": "customer.created", "data": {}},
        event(payment_status="unpaid", payment_intent=None),
    ],
)
async def test_events_we_do_not_use_are_a_200(ev: Any) -> None:
    store = Store()
    assert await post(store, ev) == 200 and store.seen == []


def refund_event(kind: str, **change: Any) -> dict[str, Any]:
    refund = {
        "id": "re_1",
        "object": "refund",
        "amount": 3500,
        "currency": "usd",
        "payment_intent": "pi_1",
        "status": "succeeded",
    }
    return {"id": "evt_re", "type": kind, "livemode": False, "data": {"object": {**refund, **change}}}


@pytest.mark.parametrize(
    ("kind", "said", "status"),
    [
        ("refund.created", "pending", RefundStatus.PENDING),
        ("refund.updated", "succeeded", RefundStatus.SUCCEEDED),
        ("refund.failed", "failed", RefundStatus.FAILED),
    ],
)
async def test_a_refund_is_followed(kind: str, said: str, status: RefundStatus) -> None:
    store = Store()
    assert await post(store, refund_event(kind, status=said)) == 200
    assert store.refunds == [
        RefundEvent(
            event_id="evt_re",
            event_type=kind,
            ref="re_1",
            payment_ref="pi_1",
            amount_cents=3500,
            currency="USD",
            status=status,
        )
    ]
    assert store.seen == [] and store.drained == 1


async def test_a_refund_that_fits_no_payment_is_sent_again() -> None:
    assert await post(Store(WebhookMismatchError("no payment")), refund_event("refund.created")) == 500


async def test_a_refund_we_cannot_use() -> None:
    store = Store()
    assert await post(store, refund_event("refund.updated", status="lost")) == 400
    assert await post(store, refund_event("refund.updated", amount="3500")) == 400
    assert await post(store, refund_event("refund.updated", payment_intent=None)) == 200, "of a charge we never make"
    assert store.refunds == []


PAYMENT = uuid.UUID("2b6a1f8e-6a55-5b5e-8a55-111111111111")


def refusal(metadata: Any) -> dict[str, Any]:
    intent = {
        "id": "pi_1",
        "object": "payment_intent",
        "metadata": metadata,
        "last_payment_error": {"code": "card_declined", "decline_code": "stolen_card"},
    }
    return {"id": "evt_no", "type": "payment_intent.payment_failed", "livemode": False, "data": {"object": intent}}


async def test_a_refused_card_is_told_by_payment_and_nothing_more() -> None:
    store = Store()
    assert await post(store, refusal({"payment_id": str(PAYMENT)})) == 200
    assert store.refusals == [
        RefusedEvent(event_id="evt_no", event_type="payment_intent.payment_failed", payment_id=PAYMENT)
    ]
    assert store.drained == 1 and "stolen" not in repr(store.refusals)
    assert await post(Store(WebhookMismatchError("no payment")), refusal({"payment_id": str(PAYMENT)})) == 500


@pytest.mark.parametrize("metadata", [{}, None, {"payment_id": "x"}, {"order": "1"}])
async def test_a_refusal_that_is_not_ours_is_a_200(metadata: Any) -> None:
    store = Store()
    assert await post(store, refusal(metadata)) == 200 and store.refusals == []
