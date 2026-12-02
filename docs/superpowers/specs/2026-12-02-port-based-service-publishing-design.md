# Port-Based Service Publishing for Nori

**Date:** 2026-12-02  
**Target repository:** `tomusdrw/nori` (branching from `origin/main`), with a small companion follow-up in `tomusdrw/sadoc`.  
**Status:** Draft (pending review and approval)

---

## 1. Intent & Why

Operators running self-hosted services via Nori (such as `sadoc` on a private Tailscale/LAN host like `nori-local`) frequently want browser access to a service's web UI without manually editing deploy scripts to manage host ports, creating custom Docker/Podman networks, or setting up an external reverse proxy per service.

Accessing services by IP or on a Tailscale Free plan does not provide wildcard nested subdomains (`*.machine.<tailnet>.ts.net`), and path-based proxying breaks web apps that hardcode root-relative URLs (`/assets/...`, `/api/...`). Port-based HTTP proxying gives every opted-in service its own `/` root and isolated browser origin with zero DNS requirements, while letting Nori manage port allocation, container reachability, and optional admin authentication in one place.

---

## 2. Goals, Non-Goals, and Anti-Goals

### Goals
- Allow an operator to pre-register a configurable pool of host ports on Nori (persisted across launcher restarts and self-updates).
- Allow any ordinary service (Custom script, Manual script, Single-container template, or Postgres template) to opt in via Nori's service configuration (dashboard UI and MCP tools) to expose an HTTP container port.
- Automatically assign and persist a stable port from the pool per opted-in service, start an HTTP reverse-proxy listener on that port, and route traffic (HTTP, SSE, WebSockets) to the service's running container.
- Protect published ports with Nori's existing admin login session by default, with a per-service opt-out for apps that manage their own auth or receive unauthenticated webhooks.
- Ensure Nori's credentials (`nori_session`, `nori_csrf`) are never forwarded to upstream containers.
- Expose full read/write support and clear schema guidance in Nori's MCP tools so agents know how to inspect the pool, configure publishing, and wire custom deploy scripts.

### Non-Goals
- Raw non-HTTP TCP/UDP forwarding (e.g. Postgres, Redis, SSH).
- Automatic TLS certificate issuance or Tailscale API/`tsnet` integration inside Nori (operators may still place `tailscale serve --https=<port>` or another TLS terminator in front of a published port).
- Subdomain-based or path-prefix routing.
- Automatic opt-in from baked-in Docker image `LABEL`s without operator approval in Nori's service configuration.
- Publishing Nori's own `IsSelf` managed service.

- **Anti-Goals:**
  - **Credential leakage:** Upstream containers must never receive Nori's `nori_session`, `nori_csrf`, or `nori_publish_session` cookies, and plain-HTTP published ports must never mint or downgrade Nori's full-admin `nori_session` cookie.
  - **Silent port drift:** Redeploying or restarting Nori or a service must not reshuffle already-assigned ports.
  - **Unbounded port ranges:** Publishing thousands of ports creates thousands of host proxy processes under Docker; the pool size must be explicitly bounded.
  - **Breaking existing services:** Services that do not opt in (and Nori instances without a configured port pool) must behave identically to today.

---

## 3. Constraints

