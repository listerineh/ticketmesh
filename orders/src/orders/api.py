"""HTTP API. The auth sidecar in front verifies the token and the route's
role, then sets X-User-Id; handlers trust only that header."""

import re
import uuid
from collections.abc import Awaitable, Callable
from datetime import datetime
from typing import Annotated, Any

import structlog
from fastapi import APIRouter, Depends, FastAPI, Header, Query, Request, Response
from fastapi.exceptions import RequestValidationError
from fastapi.responses import JSONResponse
from pydantic import BaseModel, ConfigDict, Field, field_validator, model_validator
from pydantic.alias_generators import to_camel

from orders import cursor as cursors
from orders.errors import (
    DependencyUnavailableError,
    HoldNotActiveError,
    HoldNotFoundError,
    IdempotencyKeyReusedError,
    InvalidCursorError,
    OrderInProgressError,
    OrderNotFoundError,
)
from orders.models import Order, OrderStatus
from orders.service import REJECTED_NOT_ON_SALE, OrderService, Placed, PlaceOrder, PlaceOrderFromHold

log = structlog.get_logger("orders.api")

KEY_RE = re.compile(r"^[A-Za-z0-9._-]{8,128}$")
SEAT_RE = re.compile(r"^[A-Za-z0-9-]{1,64}$")


class CamelModel(BaseModel):
    model_config = ConfigDict(alias_generator=to_camel, populate_by_name=True, extra="forbid")


class PlaceOrderBody(CamelModel):
    """One of two shapes, never both: {eventId, seatIds, paymentToken?} holds
    the seats itself; {holdId, paymentToken} pays the buyer's own hold (C5)."""

    event_id: uuid.UUID | None = None
    seat_ids: list[str] | None = Field(default=None, min_length=1, max_length=10)
    hold_id: uuid.UUID | None = None
    # A provider token from client-side tokenisation; never card data.
    payment_token: str | None = Field(default=None, pattern=r"^tok_[a-z0-9_]{1,32}$")

    @model_validator(mode="after")
    def _one_shape(self) -> "PlaceOrderBody":
        if self.hold_id is not None:
            if self.event_id is not None or self.seat_ids is not None:
                raise ValueError("send holdId, or eventId and seatIds, not both")
            if self.payment_token is None:
                raise ValueError("an order from a hold needs a paymentToken")
        elif self.event_id is None or self.seat_ids is None:
            raise ValueError("send eventId and seatIds, or holdId")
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
    return OrderOut.model_validate(order).model_dump(mode="json", by_alias=True)


def caller(x_user_id: Annotated[str | None, Header()] = None) -> str:
    """Identity set by the sidecar. Missing = called without the sidecar."""
    if not x_user_id:
        raise _Unauthorized
    return x_user_id


class _Unauthorized(Exception):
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
                        payment_token=body.payment_token or "",  # required with holdId (_one_shape)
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
        except OrderInProgressError:
            return error(request, 409, "order_in_progress", "another order is already paying this hold")
        return await answer(placed)

    async def answer(placed: Placed) -> Response:
        order = placed.order
        if after_write is not None and order.status == OrderStatus.AWAITING_PAYMENT:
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
                "items": [order_json(o) for o in page.items],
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

    @app.exception_handler(404)
    async def _not_found(request: Request, exc: Exception) -> JSONResponse:
        return error(request, 404, "route_not_found", f"no route for {request.url.path}")
