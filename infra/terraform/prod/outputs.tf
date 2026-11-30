output "database_url_secret_ids" {
  description = "DSN secret per database, for the Cloud Run services"
  value       = module.data.database_url_secret_ids
}

output "postgres_ip" {
  description = "Private IP of the Postgres VM"
  value       = module.data.postgres_ip
}

output "run_subnet_id" {
  description = "Subnet for Cloud Run Direct VPC egress"
  value       = module.network.run_subnet_id
}

output "gateway_url" {
  description = "Public entry point"
  value       = module.gateway.uri
}

output "organizer_secret" {
  description = "Secret holding the demo organizer's email:password"
  value       = google_secret_manager_secret.auth["auth-seed-organizer"].secret_id
}

output "service_urls" {
  description = "Every service's run.app URL, derived from the project number"
  value       = local.url
}
