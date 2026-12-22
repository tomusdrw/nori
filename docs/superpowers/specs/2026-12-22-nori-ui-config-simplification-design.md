# Nori UI Slimming & Configuration Simplification Design

## 1. Intent & Why

Nori's web interface has accumulated features across Services, Resources, Backups, Terminal, and Settings, resulting in two problems:

1. **Visual heaviness**: Deep drop shadows, multi-stop radial page gradients, diagonal panel gradients, double-nested bordered boxes (`dashboard-group` panel → `service-card` → inline `<pre>` log box), oversized headings/padding, and walls of helper prose make everyday pages feel dense and cluttered.
2. **Configuration overwhelm**: High-frequency operational views mix with rare setup forms, the service form exposes ~15 fields at equal weight (including always-visible cron and port-publishing panels and raw JSON textareas for managed templates), and disk thresholds are duplicated across both `/resources` and `/backups`.

The goal is to make Nori feel like a calm, crisp, low-friction operations console where everyday tasks are immediate and rare configuration stays out of the way until needed—without losing any functionality or breaking MCP parity.

## 2. Goals, Non-Goals & Anti-Goals

### Goals
- **Slim down the visual system** across all screens: flat dark surfaces, 1px hairline borders, tighter typography and padding (~25–30% less vertical chrome), concise copy with long explanations moved into existing `?` popovers.
- **Apply progressive disclosure by usage frequency**:
  - Daily views (`Services`, `Service Overview`) show only actionable live status.
  - Occasional views (`Service Form`, `Resources`, `Terminal`) separate primary workflow from optional/rare settings.
  - Rare setup forms (`S3 storage`, `Alert thresholds`, `Resource limits`, `Service optional metadata/networking`) collapse cleanly with live one-line status summaries.
- **Replace raw JSON editing with structured fields** for `single_container` and `postgres` deployment templates, while keeping a collapsible raw JSON view and full server-side compatibility with direct JSON submissions.
- **Eliminate duplicate configuration UI**: edit disk space thresholds in one canonical place (`/resources#alerts`) and link to it from `/backups`.
- **Keep existing URLs, top-level navigation, and backend endpoints intact**.

### Non-Goals
- Redesigning Nori's color identity into a light theme or rebranding the mascot/logo.
- Changing backend storage schemas, deployment execution semantics, or MCP tool schemas.
- Removing any existing feature or capability (including `POST /backups/disks`, raw `template_config` form/API acceptance, or OAuth grant management).
- Introducing frontend frameworks or new npm/Go dependencies.

### Anti-Goals
- **Hiding active configuration silently**: Any collapsed optional section that already holds user-configured values—or contains a validation error after submit—must either surface its summary clearly in the closed header or open automatically so nothing is "lost".
- **Breaking progressive enhancement**: All forms must still submit and validate cleanly without JavaScript where practical (especially structured template fields and `<details>` disclosures).
- **Breaking mobile layouts**: Every view must pass headless Chromium layout checks at `1280`, `960`, `390`, and `320` px with zero horizontal overflow.

## 3. Constraints

- **MCP Parity (`AGENTS.md`)**: No dashboard-only operations are added and no existing MCP-backed operations are removed. Existing endpoints (`POST /services`, `POST /services/{name}`, `POST /settings`, `POST /backups/s3`, `POST /backups/disks`, `POST /resources/alerts`, etc.) stay compatible.
- **Security middleware**: `/settings` keeps its single form and `POST /settings` route under `mcpSettingsBodyLimit`, `mcpSettingsOrigin`, and `CSRFMiddleware`. `/backups/import` preserves the exact `csrf_token`, `identity`, `archive` multipart field order required for streaming uploads.
- **Stack**: Go `templ` templates (`make generate` / `make test`), vanilla ES modules in `internal/web/static/`, single `internal/web/static/app.css`.
- **Tests**: Update and extend unit tests (`dashboard_test.go`, `forms_test.go`, `settings_test.go`, `backup_test.go`, `resources_test.go`, `logs_test.go`) and headless Chromium probes (`feature_layout_test.go`) to match the redesigned markup and verify new structured template fields and disclosure behaviors.

## 4. Approaches Considered

