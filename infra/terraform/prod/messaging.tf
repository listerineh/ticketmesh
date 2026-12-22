# Events between services (ADR 0009). Routing mirrors the NATS consumers:
# inventory <- catalog.event.published / .unpublished / .cancelled, orders <- payments.payment.* / catalog.event.cancelled,
# payments <- orders.order.placed / orders.refund.requested,
# notifier <- the four final order states, and inventory.availability.changed
# for the events' public channels (C3; the notifier runs as one instance, so
# the instance that gets the push holds every page's socket).

# Signs every push and tick. It holds no roles: the sidecars admit it by email.
resource "google_service_account" "invoker" {
  project      = var.project_id
  account_id   = "${local.name}-invoker"
  display_name = "Pub/Sub push and Cloud Scheduler"
}

module "messaging" {
  source = "../modules/messaging"

  name          = local.name
  project_id    = var.project_id
  region        = var.region
  invoker_email = google_service_account.invoker.email
  topics        = ["catalog", "inventory", "orders", "payments"]

  subscriptions = {
    inventory-catalog = {
      topic       = "catalog"
      service_uri = local.url.inventory
      subjects    = ["catalog.event.published", "catalog.event.unpublished", "catalog.event.cancelled"]
    }
    orders-payments = {
      topic       = "payments"
      service_uri = local.url.orders
      subjects    = ["payments.payment.succeeded", "payments.payment.failed", "payments.payment.refunded"]
    }
    orders-catalog = {
      topic       = "catalog"
      service_uri = local.url.orders
      subjects    = ["catalog.event.cancelled"]
    }
    payments-charges = {
      topic       = "orders"
      service_uri = local.url.payments
      subjects    = ["orders.order.placed"]
    }
    payments-refunds = {
      topic       = "orders"
      service_uri = local.url.payments
      subjects    = ["orders.refund.requested"]
    }
    notifier-availability = {
      topic       = "inventory"
      service_uri = local.url.notifier
      subjects    = ["inventory.availability.changed"]
    }
    notifier-outcomes = {
      topic       = "orders"
      service_uri = local.url.notifier
      subjects    = ["orders.order.paid", "orders.order.cancelled", "orders.order.expired", "orders.order.refunded"]
    }
  }

  # The 3 free Scheduler jobs. Orders sweeps expired orders every minute;
  # catalog and payments only re-drain their outbox (normally drained inline).
  # Inventory has none: a lapsed hold is reclaimable at once (ADR 0005), so its
  # sweep is housekeeping that a 4th job ($0.10/month) is not worth.
  ticks = {
    orders   = { service_uri = local.url.orders, schedule = "* * * * *" }
    catalog  = { service_uri = local.url.catalog, schedule = "*/5 * * * *" }
    payments = { service_uri = local.url.payments, schedule = "*/5 * * * *" }
  }

  depends_on = [google_project_service.api]
}

# Each publisher may publish to its own stream only.
resource "google_pubsub_topic_iam_member" "publishes" {
  for_each = {
    catalog   = module.catalog.service_account_member
    inventory = module.inventory.service_account_member
    orders    = module.orders.service_account_member
    payments  = module.payments.service_account_member
  }

  project = var.project_id
  topic   = module.messaging.topic_ids[each.key]
  role    = "roles/pubsub.publisher"
  member  = each.value
}
