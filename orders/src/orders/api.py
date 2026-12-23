"""HTTP API. The auth sidecar in front verifies the token and the route's
role, then sets X-User-Id; handlers trust only that header."""

import re
import uuid
from collections.abc import Awaitable, Callable
from datetime import UTC, datetime
from typing import Annotated, Any, Literal

import structlog
from fastapi import APIRouter, Depends, FastAPI, Header, Query, Request, Response
from fastapi.exceptions import RequestValidationError
from fastapi.responses import JSONResponse
from pydantic import BaseModel, ConfigDict, Field, field_validator, model_validator
from pydantic.alias_generators import to_camel

from orders import cursor as cursors
from orders.errors import (
    AmountTooSmallError,
    DependencyUnavailableError,
    HoldNotActiveError,
    HoldNotFoundError,
    IdempotencyKeyReusedError,
    InvalidCursorError,
    OrderInProgressError,
    OrderNotFoundError,
    PaymentRequiredError,
    PriceChangedError,
)
from orders.events import Checkout
from orders.models import Order, OrderStatus
from orders.pricing import Price
from orders.service import REJECTED_NOT_ON_SALE, OrderService, Placed, PlaceOrder, PlaceOrderFromHold

log = structlog.get_logger("orders.api")

KEY_RE = re.compile(r"^[A-Za-z0-9._-]{8,128}$")
SEAT_RE = re.compile(r"^[A-Za-z0-9-]{1,64}$")
REFERRAL_CODE = r"^[A-Z0-9-]{4,20}$"


class CamelModel(BaseModel):
    model_config = ConfigDict(alias_generator=to_camel, populate_by_name=True, extra="forbid")


# A web address with the order's id in its path, and no query or fragment. Its
# origin is payments' to check, against its own list.
RETURN_URL = r"^https?://[A-Za-z0-9.-]+(:[0-9]{1,5})?/[^\s{}?#]*\{orderId\}[^\s{}?#]*$"


class CheckoutBody(CamelModel):
    return_url: str = Field(max_length=300, pattern=RETURN_URL)
    locale: Literal["en", "es"]


class PlaceOrderBody(CamelModel):
    """One of two shapes, never both: {eventId, seatIds, paymentToken?} holds
    the seats itself; {holdId, checkout? or paymentToken?, referralCode?,
    expectedTotalCents?} pays the buyer's own hold (C5, C18, C27). With neither
    the hold's order must be free (422 payment_required otherwise)."""

    event_id: uuid.UUID | None = None
    seat_ids: list[str] | None = Field(default=None, min_length=1, max_length=10)
    hold_id: uuid.UUID | None = None
    # A provider token from client-side tokenisation; never card data.
    payment_token: str | None = Field(default=None, pattern=r"^tok_[a-z0-9_]{1,32}$")
    # The buyer pays on the provider's page instead (C27).
    checkout: CheckoutBody | None = None
    referral_code: str | None = Field(default=None, pattern=REFERRAL_CODE)
    expected_total_cents: int | None = Field(default=None, ge=0, le=9007199254740991)

    @model_validator(mode="after")
    def _one_shape(self) -> "PlaceOrderBody":
        if self.hold_id is not None:
            if self.event_id is not None or self.seat_ids is not None:
                raise ValueError("send holdId, or eventId and seatIds, not both")
        elif self.event_id is None or self.seat_ids is None:
            raise ValueError("send eventId and seatIds, or holdId")
        elif self.referral_code is not None or self.expected_total_cents is not None or self.checkout is not None:
            raise ValueError("a referral code, an expected total and a checkout go with holdId only")
        if self.checkout is not None and self.payment_token is not None:
            raise ValueError("send checkout or paymentToken, not both")
        return self

    @field_validator("seat_ids")
    @classmethod
    def _seats(cls, v: list[str] | None) -> list[str] | None:
        if v is None:
            return v
        if len(set(v)) != len(v):
            raise ValueError("duplicate seat ids")
        for s in v:
            if not SEAT_RE.match(s):
                raise ValueError(f"invalid seat id {s!r}")
        return v


class QuoteBody(CamelModel):
    """POST /v1/orders/quote (C18): what an order from this hold would cost."""

    hold_id: uuid.UUID
    referral_code: str | None = Field(default=None, pattern=REFERRAL_CODE)


class ZoneOut(CamelModel):
    zone_id: str
    quantity: int
    price_cents: int


class OrderOut(CamelModel):
    model_config = ConfigDict(alias_generator=to_camel, populate_by_name=True, from_attributes=True)

    id: uuid.UUID = Field(serialization_alias="orderId")
    status: str
    event_id: uuid.UUID
    seat_ids: list[str]
    zones: list[ZoneOut]
    hold_id: uuid.UUID | None
    total_cents: int | None
    currency: str | None
    hold_expires_at: datetime | None
    rejection_reason: str | None
    unavailable_seats: list[str] | None
    payment_id: uuid.UUID | None
    cancellation_reason: str | None
    created_at: datetime

    @field_validator("zones", mode="before")
    @classmethod
    def _no_zones(cls, v: Any) -> Any:
        return [] if v is None else v  # an Order not yet flushed has no default


