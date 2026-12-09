# Choosing a deployment template

Prefer `single_container` for one application image, including an app that connects to an existing external database. Choose `postgres` when Nori should own the application's PostgreSQL container, private network and data volume. Set `deployment_mode` explicitly when creating the service.

A minimal `create_service` request for a single container looks like this. Choose a free host port that the image listens on and a readiness command available inside the image. This example publishes port 80 on the host.

```json
{
  "name": "example-static",
  "watched_image": "docker.io/library/nginx:stable-alpine",
  "deployment_mode": "single_container",
  "policy": "manual",
  "template_config": {
    "version": 1,
    "internal_port": 80,
    "restart_policy": "unless-stopped",
    "health": {"command": "wget -qO /dev/null http://127.0.0.1/", "timeout_seconds": 30}
  }
}
```

For `postgres`, use the same structure with your application image and health check, and add this object under `template_config.postgres`.

```json
{
  "image": "postgres:16",
  "database": "app",
  "user": "app",
  "password_env": "POSTGRES_PASSWORD",
  "connection_url_env": "DATABASE_URL",
  "ready_timeout_seconds": 60
}
```

Declare the four environment keys in the service dotenv template. Set their values with `set_service_secret` before deployment. Set `POSTGRES_DB` and `POSTGRES_USER` to the configured database and user. Set `POSTGRES_PASSWORD` and a matching `DATABASE_URL` using host `nori-<service_id>-postgres`. Keep credentials out of template JSON. Review persistent data with `get_service_backup_policy`.

For external nginx-proxy routing call `get_nginx_proxy_guide`. For Nori's port pool call `get_publish_pool`. Before migrating an existing script, check its mounts, network aliases, certificate renewal, hooks and rollback procedure. Nori creates its own named resources. Plan data transfer and retirement of the old container before switching. Read `get_service` and pass its `expected_config_version` and the complete template configuration to `update_service`. Check `preview_service_template` before deploying, then verify the deployment and the actual endpoint.

If the standard templates cannot express a required step, use `custom` for an image deployment or `manual_script` for an explicitly triggered job. For a reusable gap, suggest filing a template proposal. Search the [Nori issues](https://github.com/tomusdrw/nori/issues) for the pattern first. Link an existing proposal or offer to open one describing the workload, the missing behavior and the configuration a template would need. Use a sanitized example and get the user's go-ahead before posting.
