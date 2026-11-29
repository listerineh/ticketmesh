output "backups_bucket" {
  description = "Bucket that receives the nightly pg_dumpall"
  value       = google_storage_bucket.backups.name
}

output "database_url_secret_ids" {
  description = "Per database, the Secret Manager secret holding its DSN (for Cloud Run)"
  value       = { for d, s in google_secret_manager_secret.database_url : d => s.secret_id }
}

output "postgres_ip" {
  description = "Private IP of the Postgres VM"
  value       = google_compute_address.postgres.address
}

output "postgres_service_account" {
  description = "Service account of the Postgres VM"
  value       = google_service_account.postgres.email
}
