output "api_url" {
  description = "Render URL of the API service."
  value       = render_web_service.api.url
}

output "public_api_url" {
  description = "Public ingress URL clients should use."
  value       = var.canary_proxy_enabled ? render_web_service.canary_proxy[0].url : render_web_service.api.url
}

output "database_id" {
  description = "Render Postgres resource ID."
  value       = render_postgres.tuitio.id
}
