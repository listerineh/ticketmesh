output "dead_letter_subscription" {
  description = "Pull subscription holding messages that failed every attempt"
  value       = google_pubsub_subscription.dead_letter.name
}

output "topic_ids" {
  description = "Topic IDs by name, for publisher IAM"
  value       = { for k, t in google_pubsub_topic.stream : k => t.id }
}
