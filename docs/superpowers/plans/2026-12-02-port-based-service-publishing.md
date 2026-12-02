# Port-Based Service Publishing Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Enable Nori to pre-register a configurable pool of host ports, assign a persistent HTTP reverse-proxy port to opted-in services (via UI and MCP), route HTTP/SSE/WebSocket traffic over a shared container bridge network, and wire `sadoc` as a companion integration.

**Architecture:** Nori's launcher pre-publishes a bounded host port range (`NORI_PUBLISH_PORT_RANGE`, max 256 ports) and attaches Nori itself to a non-internal bridge network (`nori-publish`) at container creation time (working on both Docker and rootless Podman). SQLite atomically allocates and persists a unique pool port per opted-in service, `internal/publish` reconciles one Go `httputil.ReverseProxy` listener per assigned port (with optional Nori login using a publish-only fallback cookie `nori_publish_session` and unconditional Nori cookie scrubbing), and `executor`/`web`/`mcp` expose full UI, template, custom-script, and MCP agent support.

**Tech Stack:** Go 1.25+, SQLite (`modernc.org/sqlite`), `templ`, `chi`, Docker Engine Go SDK (`github.com/docker/docker/client`), official Go MCP SDK (`github.com/modelcontextprotocol/go-sdk/mcp`); Python 3.11+ stdlib & Bash for the companion `sadoc` PR.

**Spec:** `docs/superpowers/specs/2026-12-02-port-based-service-publishing-design.md`

## Global Constraints

- Pool range bounds: `1024 <= start <= end <= 65535`, pool size `(end - start + 1) <= 256`, must not overlap Nori's `NORI_LISTEN` port.
- Defaults: `NORI_PUBLISH_BIND=0.0.0.0`, `NORI_PUBLISH_NETWORK=nori-publish`, `NORI_PUBLISH_SCHEME=http` (allowed: `http`, `https`).
- Publish network must be a non-internal bridge network (`Internal: false`) so containers retain outbound internet access.
- Rootless Podman compatibility: both Nori (via `launcher`) and published containers join `nori-publish` at container creation time (no reliance on hot-connecting `pasta`/`slirp4netns` containers).
- Cookie security: `nori_session`, `nori_csrf`, and `nori_publish_session` are ALWAYS scrubbed from upstream `Cookie` headers; `nori_publish_session` can NEVER authenticate Nori's admin dashboard/API/MCP.
- Existing Nori MCP security boundaries (`docs/mcp.md`): all MCP tools register via `addNoriTool` with explicit scopes, secret redaction, optimistic concurrency (`expected_config_version`), and `IsSelf` write guards.
- `sadoc` companion repo (`/home/tomusdrw/.t3/worktrees/sadoc/t3-98220826-661ba9e0ecdc269f`): Python standard library only, `pytest` + `ruff check .` clean, `shellcheck` clean.

## Review Focus

1. **Mixed HTTPS dashboard + plain-HTTP published port cookie collision & privilege isolation:** Logging in on a plain-HTTP published port must mint `nori_publish_session` (never overwrite `nori_session`), and presenting `nori_publish_session` to Nori's admin `Middleware` must be rejected (pinned in Task 4 & Task 6).
2. **Upstream cookie scrubbing preserves app cookies:** Inbound `Cookie: nori_session=a; app_sid=keep; nori_csrf=b; nori_publish_session=c; prefs=1` must reach upstream as `Cookie: app_sid=keep; prefs=1` regardless of `PublishRequireAuth` (pinned in Task 6).
3. **Open-redirect & authenticated `/login` non-interference:** Unauthenticated `POST /__nori/auth/login` with `next=//evil.example` or `next=https://evil.example` must redirect to `/`; authenticated requests to `/login` or `/__nori/auth/login` must be forwarded straight to upstream (pinned in Task 6).
4. **Shrunk port pool with existing DB assignment:** Restarting Nori with a narrower `NORI_PUBLISH_PORT_RANGE` that excludes a service's stored `PublishPort` must not fail startup, must not bind the out-of-range port, must keep the DB row intact, and must report `publish_status = "out_of_range"` in UI and MCP (pinned in Task 3, Task 6 & Task 8).
5. **Multi-container service targeting (`postgres` mode):** In `postgres` mode, only the app container (`nori.role=app`) joins `nori-publish` (never `nori.role=postgres`), and the reverse proxy must select `nori.role=app` and ignore `postgres`, `candidate`, and `rollback` containers (pinned in Task 6 & Task 7).

---

### Task 1: Publish Pool Configuration (`internal/config`)

**Files:**
- Modify: `internal/config/config.go:11-125`
- Test: `internal/config/config_test.go`

**Interfaces:**
- Produces:
  - `type PublishConfig struct { RangeStart int; RangeEnd int; Bind string; Network string; Scheme string }`
  - `(p PublishConfig) Enabled() bool`
  - `(p PublishConfig) Contains(port int) bool`
  - `(p PublishConfig) Size() int`
  - `func ParsePublishPortRange(raw string) (start, end int, err error)`
  - `Config.Publish PublishConfig`