| Approach | Summary | Trade-offs |
|---|---|---|
| **A. Slimming + Progressive Disclosure (Selected)** | Keep all 5 top-level tabs and routes. Flatten CSS, slim dashboard cards, reorganize Service Form with structured template fields + collapsible optional sections, collapse rare setup forms under status headers, deduplicate disk thresholds UI to `/resources#alerts`. | Maximum reduction in visual weight and cognitive load with zero disruption to navigation habits, URLs, or backend/MCP contracts. |
| **B. Centralize All Config into Settings** | Everything in A, plus move S3, recovery key, disk thresholds, and host alert thresholds into sub-tabs inside `/settings`. | Purest ops-vs-admin split, but requires migrating routes/redirects and forces jumping to Settings when tuning backup/resource behavior. |
| **C. Visual Lifting Only (Keep JSON Templates)** | Flatten CSS, slim dashboard, hide conditional fields (`Cron`, disabled port pool), but leave `single_container`/`postgres` templates as raw JSON textareas. | Fastest to ship, but leaves the most intimidating configuration workflow untouched. |

**Decision**: User selected **Approach A**.

## 5. Detailed Design

### 5.1 Global Visual System (`internal/web/static/app.css`, `internal/web/layout.templ`)
- **Flat dark palette**:
  - Replace radial body gradients with a solid dark background (`--bg: #0b0f19`).
  - Replace diagonal panel gradients (`linear-gradient(145deg, ...)`) and heavy shadows (`0 18px 55px`) with flat solid surfaces (`--surface: #121724`, `--surface-raised: #171d2e`, `--surface-inset: #090d16`) and subtle `1px solid` borders (`rgba(148, 163, 184, 0.14)`).
  - Slightly tighter corner radii (`--radius: 12px`, `--radius-small: 8px`).
- **Tighter proportions & typography**:
  - Topbar: `min-height: 54px`, subtle solid translucent backdrop, crisp active tab underline.
  - `.page-wrap`: `padding: 24px 0 48px` (down from `56px 0 80px`).
  - Page `h1`: `clamp(1.35rem, 2.2vw, 1.75rem)`, `margin-bottom: 16px` (down from `2.75rem` / `30px`).
  - `.panel-heading`: `padding: 14px 18px` (down from `23px 24px`); `.form-grid`: `padding: 16px 18px; gap: 14px 16px`; `.panel-body`: `padding: 16px 18px; gap: 14px`.
  - Controls: inputs/selects `height: 36px`; `.button` `min-height: 34px`; `.button-small` `min-height: 28px; padding: 4px 10px`.
  - Retain Nori's signature lowercase micro-typography on nav links, buttons, and action links (builder call, consistent with existing branding & tests).
- **Reusable Disclosure Pattern (`details.disclosure-panel`)**:
  - Styled `<details>` panel used uniformly across Service Form, Resources, Backups, and Settings.
  - `<summary class="disclosure-summary">` renders as a single clean row: chevron + title + right-aligned muted/colored status summary (e.g., `Not configured`, `Port :18001 · auth`, `CPU 80%/95% · RAM 85%/95%`).
  - Optional tiny hash-open helper (inline or tiny module) so deep links like `/resources#alerts` or `/backups#s3-storage` automatically open the target `<details>` element when navigated to.
- **Concise microcopy**:
  - Trim multi-sentence `.field-help` paragraphs to short single-line hints (≤10 words) or move nuanced operational explanations into existing `sectionHelp` `?` popovers.

### 5.2 Services Dashboard (`/`) (`internal/web/dashboard.templ`)
- **Flat groups (eliminate double-boxing)**:
  - Remove `.panel` wrapper styling (border/background/shadow) from `.dashboard-group`. Render each group as a clean section with a lightweight header bar (collapse button + chevron + name + count + collapsed status dots + drag handle) and a hairline bottom divider when expanded, followed directly by the `.service-grid`.
- **Compact summary strip**:
  - Tighten `.dashboard-summary` (`dd` font-size `1.35rem`, `padding-bottom: 14px`, compact gaps).
- **Slimmed service cards**:
  - Flat `.service-card` (`background: var(--surface)`, `1px solid var(--border)`, `padding: 14px`, `gap: 10px`, subtle 2px top status accent border).
  - Header: 30px avatar, service name, single concise status line (dot + state + only relevant tags: `Managed`, `Manual`, `rollback`, `update available`, `:{port}`).
  - Digests at top-right: keep compact digest pill(s) aligned with avatar top (preserving `feature_layout_test.go` spatial clarity).
  - Single compact metadata row (`Running for` · `Last deploy`), no heavy divider overhead.
  - **Remove inline 6-line `<pre>` log preview from dashboard cards** (builder call — dramatically cuts card height and avoids N Docker log calls per 5s HTMX poll). Replace with a direct `logs` link (`/services/{name}#logs`) alongside `details` in `.service-card-actions`.
  - Keep `loadViews` from fetching `recentLogs` for `/` (improving dashboard poll latency); keep `recentLogs` helper or update unit tests accordingly so log formatting/streaming tests remain thorough.

