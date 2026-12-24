"""Stripe's Checkout over its REST API: the calls we use and the webhook's
signature (docs.stripe.com, read 2026-12-23). No SDK: httpx is already here,
and this is six calls and one HMAC. psp-sandbox answers the same calls
locally and in CI (ADR 0016); only the address and the keys differ."""

import hashlib
import hmac
import uuid
from typing import Annotated, Any, Literal
from urllib.parse import quote

import httpx
from pydantic import BaseModel, ConfigDict, Field, ValidationError

from payments.providers import (
    PaidSession,
    ProviderRefusedError,
    ProviderUnavailableError,
    Refund,
    RefundStatus,
    Session,
    SessionRequest,
    SessionStatus,
    SessionView,
)

API_VERSION = "2026-12-16.endive"
TIMEOUT_S = 10.0
# Stripe's own limit for a webhook's age, in seconds: an older one may be a replay.
TOLERANCE_S = 300
# Another request with the same idempotency key is still running, or we are asked to slow down.
TRANSIENT = {409, 429}
SESSIONS = "/v1/checkout/sessions"
REFUNDS = "/v1/refunds"


class CheckoutSession(BaseModel):
    """A Checkout Session: the same object in an answer and in a webhook."""

    # An error names the field, never the value: the body describes a payment.
    model_config = ConfigDict(extra="ignore", frozen=True, hide_input_in_errors=True)

    id: str
    client_reference_id: str | None
    payment_status: str
    payment_intent: str | None
    amount_total: Annotated[int, Field(strict=True)]
    currency: str
    status: str | None = None

    def view(self) -> SessionView:
        if self.payment_status == "paid" and self.payment_intent:
            paid = PaidSession(
                session_ref=self.id,
                payment_id=self.client_reference_id or "",
                payment_ref=self.payment_intent,
                amount_cents=self.amount_total,
                currency=self.currency.upper(),
            )
            return SessionView(SessionStatus.PAID, paid)
        return SessionView(SessionStatus.EXPIRED if self.status == "expired" else SessionStatus.OPEN)


class RefundObject(BaseModel):
    """A Refund: the same object in an answer and in a webhook."""

    model_config = ConfigDict(extra="ignore", frozen=True, hide_input_in_errors=True)

    id: str
    payment_intent: str | None  # null for a charge made without one, which we never make
    amount: Annotated[int, Field(strict=True)]
    currency: str
    status: Literal["pending", "requires_action", "succeeded", "failed", "canceled"]

    def view(self) -> Refund:
        match self.status:
            case "succeeded":
                status = RefundStatus.SUCCEEDED
            case "failed" | "canceled":
                status = RefundStatus.FAILED
            case _:
                status = RefundStatus.PENDING
        return Refund(self.id, self.payment_intent or "", self.amount, self.currency.upper(), status)


class PaymentIntent(BaseModel):
    """What we read of the payment behind a session: which of ours it is. Why a
    card was refused stays unread (some codes are not to be told)."""

    model_config = ConfigDict(extra="ignore", frozen=True, hide_input_in_errors=True)

    metadata: dict[str, str] | None = None

    def payment_id(self) -> uuid.UUID | None:
        """None when it is not one of ours."""
        try:
            return uuid.UUID((self.metadata or {}).get("payment_id", ""))
        except ValueError:
            return None


