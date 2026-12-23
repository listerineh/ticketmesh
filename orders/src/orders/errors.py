"""Domain errors. The API maps each one to a status code."""

import uuid


class OrdersError(Exception):
    pass


class IdempotencyKeyReusedError(OrdersError):
    """The Idempotency-Key was already used for a different request."""


class SeatsUnavailableError(OrdersError):
    def __init__(self, seats: list[str]) -> None:
        super().__init__(f"seats unavailable: {', '.join(seats)}")
        self.seats = seats


class EventNotFoundError(OrdersError):
    """The event has no inventory (not published, or unknown)."""


class DependencyUnavailableError(OrdersError):
    """A dependency failed transiently. Safe to retry with the same key."""


class OrderNotFoundError(OrdersError):
    pass


class HoldNotFoundError(OrdersError):
    """The hold is unknown or someone else's (reported alike, so ids cannot be probed)."""


class HoldNotActiveError(OrdersError):
    """The hold is no longer held: it lapsed, or was released or paid."""

    def __init__(self, *, expired: bool) -> None:
        super().__init__("the hold lapsed" if expired else "the hold is released or already paid")
        self.expired = expired


class OrderInProgressError(OrdersError):
    """Another order is already paying this hold: the buyer's own, so its id goes with the error (C27)."""

    def __init__(self, hold_id: str, order_id: uuid.UUID) -> None:
        super().__init__(hold_id)
        self.order_id = order_id


class InvalidCursorError(OrdersError):
    """The list cursor is not one this service wrote."""


class PriceChangedError(OrdersError):
    """The order's price is not the total the buyer was shown (C18): the new
    price travels with it, so checkout can show it to confirm."""

    def __init__(self, price: object) -> None:
        super().__init__("the price is not the one shown")
        self.price = price


class PaymentRequiredError(OrdersError):
    """An order with a total above 0 came with neither a payment token nor a checkout (C18, C27)."""


class AmountTooSmallError(OrdersError):
    """The total is above 0 but under what the provider charges (C27)."""