- **Nori runs inside its own container** (`launcher.go` manages `RunSpec.Ports` in `/config/run.json`, defaulting to `8080:8080`). A listener opened dynamically by Nori on port `P` is only reachable on the host if `P` was pre-published on the `nori` container.
- **Docker and rootless Podman support:** Nori talks to `/var/run/docker.sock` (which may be a Docker daemon or rootless Podman's Docker-compatible socket, as used by `sadoc`'s host-recipes deployment). On rootless Podman, containers on the default `pasta`/`slirp4netns` network have no shared bridge IP and cannot be hot-connected to a bridge network after creation; both **Nori itself** and **published service containers** must join a user-defined bridge network at container creation time.
- **Outbound internet access:** The shared publish network must be a normal (non-`--internal`) bridge network so containers attached solely to it retain outbound internet access (needed by services like `sadoc` to reach GitHub and registries).
- **Container bind address:** Because traffic crosses a container bridge network, the target application inside the container must bind to `0.0.0.0:<container_port>` (or `::`), not `127.0.0.1`.
- **Cross-port cookies & RFC 6265bis ("Leave Secure Cookies Alone"):** Browsers share cookies across ports on the same hostname (RFC 6265), so same-scheme access (`http://host:8080` + `http://host:18001`, or `https://host` + `https://host:18001`) reuses `nori_session` seamlessly. In mixed mode (HTTPS dashboard with `Secure` `nori_session` + plain-HTTP published port), browsers refuse to send `Secure` cookies over HTTP **and** forbid `http://` from overwriting an existing `Secure` cookie of the same name. Plain-HTTP published-port login must therefore use a separate, publish-only scoped cookie (`nori_publish_session`).
- **Existing Nori security invariants:** Preserve `docs/mcp.md` boundaries (OAuth scope checks via `addNoriTool`, secret redaction, optimistic concurrency via `expected_config_version`, no secrets in template/publish configs, `IsSelf` write guards).

---

## 4. Approaches Considered

### Approach A: Shared Nori publish network (`nori-publish`) + direct Go `httputil.ReverseProxy` *(Selected)*
- Nori ensures a dedicated non-internal bridge network (`nori-publish`) exists and attaches its own container to it on startup.
- Managed template deployments attach the app container to `nori-publish` automatically when publishing is enabled.
- Custom/manual deploy scripts receive `NORI_PUBLISH_NETWORK`, `NORI_PUBLISH_PORT`, and `NORI_PUBLISH_TARGET_PORT` in their environment; adding `--network "$NORI_PUBLISH_NETWORK"` works on both Docker and rootless Podman. On Docker, if a running container already shares any network with Nori, Nori can also route over that shared network as a fallback.
- **Tradeoffs:** Native Go `httputil.ReverseProxy` with zero helper processes, works with any container image (including Alpine/scratch/distroless), full SSE and WebSocket support. Requires the container app to listen on `0.0.0.0` (not `127.0.0.1`).

### Approach B: `docker exec` loopback tunnel (no shared network)
- Nori uses `ContainerExecAttach` to run a stdio tunnel (`socat`/`python3`/`nc`) inside the target container to `127.0.0.1:<port>` and pipes Go's HTTP transport `DialContext` over it.
- **Tradeoffs:** Lets loopback-only apps (`127.0.0.1`) work with zero network changes, but fails on minimal/distroless images without a tunneling binary, spawns a process inside the container per pooled connection, and is fragile across SSE/WebSocket reconnects and container restarts.

**Why Approach A was selected:** It works universally across container images, handles streaming protocols cleanly with Go's standard library, and fits Nori's existing Docker network management in `internal/docker/managed_real.go`.

---

## 5. Design Specification

### 5.1 Port Pool Configuration & Launcher Pre-Registration

