output "name" {
  description = "Cloud Run service name"
  value       = google_cloud_run_v2_service.service.name
}

output "service_account_email" {
  description = "Identity the service runs as"
  value       = google_service_account.service.email
}

output "service_account_member" {
  description = "The same identity as an IAM member"
  value       = google_service_account.service.member
}

output "uri" {
  description = "HTTPS URL of the service"
  value       = google_cloud_run_v2_service.service.uri
}