- [ ] **Step 1: Write the failing tests in `internal/config/config_test.go`**

```go
func TestLoadPublishConfig(t *testing.T) {
    // 1. Unset NORI_PUBLISH_PORT_RANGE -> Publish.Enabled() == false, defaults populated (Bind "0.0.0.0", Network "nori-publish", Scheme "http").
    // 2. Single port "18000" -> RangeStart=18000, RangeEnd=18000, Size()=1, Contains(18000)==true, Contains(18001)==false.
    // 3. Valid range "18000-18049" + NORI_PUBLISH_BIND=127.0.0.1 + NORI_PUBLISH_NETWORK=custom-net + NORI_PUBLISH_SCHEME=https -> parsed cleanly.
    // 4. Rejects start < 1024 ("80-90"), start > end ("18010-18000"), end > 65535 ("65530-65540"), size > 256 ("18000-18256").
    // 5. Rejects overlap with NORI_LISTEN port (NORI_LISTEN=":8080", NORI_PUBLISH_PORT_RANGE="8070-8090").
    // 6. Rejects invalid NORI_PUBLISH_SCHEME ("ftp"), invalid NORI_PUBLISH_BIND ("not-an-ip"), invalid NORI_PUBLISH_NETWORK ("bad/name").
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/config -run TestLoadPublishConfig -v`
Expected: FAIL with undefined `PublishConfig` / `Publish` field.

- [ ] **Step 3: Implement `PublishConfig` and `loadPublish` in `internal/config/config.go`**

Add `Publish PublishConfig` to `Config`, export `ParsePublishPortRange(raw string) (int, int, error)` (reused by `internal/launcher`), validate bounds (`1024 <= start <= end <= 65535`, `end-start+1 <= 256`), parse `NORI_LISTEN` port via `net.SplitHostPort` and reject overlap when enabled, validate `NORI_PUBLISH_BIND` via `net.ParseIP` (default `"0.0.0.0"`), validate `NORI_PUBLISH_NETWORK` against `^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$` (default `"nori-publish"`), and validate `NORI_PUBLISH_SCHEME` in `{"http", "https"}` (default `"http"`).

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/config -v`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/config/config.go internal/config/config_test.go
git commit -m "feat(config): parse and validate publish port pool settings"
```

---

### Task 2: Launcher Pre-Registration & Publish Network Attachment (`internal/launcher`, `cmd/nori`)

**Files:**
- Modify: `internal/launcher/launcher.go:40-560`
- Modify: `cmd/nori/launcher.go:40-90`
- Test: `internal/launcher/launcher_test.go`, `cmd/nori/launcher_test.go`

**Interfaces:**
- Consumes: `config.ParsePublishPortRange` from Task 1
- Produces:
  - `RunSpec.PublishPortMapping string` (`json:"publish_port_mapping,omitempty"`)
  - `RunSpec.PublishNetwork string` (`json:"publish_network,omitempty"`)
  - `UpOptions.PublishPorts string`, `UpOptions.ClearPublishPorts bool`, `UpOptions.PublishNetwork string`
  - CLI flags on `nori up`: `--publish-ports`, `--clear-publish-ports`, `--publish-network`

- [ ] **Step 1: Write the failing tests in `internal/launcher/launcher_test.go` and `cmd/nori/launcher_test.go`**

```go
func TestLauncherUpPublishPortsBootstrapAndUpdate(t *testing.T) {
    // 1. Bootstrap with PublishPorts="18000-18049":
    //    - Writes PublishPortMapping="18000-18049:18000-18049" and PublishNetwork="nori-publish" to run.json
    //    - Writes NORI_PUBLISH_PORT_RANGE=18000-18049 to nori.env
    //    - Ensures network via `docker network inspect nori-publish` / `docker network create --label nori.managed=true --label nori.role=publish nori-publish`
    //    - Runs `docker run ... -p 8080:8080 -p 18000-18049:18000-18049 --network nori-publish ...`
    // 2. Bootstrap with host IP prefix PublishPorts="127.0.0.1:18000-18009" and existing Network="proxy-net":
    //    - Writes PublishPortMapping="127.0.0.1:18000-18009:18000-18009" and NORI_PUBLISH_PORT_RANGE=18000-18009
    //    - Uses `docker create --network proxy-net ... -p 127.0.0.1:18000-18009:18000-18009 ...`, then `docker network connect nori-publish nori`, then `docker start nori`
    // 3. Rejects Network="host" combined with PublishPorts="18000-18009" (both bootstrap and override).
    // 4. Re-running Up with ClearPublishPorts=true removes PublishPortMapping, PublishNetwork, NORI_PUBLISH_PORT_RANGE, and NORI_PUBLISH_NETWORK.
    // 5. Update() preserves PublishPortMapping and PublishNetwork across self-updates.
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/launcher ./cmd/nori -run "TestLauncher.*Publish" -v`
Expected: FAIL with unknown struct fields / flags.

