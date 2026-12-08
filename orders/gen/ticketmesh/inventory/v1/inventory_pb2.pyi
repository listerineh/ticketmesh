import datetime

from google.protobuf import timestamp_pb2 as _timestamp_pb2
from google.protobuf.internal import containers as _containers
from google.protobuf.internal import enum_type_wrapper as _enum_type_wrapper
from google.protobuf import descriptor as _descriptor
from google.protobuf import message as _message
from collections.abc import Iterable as _Iterable, Mapping as _Mapping
from typing import ClassVar as _ClassVar, Optional as _Optional, Union as _Union

DESCRIPTOR: _descriptor.FileDescriptor

class HoldStatus(int, metaclass=_enum_type_wrapper.EnumTypeWrapper):
    __slots__ = ()
    HOLD_STATUS_UNSPECIFIED: _ClassVar[HoldStatus]
    HOLD_STATUS_HELD: _ClassVar[HoldStatus]
    HOLD_STATUS_CONFIRMED: _ClassVar[HoldStatus]
    HOLD_STATUS_RELEASED: _ClassVar[HoldStatus]
    HOLD_STATUS_EXPIRED: _ClassVar[HoldStatus]
HOLD_STATUS_UNSPECIFIED: HoldStatus
HOLD_STATUS_HELD: HoldStatus
HOLD_STATUS_CONFIRMED: HoldStatus
HOLD_STATUS_RELEASED: HoldStatus
HOLD_STATUS_EXPIRED: HoldStatus

class HeldSeat(_message.Message):
    __slots__ = ("seat_id", "price_cents")
    SEAT_ID_FIELD_NUMBER: _ClassVar[int]
    PRICE_CENTS_FIELD_NUMBER: _ClassVar[int]
    seat_id: str
    price_cents: int
    def __init__(self, seat_id: _Optional[str] = ..., price_cents: _Optional[int] = ...) -> None: ...

class HeldZone(_message.Message):
    __slots__ = ("zone_id", "quantity", "price_cents")
    ZONE_ID_FIELD_NUMBER: _ClassVar[int]
    QUANTITY_FIELD_NUMBER: _ClassVar[int]
    PRICE_CENTS_FIELD_NUMBER: _ClassVar[int]
    zone_id: str
    quantity: int
    price_cents: int
    def __init__(self, zone_id: _Optional[str] = ..., quantity: _Optional[int] = ..., price_cents: _Optional[int] = ...) -> None: ...

class Hold(_message.Message):
    __slots__ = ("hold_id", "event_id", "buyer_id", "seats", "status", "expires_at", "currency", "total_cents", "zones")
    HOLD_ID_FIELD_NUMBER: _ClassVar[int]
    EVENT_ID_FIELD_NUMBER: _ClassVar[int]
    BUYER_ID_FIELD_NUMBER: _ClassVar[int]
    SEATS_FIELD_NUMBER: _ClassVar[int]
    STATUS_FIELD_NUMBER: _ClassVar[int]
    EXPIRES_AT_FIELD_NUMBER: _ClassVar[int]
    CURRENCY_FIELD_NUMBER: _ClassVar[int]
    TOTAL_CENTS_FIELD_NUMBER: _ClassVar[int]
    ZONES_FIELD_NUMBER: _ClassVar[int]
    hold_id: str
    event_id: str
    buyer_id: str
    seats: _containers.RepeatedCompositeFieldContainer[HeldSeat]
    status: HoldStatus
    expires_at: _timestamp_pb2.Timestamp
    currency: str
    total_cents: int
    zones: _containers.RepeatedCompositeFieldContainer[HeldZone]
    def __init__(self, hold_id: _Optional[str] = ..., event_id: _Optional[str] = ..., buyer_id: _Optional[str] = ..., seats: _Optional[_Iterable[_Union[HeldSeat, _Mapping]]] = ..., status: _Optional[_Union[HoldStatus, str]] = ..., expires_at: _Optional[_Union[datetime.datetime, _timestamp_pb2.Timestamp, _Mapping]] = ..., currency: _Optional[str] = ..., total_cents: _Optional[int] = ..., zones: _Optional[_Iterable[_Union[HeldZone, _Mapping]]] = ...) -> None: ...

class HoldSeatsRequest(_message.Message):
    __slots__ = ("event_id", "buyer_id", "seat_ids", "idempotency_key")
    EVENT_ID_FIELD_NUMBER: _ClassVar[int]
    BUYER_ID_FIELD_NUMBER: _ClassVar[int]
    SEAT_IDS_FIELD_NUMBER: _ClassVar[int]
    IDEMPOTENCY_KEY_FIELD_NUMBER: _ClassVar[int]
    event_id: str
    buyer_id: str
    seat_ids: _containers.RepeatedScalarFieldContainer[str]
    idempotency_key: str
    def __init__(self, event_id: _Optional[str] = ..., buyer_id: _Optional[str] = ..., seat_ids: _Optional[_Iterable[str]] = ..., idempotency_key: _Optional[str] = ...) -> None: ...

class HoldSeatsResponse(_message.Message):
    __slots__ = ("hold", "replayed")
    HOLD_FIELD_NUMBER: _ClassVar[int]
    REPLAYED_FIELD_NUMBER: _ClassVar[int]
    hold: Hold
    replayed: bool
    def __init__(self, hold: _Optional[_Union[Hold, _Mapping]] = ..., replayed: _Optional[bool] = ...) -> None: ...

class ConfirmHoldRequest(_message.Message):
    __slots__ = ("hold_id",)
    HOLD_ID_FIELD_NUMBER: _ClassVar[int]
    hold_id: str
    def __init__(self, hold_id: _Optional[str] = ...) -> None: ...

class ConfirmHoldResponse(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class ReleaseHoldRequest(_message.Message):
    __slots__ = ("hold_id", "buyer_id")
    HOLD_ID_FIELD_NUMBER: _ClassVar[int]
    BUYER_ID_FIELD_NUMBER: _ClassVar[int]
    hold_id: str
    buyer_id: str
    def __init__(self, hold_id: _Optional[str] = ..., buyer_id: _Optional[str] = ...) -> None: ...

class ReleaseHoldResponse(_message.Message):
    __slots__ = ()
    def __init__(self) -> None: ...

class GetHoldRequest(_message.Message):
    __slots__ = ("hold_id", "buyer_id")
    HOLD_ID_FIELD_NUMBER: _ClassVar[int]
    BUYER_ID_FIELD_NUMBER: _ClassVar[int]
    hold_id: str
    buyer_id: str
    def __init__(self, hold_id: _Optional[str] = ..., buyer_id: _Optional[str] = ...) -> None: ...

class GetHoldResponse(_message.Message):
    __slots__ = ("hold",)
    HOLD_FIELD_NUMBER: _ClassVar[int]
    hold: Hold
    def __init__(self, hold: _Optional[_Union[Hold, _Mapping]] = ...) -> None: ...
