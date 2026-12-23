"""The webhook endpoint in front of a fake payment store: what gets through to it, and each answer."""

import hashlib
import hmac
import json
from pathlib import Path
from typing import Any

import httpx
import pytest
from fastapi import FastAPI

from payments.processor import PaidSession, WebhookMismatchError
from payments.webhooks import MAX_BODY, router

SECRET = "whsec_unit"
NOW = 1_800_000_000
PATH = "/v1/payments/webhooks/stripe"
FIXTURE = Path(__file__).parent / "fixtures" / "checkout.session.completed.json"


class Store:
    def __init__(self, answer: bool | Exception = True) -> None:
        self.answer, self.seen, self.drained = answer, list[PaidSession](), 0

    async def settle(self, paid: PaidSession) -> bool:
        self.seen.append(paid)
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
    app.include_router(router(store.settle, secret=SECRET, after=store.drain, clock=lambda: NOW))
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app), base_url="http://payments") as http:
        resp = await http.post(PATH, content=body + tail, headers={"Stripe-Signature": f"t={at},v1={signature}"})
    return resp.status_code


async def test_a_paid_session_is_settled() -> None:
    store, ev = Store(), event()
    assert await post(store, ev) == 200
    session = ev["data"]["object"]
    assert store.seen == [
        PaidSession(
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
    app.include_router(router(store.settle, secret=SECRET))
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