- [ ] **Step 3: Implement launcher & CLI support in `internal/launcher/launcher.go` and `cmd/nori/launcher.go`**

Parse `PublishPorts` accepting `[host_ip:]start-end` or `[host_ip:]port` using `config.ParsePublishPortRange`, canonicalizing to `[host_ip:]<range>:<range>`. Reject `--network host` when publish ports are active (`validateSpec`). Update `bootstrap` and `applyOverrides` to persist `PublishPortMapping`/`PublishNetwork` in `RunSpec` and sync `NORI_PUBLISH_PORT_RANGE` / `NORI_PUBLISH_NETWORK` in `nori.env` (deleting them on `ClearPublishPorts`). In `runContainer`, ensure the publish network exists before creating the container; if `spec.Network == ""`, use `docker run --network <publishNetwork>`; if `spec.Network != ""` and `spec.Network != publishNetwork`, use `docker create --network <spec.Network>`, `docker network connect <publishNetwork> <name>`, `docker start <name>` (cleaning up the created container if `connect` or `start` fails). Wire `--publish-ports`, `--clear-publish-ports`, and `--publish-network` in `cmd/nori/launcher.go`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/launcher ./cmd/nori -v`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/launcher/launcher.go internal/launcher/launcher_test.go cmd/nori/launcher.go cmd/nori/launcher_test.go
git commit -m "feat(launcher): support pre-registered publish port pool and network attachment"
```

---

### Task 3: SQLite Publish Storage & Atomic Port Allocation (`internal/store`)

**Files:**
- Modify: `internal/store/models.go:20-40`
- Modify: `internal/store/store.go:33-198`
- Modify: `internal/store/service.go:25-115,210-269`
- Modify: `internal/store/service_config.go:1-106`
- Create: `internal/store/publish_test.go`

**Interfaces:**
- Produces:
  - `Service.PublishEnabled bool` (`json:"publish_enabled"`)
  - `Service.PublishContainerPort int` (`json:"publish_container_port"`)
  - `Service.PublishPort *int` (`json:"publish_port"`)
  - `Service.PublishRequireAuth bool` (`json:"publish_require_auth"`)
  - `ErrPublishPoolDisabled`, `ErrPublishPoolExhausted`
  - `(s *Store) SetPublishPool(start, end int)`

- [ ] **Step 1: Write the failing tests in `internal/store/publish_test.go`**

```go
func TestPublishPortAllocationLifecycle(t *testing.T) {
    // 1. Enabling publish when pool is not set returns ErrPublishPoolDisabled.
    // 2. With pool 18000..18001, creating svc1 (PublishEnabled=true, PublishContainerPort=8765, PublishRequireAuth=true) allocates 18000; creating svc2 allocates 18001.
    // 3. Creating svc3 with PublishEnabled=true returns ErrPublishPoolExhausted and leaves DB unchanged.
    // 4. Updating svc1 (e.g. changing Description or PublishContainerPort=9000) preserves PublishPort=18000 (no port drift).
    // 5. Disabling publish on svc1 clears PublishContainerPort=0 and PublishPort=nil, allowing svc3 to allocate 18000.
    // 6. Deleting svc2 frees 18001 for reuse.
    // 7. Review Focus #4: If svc has stored PublishPort=18040 and Store restarts with SetPublishPool(18000, 18010), GetService still returns 18040 intact; re-saving with PublishEnabled=true reallocates lowest free in-pool port (18000).
    // 8. Migration test: opening a pre-existing DB without publish_* columns adds all 4 columns and partial unique index cleanly with publish_require_auth defaulting to 1.
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/store -run TestPublishPortAllocationLifecycle -v`
Expected: FAIL with undefined fields / methods.

- [ ] **Step 3: Implement schema migration, scanning, and transactional port allocation in `internal/store`**

Add the 4 columns to `schema` and idempotent `migrate(db)` in `internal/store/store.go`, plus `CREATE UNIQUE INDEX IF NOT EXISTS idx_service_publish_port ON service(publish_port) WHERE publish_port IS NOT NULL`. Add `publishPoolStart, publishPoolEnd int` to `Store` with `SetPublishPool(start, end int)`. Update `serviceColumns`, `scanService`, `CreateService`, `UpdateService`, and `saveServiceConfig`. Inside `saveServiceConfig` (which runs in an `IMMEDIATE` transaction):
- If `svc.PublishEnabled`: validate `!svc.IsSelf`, pool enabled, `1 <= svc.PublishContainerPort <= 65535`. If `previous != nil && previous.PublishPort != nil && *previous.PublishPort >= s.publishPoolStart && *previous.PublishPort <= s.publishPoolEnd`, keep `*previous.PublishPort`; else query `SELECT publish_port FROM service WHERE publish_port IS NOT NULL` inside `tx` and pick the lowest free port in `s.publishPoolStart..s.publishPoolEnd`, returning `ErrPublishPoolExhausted` if full.
- If `!svc.PublishEnabled`: set `svc.PublishContainerPort = 0`, `svc.PublishPort = nil`.
Persist all four columns on `INSERT` and `UPDATE`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/store -v`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/store/models.go internal/store/store.go internal/store/service.go internal/store/service_config.go internal/store/publish_test.go
git commit -m "feat(store): persist service publish settings and allocate pool ports atomically"
```

