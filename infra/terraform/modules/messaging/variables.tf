variable "invoker_email" {
  description = "Service account that signs push and tick OIDC tokens (created by the caller, so services can trust it without a cycle)"
  type        = string
}

variable "name" {
  description = "Prefix for the dead-letter topic and the scheduler jobs"
  type        = string
}

variable "project_id" {
  description = "GCP project"
  type        = string
}

variable "region" {
  description = "Region of the Cloud Scheduler jobs"
  type        = string
}

variable "subscriptions" {
  description = <<-EOT
    Push subscriptions, keyed by name. Each pushes to <service_uri>/internal/pubsub/<name>
    and receives only the subjects its filter matches (a Pub/Sub filter on attributes.subject).
  EOT
  type = map(object({
    topic       = string
    service_uri = string
    subjects    = list(string)
  }))

  validation {
    condition     = alltrue([for s in var.subscriptions : length(s.subjects) > 0])
    error_message = "Every subscription needs at least one subject: an unfiltered push would receive the whole topic."
  }

  validation {
    condition = alltrue([
      for s in var.subscriptions :
      length(join(" OR ", [for subject in s.subjects : "attributes.subject = \"${subject}\""])) <= 256
    ])
    error_message = "A Pub/Sub filter is at most 256 bytes: too many subjects for one subscription."
  }
}

variable "ticks" {
  description = "Cloud Scheduler jobs, keyed by service: POST <service_uri>/internal/tick on a cron schedule"
  type = map(object({
    service_uri = string
    schedule    = string
  }))
  default = {}

  validation {
    condition     = length(var.ticks) <= 3
    error_message = "Cloud Scheduler is free for 3 jobs per billing account; a 4th costs $0.10/month."
  }
}

variable "topics" {
  description = "Topics, named after the first token of the subjects they carry (catalog, orders, payments)"
  type        = set(string)
}
