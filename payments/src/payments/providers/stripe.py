"""Stripe's Checkout over its REST API: the calls we use and the webhook's
signature (docs.stripe.com, read 2026-12-23). No SDK: httpx is already here,
and this is two calls and one HMAC. psp-sandbox answers the same calls
locally and in CI (ADR 0016); only the address and the keys differ."""

import hashlib
import hmac
from typing import Any

import httpx

from payments.providers import ProviderRefusedError, ProviderUnavailableError, Session, SessionRequest

API_VERSION = "2026-12-16.endive"
TIMEOUT_S = 10.0
# Stripe's own limit for a webhook's age, in seconds: an older one may be a replay.
TOLERANCE_S = 300
# Another request with the same idempotency key is still running, or we are asked to slow down.
TRANSIENT = {409, 429}


class StripeProvider:
    def __init__(self, http: httpx.AsyncClient, *, api_url: str, secret_key: str) -> None:
        self._http, self._url, self._key = http, api_url.rstrip("/"), secret_key

    async def open_session(self, request: SessionRequest) -> Session:
        price = "line_items[0][price_data]"
        body = await self._post(
            "/v1/checkout/sessions",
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

    async def refund(self, *, idempotency_key: str, charge_ref: str, amount_cents: int) -> str:
        try:
            body = await self._post(
                "/v1/refunds",
                {"payment_intent": charge_ref, "amount": str(amount_cents)},
                idempotency_key=idempotency_key,
            )
        except AlreadyRefundedError:
            # The provider forgets a key after a day; the money went back the first time.
            return charge_ref
        if body.get("status") not in ("succeeded", "pending"):
            raise ProviderUnavailableError(f"refund {body.get('status')}")
        return str(body.get("id"))

    async def _post(self, path: str, form: dict[str, str], *, idempotency_key: str) -> dict[str, Any]:
        try:
            resp = await self._http.post(
                self._url + path,
                data=form,
                headers={
                    "Authorization": f"Bearer {self._key}",
                    "Stripe-Version": API_VERSION,
                    "Idempotency-Key": idempotency_key,
                },
                timeout=TIMEOUT_S,
            )
        except httpx.HTTPError as e:
            raise ProviderUnavailableError(f"{path}: {type(e).__name__}") from e
        try:
            body = resp.json()
        except ValueError:
            body = None
        if resp.status_code >= 500 or resp.status_code in TRANSIENT:
            raise ProviderUnavailableError(f"{path}: {resp.status_code}")
        if not isinstance(body, dict):
            raise ProviderUnavailableError(f"{path}: {resp.status_code} without a JSON object")
        if resp.status_code != 200:
            raw = body.get("error")
            error = raw if isinstance(raw, dict) else {}
            if error.get("code") == "charge_already_refunded":
                raise AlreadyRefundedError(path)
            # Its message is left out: it can repeat what we sent, and part of the key.
            detail = " ".join(str(error[k]) for k in ("type", "code", "param") if error.get(k))
            raise ProviderRefusedError(f"{path}: {resp.status_code} {detail}".rstrip())
        return body


class AlreadyRefundedError(ProviderRefusedError):
    pass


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