---

### Task 4: Publish-Only Scoped Session Cookie (`internal/auth`)

**Files:**
- Modify: `internal/auth/auth.go:20-256`
- Test: `internal/auth/auth_test.go`

**Interfaces:**
- Produces:
  - `const SessionCookie = "nori_session"`, `const CSRFCookie = "nori_csrf"`, `const PublishSessionCookie = "nori_publish_session"`
  - `(a *Auth) AuthenticatePublish(r *http.Request) bool`
  - `(a *Auth) LoginPublish(w http.ResponseWriter, r *http.Request, password string, remember bool) error`

- [ ] **Step 1: Write the failing tests in `internal/auth/auth_test.go`**

```go
func TestPublishAuthIsolationAndSSO(t *testing.T) {
    // 1. Valid nori_session cookie -> AuthenticatePublish(r) == true (same-scheme SSO).
    // 2. LoginPublish with wrong password returns error and sets no cookie.
    // 3. LoginPublish with valid password on plain HTTP sets nori_publish_session (HttpOnly, SameSite=Lax, Secure=false) and does NOT set nori_session or nori_csrf.
    // 4. Request with ONLY nori_publish_session -> AuthenticatePublish(r) == true.
    // 5. Review Focus #1: Request with ONLY nori_publish_session to admin Middleware -> redirected to /login (REJECTED, cannot escalate to admin dashboard/API).
    // 6. Logout(w) clears nori_session, nori_csrf, AND nori_publish_session.
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/auth -run TestPublishAuthIsolationAndSSO -v`
Expected: FAIL with undefined `LoginPublish` / `AuthenticatePublish`.

- [ ] **Step 3: Implement scoped publish session methods in `internal/auth/auth.go`**

Export cookie name constants (`SessionCookie`, `CSRFCookie`, `PublishSessionCookie`). Sign publish-only sessions with a distinct HMAC payload prefix (`"publish|" + user + "|" + ttl + "|" + exp`) and verify them only in `verifyPublishSession` (never accepted by `verifySession` / `userFromRequest`). `AuthenticatePublish(r)` returns `true` if `userFromRequest(r)` succeeds OR if `r.Cookie(PublishSessionCookie)` verifies with `verifyPublishSession`. `LoginPublish` checks bcrypt password and writes `PublishSessionCookie` with `Path: "/"`, `HttpOnly: true`, `SameSite: http.SameSiteLaxMode`, `Secure: requestSecure(r)`. Update `Logout(w)` to also call `clearCookie(w, PublishSessionCookie)`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/auth -v`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/auth/auth.go internal/auth/auth_test.go
git commit -m "feat(auth): add publish-only session cookie with admin isolation"
```

---

### Task 5: Docker Network Discovery & Container IP Inspection (`internal/docker`)

**Files:**
- Modify: `internal/docker/docker.go:16-155`
- Modify: `internal/docker/managed.go:50-90`
- Modify: `internal/docker/managed_real.go:100-225`
- Modify: `internal/docker/fake.go`
- Test: `internal/docker/fake_test.go`

**Interfaces:**
- Produces:
  - `Container.Labels map[string]string`
  - `Container.NetworkIPs map[string]string` (network name -> IPv4/IPv6 address)
  - On `docker.Client`:
    - `EnsurePublishNetwork(ctx context.Context, name string) error`
    - `ConnectSelfToNetwork(ctx context.Context, selfContainer, networkName string) error`
    - `SelfNetworks(ctx context.Context, selfContainer string) ([]string, error)`

- [ ] **Step 1: Write the failing tests in `internal/docker/fake_test.go`**

```go
func TestFakePublishNetworkOperations(t *testing.T) {
    // 1. EnsurePublishNetwork creates a non-internal bridge network labeled nori.managed=true, nori.role=publish; idempotent on second call.
    // 2. EnsurePublishNetwork rejects an existing network marked Internal=true.
    // 3. ConnectSelfToNetwork attaches selfContainer to networkName and SelfNetworks returns it.
    // 4. ListByService preserves Labels and NetworkIPs on returned Container structs.
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/docker -run TestFakePublishNetworkOperations -v`
Expected: FAIL with undefined methods/fields.

- [ ] **Step 3: Implement network methods on `realClient` and `Fake`**