- **Environment variables (in `internal/config/config.go`):**
  - `NORI_PUBLISH_PORT_RANGE`: optional inclusive range `<start>-<end>` (e.g. `18000-18049`) or single port `<port>`. Empty disables publishing.
    - Validation: `1024 <= start <= end <= 65535`, pool size `(end - start + 1) <= 256`, and must not contain Nori's own `NORI_LISTEN` port.
  - `NORI_PUBLISH_BIND`: optional bind IP inside Nori for the proxy listeners (default `0.0.0.0` so Docker/Podman `-p` port publishing reaches it).
  - `NORI_PUBLISH_NETWORK`: optional Docker/Podman bridge network name (default `nori-publish`).
  - `NORI_PUBLISH_SCHEME` *(designer call)*: optional `http` or `https` (default `http`, since Nori's proxy listeners serve plain HTTP natively). Operators who terminate TLS in front of published ports (e.g. `tailscale serve --https=<port>`) set `NORI_PUBLISH_SCHEME=https` so dashboard/MCP links emit `https://`.
- **Launcher support (in `internal/launcher/launcher.go` & `cmd/nori/launcher.go`):**
  - Add `--publish-ports` flag to `nori up` accepting `[host_ip:]start-end` (e.g. `18000-18049` or `127.0.0.1:18000-18049`) and optional `--publish-network` (default `nori-publish`).
  - Persists `PublishPortMapping` and `PublishNetwork` in `RunSpec` (avoiding fragile parsing of `RunSpec.Ports`), emits the matching `-p` flag alongside existing `Ports` (without clobbering `8080:8080` or `--no-port`), and writes `NORI_PUBLISH_PORT_RANGE` (and `NORI_PUBLISH_NETWORK` if customized) into `nori.env` so container restarts and Nori self-updates preserve everything.
  - **Attach Nori itself to `nori-publish` at container creation time** *(required for rootless Podman and clean for Docker)*:
    - When `PublishPortMapping` is set:
      - Reject `--network host` with `--publish-ports` (incompatible with container bridge attachment and `-p` port publishing).
      - Ensure the `PublishNetwork` bridge network exists (`docker network inspect` / `docker network create --label nori.managed=true --label nori.role=publish`).
      - If `spec.Network == ""`: create and start Nori with `--network <PublishNetwork>`.
      - If `spec.Network != ""` (e.g. an external reverse-proxy network): create Nori with `--network <spec.Network>`, run `docker network connect <PublishNetwork> <container>`, then `docker start <container>`. (Connecting a second bridge network to a container created on a user-defined bridge network works on both Docker and rootless Podman.)
  - Also supports `--clear-publish-ports` on `nori up` to remove the range and detach the publish network.
  - When Nori is run directly as a host binary (no launcher), setting `NORI_PUBLISH_PORT_RANGE` directly in the environment works against Docker bridge IPs (note: host-binary mode cannot reach rootless Podman bridge IPs without container execution; running Nori as a container is the supported Podman path).

### 5.2 Per-Service Publish Configuration & SQLite Storage

Extend `store.Service` and the `service` table (with idempotent `ALTER TABLE` migration in `internal/store/store.go`):

| Field (Go / JSON) | SQLite Column | Type / Default | Semantics |
|---|---|---|---|
| `PublishEnabled` (`publish_enabled`) | `publish_enabled` | `INTEGER NOT NULL DEFAULT 0` | Whether the service opts into Nori port publishing |
| `PublishContainerPort` (`publish_container_port`) | `publish_container_port` | `INTEGER NOT NULL DEFAULT 0` | Target HTTP port inside the container (`1..65535` when enabled, `0` when disabled) |
| `PublishPort` (`publish_port`) | `publish_port` | `INTEGER` (`NULL` when unassigned, `UNIQUE` partial index `WHERE publish_port IS NOT NULL`) | Host/pool port assigned by Nori |
| `PublishRequireAuth` (`publish_require_auth`) | `publish_require_auth` | `INTEGER NOT NULL DEFAULT 1` | Require Nori admin session on the published port (defaults to `true`) |

**Allocation & lifecycle rules (executed atomically inside the SQLite write transaction):**
- **Enable publishing:**
  - Rejected if no port pool is configured (`NORI_PUBLISH_PORT_RANGE` empty) or if `PublishContainerPort` is outside `1..65535` or if `IsSelf` is true.
  - If the service already has a `PublishPort` that falls inside the configured pool, preserve it (no port drift on unrelated edits).
  - Otherwise, allocate the lowest unused port in the configured pool. If all pool ports are assigned, fail validation with a clear `"publish port pool exhausted"` error.
- **Disable publishing:** Clears `PublishEnabled = false`, `PublishContainerPort = 0`, and `PublishPort = nil` (releasing the port back to the pool) and stops its listener.
- **Delete service:** `DELETE` frees its `PublishPort` and triggers listener reconciliation to stop the listener.
- **Pool shrunk below an existing assignment (on restart):** Do not silently reassign or drop the DB record; log a warning, do not bind a listener outside the configured pool, and surface a clear status warning on the service detail page and MCP `get_service` response so the operator can re-save or expand the pool.
- **Config revisions & optimistic concurrency:** Publish fields are part of the service configuration guarded by `expected_config_version` and ordinary service validation (`saveOrdinaryService`).

### 5.3 Container Network & Target Resolution

- **Publish network bootstrap (on Nori startup when a pool is configured):**
  - Ensure a non-internal bridge network named `cfg.PublishNetwork` (default `nori-publish`) exists with labels `nori.managed=true` and `nori.role=publish` (reusing an existing non-internal network of that name if already present; logging a warning if it lacks Nori labels).
  - For containers not created via `launcher` (e.g. manual `docker run`), perform a best-effort self-connect of Nori's container (identified by `os.Hostname()` / `nori.service=nori`) to `cfg.PublishNetwork` if not already attached, logging a clear error if the engine rejects hot-connect (as on rootless Podman default network, guiding the operator to use `launcher up --publish-ports`).
- **Template deployments (`single_container`, `postgres`):**
  - `deploytemplate.Config` has no separate host-port field — it only stores `InternalPort` (`internal/deploytemplate/plan.go`), and `internal/executor/executor.go` currently binds host port `InternalPort:InternalPort` only when `plan.Proxy == nil && plan.ExternalNetwork == ""`.
  - When `svc.PublishEnabled` is true:
    - **Backend & MCP normalization:** If `PublishContainerPort == 0` on save, automatically default it to the template's `InternalPort` (both dashboard and MCP writes).
    - **Network & host port behavior:** `executor` automatically adds `cfg.PublishNetwork` to the **app container's** `Networks` list (never the Postgres container) and **skips** direct host port binding (`spec.PublishedPort = 0`), just like `plan.ExternalNetwork != ""`. This also eliminates the stop-before-swap downtime window because candidate and current containers no longer contend for a host port.
    - `deploytemplate.Config` stays untouched so disabling Nori publishing later restores the prior template behavior cleanly.
- **Custom & Manual script deployments (`custom`, `manual_script`):**
  - In `executor.buildEnv`, when `svc.PublishEnabled` is true, inject:
    - `NORI_PUBLISH_NETWORK=<network>`
    - `NORI_PUBLISH_PORT=<assigned pool port>`
    - `NORI_PUBLISH_TARGET_PORT=<container port>`
  - Custom deploy scripts pass `--network "$NORI_PUBLISH_NETWORK"` (or connect the container to it before start). This works identically on Docker and rootless Podman.
- **Container target lookup (at request time, with short-TTL cache invalidated on dial error or deploy):**
  - List running containers for `nori.service=<service_name>`.
  - Filter out candidate/rollback/database helper containers (`nori.role=candidate`, `nori.role=rollback`, `nori.role=postgres`); if a container carries `nori.role=app`, prefer it.
  - Pick the container's IP on `cfg.PublishNetwork`. If the container is not on `cfg.PublishNetwork`, fall back to any bridge network shared between Nori's container and the target container (covers standard Docker setups where both sit on `bridge` or a custom network).
  - Target URL: `http://<container_ip>:<publish_container_port>`.

### 5.4 HTTP Reverse Proxy & Authentication (`internal/publish`)

- **Manager (`publish.Manager`):**
  - Owns the pool definition (`start..end`, `bind`, `network`, `scheme`) and a map of active `port -> listener`.
  - `Reconcile(ctx)` reads all services from SQLite, starts listeners for newly assigned in-pool ports, updates handlers in place if target container port or auth requirement changed (without dropping the listening socket), and gracefully shuts down listeners for removed/disabled services.
  - Called at startup (in `cmd/nori/main.go`), after every service create/update/delete, and cleanly shut down on SIGINT/SIGTERM.
- **Reverse proxy behavior:**
  - Standard Go `httputil.ReverseProxy` with `FlushInterval: -1` (ensures Server-Sent Events like Sadoc's `/api/stream` flush immediately with zero buffering).
  - Supports WebSocket upgrades natively (Go's `httputil.ReverseProxy` handles `101 Switching Protocols` when `Upgrade` / `Connection` headers pass through).
  - Sets `X-Forwarded-For`, `X-Forwarded-Proto`, and `X-Forwarded-Host` cleanly; preserves client `Host` header so upstream redirects use the right host:port.
  - **Cookie scrubbing (always active, whether auth is required or not):** Strip `nori_session`, `nori_csrf`, and `nori_publish_session` cookies from the inbound `Cookie` header before forwarding to the upstream container while leaving all other cookies (such as the upstream app's own session cookies) intact.
  - **Error handling:** When no running container is found or the upstream is unreachable/refusing connections, return a clean `503 Service Unavailable` / `502 Bad Gateway` page explaining why (e.g., container not running, container not attached to `nori-publish`, or container port not listening).
- **Authentication when `PublishRequireAuth == true` *(designer call for mixed HTTPS/HTTP safety)*:**
  - Accept **either** a valid full-admin `nori_session` cookie (giving seamless single sign-on when dashboard and published port use the same scheme, e.g. both HTTP or both HTTPS) **or** a valid publish-only `nori_publish_session` cookie (signed with a distinct HMAC domain separator in `internal/auth` so it can **never** authenticate Nori's admin dashboard, API, or MCP).
  - If authenticated: forward directly to upstream (with all Nori cookies stripped).
  - If **not** authenticated:
    - Do **not** hijack `/login` on authenticated requests.
    - Intercept unauthenticated `POST /__nori/auth/login` (with Origin/SameSite validation) to verify the Nori admin password:
      - Mint the **publish-only** `nori_publish_session` cookie (`Path=/`, `HttpOnly`, `SameSite=Lax`, `Secure: requestSecure(r)`). Because it has a distinct cookie name, it never collides with a `Secure` `nori_session` cookie under RFC 6265bis and never exposes Nori's full-admin session over plain HTTP.
      - Redirect back to the originally requested path (`next`, validated as a relative path starting with `/` and not `//`).
    - On Nori dashboard logout (`POST /logout`), also clear `nori_publish_session` so logging out of Nori signs out published ports on the same host.
    - For any other unauthenticated request: if `Accept` includes `text/html`, render a minimal Nori login page posting to `/__nori/auth/login`; for non-HTML/API requests (`fetch`, `EventSource`), return `401 Unauthorized`.

### 5.5 Dashboard UI

- **Service form (`service_form.templ` + handlers):**
  - Add a **Published HTTP port** panel (for non-self services):
    - Checkbox: *Publish HTTP port through Nori* (disabled with an explanation when `NORI_PUBLISH_PORT_RANGE` is not configured).
    - Input: *Container port* (`1–65535`; auto-suggested from template `InternalPort` in template modes).
    - Checkbox: *Require Nori login* (checked by default).
    - Shows the currently assigned port (or `"Assigned automatically from pool 18000–18049 on save"`) and, for Custom/Manual script modes, notes the injected `$NORI_PUBLISH_NETWORK`, `$NORI_PUBLISH_PORT`, and `$NORI_PUBLISH_TARGET_PORT` env vars.
- **Service detail page (`service_detail.templ`):**
  - When publishing is enabled, show the assigned port and an **Open (`:<port>`)** link built from `cfg.PublishScheme` (`http` by default, or `https` if `NORI_PUBLISH_SCHEME=https`) + current browser hostname + assigned port, with a status indicator showing active vs out-of-range/stopped.
- **Dashboard (`dashboard.templ`):**
  - Show a compact `:18001` badge/link on cards for published services.
- **Settings (`settings.templ`):**
  - Show a read-only **Published port pool** summary (configured range, scheme, publish network, assigned count / capacity, and how to change it via launcher/env).

### 5.6 MCP Tools & Agent Guidance

Agents using Nori's MCP interface must be able to discover the pool state and configure publishing reliably without guessing:
- **New read-only tool `get_publish_pool` (`nori:read`):**
  - Returns `{ enabled, range_start, range_end, bind, scheme, network, total_ports, available_ports, assignments: [{ service_id, service_name, port, container_port, require_auth, active }] }`.
  - Description explicitly explains that publishing assigns a persistent HTTP reverse-proxy port from the pre-registered pool, routes over `network`, and injects `NORI_PUBLISH_NETWORK`, `NORI_PUBLISH_PORT`, and `NORI_PUBLISH_TARGET_PORT` into custom deploy scripts.
- **Updated existing tools (`internal/web/mcp.go` + `docs/mcp.md`):**
  - `list_services` and `get_service`: include `publish_enabled`, `publish_container_port`, `publish_port`, `publish_require_auth` on the returned service object, plus live listener status (`publish_status`: `"active"`, `"out_of_range"`, `"pool_disabled"`, `"disabled"`) in `get_service`.
  - `create_service` (`mcpCreate`) and `update_service` (`mcpUpdate`): add optional fields with explicit `jsonschema` descriptions:
    - `publish_enabled` (`*bool`): `"Opt into exposing an HTTP port through Nori's reverse proxy from the configured publish port pool. Custom/manual scripts must attach the container to $NORI_PUBLISH_NETWORK and listen on 0.0.0.0:$NORI_PUBLISH_TARGET_PORT; managed templates attach automatically."`
    - `publish_container_port` (`*int`): `"Container HTTP port (1..65535) to proxy to when publish_enabled is true."`
    - `publish_require_auth` (`*bool`): `"Require Nori admin login on the published port (defaults to true). Set false only if the service handles its own authentication or requires unauthenticated access."`
  - Update `docs/mcp.md` code map and security notes to document the publish fields, cookie scrubbing, and `get_publish_pool`.

### 5.7 Companion Follow-Up in `sadoc` (Separate PR)

Once Nori supports `NORI_PUBLISH_NETWORK`, a small companion PR in `tomusdrw/sadoc`:
- Update `deploy/nori-deploy` to pass `--network "$NORI_PUBLISH_NETWORK"` when `NORI_PUBLISH_NETWORK` is set (keeping `--add-host host.docker.internal:host-gateway` so the model endpoint remains reachable).
- Add an explicit opt-in in `sadoc/ui.py` (e.g. `SADOC_UI_TRUST_PROXY_AUTH=1`, documented and tested in `tests/test_ui.py`) that permits binding `0.0.0.0` without `SADOC_UI_TOKEN` when fronted by an authenticated reverse proxy on a private container network like `nori-publish` — keeping the default strict (`refusing to bind UI to non-loopback address ... without SADOC_UI_TOKEN`) whenever the opt-in is not set, and still enforcing `SADOC_UI_TOKEN` if a token is configured.
- Update `docs/nori.md` with the simplified Nori-published UI setup (`ui_host = "0.0.0.0"`, `SADOC_UI_TRUST_PROXY_AUTH=1`, and enabling Publish HTTP port `8765` in Nori).

---

## 6. What's Left to the Builder

- Exact HTML/CSS styling of the Nori publish panels, badges, and 502/503/login pages (following Nori's existing Templ templates and `app.css` design system).
- Internal Go package layout inside `internal/publish` (e.g. target cache TTL, transport timeouts, graceful shutdown timeout, test fakes for `docker.Client`).
- Exact SQLite migration and transaction structure matching `internal/store/service_config.go`.
- Whether to also expose `publish` config in `convert-to-custom` script generation (recommended: preserve publish settings unchanged and include `--network "$NORI_PUBLISH_NETWORK"` if set).
