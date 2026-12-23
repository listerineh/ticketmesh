"""The provider's webhook (C28): POST /v1/payments/webhooks/stripe.

Public, so nothing is believed before the signature is checked over the raw
body, and nothing reaches the database before that. Answers:
  200 done, seen before, or an event we do not use
  400 a bad or old signature, or a body that is not an event of test mode
  413 too large
  500 a payment we do not know or that does not match: the provider sends it again
"""

import time
from collections.abc import Awaitable, Callable
from typing import Annotated, Any, Literal

import structlog
from fastapi import APIRouter, Header, Request
from fastapi.responses import JSONResponse
from pydantic import BaseModel, ConfigDict, Field, ValidationError

from payments.processor import PaidSession, WebhookMismatchError
from payments.providers.stripe import signed_by_stripe

log = structlog.get_logger("payments.webhooks")

MAX_BODY = 256 * 1024
COMPLETED = "checkout.session.completed"


class _In(BaseModel):
    # An error names the field, never the value: the body describes a payment.
    model_config = ConfigDict(extra="ignore", frozen=True, hide_input_in_errors=True)


class Event(_In):
    id: Annotated[str, Field(min_length=1, max_length=255)]
    type: str
    # F7 is test mode only: a live event is refused whatever it says.
    livemode: Literal[False]
    data: dict[str, Any]


class CheckoutSession(_In):
    id: str
    client_reference_id: str | None
    payment_status: str
    payment_intent: str | None
    amount_total: Annotated[int, Field(strict=True)]
    currency: str


def _error(status: int, code: str, message: str) -> JSONResponse:
    return JSONResponse({"error": {"code": code, "message": message}}, status_code=status)


def router(
    settle: Callable[[PaidSession], Awaitable[bool]],
    *,
    secret: str,
    after: Callable[[], Awaitable[Any]] | None = None,
    clock: Callable[[], float] = time.time,
) -> APIRouter:
    r = APIRouter()

    @r.post("/v1/payments/webhooks/stripe")
    async def stripe(request: Request, stripe_signature: Annotated[str, Header()] = "") -> JSONResponse:
        body = b""
        async for chunk in request.stream():
            body += chunk
            if len(body) > MAX_BODY:
                return _error(413, "too_large", "body too large")
        if not signed_by_stripe(stripe_signature, body, secret=secret, now=clock()):
            log.warning("webhook refused: bad or old signature")
            return _error(400, "invalid_signature", "bad or old signature")
        try:
            event = Event.model_validate_json(body)
            if event.type != COMPLETED:
                return JSONResponse({"received": True})
            session = CheckoutSession.model_validate(event.data.get("object"))
        except ValidationError as e:
            log.error("webhook refused: not an event we can read", err=str(e))
            return _error(400, "invalid_event", "not a test-mode event we can read")
        if session.payment_status != "paid" or not session.payment_intent:
            return JSONResponse({"received": True})  # finished without the money: nothing to settle
        paid = PaidSession(
            event_id=event.id,
            event_type=event.type,
            session_ref=session.id,
            payment_id=session.client_reference_id or "",
            payment_ref=session.payment_intent,
            amount_cents=session.amount_total,
            currency=session.currency.upper(),
        )
        try:
            settled = await settle(paid)
        except WebhookMismatchError as e:
            log.error("webhook not applied", event_id=event.id, err=str(e))
            return _error(500, "payment_mismatch", "no such payment here yet")
        log.info("payment settled" if settled else "webhook had nothing left to do", event_id=event.id)
        if settled and after is not None:
            try:
                await after()
            except Exception:
                # The payment is committed; the outbox row waits for the next tick.
                log.exception("outbox drain after a webhook failed", event_id=event.id)
        return JSONResponse({"received": True})

    return r