In `internal/docker/docker.go`, populate `Labels` (`maps.Clone(inspect.Config.Labels)`) and `NetworkIPs` (iterating `inspect.NetworkSettings.Networks`, recording non-empty `ep.IPAddress`) inside `ListByService`.
In `internal/docker/managed_real.go`:
- `EnsurePublishNetwork`: `NetworkInspect`; if found, error if `inspect.Internal` is true, log a warning if `nori.role != "publish"`, else return `nil`; if not found, `NetworkCreate` with `Driver: "bridge"`, `Internal: false`, `Labels: {"nori.managed": "true", "nori.role": "publish"}`.
- `ConnectSelfToNetwork`: `ContainerInspect(selfContainer)`; if already attached to `networkName`, return `nil`; otherwise call `NetworkConnect(ctx, networkName, selfContainer, nil)` and wrap any error with a clear hint about `launcher up --publish-ports` on rootless Podman.
- `SelfNetworks`: `ContainerInspect(selfContainer)` and return sorted network names from `NetworkSettings.Networks`.
Mirror all three cleanly on `docker.Fake`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/docker -v`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/docker/docker.go internal/docker/managed.go internal/docker/managed_real.go internal/docker/fake.go internal/docker/fake_test.go
git commit -m "feat(docker): inspect container network IPs and manage publish network"
```

---

### Task 6: HTTP Reverse Proxy Manager & Listeners (`internal/publish`, `cmd/nori/main.go`)

**Files:**
- Create: `internal/publish/manager.go`
- Create: `internal/publish/proxy.go`
- Create: `internal/publish/manager_test.go`
- Modify: `cmd/nori/main.go:65-125`

**Interfaces:**
- Consumes: `config.PublishConfig` (Task 1), `store.Store` (Task 3), `auth.Auth` + cookie constants (Task 4), `docker.Client` (Task 5)
- Produces:
  - `type Manager struct { ... }`
  - `func NewManager(cfg config.PublishConfig, st *store.Store, dk docker.Client, a *auth.Auth, selfContainer string) *Manager`
  - `(m *Manager) Bootstrap(ctx context.Context) error`
  - `(m *Manager) Reconcile(ctx context.Context) error`
  - `(m *Manager) InvalidateTarget(serviceName string)`
  - `(m *Manager) Shutdown(ctx context.Context) error`
  - `(m *Manager) ServiceStatus(svc *store.Service) string` (`"active"`, `"out_of_range"`, `"pool_disabled"`, `"disabled"`, `"error"`)
  - `(m *Manager) PoolSnapshot(ctx context.Context) (PoolSnapshot, error)`

- [ ] **Step 1: Write the failing tests in `internal/publish/manager_test.go`**