class StripeProvider:
    def __init__(self, http: httpx.AsyncClient, *, api_url: str, secret_key: str) -> None:
        self._http, self._url, self._key = http, api_url.rstrip("/"), secret_key

    async def open_session(self, request: SessionRequest) -> Session:
        price = "line_items[0][price_data]"
        body = await self._post(
            SESSIONS,
            {
                "mode": "payment",
                "payment_method_types[0]": "card",
                "line_items[0][quantity]": "1",
                f"{price}[currency]": request.currency.lower(),
                f"{price}[unit_amount]": str(request.amount_cents),
                f"{price}[product_data][name]": request.description,
                "success_url": request.success_url,
                "cancel_url": request.cancel_url,
                "client_reference_id": str(request.payment_id),
                # A refused card's webhook is about the payment intent, which does not name the session.
                "payment_intent_data[metadata][payment_id]": str(request.payment_id),
                "locale": request.locale,
                "expires_at": str(int(request.expires_at.timestamp())),
            },
            idempotency_key=str(request.payment_id),
        )
        ref, url = body.get("id"), body.get("url")
        if not isinstance(ref, str) or not isinstance(url, str):
            # A replayed key can answer with a session that is no longer open, which has no url.
            raise ProviderRefusedError("the session has no payment page")
        return Session(ref=ref, url=url)

    async def read_session(self, ref: str) -> SessionView:
        try:
            return _view(await self._call("GET", f"{SESSIONS}/{quote(ref, safe='')}", name="read session"))
        except NoSuchObjectError:
            return SessionView(SessionStatus.UNKNOWN)

    async def close_session(self, ref: str) -> SessionView:
        # No idempotency key: closing twice is harmless, and with a key the
        # provider would repeat a first failure for a day.
        path = f"{SESSIONS}/{quote(ref, safe='')}/expire"
        try:
            return _view(await self._call("POST", path, name="close session"))
        except ProviderRefusedError:
            # Only an open session can be closed, so this one ended by itself: ask how.
            view = await self.read_session(ref)
            if view.status == SessionStatus.OPEN:
                raise
            return view

    async def refund(self, *, idempotency_key: str, charge_ref: str, amount_cents: int) -> Refund:
        try:
            body = await self._post(
                REFUNDS,
                {"payment_intent": charge_ref, "amount": str(amount_cents)},
                idempotency_key=idempotency_key,
            )
        except AlreadyRefundedError:
            # The provider forgets a key after a day. That first refund may still wait, or have
            # failed since, so it is read and not assumed. The most recent comes first.
            last = {"payment_intent": charge_ref, "limit": "1"}
            data = (await self._call("GET", REFUNDS, name="list refunds", params=last)).get("data")
            if not isinstance(data, list) or not data:
                raise ProviderUnavailableError("a refund already made is not in the list") from None
            body = data[0]
        return _refund(body)

    async def read_refund(self, ref: str) -> Refund:
        return _refund(await self._call("GET", f"{REFUNDS}/{quote(ref, safe='')}", name="read refund"))

    async def _post(self, path: str, form: dict[str, str], *, idempotency_key: str) -> dict[str, Any]:
        return await self._call("POST", path, name=path, form=form, idempotency_key=idempotency_key)

    async def _call(
        self,
        method: str,
        path: str,
        *,
        name: str,
        form: dict[str, str] | None = None,
        params: dict[str, str] | None = None,
        idempotency_key: str | None = None,
    ) -> dict[str, Any]:
        """`name` is what an error says: a path may hold a session's id, and
        with psp-sandbox that is all it takes to open the payment page."""
        headers = {"Authorization": f"Bearer {self._key}", "Stripe-Version": API_VERSION}
        if idempotency_key is not None:
            headers["Idempotency-Key"] = idempotency_key
        try:
            resp = await self._http.request(
                method, self._url + path, data=form, params=params, headers=headers, timeout=TIMEOUT_S
            )
        except httpx.HTTPError as e:
            raise ProviderUnavailableError(f"{name}: {type(e).__name__}") from e
        try:
            body = resp.json()
        except ValueError:
            body = None
        if resp.status_code >= 500 or resp.status_code in TRANSIENT:
            raise ProviderUnavailableError(f"{name}: {resp.status_code}")
        if not isinstance(body, dict):
            raise ProviderUnavailableError(f"{name}: {resp.status_code} without a JSON object")
        if resp.status_code != 200:
            raw = body.get("error")
            error = raw if isinstance(raw, dict) else {}
            if error.get("code") == "charge_already_refunded":
                raise AlreadyRefundedError(name)
            if resp.status_code == 404 and error.get("code") == "resource_missing":
                raise NoSuchObjectError(f"{name}: no such object")
            # Its message is left out: it can repeat what we sent, and part of the key.
            detail = " ".join(str(error[k]) for k in ("type", "code", "param") if error.get(k))
            raise ProviderRefusedError(f"{name}: {resp.status_code} {detail}".rstrip())
        return body


class AlreadyRefundedError(ProviderRefusedError):
    pass


class NoSuchObjectError(ProviderRefusedError):
    pass


def _view(body: dict[str, Any]) -> SessionView:
    try:
        return CheckoutSession.model_validate(body).view()
    except ValidationError as e:
        raise ProviderUnavailableError("the provider's session is not one we can read") from e


def _refund(body: Any) -> Refund:
    try:
        return RefundObject.model_validate(body).view()
    except ValidationError as e:
        raise ProviderUnavailableError("the provider's refund is not one we can read") from e


def signed_by_stripe(header: str, body: bytes, *, secret: str, now: float) -> bool:
    """Whether a Stripe-Signature header (t=…,v1=…,…) signs exactly these
    bytes with our secret, less than five minutes ago. There may be several v1
    entries while a secret is being replaced, and others to skip."""
    timestamp, signatures = "", []
    for entry in header.split(","):
        name, _, value = entry.strip().partition("=")
        if name == "t":
            timestamp = value
        elif name == "v1":
            signatures.append(value.encode())
    if not (timestamp.isascii() and timestamp.isdigit() and len(timestamp) <= 12):
        return False
    if abs(now - int(timestamp)) > TOLERANCE_S:
        return False
    expected = hmac.new(secret.encode(), timestamp.encode() + b"." + body, hashlib.sha256).hexdigest().encode()
    return any([hmac.compare_digest(expected, s) for s in signatures])
