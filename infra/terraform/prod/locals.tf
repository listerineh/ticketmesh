data "google_project" "this" {
  project_id = var.project_id
}

locals {
  services = ["auth", "catalog", "gateway", "inventory", "notifier", "orders", "payments"]

  # Cloud Run's deterministic URLs, https://<service>-<project number>.<region>.run.app,
  # are known before the services exist: issuer, routes and audiences need no cycle.
  url  = { for s in local.services : s => "https://${local.name}-${s}-${data.google_project.this.number}.${var.region}.run.app" }
  host = { for s, u in local.url : s => trimprefix(u, "https://") }

  image = {
    for i in ["catalog", "gateway", "identity", "inventory", "notifier", "orders", "payments"] :
    i => "${var.region}-docker.pkg.dev/${var.project_id}/${local.name}/${i}:${var.image_tag}"
  }

  # Telemetry export is off on GCP until the observability step.
  otel_off = { OTEL_SDK_DISABLED = "true" }

  # What every sidecar shares: user JWTs from auth, Google OIDC from the invoker.
  sidecar_common = {
    SIDECAR_JWKS_URL        = "${local.url.auth}/.well-known/jwks.json"
    SIDECAR_ISSUER          = local.url.auth
    SIDECAR_AUDIENCE        = "ticketmesh"
    SIDECAR_GOOGLE_INVOKERS = google_service_account.invoker.email
    SIDECAR_DRAIN_DELAY     = "1s"
    OTEL_SDK_DISABLED       = "true"
  }

  # Only Pub/Sub push and Cloud Scheduler (the invoker) may call /internal.
  internal_routes = "POST /internal/pubsub=google;POST /internal/tick=google"
}