```go
func TestPublishManagerProxyAuthAndLifecycle(t *testing.T) {
    // 1. Basic HTTP proxying: starts listener on assigned port (using ephemeral/test port range), forwards GET/POST to httptest upstream, preserves client Host, sets X-Forwarded-For/Proto/Host.
    // 2. SSE streaming: upstream flushes chunks incrementally; client reads first chunk before upstream closes (proves FlushInterval: -1).
    // 3. WebSocket upgrade: gorilla/websocket client upgrades through published port to httptest WebSocket upstream and echoes a frame.
    // 4. Review Focus #2 (Cookie scrubbing): request with `Cookie: nori_session=a; app_sid=keep; nori_csrf=b; nori_publish_session=c; theme=dark` arrives upstream as `Cookie: app_sid=keep; theme=dark` (both with RequireAuth=true and RequireAuth=false).
    // 5. Review Focus #1 & #3 (Auth gate):
    //    - Unauthenticated browser GET (`Accept: text/html`) -> 200 login HTML form posting to /__nori/auth/login.
    //    - Unauthenticated API GET (`Accept: application/json`) -> 401 Unauthorized.
    //    - Unauthenticated POST /__nori/auth/login with valid password and `next=//evil.example` -> sets nori_publish_session (not nori_session) and redirects to `/`.
    //    - Subsequent GET with nori_publish_session -> proxied 200 to upstream; authenticated GET /login and POST /__nori/auth/login -> proxied straight to upstream (no hijack).
    //    - Valid nori_session cookie -> proxied 200 without re-login.
    // 6. Review Focus #5 (Role selection): when service has containers labeled nori.role=postgres (10.0.0.2), nori.role=candidate (10.0.0.3), and nori.role=app (10.0.0.4), proxy targets 10.0.0.4.
    // 7. Review Focus #4 (Out-of-range assignment): service with PublishPort outside cfg range -> Reconcile succeeds without binding that port, ServiceStatus returns "out_of_range", PoolSnapshot marks active=false.
    // 8. Live update & removal: updating PublishRequireAuth or PublishContainerPort updates handler in-place without dropping the listener; disabling publish stops the listener cleanly.
    // 9. Container stopped / unreachable -> clean 503/502 error page mentioning service name.
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/publish -v`
Expected: FAIL (package does not exist).

- [ ] **Step 3: Implement `internal/publish/manager.go`, `internal/publish/proxy.go`, and wire into `cmd/nori/main.go`**

- `manager.go`: `Manager` tracks `listeners map[int]*portListener` (each holds `*http.Server`, `net.Listener`, and `atomic.Pointer[routeConfig]`) and a mutex-guarded target IP cache (5s TTL, invalidated by `InvalidateTarget` or on proxy dial error with single retry). `Bootstrap` calls `EnsurePublishNetwork` and best-effort `ConnectSelfToNetwork` (logging a clear hint on failure). `Reconcile` reads `ListServices`, starts listeners for active in-pool ports, swaps `routeConfig` in-place when port is unchanged, shuts down removed listeners, and records bind errors in `bindErrors[port]`. `PoolSnapshot` returns `{Enabled, RangeStart, RangeEnd, Bind, Scheme, Network, TotalPorts, AvailablePorts, Assignments}`.
- `proxy.go`: target selection helper (filters running containers, excludes `nori.role` in `{"candidate","rollback","postgres"}`, prefers `nori.role=="app"`, looks up IP on `cfg.Network` with fallback to any network in `SelfNetworks`). `scrubNoriCookies(header string) string` parses cookie pairs and drops `auth.SessionCookie`, `auth.CSRFCookie`, `auth.PublishSessionCookie`. `httputil.ReverseProxy` with `FlushInterval: -1`, `Rewrite` setting `SetXForwarded()`, preserving `r.In.Host`, and scrubbing cookies; custom `ErrorHandler` invalidating cache and returning styled 502/503 HTML. Auth wrapper handling `AuthenticatePublish`, unauthenticated `POST /__nori/auth/login` with Origin check (when `Origin` header present, host must match `r.Host`) and `safePublishNext` (relative path starting with `/`, not `//`, no `\r\n` or `\`), login HTML form, and `401` for non-HTML clients.
- `cmd/nori/main.go`: call `st.SetPublishPool(cfg.Publish.RangeStart, cfg.Publish.RangeEnd)`, construct `publish.NewManager(cfg.Publish, st, dk, a, os.Getenv("NORI_SELF_CONTAINER"))`, run `Bootstrap` + `Reconcile`, shut down on signal.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/publish ./cmd/nori -v`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/publish/manager.go internal/publish/proxy.go internal/publish/manager_test.go cmd/nori/main.go
git commit -m "feat(publish): add HTTP reverse proxy manager with scoped auth and cookie scrubbing"
```

---

### Task 7: Executor & Template Network Wiring (`internal/executor`)

**Files:**
- Modify: `internal/executor/executor.go:80-135,345-415,515-540,770-810`
- Modify: `cmd/nori/main.go:75-90`
- Test: `internal/executor/executor_test.go`

**Interfaces:**
- Consumes: `store.Service` publish fields (Task 3), `docker.Client.EnsurePublishNetwork` (Task 5), `publish.Manager.InvalidateTarget` (Task 6)
- Produces:
  - `(e *Executor) SetPublishNetwork(name string)`
  - `(e *Executor) SetOnDeploySuccess(fn func(serviceName string))`
  - Custom/manual script env vars when `svc.PublishEnabled && svc.PublishPort != nil`: `NORI_PUBLISH_NETWORK`, `NORI_PUBLISH_PORT`, `NORI_PUBLISH_TARGET_PORT`

- [ ] **Step 1: Write the failing tests in `internal/executor/executor_test.go`**

```go
func TestExecutorPublishEnvAndTemplateAttachment(t *testing.T) {
    // 1. Custom script with PublishEnabled=true, PublishPort=18001, PublishContainerPort=8765 -> script receives NORI_PUBLISH_NETWORK=nori-publish, NORI_PUBLISH_PORT=18001, NORI_PUBLISH_TARGET_PORT=8765.
    // 2. Custom script with PublishEnabled=false -> none of the NORI_PUBLISH_* env vars are injected.
    // 3. Review Focus #5: Postgres template with PublishEnabled=true -> EnsurePublishNetwork called, app candidate Networks includes "nori-publish", Postgres container Networks does NOT include "nori-publish", app spec PublishedPort == 0, current app container is NOT stopped before candidate health check succeeds.
    // 4. Single-container template with PublishEnabled=false -> keeps existing direct PublishedPort behavior unchanged.
    // 5. OnDeploySuccess callback fires with svc.Name after successful deploy.
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/executor -run TestExecutorPublishEnvAndTemplateAttachment -v`
Expected: FAIL with undefined `SetPublishNetwork` / missing env vars.

- [ ] **Step 3: Implement executor publish wiring in `internal/executor/executor.go` and `cmd/nori/main.go`**