### 5.3 Service Form (`/services/new`, `/services/{name}/edit`)
Files: `internal/web/service_form.templ`, `internal/web/forms.go`, `internal/web/server.go`, `internal/web/template_config.go`, `internal/web/static/template-form.js`.

#### Tier 1 — Primary Configuration (always visible)
1. **Core panel**:
   - `Service name` (editable on create, readonly on edit).
   - `Deployment mode` (hidden for `IsSelf`): `Custom script`, `Manual script`, `Single container`, `App + PostgreSQL`.
   - `Watched image` (hidden when `manual_script`).
   - `Deployment policy` (hidden when `manual_script`): `Manual`, `Immediate`, `Scheduled`.
   - `Cron expression`: **visible and enabled ONLY when `policy == "scheduled"` and not `manual_script`** (fixes current bug where cron shows for manual/immediate policies).
2. **Deployment & Environment editors**:
   - For `custom` / `manual_script`: CodeMirror Bash `Deployment script` + `.env` file side-by-side (`.editor-grid`), with slimmed headers and concise variable hints (detailed variable list in `?` popover).
   - **For `single_container` and `postgres` templates — Structured Template Form** (side-by-side with `.env` on wide screens, or stacked cleanly above `.env` if width < 1000px):
     - Hidden input `name="template_config_mode"` (`"structured"` by default in UI; switches to `"json"` if user edits the raw JSON textarea directly).
     - **App container fields (always visible in template mode)**:
       - `Internal port` (`tpl_internal_port`, number, placeholder `8080`).
       - `Restart policy` (`tpl_restart_policy`, select: `unless-stopped` default, `always`, `on-failure`, `no`).
       - `Health check` (`tpl_health_kind`, select: `HTTP URL` (default) or `Container command` — required by `deploytemplate.Config.Validate()`):
         - Conditionally shows `Health check URL` (`tpl_health_url`, placeholder `https://app.example/health`) or `Health check command` (`tpl_health_command`, placeholder `curl -f http://localhost:8080/health`).
         - `Timeout (s)` (`tpl_health_timeout`, always visible, range `5–300`, default `30`).
     - **PostgreSQL fields (visible only in `postgres` mode)**:
       - `Image` (`tpl_pg_image`, placeholder `postgres:16.4`).
       - `Database` (`tpl_pg_database`, placeholder `app`), `User` (`tpl_pg_user`, placeholder `app`).
       - `Password env key` (`tpl_pg_password_env`, placeholder `POSTGRES_PASSWORD`), `Connection URL env key` (`tpl_pg_connection_url_env`, placeholder `DATABASE_URL`).
       - `Ready timeout (s)` (`tpl_pg_ready_timeout`, placeholder `30`).
     - **Collapsed template sub-sections (`<details class="disclosure-sub">`)**, auto-opened when populated:
       - `Volumes & serving network` (summary shows count/network or `None`):
         - `Serving network` (`tpl_serving_network`).
         - `Named volumes` (`tpl_volumes`, textarea, one `name:/container/path` per line, placeholder `data:/var/lib/app`).
       - `Reverse proxy (nginx-proxy)` (summary shows domain or `Off`):
         - Checkbox `Enable proxy` (`tpl_proxy_enabled`) revealing: `Proxy network` (`tpl_proxy_network`), `Domain` (`tpl_proxy_domain`), `Port` (`tpl_proxy_port`), `Blue-green deploys` (`tpl_proxy_blue_green`), `ACME companion` (`tpl_proxy_acme_companion`).
         - Blue-green guidance lives in a `?` popover instead of an inline prose block.
       - `Advanced: Preview & Raw JSON` (closed by default; auto-opened if `TemplateConfig` failed JSON parsing or user switched to JSON mode):
         - Read-only deployment preview (when non-empty).
         - Raw JSON `<textarea>` (`template_config_single` / `template_config_postgres`) kept live-synced from structured inputs via `template-form.js`; editing the raw JSON switches `template_config_mode` to `"json"` and parses back into structured fields when valid.
     - **Server-side parsing contract**:
       - `ServiceFormData` gains a parsed `TemplateForm` helper struct (`internal/web/template_config.go`) populated from `TemplateConfig` on GET / re-render.
       - On POST, if `template_config_mode == "structured"`, server constructs `deploytemplate.Config` directly from `tpl_*` fields (setting `Version: 1`, omitting zero/disabled optional blocks) and serializes to canonical JSON before running existing `normalizedTemplateConfig` / `deploytemplate.ParseConfig` validation.
       - If `template_config_mode != "structured"` (including `"json"` edits, legacy forms, or direct POST tests submitting `template_config` / `template_config_single` / `template_config_postgres`), existing raw JSON parsing runs unchanged.