def error(request: Request, status: int, code: str, message: str, **extra: Any) -> JSONResponse:
    body: dict[str, Any] = {"code": code, "message": message, "request_id": request.headers.get("x-request-id", "")}
    if extra:
        body["details"] = extra
    return JSONResponse({"error": body}, status_code=status)


def order_json(order: Order) -> dict[str, Any]:
    """For its buyer alone: it may carry the link to pay."""
    out = _order_json(order)
    page = order.payment_page(datetime.now(UTC))
    # The provider's page and until when (C27); null in the 201, as the link comes a moment later.
    out["payment"] = {"url": page, "expiresAt": out["holdExpiresAt"]} if page else None
    return out


def list_item(order: Order) -> dict[str, Any]:
    """The list says an order can still be paid, never where (C27)."""
    return _order_json(order) | {"payable": order.payment_page(datetime.now(UTC)) is not None}


def _order_json(order: Order) -> dict[str, Any]:
    out = OrderOut.model_validate(order).model_dump(mode="json", by_alias=True)
    # The price frozen at placement (C18), on orders from a hold since slice c.
    if order.subtotal_cents is not None:
        out["subtotalCents"] = order.subtotal_cents
        out["discountCents"] = order.discount_cents or 0
        out["referral"] = {"code": order.referral_code, "label": order.referral_label} if order.referral_code else None
    # The event as it was at placement (b5a); null when catalog did not answer,
    # and on orders placed before b5a.
    out["event"] = order.event
    # Why the money goes back, or went (C25); null on every other order.
    out["refund"] = {"cause": order.refund_cause, "message": order.refund_message} if order.refund_cause else None
    return out


def caller(x_user_id: Annotated[str | None, Header()] = None) -> str:
    """Identity set by the sidecar. Missing = called without the sidecar."""
    if not x_user_id:
        raise _Unauthorized
    return x_user_id


class _Unauthorized(Exception):
    pass


def admin(user: Annotated[str, Depends(caller)], x_user_roles: Annotated[str | None, Header()] = None) -> str:
    """The sidecar's policy already refuses the rest; this is defence in depth, as in catalog."""
    if "admin" not in (x_user_roles or "").split(","):
        raise _NotAdmin
    return user


class _NotAdmin(Exception):
    pass