Add `publishNetwork string` and `onDeploySuccess func(string)` to `Executor`. In `buildEnv`, when `svc.PublishEnabled && svc.PublishPort != nil && e.publishNetwork != ""`, append `NORI_PUBLISH_NETWORK`, `NORI_PUBLISH_PORT`, and `NORI_PUBLISH_TARGET_PORT`. In template deploy (`deployTemplate`), when `svc.PublishEnabled && e.publishNetwork != ""`: ensure `dk.EnsurePublishNetwork(ctx, e.publishNetwork)`, append `e.publishNetwork` to `plan.AppCandidate.Networks` (deduplicated, never touching `plan.Database.Networks`), treat publishing as external-network serving so `currentStopped` is skipped and `publishPort` is `false`. Invoke `onDeploySuccess(svc.Name)` after successful custom or template deploy, wired in `cmd/nori/main.go` to `pubMgr.InvalidateTarget`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/executor -v`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/executor/executor.go internal/executor/executor_test.go cmd/nori/main.go
git commit -m "feat(executor): inject publish env vars and attach templates to publish network"
```

---

### Task 8: Dashboard UI, Settings Summary, & MCP Tools (`internal/web`, `docs/mcp.md`)

**Files:**
- Modify: `internal/web/server.go`, `internal/web/service_write.go`, `internal/web/forms.go`, `internal/web/view.go`, `internal/web/mcp.go`, `internal/web/template_config.go`
- Modify: `internal/web/service_form.templ`, `internal/web/service_detail.templ`, `internal/web/dashboard.templ`, `internal/web/settings.templ`
- Modify: `docs/mcp.md`, `cmd/nori/main.go`
- Create: `internal/web/publish_test.go`
- Modify: `internal/web/mcp_test.go`

**Interfaces:**
- Consumes: `publish.Manager` (`Reconcile`, `ServiceStatus`, `PoolSnapshot`) from Task 6
- Produces:
  - `type Publisher interface { Reconcile(context.Context) error; ServiceStatus(*store.Service) string; PoolSnapshot(context.Context) (publish.PoolSnapshot, error) }`
  - `(s *Server) SetPublisher(p Publisher)`
  - MCP tool `get_publish_pool` (`nori:read`)
  - MCP fields on `create_service` / `update_service`: `publish_enabled`, `publish_container_port`, `publish_require_auth` with explicit agent-readable `jsonschema` descriptions
  - `publish_status` in `get_service` response

- [ ] **Step 1: Write the failing tests in `internal/web/publish_test.go` and `internal/web/mcp_test.go`**

```go
func TestWebPublishFormDetailAndReconcile(t *testing.T) {
    // 1. Creating a service via dashboard POST with publish_enabled=1, publish_container_port=8765, publish_require_auth=1 persists assigned port, calls publisher.Reconcile, and renders Open link with configured scheme on service detail and :port badge on dashboard.
    // 2. Template service saved with publish_enabled=1 and empty publish_container_port auto-defaults PublishContainerPort to template InternalPort.
    // 3. Disabling publish via edit form clears PublishPort and calls publisher.Reconcile.
    // 4. Deleting a published service calls publisher.Reconcile.
    // 5. Settings page renders read-only publish pool summary (range, scheme, network, assigned/total).
    // 6. Review Focus #4: Service with out-of-range PublishPort renders out-of-range warning on service detail page.
}

func TestMCPPublishToolsAndSchema(t *testing.T) {
    // 1. tools/list advertises get_publish_pool (readOnlyHint=true) and includes publish_enabled, publish_container_port, publish_require_auth in create_service & update_service input schemas with descriptions mentioning NORI_PUBLISH_NETWORK.
    // 2. get_publish_pool returns pool config, available count, and active assignments.
    // 3. create_service with publish_enabled=true, publish_container_port=8765 assigns a port, defaults publish_require_auth=true, and triggers Reconcile; get_service includes publish_port and publish_status="active".
    // 4. update_service with publish_enabled=false releases port and triggers Reconcile.
    // 5. Template create_service with publish_enabled=true and omitted publish_container_port defaults to template internal_port.
    // 6. Review Focus #4: get_service reports publish_status="out_of_range" when assigned port is outside current pool.
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/web -run "TestWebPublish|TestMCPPublish" -v`
Expected: FAIL with undefined `SetPublisher` / missing MCP tool & fields.

- [ ] **Step 3: Implement backend write/reconcile hooks, Templ UI updates, MCP tools, and `docs/mcp.md`**

