# Render deployment rollback

The Render rollback workflow can restore the most recent eligible previous
deploy, then verify the configured health URL. A rollback reuses a retained
build artifact, so it avoids rebuilding; Render's deploy and health-check
times still determine whether the 60-second verification target is met. If the
workflow times out or the health check fails, inspect the deploy in Render
before taking further action.

## One-click GitHub Actions rollback

Configure these repository settings before using the workflow:

- **Secret `RENDER_API_KEY`:** a Render API key with Deploys **Read** and
  **Run** permissions.
- **Variable `RENDER_SERVICE_ID`:** the Render service ID (for example,
  `srv-...`).
- **Variable `RENDER_HEALTHCHECK_URL`:** the HTTPS health endpoint for that
  service, typically `https://<service-host>/healthz`.

To roll back, open **Actions → Roll back Render deployment**, select the
`main` branch, and click **Run workflow**. Leave `deploy_id` empty to select
the newest deploy with `deactivated` status, or provide a specific eligible
deactivated deploy ID. The workflow calls Render's rollback API, waits for the
rollback deploy to become `live`, then requires the health URL to return HTTP
200 within 60 seconds of the rollback being accepted. If the deploy fails,
remains unhealthy, or exceeds that deadline, the workflow fails and points to
the Render dashboard.

Render's API rollback endpoint does not disable automatic deploys. Turn
**Auto-Deploy** off in the service's **Settings** before relying on the
automated workflow, so a later commit cannot immediately replace the rollback.
Re-enable it after the underlying issue is fixed.

Render only permits rollback to eligible successful deploys whose artifacts
are still retained. A free web service's old build artifacts expire after
seven days, so an older deployment might no longer be rollbackable.

## Manual dashboard rollback

1. In the [Render Dashboard](https://dashboard.render.com), open the service's
   **Deploys** page.
2. Find the successful previous deploy you want to restore and click its
   enabled **Rollback** button.
3. Confirm **Rollback to this deploy**.
4. Wait for the rollback deploy to become live, then check
   `https://<service-host>/healthz` returns HTTP 200. Check `/readyz` as well
   when verifying indexer readiness.

For service-specific rollback eligibility and behavior, see Render's
[rollback documentation](https://render.com/docs/rollbacks).
