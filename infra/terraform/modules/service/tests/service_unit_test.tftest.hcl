# Mock Google provider: no credentials, nothing created.
mock_provider "google" {
  override_resource {
    target = google_service_account.service
    values = {
      email  = "tm-orders@p.iam.gserviceaccount.com"
      member = "serviceAccount:tm-orders@p.iam.gserviceaccount.com"
    }
  }
}

variables {
  name       = "tm-orders"
  project_id = "p"
  region     = "us-central1"
  subnetwork = "projects/p/regions/us-central1/subnetworks/tm-run"
  image      = "us-central1-docker.pkg.dev/p/ticketmesh/orders:abc"
  port       = 8083
  secret_env = { ORDERS_DATABASE_URL = "tm-orders-database-url" }
  sidecar = {
    image = "us-central1-docker.pkg.dev/p/ticketmesh/sidecar:abc"
    env   = { SIDECAR_POLICY = "POST /v1/orders=role:buyer" }
  }
}

run "internal_and_scales_to_zero" {
  assert {
    condition     = google_cloud_run_v2_service.service.ingress == "INGRESS_TRAFFIC_INTERNAL_ONLY"
    error_message = "Services other than the gateway must not be reachable from the internet."
  }
  assert {
    condition     = google_cloud_run_v2_service.service.template[0].scaling[0].min_instance_count == 0
    error_message = "min_instances must be 0: idle instances are billed."
  }
  assert {
    condition     = google_cloud_run_v2_service.service.template[0].vpc_access[0].egress == "ALL_TRAFFIC"
    error_message = "Egress must go through the VPC so service-to-service calls count as internal."
  }
}

run "sidecar_is_the_ingress_and_the_app_stays_behind_it" {
  assert {
    condition     = google_cloud_run_v2_service.service.template[0].containers[0].name == "sidecar" && google_cloud_run_v2_service.service.template[0].containers[0].ports[0].container_port == 8080
    error_message = "The sidecar must own the ingress port."
  }
  assert {
    condition     = length(google_cloud_run_v2_service.service.template[0].containers[1].ports) == 0
    error_message = "The app must not expose a port: every request goes through the sidecar."
  }
  assert {
    condition = contains([
      for e in google_cloud_run_v2_service.service.template[0].containers[0].env : "${e.name}=${e.value}"
    ], "SIDECAR_UPSTREAM=http://127.0.0.1:8083")
    error_message = "The sidecar must forward to the app on loopback."
  }
  assert {
    condition     = google_cloud_run_v2_service.service.template[0].containers[0].depends_on == tolist(["app"])
    error_message = "The sidecar must start after the app is healthy."
  }
}

run "one_vcpu_per_instance" {
  assert {
    condition = sum([
      for c in google_cloud_run_v2_service.service.template[0].containers : tonumber(c.resources[0].limits.cpu)
    ]) == 1
    error_message = "An instance must bill exactly 1 vCPU (the Cloud Run minimum)."
  }
}

run "secrets_come_from_secret_manager_and_are_granted" {
  assert {
    condition = one([
      for e in google_cloud_run_v2_service.service.template[0].containers[1].env : e.value_source[0].secret_key_ref[0].secret
      if e.name == "ORDERS_DATABASE_URL"
    ]) == "tm-orders-database-url"
    error_message = "The DSN must be a secret reference, not a plain value."
  }
  assert {
    condition     = keys(google_secret_manager_secret_iam_member.reads) == ["tm-orders-database-url"]
    error_message = "The service may read exactly its own secrets."
  }
}

run "grpc_sidecar_speaks_h2c" {
  variables {
    sidecar = {
      image = "sidecar"
      http2 = true
    }
  }

  assert {
    condition     = google_cloud_run_v2_service.service.template[0].containers[0].ports[0].name == "h2c"
    error_message = "A gRPC service needs end-to-end HTTP/2 (h2c) on its single port."
  }
}

run "gateway_without_sidecar_is_public" {
  variables {
    name       = "tm-gateway"
    port       = 8080
    public     = true
    sidecar    = null
    secret_env = {}
  }

  assert {
    condition     = google_cloud_run_v2_service.service.ingress == "INGRESS_TRAFFIC_ALL"
    error_message = "The gateway is the one public entry point."
  }
  assert {
    condition     = length(google_cloud_run_v2_service.service.template[0].containers) == 1 && google_cloud_run_v2_service.service.template[0].containers[0].ports[0].container_port == 8080
    error_message = "Without a sidecar the app is the ingress container."
  }
}

run "timeout_over_an_hour_is_refused" {
  command = plan

  variables {
    timeout_seconds = 7200
  }

  expect_failures = [var.timeout_seconds]
}