- Add `Publisher` interface and `SetPublisher` on `web.Server` (wired in `cmd/nori/main.go`).
- In `service_write.go`: normalize `PublishContainerPort` to template `InternalPort` when `PublishEnabled && PublishContainerPort == 0` in `single_container`/`postgres` modes; validate `PublishContainerPort` (`1..65535`) when enabled; map `store.ErrPublishPoolDisabled` / `store.ErrPublishPoolExhausted` cleanly to validation errors; call `s.reconcilePublish(ctx)` after successful save and delete.
- On `convert-to-custom`, preserve publish settings and add `--network "$NORI_PUBLISH_NETWORK"` when `NORI_PUBLISH_NETWORK` is set in the generated script.
- Update `service_form.templ`, `service_detail.templ`, `dashboard.templ`, `settings.templ` and run `make generate`.
- In `internal/web/mcp.go`: register `get_publish_pool` via `addNoriTool(..., mcpauth.ScopeRead, ...)`, add `PublishEnabled *bool`, `PublishContainerPort *int`, `PublishRequireAuth *bool` with rich `jsonschema` tags to `mcpCreate` and `mcpUpdate` (defaulting `PublishRequireAuth` to `true` on create when omitted), include `publish_status` in `get_service`, and update `docs/mcp.md`.

- [ ] **Step 4: Generate templates and run full Nori test suite**

Run: `make test`
Expected: PASS across all packages with 0 failures.

- [ ] **Step 5: Commit**

```bash
git add internal/web/ docs/mcp.md cmd/nori/main.go
git commit -m "feat(web,mcp): expose port-based service publishing in UI and MCP tools"
```

---

### Task 9: Companion Integration in `sadoc` (Separate Repository/PR)

**Repository:** `/home/tomusdrw/.t3/worktrees/sadoc/t3-98220826-661ba9e0ecdc269f`

**Files:**
- Modify: `sadoc/ui.py:68-76,1553-1602`
- Modify: `deploy/nori-deploy:95-105`
- Modify: `docs/nori.md:173-196`
- Modify: `tests/test_ui.py`

**Interfaces:**
- Consumes: `NORI_PUBLISH_NETWORK` injected by Nori Task 7
- Produces:
  - `UI_TRUST_PROXY_AUTH_ENV = "SADOC_UI_TRUST_PROXY_AUTH"` in `sadoc/ui.py`
  - Optional `--network "$NORI_PUBLISH_NETWORK"` in `deploy/nori-deploy`

- [ ] **Step 1: Write the failing tests in `tests/test_ui.py`**

```python
def test_ui_trust_proxy_auth_allows_non_loopback_without_token(...):
    # 1. Default (no token, no SADOC_UI_TRUST_PROXY_AUTH) on 0.0.0.0 still raises ValueError.
    # 2. SADOC_UI_TRUST_PROXY_AUTH="1" (or "true") on 0.0.0.0 with no SADOC_UI_TOKEN starts cleanly and serves /api/status without requiring SADOC_UI_TOKEN.
    # 3. SADOC_UI_TRUST_PROXY_AUTH="0" or "false" still refuses non-loopback without token.
    # 4. When BOTH SADOC_UI_TRUST_PROXY_AUTH="1" and SADOC_UI_TOKEN="secret" are set, SADOC_UI_TOKEN is still enforced.
```

- [ ] **Step 2: Run test to verify it fails**

Run: `/home/tomusdrw/Work/sadoc/.venv/bin/pytest tests/test_ui.py -k trust_proxy_auth -v`
Expected: FAIL (raises ValueError on 0.0.0.0 without token).

- [ ] **Step 3: Implement `SADOC_UI_TRUST_PROXY_AUTH`, `deploy/nori-deploy`, and `docs/nori.md`**

- In `sadoc/ui.py`: add `UI_TRUST_PROXY_AUTH_ENV = "SADOC_UI_TRUST_PROXY_AUTH"` and `trust_proxy_auth: bool | None = None` param on `UIServer.__init__` (reading env var truthiness `{"1", "true", "yes"}` case-insensitively when `None`). In `UIServer.start()`, skip the non-loopback `ValueError` only when `self.auth_token` OR `self.trust_proxy_auth` is true (preserving token enforcement whenever `self.auth_token` is non-empty).
- In `deploy/nori-deploy`: when `${NORI_PUBLISH_NETWORK:-}` is non-empty, add `--network "$NORI_PUBLISH_NETWORK"` to the candidate `create` call (keeping `--add-host host.docker.internal:host-gateway`).
- In `docs/nori.md`: document enabling Nori's published HTTP port (`8765`), setting `ui_host = "0.0.0.0"`, and `SADOC_UI_TRUST_PROXY_AUTH=1` (while keeping the `SADOC_UI_TOKEN` + TLS instructions for direct/non-Nori proxy deployments).

- [ ] **Step 4: Run `sadoc` verification suite**

Run: `/home/tomusdrw/Work/sadoc/.venv/bin/pytest && /home/tomusdrw/Work/sadoc/.venv/bin/ruff check . && bash -n deploy/nori-deploy`
Expected: All tests pass, ruff clean, bash syntax clean.

- [ ] **Step 5: Commit**

```bash
git add sadoc/ui.py deploy/nori-deploy docs/nori.md tests/test_ui.py
git commit -m "feat(nori): support Nori publish network and proxy-authenticated UI binding"
```