#### Tier 2 — Optional Service Disclosures (`<details class="disclosure-panel">`)
1. **Organization & display** (collapsed by default; open on edit only if user opens it; summary pill shows group / icon / description status, e.g., `Production` or `Ungrouped`):
   - `Dashboard group` (with existing `<datalist>`), `Icon URL`, `Description`.
2. **Networking & health** (for `IsSelf`, titled **Health probe** and containing only `Health URL` so saving the self-service never drops `HealthURL`; collapsed by default unless `PublishEnabled` or `HealthURL != ""` or pool warning; summary pill shows e.g. `Port :18001` / `Health probe` / `Not configured`):
   - `Published HTTP port` (omitted for `IsSelf`):
     - When `PublishPoolEnabled || PublishEnabled`: checkbox `Publish HTTP port through Nori`, plus `Container port` and `Require Nori login` (muted/hidden when unchecked via `template-form.js`, preserving `publish_enabled`, `publish_container_port`, `publish_require_auth` field names and values).
     - When `!PublishPoolEnabled && !PublishEnabled`: compact 1-line note explaining `--publish-ports` / `NORI_PUBLISH_PORT_RANGE` (keeps disabled checkbox cleanly without a giant panel).
   - `Health URL` (optional external HTTP probe; available for both regular services and `IsSelf`).

#### Tier 3 — Danger Zone (edit only, `!IsSelf`)
- Single compact `<details class="disclosure-panel danger-disclosure">` (or slim single-box footer) containing `Convert to Custom` (when template mode) and `Delete service` as concise inline action rows, instead of two full-height red boxes.

### 5.4 Service Overview (`/services/{name}`) & Deployment (`/deployments/{id}`) (`internal/web/service_detail.templ`)
- Retain the existing layout and controls (header + rollback/deploy actions → service nav → summary strip → 2-col logs & containers → deployment history).
- Apply global visual slimming: smaller heading, tighter summary bar, flat panels, compact container list rows and table padding.

### 5.5 Resources (`/resources` & `/services/{name}/resources`) (`internal/web/resources.templ`)
- **Global `/resources`**:
  - Keep monitoring prominent: Machine overview charts, Disk space meters, Tracked storage summary, tabbed category tables.
  - Convert `Alert thresholds` (`#alerts`) into `<details class="panel disclosure-panel" id="alerts">` (open when `data.alertsSaved` is true or URL hash is `#alerts`).
  - Summary row shows active thresholds concisely: e.g. `CPU 80%/95% · RAM 85%/95% · Disk 15% / 5 GiB`.
  - Keep all existing form field names and `POST /resources/alerts` untouched.
- **Per-service `/services/{name}/resources`**:
  - Keep storage summary, history charts, and tables prominent.
  - Convert `Resource settings` (`#thresholds`) into `<details class="panel disclosure-panel" id="thresholds">` (open when `data.saved` is true or URL hash is `#thresholds`).
  - Summary row shows active status (e.g., `Usage 10 GiB · Growth 1 GiB/d` or `No limits configured`).

### 5.6 Backups (`/backups` & `/services/{name}/backups`) (`internal/web/backup.templ`, `internal/web/backup.go`)
- **Global `/backups`**:
  1. **Top**: `Backup history` panel always first, with an inline action bar in the page heading or tools bar:
     - `Browse remote backups` link (when S3 enabled).
     - `Download recovery key` compact POST button (when `KeyAvailable`, removing the full standalone Recovery key card).
  2. **Import a backup**: Compact `<details class="panel disclosure-panel" id="import-backup">` (or compact slim card when user clicks `Import archive` — wait: keep it as a `<details>` closed by default, or open if `len(data.Jobs) == 0`, preserving exact field order `csrf_token`, `identity`, `archive` in `form[action="/backups/import"]`!).
  3. **Disk space (`#disk-space`) — deduplicated**:
     - Compact read-only panel showing monitored filesystem usage meters + current warning/critical summary + link `Edit thresholds in Resources →` (`/resources#alerts`).
     - Removes the 5 duplicate threshold inputs from `/backups` while keeping `POST /backups/disks` functional on the backend.
  4. **S3 backup storage (`#s3-storage`)**:
     - `<details class="panel disclosure-panel" id="s3-storage">`, open automatically when `saved`, `message != ""`, or hash `#s3-storage`.
     - Summary header displays status badge: `Connected · {bucket}` / `Read-only · {bucket}` / `Paused` / `Not configured`.
     - Inside: same form inputs (`s3-settings-form` + `backup-s3-settings.js`), with tightened grid and shorter help hints.
