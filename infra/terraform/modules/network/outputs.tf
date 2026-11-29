output "network_id" {
  description = "ID of the VPC"
  value       = google_compute_network.main.id
}

output "run_subnet_id" {
  description = "Subnet for Cloud Run Direct VPC egress"
  value       = google_compute_subnetwork.run.id
}

output "vms_subnet_id" {
  description = "Subnet of the Postgres VM"
  value       = google_compute_subnetwork.vms.id
}
