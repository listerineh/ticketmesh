"""Domain errors. The API maps each one to a status code."""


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
