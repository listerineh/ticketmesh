# Pub/Sub replaces NATS JetStream on GCP (ADR 0009): one topic per stream,
# one push subscription per consumer, Cloud Scheduler for periodic work.
#
# Cost: $0.
#   Pub/Sub ........ first 10 GiB of throughput a month free (events are < 1 KiB)
#   Scheduler ...... 3 jobs per billing account free (the variable enforces it)
#   retained dead letters: storage billed per GiB-month, a few KiB here
#
# Delivery, as with JetStream: at least once, so every consumer keeps its inbox.
# Retries back off from 1 s to 30 s; after 5 attempts a message is parked on
# the dead-letter topic, where a pull subscription keeps it 7 days.

locals {
  max_attempts = 5

  # attributes.subject = "a" OR attributes.subject = "b"
  filters = {
    for k, s in var.subscriptions :
    k => join(" OR ", [for subject in s.subjects : "attributes.subject = \"${subject}\""])
  }
}

data "google_project" "this" {
  project_id = var.project_id
}

locals {
  pubsub_agent = "serviceAccount:service-${data.google_project.this.number}@gcp-sa-pubsub.iam.gserviceaccount.com"
}

# ---- who calls the services: one identity for push and ticks ----

# The sidecars admit it through SIDECAR_GOOGLE_INVOKERS; it holds no roles.
resource "google_service_account" "invoker" {
  project      = var.project_id
  account_id   = "${var.name}-invoker"
  display_name = "Pub/Sub push and Cloud Scheduler"
}

# ---- topics ----

resource "google_pubsub_topic" "stream" {
  for_each = var.topics

  project                    = var.project_id
  name                       = each.value
  message_retention_duration = "86400s" # replay a day after a bad deploy
}

resource "google_pubsub_topic" "dead_letter" {
  project = var.project_id
  name    = "${var.name}-dead-letter"
}

# A topic with no subscription drops what it receives: this one keeps dead letters.
resource "google_pubsub_subscription" "dead_letter" {
  project                    = var.project_id
  name                       = "${var.name}-dead-letter"
  topic                      = google_pubsub_topic.dead_letter.id
  message_retention_duration = "604800s"

  expiration_policy {
    ttl = "" # never expires, even with nobody pulling
  }
}

# ---- push subscriptions ----

resource "google_pubsub_subscription" "push" {
  for_each = var.subscriptions

  project              = var.project_id
  name                 = each.key
  topic                = google_pubsub_topic.stream[each.value.topic].id
  filter               = local.filters[each.key]
  ack_deadline_seconds = 30

  push_config {
    push_endpoint = "${each.value.service_uri}/internal/pubsub/${each.key}"

    # The sidecar verifies this token (issuer Google, audience the service URL,
    # email in SIDECAR_GOOGLE_INVOKERS) before the push reaches the service.
    oidc_token {
      service_account_email = google_service_account.invoker.email
      audience              = each.value.service_uri
    }
  }

  retry_policy {
    minimum_backoff = "1s"
    maximum_backoff = "30s"
  }

  dead_letter_policy {
    dead_letter_topic     = google_pubsub_topic.dead_letter.id
    max_delivery_attempts = local.max_attempts
  }

  expiration_policy {
    ttl = "" # the default expires a subscription after 31 idle days
  }
}

# Dead-lettering is done by the Pub/Sub service agent: it must publish to the
# dead-letter topic and ack the original on each source subscription.
resource "google_pubsub_topic_iam_member" "agent_publishes_dead_letters" {
  project = var.project_id
  topic   = google_pubsub_topic.dead_letter.name
  role    = "roles/pubsub.publisher"
  member  = local.pubsub_agent
}

resource "google_pubsub_subscription_iam_member" "agent_acks_dead_letters" {
  for_each = google_pubsub_subscription.push

  project      = var.project_id
  subscription = each.value.name
  role         = "roles/pubsub.subscriber"
  member       = local.pubsub_agent
}

# ---- scheduler ticks ----

resource "google_cloud_scheduler_job" "tick" {
  for_each = var.ticks

  project          = var.project_id
  region           = var.region
  name             = "${var.name}-${each.key}-tick"
  schedule         = each.value.schedule
  time_zone        = "Etc/UTC"
  attempt_deadline = "60s"

  retry_config {
    retry_count = 0 # the next tick is the retry
  }

  http_target {
    http_method = "POST"
    uri         = "${each.value.service_uri}/internal/tick"

    oidc_token {
      service_account_email = google_service_account.invoker.email
      audience              = each.value.service_uri
    }
  }
}
