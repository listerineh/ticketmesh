# Mock Google provider: no credentials, nothing created. The routing below is
# the real one (consumer subjects as in the NATS consumers).
mock_provider "google" {
  override_resource {
    target = google_service_account.invoker
    values = {
      email  = "tm-invoker@p.iam.gserviceaccount.com"
      member = "serviceAccount:tm-invoker@p.iam.gserviceaccount.com"
    }
  }
  override_data {
    target = data.google_project.this
    values = { number = "123456789" }
  }
}

variables {
  name       = "tm"
  project_id = "p"
  region     = "us-central1"
  topics     = ["catalog", "orders", "payments"]
  subscriptions = {
    inventory-catalog = { topic = "catalog", service_uri = "https://inventory.run.app", subjects = ["catalog.event.published"] }
    payments-charges  = { topic = "orders", service_uri = "https://payments.run.app", subjects = ["orders.order.placed"] }
    notifier-outcomes = {
      topic       = "orders"
      service_uri = "https://notifier.run.app"
      subjects    = ["orders.order.paid", "orders.order.cancelled", "orders.order.expired", "orders.order.refunded"]
    }
  }
  ticks = {
    orders = { service_uri = "https://orders.run.app", schedule = "* * * * *" }
  }
}

run "topics_named_after_the_subject_stream" {
  assert {
    condition     = toset([for t in google_pubsub_topic.stream : t.name]) == toset(["catalog", "orders", "payments"])
    error_message = "Publishers send to the subject's first token: topics must be named exactly that."
  }
}

run "each_consumer_gets_only_its_subjects" {
  assert {
    condition     = google_pubsub_subscription.push["payments-charges"].filter == "attributes.subject = \"orders.order.placed\""
    error_message = "payments must not receive the other orders.* subjects."
  }
  assert {
    condition     = length(regexall(" OR ", google_pubsub_subscription.push["notifier-outcomes"].filter)) == 3
    error_message = "The notifier filter must match its four outcome subjects."
  }
}

run "push_is_authenticated_and_routed_by_subscription" {
  assert {
    condition     = google_pubsub_subscription.push["inventory-catalog"].push_config[0].push_endpoint == "https://inventory.run.app/internal/pubsub/inventory-catalog"
    error_message = "Pushes go to /internal/pubsub/<subscription>."
  }
  assert {
    condition     = google_pubsub_subscription.push["inventory-catalog"].push_config[0].oidc_token[0].audience == "https://inventory.run.app"
    error_message = "The OIDC audience must be the service URL the sidecar checks."
  }
  assert {
    condition     = google_pubsub_subscription.push["inventory-catalog"].push_config[0].oidc_token[0].service_account_email == "tm-invoker@p.iam.gserviceaccount.com"
    error_message = "Pushes must be signed by the invoker account."
  }
}

run "five_attempts_then_dead_letter" {
  assert {
    condition = alltrue([
      for s in google_pubsub_subscription.push : s.dead_letter_policy[0].max_delivery_attempts == 5
    ])
    error_message = "Every subscription parks a message after 5 attempts, like MaxDeliver 5 locally."
  }
  assert {
    condition     = google_pubsub_subscription.dead_letter.expiration_policy[0].ttl == ""
    error_message = "The dead-letter subscription must never expire."
  }
  assert {
    condition     = length(google_pubsub_subscription_iam_member.agent_acks_dead_letters) == 3
    error_message = "The Pub/Sub agent needs subscriber on every push subscription to dead-letter."
  }
  assert {
    condition     = google_pubsub_topic_iam_member.agent_publishes_dead_letters.member == "serviceAccount:service-123456789@gcp-sa-pubsub.iam.gserviceaccount.com"
    error_message = "The Pub/Sub service agent must be able to publish dead letters."
  }
}

run "subscriptions_never_expire" {
  assert {
    condition     = alltrue([for s in google_pubsub_subscription.push : s.expiration_policy[0].ttl == ""])
    error_message = "An idle subscription would be deleted after 31 days by default."
  }
}

run "ticks_call_the_tick_route_with_oidc" {
  assert {
    condition     = google_cloud_scheduler_job.tick["orders"].http_target[0].uri == "https://orders.run.app/internal/tick"
    error_message = "Ticks must POST /internal/tick."
  }
  assert {
    condition     = google_cloud_scheduler_job.tick["orders"].http_target[0].oidc_token[0].audience == "https://orders.run.app"
    error_message = "Ticks must carry an OIDC token for the service URL."
  }
}

run "a_fourth_scheduler_job_is_refused" {
  command = plan

  variables {
    ticks = {
      a = { service_uri = "https://a", schedule = "* * * * *" }
      b = { service_uri = "https://b", schedule = "* * * * *" }
      c = { service_uri = "https://c", schedule = "* * * * *" }
      d = { service_uri = "https://d", schedule = "* * * * *" }
    }
  }

  expect_failures = [var.ticks]
}

run "unfiltered_subscription_is_refused" {
  command = plan

  variables {
    subscriptions = {
      all = { topic = "orders", service_uri = "https://x", subjects = [] }
    }
  }

  expect_failures = [var.subscriptions]
}