- **Per-service `/services/{name}/backups`**:
  - Header action `Create backup now` placed prominently next to the service title/section; `Backup history` shown immediately.
  - `Backup policy` rendered as a `<details class="panel disclosure-panel">` with summary showing schedule & retention (e.g. `0 3 * * * · keep 7` or `Manual · keep 7`), open by default only if the user expands it (or keep clean compact form inside).

### 5.7 Settings (`/settings`) (`internal/web/settings.templ`)
- Constrain Settings content to a calm readable width (`max-width: 860px`).
- Keep the single `<form method="post" action="/settings">` intact so all security middleware (`mcpSettingsBodyLimit`, `mcpSettingsOrigin`, CSRF) and `POST /settings` validation work unchanged.
- Organize into 3 clean, flat panels + compact runtime status:
  1. **Instance** (compact): `Bot name` input + compact read-only row for `Published port pool` (`18000–18049 · 2/50 used` or `Not configured`, with `?` popover explaining `--publish-ports` instead of a full standalone panel).
  2. **Notifications**:
     - Inline status badges for `Twilio SMS` and `Telegram`.
     - If either channel is unconfigured, tuck the env-var instructions into a compact `<details>Configure channels</details>` instead of loud bordered rows above the matrix.
     - Compact 5×2 routing matrix preserving exact `notify_<ch>_<kind>` checkbox names and disabled attributes.
  3. **Agent access (MCP)**:
     - Clean 2-column row: `MCP server` (`Disabled`/`Enabled`) + `Public instance URL`.
     - Show endpoint URL pill when enabled; condense security notes into one crisp line + `?` popover.
- When `mcpConfig.Enabled`: keep `Connected OAuth clients` inventory (slimmed table) and compact single-row `Revoke all agent access` danger bar.

### 5.8 Terminal (`/terminal`) (`internal/web/terminal.templ`)
- Merge page heading and privileged-shell warning into a single compact header bar:
  - Left: `Terminal` heading + subtle amber `privileged` badge with `?` popover explaining Docker socket access & tmux persistence.
  - Right: connection status indicator + `Reconnect` button.
- Remove the standalone `.terminal-warning` banner box so the xterm viewport gains ~160px of vertical height (`height: min(76vh, 800px)`).

## 6. Calls Made by Designer (for User Review)

1. **Dashboard card logs**: Remove the 6-line `<pre>` log preview box from service cards on `/` and replace it with a direct `logs` link (`/services/{name}#logs`), making cards ~50% shorter and eliminating per-card Docker log calls on 5s polling.
2. **Canonical disk thresholds location**: Keep editable disk thresholds in `/resources#alerts` (alongside CPU/RAM alerts) and make `/backups#disk-space` read-only with a direct link to `/resources#alerts` (while keeping `POST /backups/disks` intact on the backend).
3. **Structured template form + raw JSON toggle**: Provide native form controls for all `deploytemplate.Config` fields (with volumes as `name:/path` lines and proxy/blue-green in a collapsible subsection) plus an `Advanced: Preview & Raw JSON` disclosure that stays synced and preserves 100% compatibility with raw JSON posts.
4. **Lowercase action typography**: Preserve Nori's lowercase styling on navigation/buttons to keep its visual identity and existing layout probe expectations intact while stripping heavy gradients and shadows.

## 7. Left to the Builder

- Exact CSS color token fine-tuning (contrast ratios ≥ 4.5:1 for body text, ≥ 3:1 for muted borders/badges).
- Exact JS module organization for hash-targeted `<details>` opening and structured↔JSON syncing in `template-form.js`.
- Specific Go helper struct naming for `TemplateForm` serialization/deserialization and test case structure.
- Verification screenshots via headless Chromium before and after across desktop (1280px) and mobile (390px) viewports.
