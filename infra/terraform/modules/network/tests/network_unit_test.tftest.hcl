# Runs against a mock provider: no credentials, no resources.
mock_provider "google" {}

variables {
  name       = "tm"
  project_id = "p"
  region     = "us-central1"
}

run "private_google_access_on_both_subnets" {
  assert {
    condition     = google_compute_subnetwork.vms.private_ip_google_access && google_compute_subnetwork.run.private_ip_google_access
    error_message = "Both subnets need Private Google Access: there is no NAT and the VM has no public IP."
  }
}

run "postgres_only_from_the_run_subnet" {
  assert {
    condition     = google_compute_firewall.postgres_from_run.source_ranges == toset(["10.10.1.0/26"])
    error_message = "5432 must be reachable only from the Cloud Run subnet."
  }
  assert {
    condition     = one(google_compute_firewall.postgres_from_run.allow).ports == tolist(["5432"])
    error_message = "The Postgres rule must open 5432 only."
  }
}

run "no_rule_opens_to_the_internet" {
  assert {
    condition = alltrue([
      for r in [google_compute_firewall.postgres_from_run, google_compute_firewall.ssh_from_iap] :
      !contains(tolist(r.source_ranges), "0.0.0.0/0")
    ])
    error_message = "No ingress rule may accept 0.0.0.0/0."
  }
  assert {
    condition     = google_compute_firewall.ssh_from_iap.source_ranges == toset(["35.235.240.0/20"])
    error_message = "SSH must come only through IAP."
  }
}

run "run_subnet_too_small_is_refused" {
  command = plan

  variables {
    run_cidr = "10.10.1.0/28"
  }

  expect_failures = [var.run_cidr]
}
