# Render Terraform module

This module provisions the Tuitio API, its Postgres database, and (by default)
the canary reverse proxy described in the root [deployment guide](../../README.md#deployment).

## Requirements

- Terraform 1.5 or later
- A Render API key and owner ID. Set `RENDER_API_KEY` and `RENDER_OWNER_ID`
  in your shell; do not put credentials in Terraform files or commit them.
- The Render account must have access to `repo_url`.

## Create an environment

Run these commands from this directory:

```sh
export RENDER_API_KEY="your-render-api-key"
export RENDER_OWNER_ID="your-render-owner-id"
terraform init
terraform plan -out=tfplan
terraform apply tfplan
```

The `public_api_url` output is the URL clients should use. To attach a custom
domain, pass the DNS name to `custom_domains`:

```sh
terraform apply -var='custom_domains=["api.example.com"]'
```

Add the DNS records Render requests for that domain at your DNS provider. The
module configures the domain on the public proxy by default, or on the API
service when `canary_proxy_enabled` is false. An empty list uses Render's
`onrender.com` hostname.

The API service uses the Render Postgres private connection string. The canary
proxy routes all requests to stable until `canary_upstream_url` is set:

```sh
terraform apply -var='canary_upstream_url=https://candidate.example.com'
```

Set `canary_upstream_url` back to an empty string to disable candidate routing.
When deploying a candidate API that shares this database, set
`INDEXER_ENABLED=false` on that candidate so it does not run a second indexer.

## Plans and state

The Render Terraform provider currently requires the web-service plan to be
`starter` or higher; set `service_plan` to select a different supported tier.
The default Postgres plan is `free` to match `render.yaml`, but Render deletes
free databases after 30 days. Set `database_plan` to a paid plan for persistent
environments.

Terraform state contains the database connection string. Store remote state in
a trusted, encrypted backend and restrict access to it.

## Inputs

| Name | Default | Description |
|---|---|---|
| `repo_url` | `https://github.com/tetedu/tuitio-backend` | Git repository to deploy |
| `branch` | `main` | Branch to deploy |
| `region` | `oregon` | Render region shared by services and database |
| `service_plan` | `starter` | Render web-service plan |
| `database_plan` | `free` | Render Postgres plan |
| `postgres_version` | `17` | PostgreSQL major version |
| `custom_domains` | `[]` | DNS names to attach to public ingress |
| `allowed_origins` | `[]` | Browser origins allowed by the API |
| `canary_proxy_enabled` | `true` | Whether to create the canary proxy |
| `canary_upstream_url` | `""` | Optional candidate API URL |
| `canary_traffic_percent` | `5` | Percentage of eligible requests sent to canary |

Other inputs are documented in [variables.tf](./variables.tf).
