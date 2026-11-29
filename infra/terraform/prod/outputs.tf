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
