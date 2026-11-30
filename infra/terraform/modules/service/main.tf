# One ticketmesh service on Cloud Run, with the auth sidecar as its ingress.
#
# Cost: $0 within the monthly free tier (request-based billing: CPU only while
# a request is in flight): 180,000 vCPU-seconds, 360,000 GiB-seconds and
# 2 million requests, shared by every service. Each instance bills 1 vCPU
# (app 0.75 + sidecar 0.25, the minimum per instance), so the free tier is
# about 50 instance-hours of active requests a month. min_instances = 0:
# nothing is billed while idle.

locals {
  ingress_port = 8080 # Cloud Run sends traffic here; the sidecar listens on it
  has_sidecar  = var.sidecar != null

  sidecar_env = local.has_sidecar ? merge(var.sidecar.env, {
    SIDECAR_ADDR     = ":${local.ingress_port}"
    SIDECAR_UPSTREAM = "http://127.0.0.1:${var.port}"
  }) : {}
}

resource "google_service_account" "service" {
  project      = var.project_id
  account_id   = var.name
  display_name = "Cloud Run ${var.name}"
}

locals {
  secret_ids = toset(concat(values(var.secret_env), var.secret_file == null ? [] : [var.secret_file.secret]))
}

resource "google_secret_manager_secret_iam_member" "reads" {
  for_each = local.secret_ids

  project   = var.project_id
  secret_id = each.value
  role      = "roles/secretmanager.secretAccessor"
  member    = google_service_account.service.member
}

resource "google_cloud_run_v2_service" "service" {
  project             = var.project_id
  name                = var.name
  location            = var.region
  deletion_protection = false

  # Internal services take traffic only from the VPC (other services) and from
  # Pub/Sub and Cloud Scheduler in this project. The sidecar does the
  # authorization, as it does locally, so Cloud Run's IAM check is off.
  ingress              = var.public ? "INGRESS_TRAFFIC_ALL" : "INGRESS_TRAFFIC_INTERNAL_ONLY"
  invoker_iam_disabled = true

  template {
    service_account                  = google_service_account.service.email
    timeout                          = "${var.timeout_seconds}s"
    max_instance_request_concurrency = var.concurrency

    scaling {
      min_instance_count = 0
      max_instance_count = var.max_instances
    }

    # Everything leaves through the VPC: calls to other services count as
    # internal, Google APIs go through Private Google Access, and there is no
    # route to the internet (nothing here needs one).
    vpc_access {
      egress = "ALL_TRAFFIC"

      network_interfaces {
        subnetwork = var.subnetwork
      }
    }

    dynamic "volumes" {
      for_each = var.secret_file == null ? [] : [var.secret_file]

      content {
        name = "secret-file"

        secret {
          secret       = volumes.value.secret
          default_mode = 288 # 0440

          items {
            path    = volumes.value.file
            version = "latest"
          }
        }
      }
    }

    dynamic "containers" {
      for_each = local.has_sidecar ? [var.sidecar] : []

      content {
        name       = "sidecar"
        image      = containers.value.image
        command    = containers.value.command
        depends_on = ["app"]

        ports {
          name           = containers.value.http2 ? "h2c" : "http1"
          container_port = local.ingress_port
        }

        resources {
          limits            = { cpu = "0.25", memory = "128Mi" }
          cpu_idle          = true
          startup_cpu_boost = true
        }

        dynamic "env" {
          for_each = local.sidecar_env

          content {
            name  = env.key
            value = env.value
          }
        }
      }
    }

    containers {
      name    = "app"
      image   = var.image
      command = var.command

      dynamic "volume_mounts" {
        for_each = var.secret_file == null ? [] : [var.secret_file.mount_path]

        content {
          name       = "secret-file"
          mount_path = volume_mounts.value
        }
      }

      # Without a sidecar the app is the ingress container.
      dynamic "ports" {
        for_each = local.has_sidecar ? [] : [var.port]

        content {
          name           = "http1"
          container_port = ports.value
        }
      }

      resources {
        limits            = { cpu = local.has_sidecar ? "0.75" : "1", memory = var.memory }
        cpu_idle          = true
        startup_cpu_boost = true
      }

      startup_probe {
        period_seconds    = 2
        failure_threshold = 30

        http_get {
          path = var.health_path
          port = var.port
        }
      }

      dynamic "env" {
        for_each = var.env

        content {
          name  = env.key
          value = env.value
        }
      }

      dynamic "env" {
        for_each = var.secret_env

        content {
          name = env.key

          value_source {
            secret_key_ref {
              secret  = env.value
              version = "latest"
            }
          }
        }
      }
    }
  }

  depends_on = [google_secret_manager_secret_iam_member.reads]
}