def router(
    get_service: Callable[[], OrderService], *, after_write: Callable[[], Awaitable[Any]] | None = None
) -> APIRouter:
    """after_write runs once an order was placed: on Cloud Run it publishes
    the outbox before the response, since nothing runs after it."""
    r = APIRouter()

    @r.post("/v1/orders")
    async def place(
        request: Request,
        body: PlaceOrderBody,
        buyer: Annotated[str, Depends(caller)],
        idempotency_key: Annotated[str | None, Header()] = None,
    ) -> Response:
        if not idempotency_key or not KEY_RE.match(idempotency_key):
            return error(
                request, 400, "idempotency_key_required", "send an Idempotency-Key header (8-128 of A-Z a-z 0-9 . _ -)"
            )
        svc = get_service()
        try:
            if body.hold_id is not None:
                placed = await svc.place_from_hold(
                    PlaceOrderFromHold(
                        buyer_id=buyer,
                        idempotency_key=idempotency_key,
                        hold_id=body.hold_id,
                        payment_token=body.payment_token,
                        checkout=Checkout(body.checkout.return_url, body.checkout.locale) if body.checkout else None,
                        referral_code=body.referral_code,
                        expected_total_cents=body.expected_total_cents,
                    )
                )
            else:
                assert body.event_id is not None and body.seat_ids is not None  # _one_shape
                placed = await svc.place(
                    PlaceOrder(
                        buyer_id=buyer,
                        idempotency_key=idempotency_key,
                        event_id=body.event_id,
                        seat_ids=body.seat_ids,
                        payment_token=body.payment_token,
                    )
                )
        except IdempotencyKeyReusedError:
            return error(request, 422, "idempotency_key_reused", "this Idempotency-Key was used for a different order")
        except DependencyUnavailableError:
            # The order (if created) is still pending: the same key resumes it.
            resp = error(request, 503, "temporarily_unavailable", "try again with the same Idempotency-Key")
            resp.headers["Retry-After"] = "1"
            return resp
        except HoldNotFoundError:
            return error(request, 404, "hold_not_found", "hold not found")
        except HoldNotActiveError as exc:
            return error(request, 409, "hold_expired" if exc.expired else "hold_not_active", str(exc))
        except OrderInProgressError as exc:
            # The buyer's own order: checkout can send them to it (C27).
            message = "another order is already paying this hold"
            return error(request, 409, "order_in_progress", message, orderId=str(exc.order_id))
        except PriceChangedError as exc:
            assert isinstance(exc.price, Price)
            return error(request, 409, "price_changed", "the price is not the one shown", **exc.price.as_json())
        except PaymentRequiredError:
            message = "an order with a total above 0 needs a checkout or a paymentToken"
            return error(request, 422, "payment_required", message)
        except AmountTooSmallError:
            return error(request, 422, "amount_too_small", "a total above 0 must be at least 50 cents")
        return await answer(placed)

    @r.post("/v1/orders/quote")
    async def quote(request: Request, body: QuoteBody, buyer: Annotated[str, Depends(caller)]) -> Response:
        """What an order from the buyer's own hold would cost with this code (C18)."""
        try:
            p = await get_service().quote(buyer, body.hold_id, body.referral_code)
        except DependencyUnavailableError:
            resp = error(request, 503, "temporarily_unavailable", "try again")
            resp.headers["Retry-After"] = "1"
            return resp
        except HoldNotFoundError:
            return error(request, 404, "hold_not_found", "hold not found")
        except HoldNotActiveError as exc:
            return error(request, 409, "hold_expired" if exc.expired else "hold_not_active", str(exc))
        return JSONResponse(p.as_json())

    async def answer(placed: Placed) -> Response:
        order = placed.order
        # A free order is paid at once: its outcome waits in the outbox too.
        if after_write is not None and order.status in (OrderStatus.AWAITING_PAYMENT, OrderStatus.PAID):
            try:
                await after_write()
            except Exception:
                # The order is committed; the next tick publishes its event.
                log.exception("outbox drain after placing failed", order_id=str(order.id))
        headers = {"Location": f"/v1/orders/{order.id}"}
        if not placed.created:
            headers["Idempotent-Replayed"] = "true"
        if order.status == OrderStatus.REJECTED:
            status = 404 if order.rejection_reason == REJECTED_NOT_ON_SALE else 409
            return JSONResponse(order_json(order), status_code=status, headers=headers)
        return JSONResponse(order_json(order), status_code=201 if placed.created else 200, headers=headers)

    @r.get("/v1/orders")
    async def mine(
        request: Request,
        buyer: Annotated[str, Depends(caller)],
        limit: Annotated[int, Query(ge=1, le=50)] = 20,
        cursor: str | None = None,
    ) -> Response:
        """The caller's orders, newest first (C6). nextCursor is null on the last page."""
        try:
            after = cursors.decode(cursor) if cursor is not None else None
        except InvalidCursorError:
            return error(request, 400, "invalid_cursor", "this cursor is not one the list gave")
        page = await get_service().list_for_buyer(buyer, limit, after)
        return JSONResponse(
            {
                "items": [list_item(o) for o in page.items],
                "nextCursor": cursors.encode(*page.after) if page.after else None,
            }
        )

    @r.get("/v1/orders/{order_id}")
    async def get(request: Request, order_id: uuid.UUID, buyer: Annotated[str, Depends(caller)]) -> Response:
        try:
            order = await get_service().get_for_buyer(order_id, buyer)
        except OrderNotFoundError:
            return error(request, 404, "not_found", "order not found")
        return JSONResponse(order_json(order))

    @r.get("/v1/admin/events/{event_id}/refunds")
    async def refunds(event_id: uuid.UUID, _: Annotated[str, Depends(admin)]) -> Response:
        """How many paid orders the event has, and how many its cancel has refunded (C23)."""
        n = await get_service().event_refunds(event_id)
        return JSONResponse({"orders": n.orders, "refunded": n.refunded, "inProgress": n.in_progress})

    return r


def install_error_handlers(app: FastAPI) -> None:
    """Same error envelope as every ticketmesh service, including FastAPI's
    own validation errors (which default to a different shape and 422)."""

    @app.exception_handler(RequestValidationError)
    async def _validation(request: Request, exc: RequestValidationError) -> JSONResponse:
        details = [
            {"path": ".".join(str(p) for p in e["loc"] if p != "body"), "message": e["msg"]} for e in exc.errors()
        ]
        return error(request, 400, "validation_failed", "request is invalid", fields=details)

    @app.exception_handler(_Unauthorized)
    async def _unauth(request: Request, exc: _Unauthorized) -> JSONResponse:
        return error(request, 401, "unauthorized", "missing caller identity")

    @app.exception_handler(_NotAdmin)
    async def _forbidden(request: Request, exc: _NotAdmin) -> JSONResponse:
        return error(request, 403, "insufficient_role", "admin only")

    @app.exception_handler(404)
    async def _not_found(request: Request, exc: Exception) -> JSONResponse:
        return error(request, 404, "route_not_found", f"no route for {request.url.path}")
