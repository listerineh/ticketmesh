"""Settings that must stop the service before it takes a payment."""

import httpx
import pytest
from pydantic import ValidationError

from payments.config import Settings
from payments.main import create_app

HOSTED = {
    "database_url": "postgresql+asyncpg://u:p@db/x",
    "stripe_secret_key": "sk_test_unit",
    "stripe_webhook_secret": "whsec_unit",
    "return_origins": "http://localhost:5173, https://tickets.example",
}


def test_hosted_settings() -> None:
    cfg = Settings.model_validate(HOSTED)
    assert cfg.allowed_return_origins == {"http://localhost:5173", "https://tickets.example"}
    assert "sk_test_unit" not in repr(cfg) and "whsec_unit" not in repr(cfg)


def test_without_a_key_there_is_no_hosted_page_and_no_tokens() -> None:
    cfg = Settings.model_validate({"database_url": "postgresql+asyncpg://u:p@db/x"})
    assert cfg.stripe_secret_key is None and cfg.allow_tokens is False


@pytest.mark.parametrize(
    "change",
    [
        {"stripe_secret_key": "sk_live_realmoney"},
        {"stripe_secret_key": "rk_live_realmoney"},
        {"stripe_secret_key": ""},
        {"stripe_webhook_secret": None},
        {"stripe_webhook_secret": ""},
        {"return_origins": ""},
        {"return_origins": "http://tickets.example"},
        {"return_origins": "https://tickets.example/"},
        {"return_origins": "*"},
    ],
)
def test_refuses_to_start(change: dict[str, str | None]) -> None:
    with pytest.raises(ValidationError) as e:
        Settings.model_validate({**HOSTED, **change})
    assert "realmoney" not in str(e.value) and "whsec_unit" not in str(e.value), "a secret in the error"


@pytest.mark.parametrize(("hosted", "status"), [(True, 400), (False, 404)])
async def test_the_webhook_exists_only_with_a_provider(hosted: bool, status: int) -> None:
    app = create_app(Settings.model_validate(HOSTED if hosted else {"database_url": HOSTED["database_url"]}))
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app), base_url="http://payments") as http:
        assert (await http.post("/v1/payments/webhooks/stripe", content=b"{}")).status_code == status
