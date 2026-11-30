"""Which gRPC channel orders opens to inventory: plaintext h2c locally, TLS on Cloud Run."""

import grpc
import pytest

from orders.config import Settings
from orders.inventory import open_channel


@pytest.mark.parametrize(("tls", "expected"), [(False, "insecure"), (True, "secure")])
def test_open_channel_picks_tls_from_config(monkeypatch: pytest.MonkeyPatch, tls: bool, expected: str) -> None:
    opened: list[tuple[str, str, object]] = []
    monkeypatch.setattr(grpc.aio, "insecure_channel", lambda target: opened.append(("insecure", target, None)))
    monkeypatch.setattr(grpc.aio, "secure_channel", lambda target, creds: opened.append(("secure", target, creds)))

    open_channel("inventory.run.app:443", tls=tls)

    assert len(opened) == 1
    kind, target, creds = opened[0]
    assert (kind, target) == (expected, "inventory.run.app:443")
    assert (creds is not None) == tls  # TLS carries channel credentials (system roots)


def test_tls_is_off_unless_asked(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("ORDERS_DATABASE_URL", "postgresql+asyncpg://o:o@db/o")
    monkeypatch.setenv("ORDERS_CLIENT_SECRET", "s")
    assert Settings().inventory_grpc_tls is False  # compose keeps plaintext h2c to the sidecar
    monkeypatch.setenv("ORDERS_INVENTORY_GRPC_TLS", "true")
    assert Settings().inventory_grpc_tls is True
