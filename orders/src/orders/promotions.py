"""What a referral code gives an order, from promotions (C18, phase 15 slice c).

orders asks promotions once per quote or order, with a deadline, through the
promotions sidecar with a service token (ADR 0013's addendum). A code that
does not apply (404), a slow or failing promotions, or no promotions at all
(PROMOTIONS_URL unset, as on GCP until it is deployed) all mean the same:
the order is priced without the code, so promotions never blocks a sale. The
buyer sees that price before paying: an order that carried another total is
refused with price_changed (decision 2).

A redemption reserves the order's tickets against the code's cap. When the
order is not placed after all, or the answer never came (it may have
reserved), orders releases it.
"""

import uuid
from dataclasses import dataclass
from typing import Literal, Protocol

import httpx
import structlog

from orders.tokens import ServiceTokenProvider

log = structlog.get_logger("orders.promotions")


@dataclass(frozen=True)
class Discount:
    kind: Literal["fixed", "percent"]
    amount_cents: int = 0
    percent: int = 0


@dataclass(frozen=True)
class Terms:
    code: str
    label: str
    # None when the code gives no discount, or when cap_reached.
    discount: Discount | None
    # The order's tickets do not all fit under what is left of the code's cap,
    # so it gets no discount (all or nothing, decision 4).
    cap_reached: bool = False


class Promotions(Protocol):
    async def quote(self, *, code: str, event_id: uuid.UUID, tickets: int) -> Terms | None: ...

    async def redeem(self, *, order_id: uuid.UUID, code: str, event_id: uuid.UUID, tickets: int) -> Terms | None: ...

    async def release(self, *, order_id: uuid.UUID) -> None: ...


class NoPromotions:
    """No promotions to ask: every code is ignored."""

    async def quote(self, *, code: str, event_id: uuid.UUID, tickets: int) -> Terms | None:
        return None

    async def redeem(self, *, order_id: uuid.UUID, code: str, event_id: uuid.UUID, tickets: int) -> Terms | None:
        return None

    async def release(self, *, order_id: uuid.UUID) -> None:
        return None


def _terms(body: dict[str, object]) -> Terms:
    d = body.get("discount")
    discount = None
    if isinstance(d, dict):
        kind = d["kind"]
        if kind == "fixed":
            discount = Discount("fixed", amount_cents=int(d["amountCents"]))
        elif kind == "percent":
            discount = Discount("percent", percent=int(d["percent"]))
        else:
            raise ValueError(f"unknown discount kind {kind!r}")
    return Terms(
        code=str(body["code"]), label=str(body["label"]), discount=discount, cap_reached=bool(body["capReached"])
    )


class HttpPromotions:
    def __init__(self, http: httpx.AsyncClient, tokens: ServiceTokenProvider, base_url: str, deadline_s: float) -> None:
        self._http = http
        self._tokens = tokens
        self._base = base_url.rstrip("/")
        self._deadline = deadline_s

    async def _post(self, path: str, body: dict[str, object] | None) -> httpx.Response:
        token = await self._tokens.get()
        return await self._http.post(
            self._base + path,
            json=body,
            headers={"Authorization": f"Bearer {token}"},
            timeout=self._deadline,
        )

    async def _terms(self, path: str, body: dict[str, object], *, code: str) -> Terms | None:
        try:
            resp = await self._post(path, body)
            if resp.status_code == 404:
                return None  # the code does not apply: ignored, never an error
            resp.raise_for_status()
            return _terms(resp.json())
        except Exception as exc:
            # Slow, down or answering nonsense: price without the code.
            log.warning("promotions unavailable, pricing without the code", code=code, err=repr(exc))
            raise _Unanswered from exc

    async def quote(self, *, code: str, event_id: uuid.UUID, tickets: int) -> Terms | None:
        try:
            return await self._terms(
                f"/internal/referrals/{code}/quote", {"eventId": str(event_id), "tickets": tickets}, code=code
            )
        except _Unanswered:
            return None

    async def redeem(self, *, order_id: uuid.UUID, code: str, event_id: uuid.UUID, tickets: int) -> Terms | None:
        body = {"orderId": str(order_id), "eventId": str(event_id), "tickets": tickets}
        try:
            return await self._terms(f"/internal/referrals/{code}/redemptions", body, code=code)
        except _Unanswered:
            # It may have reserved before the deadline: give it back.
            await self.release(order_id=order_id)
            return None

    async def release(self, *, order_id: uuid.UUID) -> None:
        """Best effort: a reservation left behind only narrows the cap, and
        an order that ends unpaid releases it again through its event."""
        try:
            resp = await self._post(f"/internal/referrals/redemptions/{order_id}/release", None)
            resp.raise_for_status()
        except Exception as exc:
            log.warning("promotions release failed", order_id=str(order_id), err=repr(exc))


class _Unanswered(Exception):
    pass
