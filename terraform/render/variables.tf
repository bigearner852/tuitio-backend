variable "repo_url" {
  description = "Git repository containing the Tuitio backend."
  type        = string
  default     = "https://github.com/tetedu/tuitio-backend"
}

variable "branch" {
  description = "Git branch to deploy."
  type        = string
  default     = "main"
}

variable "region" {
  description = "Render region shared by the services and database."
  type        = string
  default     = "oregon"

  validation {
    condition     = contains(["frankfurt", "ohio", "oregon", "singapore", "virginia"], var.region)
    error_message = "region must be a supported Render region."
  }
}

variable "service_plan" {
  description = "Render web-service plan. The provider currently requires a paid web-service plan."
  type        = string
  default     = "starter"
}

variable "database_plan" {
  description = "Render Postgres plan. The free plan expires after 30 days."
  type        = string
  default     = "free"
}

variable "postgres_version" {
  description = "PostgreSQL major version."
  type        = string
  default     = "17"
}

variable "service_name" {
  description = "Name of the API web service."
  type        = string
  default     = "tuitio-backend"
}

variable "database_name" {
  description = "Name of the Render Postgres resource."
  type        = string
  default     = "tuitio-db"
}

variable "custom_domains" {
  description = "Custom DNS names assigned to the public ingress service."
  type        = list(string)
  default     = []
}

variable "soroban_rpc_url" {
  description = "Soroban RPC endpoint."
  type        = string
  default     = "https://soroban-testnet.stellar.org"
}

variable "registry_contract" {
  description = "Registry contract address."
  type        = string
  default     = "CCTZVSPMIYEA4X2Z6UP5IPIO2HBIZWHLV37OUDBV32YUCP64JNIPBCPO"
}

variable "escrow_contract" {
  description = "Escrow contract address."
  type        = string
  default     = "CDPGTHO2O7LTURTJF7L7ZZZTZCXPNABAPGVRDMBYIJ737R6O3DOPWJ34"
}

variable "start_ledger" {
  description = "Ledger to start indexing from; zero starts at the current chain tip."
  type        = string
  default     = "0"

  validation {
    condition     = can(regex("^[0-9]+$", var.start_ledger))
    error_message = "start_ledger must be a non-negative integer."
  }
}

variable "allowed_origins" {
  description = "Browser origins allowed by the API, without a trailing slash."
  type        = list(string)
  default     = []
}

variable "canary_proxy_enabled" {
  description = "Whether to create the public canary reverse-proxy service."
  type        = bool
  default     = true
}

variable "canary_upstream_url" {
  description = "Optional candidate API URL. Leave empty to route all requests to stable."
  type        = string
  default     = ""
}

variable "canary_traffic_percent" {
  description = "Percentage of eligible requests routed to the canary."
  type        = number
  default     = 5

  validation {
    condition     = var.canary_traffic_percent >= 0 && var.canary_traffic_percent <= 100 && var.canary_traffic_percent == floor(var.canary_traffic_percent)
    error_message = "canary_traffic_percent must be a whole number from 0 to 100."
  }
}

variable "canary_error_window" {
  description = "Rolling window used to compare stable and canary 5xx rates."
  type        = string
  default     = "5m"
}

variable "canary_min_requests" {
  description = "Minimum requests per deployment before canary rollback comparisons begin."
  type        = number
  default     = 20

  validation {
    condition     = var.canary_min_requests >= 1 && var.canary_min_requests == floor(var.canary_min_requests)
    error_message = "canary_min_requests must be a positive whole number."
  }
}

variable "canary_error_rate_tolerance" {
  description = "Allowed canary 5xx-rate increase above stable, as a fraction from 0 to 1."
  type        = number
  default     = 0

  validation {
    condition     = var.canary_error_rate_tolerance >= 0 && var.canary_error_rate_tolerance <= 1
    error_message = "canary_error_rate_tolerance must be between 0 and 1."
  }
}
