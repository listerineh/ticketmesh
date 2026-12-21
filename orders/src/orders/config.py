"""Configuration from ORDERS_* environment variables, validated at startup."""

from functools import lru_cache
from typing import Literal, Self

from pydantic import Field, SecretStr, model_validator
from pydantic_settings import BaseSettings, SettingsConfigDict


class Settings(BaseSettings):
    model_config = SettingsConfigDict(env_prefix="ORDERS_", extra="ignore")

    # Loopback by default: the service is reached only through its sidecar.
    host: str = "127.0.0.1"
    port: int = Field(default=8083, ge=1, le=65535)

    # postgresql+asyncpg://user:pass@host:5432/db
    database_url: str
    # The message bus: NATS JetStream locally, Pub/Sub on GCP (ADR 0009).
    bus: Literal["nats", "pubsub"] = "nats"
    nats_url: str = "nats://nats:4222"
    pubsub_project: str | None = None
    # host:port of the Pub/Sub emulator; unset on GCP.
    pubsub_emulator_host: str | None = None

    # Inventory gRPC, through the inventory sidecar's h2c listener.
    inventory_grpc_target: str = "inventory:4001"
    # TLS with the system roots: on Cloud Run the target is <inventory>.run.app:443.
    inventory_grpc_tls: bool = False
    inventory_deadline_s: float = Field(default=2.0, gt=0)

    # promotions, through its sidecar, for referral codes (C18). Unset: every
    # code is ignored (promotions is not deployed on GCP yet). The deadline
    # bounds what a slow promotions adds to a quote or an order.
    promotions_url: str | None = None
    promotions_deadline_s: float = Field(default=1.0, gt=0)

    # catalog, through its sidecar, for the event an order names (b5a). Unset:
    # orders keep no snapshot. The deadline bounds what it adds to an order.
    catalog_url: str | None = None
    catalog_deadline_s: float = Field(default=1.0, gt=0)

    # OAuth 2.0 client_credentials against the auth service.
    auth_token_url: str = "http://auth:8081/v1/auth/token"  # noqa: S105 - a URL, not a secret
    client_id: str = "orders"
    client_secret: SecretStr

    relay_interval_s: float = Field(default=0.25, gt=0)
    # Expiry sweeper: how often it looks, and how long after hold_expires_at it
    # waits before giving up on an order (absorbs clock skew with inventory).
    sweep_interval_s: float = Field(default=5, gt=0)
    expiry_grace_s: float = Field(default=5, ge=0)
    drain_delay_s: float = Field(default=0, ge=0)
    log_level: str = "info"

    @model_validator(mode="after")
    def _pubsub_needs_a_project(self) -> Self:
        if self.bus == "pubsub" and not self.pubsub_project:
            raise ValueError("ORDERS_PUBSUB_PROJECT is required when ORDERS_BUS=pubsub")
        return self


@lru_cache
def settings() -> Settings:
    return Settings()  # pydantic-settings fills required fields from the environment
