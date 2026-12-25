resource "render_postgres" "tuitio" {
  name          = var.database_name
  plan          = var.database_plan
  region        = var.region
  version       = var.postgres_version
  database_name = "tuitio"
  database_user = "tuitio"
}

resource "render_web_service" "api" {
  name              = var.service_name
  plan              = var.service_plan
  region            = var.region
  health_check_path = "/healthz"
  custom_domains = var.canary_proxy_enabled ? [] : [
    for domain in var.custom_domains : { name = domain }
  ]

  runtime_source = {
    docker = {
      auto_deploy_trigger = "checksPass"
      branch              = var.branch
      dockerfile_path     = "./Dockerfile"
      repo_url            = var.repo_url
    }
  }

  env_vars = {
    ALLOWED_ORIGINS              = { value = join(",", var.allowed_origins) }
    CACHE_MAX_AGE                = { value = "5" }
    DATABASE_URL                 = { value = render_postgres.tuitio.connection_info.internal_connection_string }
    DB_CONNECT_MAX_WAIT_SECONDS  = { value = "60" }
    DB_MAX_CONNS                 = { value = "4" }
    DB_MAX_CONN_LIFETIME_SECONDS = { value = "3600" }
    ESCROW_CONTRACT              = { value = var.escrow_contract }
    HOST                         = { value = "0.0.0.0" }
    INDEXER_ENABLED              = { value = "true" }
    LOG_FORMAT                   = { value = "json" }
    POLL_SECONDS                 = { value = "10" }
    PORT                         = { value = "8080" }
    READINESS_MAX_STALE_SECONDS  = { value = "120" }
    RECONCILE_INTERVAL           = { value = "0" }
    REGISTRY_CONTRACT            = { value = var.registry_contract }
    SOROBAN_RPC_URL              = { value = var.soroban_rpc_url }
    START_LEDGER                 = { value = var.start_ledger }
  }
}

resource "render_web_service" "canary_proxy" {
  count = var.canary_proxy_enabled ? 1 : 0

  name              = "${var.service_name}-canary-proxy"
  plan              = var.service_plan
  region            = var.region
  health_check_path = "/healthz"
  custom_domains = [
    for domain in var.custom_domains : { name = domain }
  ]

  runtime_source = {
    docker = {
      auto_deploy_trigger = "checksPass"
      branch              = var.branch
      dockerfile_path     = "./Dockerfile.canary-proxy"
      repo_url            = var.repo_url
    }
  }

  env_vars = {
    CANARY_ERROR_RATE_TOLERANCE = { value = tostring(var.canary_error_rate_tolerance) }
    CANARY_ERROR_WINDOW         = { value = var.canary_error_window }
    CANARY_MIN_REQUESTS         = { value = tostring(var.canary_min_requests) }
    CANARY_TRAFFIC_PERCENT      = { value = tostring(var.canary_traffic_percent) }
    CANARY_UPSTREAM_URL         = { value = var.canary_upstream_url }
    PORT                        = { value = "8080" }
    STABLE_UPSTREAM_URL         = { value = render_web_service.api.url }
  }
}
