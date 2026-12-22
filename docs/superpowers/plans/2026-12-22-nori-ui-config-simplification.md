# Nori UI Slimming & Configuration Simplification Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Slim down Nori's visual chrome across every screen and simplify configuration via progressive disclosure, structured deployment-template fields, and deduplicated disk thresholds without breaking existing routes, security middleware, or MCP parity.

**Architecture:** All changes stay within `internal/web/` (`templ` templates, Go form helpers, vanilla ES modules, and `static/app.css`). A reusable `<details class="panel disclosure-panel">` pattern hides rare configuration behind live status summaries while auto-opening on configured/saved/error/hash states; `single_container` and `postgres` templates gain native structured form inputs backed by canonical server-side JSON assembly (`template_config_mode=structured`) alongside a synced raw JSON fallback for power users and legacy POST callers.

**Tech Stack:** Go (`net/http`, `chi`), `github.com/a-h/templ` (`make generate`), vanilla ES modules, CSS (`internal/web/static/app.css`), headless Chromium layout tests (`TestFeatureLayouts`).

**Spec:** `docs/superpowers/specs/2026-12-22-nori-ui-config-simplification-design.md`

## Global Constraints

- **MCP parity (`AGENTS.md`)**: Do not add dashboard-only backend operations or remove any MCP-backed operation or endpoint (`POST /backups/disks`, `POST /services`, `POST /settings`, etc. remain functional).
- **Zero new dependencies**: No new Go modules or npm packages.
- **Security & upload invariants**: Preserve single `<form method="post" action="/settings">` under `mcpSettingsBodyLimit` + `mcpSettingsOrigin` + CSRF; preserve exact `csrf_token`, `identity`, `archive` field order in `form[action="/backups/import"]`; keep `<details class="backup-commands"><summary>Advanced backup commands</summary>` collapsed by default on service backups.
- **Typography & branding**: Keep lowercase micro-typography on nav links, buttons, and action links; keep all 5 top-level navigation tabs (`Services`, `Resources`, `Terminal`, `Backups`, `Settings`) and all existing URLs.
- **Responsive verification**: Every page must pass `TestFeatureLayouts` in headless Chromium at `1280`, `960`, `390`, and `320` px with zero horizontal overflow.

## Review Focus

1. **Invalid structured template input (e.g., malformed volume line without `:` or invalid health timeout) or invalid raw JSON**: Form re-render must preserve user inputs, display the validation error, and auto-open the affected disclosure (`Volumes & serving network`, `Reverse proxy`, or `Advanced: Preview & Raw JSON`) — pinned in Task 3 & Task 4 tests.
2. **Saving the launcher-managed self-service (`IsSelf`)**: `Health URL` must remain rendered inside a `Health probe` disclosure so submitting the edit form never silently clears `svc.HealthURL`, while `Published HTTP port`, `Deployment mode`, and `Danger zone` stay omitted — pinned in Task 4 tests.
3. **Switching `policy` (`manual` / `immediate` / `scheduled`) and `deployment_mode`**: `Cron expression` must appear and be enabled only when `policy == "scheduled"` and mode is not `manual_script`; switching away must never leave hidden required fields blocking form submission — pinned in Task 4 tests.
4. **Deep-linking and post-save redirects to collapsed disclosures (`/resources#alerts`, `/backups#s3-storage`, `/backups?s3_saved=1`, `/services/{name}/resources#thresholds`)**: Target `<details>` must open automatically (server-side on saved/error flags, client-side on matching `#hash`) — pinned in Task 1 & Task 5 tests.
5. **Direct HTTP POSTs without JS or using legacy raw JSON fields (`template_config`, `template_config_single`, `template_config_postgres`) and `POST /backups/disks`**: Must remain 100% functional without `template_config_mode=structured` — pinned in Task 3 & Task 5 tests.

---

### File Map

| File | Responsibility |
|---|---|
| `internal/web/static/app.css` | Flat dark visual tokens, tighter spacing/typography, reusable `.disclosure-panel` / `.disclosure-sub` styles, flat dashboard groups, compact terminal/settings layouts |
| `internal/web/static/disclosure.js` | Small ES module opening any `<details id="...">` matching `location.hash` on load and `hashchange` |
| `internal/web/layout.templ` | Load `/static/disclosure.js` module |
| `internal/web/dashboard.templ` | Flat group sections, slim service cards without inline `<pre>` log box, direct `Logs` link |
| `internal/web/service_detail.templ` | Apply slimmed header/panel polish (structure unchanged) |
| `internal/web/template_config.go` | `TemplateFormData` struct, `parseTemplateFormData`, `buildTemplateConfigFromForm` (`structured` → canonical JSON) |
| `internal/web/forms.go` | Add `TemplateForm`, `TemplateConfigMode`, and disclosure summary/open helper methods on `ServiceFormData` |
| `internal/web/server.go` | Populate `TemplateForm` on GET/re-render; parse structured template fields on POST; skip unused `recentLogs` fetch in `loadViews` |
| `internal/web/service_form.templ` | Tiered form (Core, Structured Template Form + Raw JSON toggle, collapsed `Organization & display` and `Networking & health` / `Health probe`, single `Danger zone`) |
| `internal/web/static/template-form.js` | Sync deployment mode, `policy === 'scheduled'` cron visibility, `tpl_health_kind`, `tpl_proxy_enabled`, `publish_enabled`, and bidirectional structured ↔ JSON sync |
| `internal/web/resources.templ` | Collapsible `#alerts` and `#thresholds` disclosures with live threshold summaries |
| `internal/web/backup.templ` | Reordered `/backups` (history + inline actions, collapsible import, read-only `#disk-space` linking to `/resources#alerts`, collapsible `#s3-storage`), slimmed service backups |
| `internal/web/settings.templ` | `max-width: 860px` slim layout, merged `Instance` panel with port-pool status badge, collapsible unconfigured channel setup, concise MCP copy |
| `internal/web/terminal.templ` | Single-line compact header with `privileged` badge + `?` popover, taller terminal viewport |

---

### Task 1: Slim Global Visual System & Hash-Aware Disclosure Component

**Files:**
- Create: `internal/web/static/disclosure.js`
- Modify: `internal/web/layout.templ:14-21`
- Modify: `internal/web/static/app.css`
- Test: `internal/web/feature_layout_test.go`

**Interfaces:**
- Produces CSS classes used by Tasks 2, 4, 5, 6:
  - `.disclosure-panel` (styled `<details class="panel disclosure-panel">`)
  - `.disclosure-summary` (`<summary class="disclosure-summary">` with `.disclosure-title` + `.disclosure-status`)
  - `.disclosure-body` (padded content inside `.disclosure-panel`)
  - `.disclosure-sub` (nested `<details class="disclosure-sub">` inside a form panel)
  - `.danger-disclosure` (subtle destructive disclosure variant)
  - `.settings-narrow` (`max-width: 860px` container for Settings)
- Produces JS behavior: `/static/disclosure.js` opens any `<details>` whose `id` matches `window.location.hash.slice(1)` (or contains that element) on `DOMContentLoaded` and `hashchange`.

- [ ] **Step 1: Write a failing layout probe test for hash-targeted `<details>` opening and flat styling**

Add a focused test `TestDisclosureHashOpensDetails` in `internal/web/feature_layout_test.go` that renders a page using `Layout(...)` containing `<details id="target-section" class="panel disclosure-panel"><summary class="disclosure-summary"><span>Section</span><span class="disclosure-status">Off</span></summary><div class="disclosure-body"><p>Body</p></div></details>`, opens `/view#target-section` in headless Chromium, and asserts `document.getElementById('target-section').open === true` and zero horizontal overflow at 1280px and 320px.

- [ ] **Step 2: Run the new test to verify it fails**

Run: `go test ./internal/web -run TestDisclosureHashOpensDetails -v`
Expected: FAIL (`target-section` is not opened because `disclosure.js` does not exist yet).

- [ ] **Step 3: Create `internal/web/static/disclosure.js` and load it in `internal/web/layout.templ`**

Implement `disclosure.js` to listen on `DOMContentLoaded` and `hashchange`: look up `document.getElementById(decodeURIComponent(location.hash.slice(1)))`; if it is a `<details>` or inside one (`el.closest('details')`), set `.open = true` on every ancestor `<details>`.
Add `<script src="/static/disclosure.js" type="module"></script>` to `Layout` in `internal/web/layout.templ`.

- [ ] **Step 4: Slim down `internal/web/static/app.css` and add disclosure styles**

Update `internal/web/static/app.css` per Spec §5.1:
- Flat dark tokens: `--bg: #0b0f19`, `--bg-soft: #0e1320`, `--surface: #121724`, `--surface-solid: #121724`, `--surface-raised: #171d2e`, `--surface-inset: #090d16`, `--border: rgba(148, 163, 184, 0.14)`, `--border-strong: rgba(148, 163, 184, 0.24)`, `--radius: 12px`, `--radius-small: 8px`, `--shadow: 0 8px 24px rgba(0, 0, 0, 0.2)`.
- Remove multi-radial atmospheric gradients from `body`; remove diagonal panel gradients and `0 18px 55px` shadow from `.panel, .stat-card` (use flat `background: var(--surface)` + `1px solid var(--border)`).
- Tighten proportions: `.topbar` `min-height: 54px`; `.page-wrap` `padding: 24px 0 48px`; `.page-heading h1, .detail-heading h1` `font-size: clamp(1.35rem, 2.2vw, 1.75rem)`; `.page-heading, .detail-heading` `margin-bottom: 16px`; `.panel-heading` `padding: 14px 18px`; `.form-grid` `padding: 16px 18px; gap: 14px 16px`; `.panel-body` `padding: 16px 18px; gap: 14px`; `input, select` `height: 36px`; `.button` `min-height: 34px; padding: 6px 13px`; `.button-small` `min-height: 28px; padding: 4px 10px`.
- Add clean styles for `.disclosure-panel`, `.disclosure-summary` (flex row with chevron indicator, title, right-aligned `.disclosure-status` pill, `list-style: none`), `.disclosure-body` (`border-top: 1px solid var(--border)`), `.disclosure-sub` (lightweight border-top nested disclosure inside form panels), `.danger-disclosure`, and `.settings-narrow`.
- In `internal/web/feature_layout_test.go`, update the help-popover filter (`tips`) to exclude triggers inside closed disclosures (`!tip.closest('details:not([open])')`) so section help placed inside `.disclosure-body` never breaks closed-state probes while still validating every visible help popover. Never place `<button class="help-trigger">` inside `<summary>` (clicking it would also toggle `<details>`).

- [ ] **Step 5: Generate templ and run layout tests**

Run: `make generate && go test ./internal/web -run "TestDisclosureHashOpensDetails|TestFeatureLayouts" -v`
Expected: PASS across all viewports (1280, 960, 390, 320).

- [ ] **Step 6: Commit**

```bash
git add internal/web/static/disclosure.js internal/web/layout.templ internal/web/layout_templ.go internal/web/static/app.css internal/web/feature_layout_test.go
git commit -m "ui: slim global visual tokens and add hash-aware disclosure component"
```

---

### Task 2: Slim Services Dashboard & Service Detail Views

**Files:**
- Modify: `internal/web/dashboard.templ`
- Modify: `internal/web/server.go:603-655` (`loadViews`)
- Modify: `internal/web/service_detail.templ`
- Modify: `internal/web/static/app.css` (dashboard group & card rules)
- Test: `internal/web/dashboard_test.go`, `internal/web/logs_test.go`, `internal/web/feature_layout_test.go`

**Interfaces:**
- Consumes: Task 1 flat CSS tokens and spacing.
- Produces: Dashboard cards without `.dashboard-log-preview` `<pre>` block; card footer has `.service-logs-link` (`href="/services/{name}#logs"`, text `Logs`) next to `.service-detail-link` (`Details`).

- [ ] **Step 1: Update tests to assert the slimmed dashboard card contract**

- In `internal/web/dashboard_test.go` (`TestDashboard_RendersServiceWithUpdate`): replace assertions for `"Recent logs"`, `"listening on :8080"`, `"Open full logs"` with assertions that the card contains `href="/services/blog#logs"`, `>Logs<`, and does **not** render `<pre>` log previews on `/`.
- In `internal/web/logs_test.go` (`TestJSONLogsInDashboardAndStream`): keep testing `srv.recentLogs(...)` formatting and `handleLogsStream` HTML escaping, and verify escaped logs render in `containerLogsFragment` rather than dashboard `Page(...)`.
- In `internal/web/feature_layout_test.go` (`services` probe): replace `.log-preview-heading a` check with `checkLayout(updateCard.querySelector('.service-logs-link').innerText === 'logs', 'lowercase logs link')` and `checkLayout(!updateCard.querySelector('.dashboard-log-preview'), 'no inline log box on dashboard')`.

- [ ] **Step 2: Run targeted tests to verify they fail**

Run: `go test ./internal/web -run "TestDashboard_RendersServiceWithUpdate|TestJSONLogsInDashboardAndStream|TestFeatureLayouts/services" -v`
Expected: FAIL (dashboard still renders inline log preview and lacks `.service-logs-link`).

- [ ] **Step 3: Slim `internal/web/dashboard.templ`, `internal/web/server.go`, `internal/web/service_detail.templ`, and dashboard CSS**

- `internal/web/dashboard.templ`:
  - Remove `panel` class from `<section class="dashboard-group">` so groups use a flat header bar with hairline bottom separator instead of nested bordered boxes.
  - Remove `.dashboard-log-preview` block from `serviceCards`.
  - In `.service-card-actions`, group `<a class="service-logs-link" href={"/services/" + v.Name + "#logs"}>Logs</a>` and `<a class="service-detail-link" href={"/services/" + v.Name}>Details</a>` in a compact `.service-card-links` wrapper.
- `internal/web/server.go` (`loadViews`): stop calling `s.recentLogs(ctx, cs, 6)` (avoids N Docker log calls per 5s poll); keep `recentLogs` helper method so `TestRecentLogsLimitsDashboardPreview` and `logs_test.go` remain valid.
- `internal/web/static/app.css`: flatten `.dashboard-group` (no outer border/gradient/shadow; subtle header bar with bottom border), tighten `.dashboard-summary` (`dd` `1.35rem`, `padding-bottom: 14px`), flatten `.service-card` (`background: var(--surface)`, `padding: 14px`, `gap: 10px`, `border-radius: var(--radius-small)`), style `.service-card-links` and `.service-logs-link`, tighten `.service-avatar` to `30px` while keeping top-right `.version-summary` aligned with `.service-avatar` top.
- `internal/web/service_detail.templ`: keep existing structure and controls intact; trim redundant verbose subtitle in `Container logs` panel heading (`Latest 100 lines`).

- [ ] **Step 4: Generate templ and run tests**

Run: `make generate && go test ./internal/web -run "TestDashboard|TestServiceDetail|TestRecentLogs|TestJSONLogs|TestFeatureLayouts" -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/web/dashboard.templ internal/web/dashboard_templ.go internal/web/service_detail.templ internal/web/service_detail_templ.go internal/web/server.go internal/web/static/app.css internal/web/dashboard_test.go internal/web/logs_test.go internal/web/feature_layout_test.go
git commit -m "ui: flatten dashboard groups and remove inline log boxes from service cards"
```

---

### Task 3: Structured Template Config Backend & Form Parsing

**Files:**
- Modify: `internal/web/template_config.go`
- Modify: `internal/web/forms.go`
- Modify: `internal/web/server.go` (`handleServiceCreate`, `handleServiceUpdate`, `serviceToEditForm`, `serviceForm`, `parseServiceForm`)
- Test: `internal/web/forms_test.go`

**Interfaces:**
- Produces in `internal/web/template_config.go`:
  - `type TemplateFormData struct` with fields:
    - `InternalPort string`, `RestartPolicy string` (default `"unless-stopped"`), `ServingNetwork string`
    - `HealthKind string` (`"url"` or `"command"`, default `"url"`), `HealthURL string`, `HealthCommand string`, `HealthTimeout string` (default `"30"`)
    - `Volumes string` (newline-separated `name:/target`)
    - `ProxyEnabled bool`, `ProxyNetwork string`, `ProxyDomain string`, `ProxyPort string`, `ProxyBlueGreen bool`, `ProxyACMECompanion bool`
    - `PostgresImage string` (default `"postgres:16.4"`), `PostgresDatabase string`, `PostgresUser string`, `PostgresPasswordEnv string` (default `"POSTGRES_PASSWORD"`), `PostgresConnectionURLEnv string` (default `"DATABASE_URL"`), `PostgresReadyTimeout string` (default `"30"`)
    - `ParseError bool` (true when existing `TemplateConfig` JSON could not be decoded into structured fields, so Task 4 auto-opens Raw JSON)
  - `func defaultTemplateFormData() TemplateFormData`
  - `func parseTemplateFormData(raw string) TemplateFormData`
  - `func (f TemplateFormData) HasNetworkOrVolumes() bool`
  - `func (f TemplateFormData) HasProxy() bool`
  - `func (f TemplateFormData) NetworkVolumesSummary() string`
  - `func (f TemplateFormData) ProxySummary() string`
  - `func buildTemplateConfigFromForm(mode string, f TemplateFormData) (string, error)`
- Produces in `internal/web/forms.go`:
  - `ServiceFormData.TemplateForm TemplateFormData`
  - `ServiceFormData.TemplateConfigMode string` (`"structured"` or `"json"`)
  - `ServiceFormData.TemplateError string` (preserved when structured field assembly fails before `normalizedTemplateConfig`, e.g., malformed volume line)
  - Helper methods on `ServiceFormData`: `HasOrganization() bool`, `OrganizationSummary() string`, `HasNetworkingOrHealth() bool`, `NetworkingSummary() string`.

- [ ] **Step 1: Write failing unit tests in `internal/web/forms_test.go`**

Add tests covering:
1. `TestParseServiceFormStructuredSingleContainer`: POST with `deployment_mode=single_container`, `template_config_mode=structured`, `tpl_internal_port=8080`, `tpl_restart_policy=unless-stopped`, `tpl_health_kind=url`, `tpl_health_url=https://app.example/health`, `tpl_health_timeout=30`, `tpl_volumes="data:/var/lib/app\ncache:/tmp/cache"`, `tpl_proxy_enabled=1`, `tpl_proxy_network=proxy`, `tpl_proxy_domain=app.example`, `tpl_proxy_port=8080`, `tpl_proxy_blue_green=1` → produces valid `deploytemplate.Config` JSON that passes `validateServiceForm` and round-trips through `parseTemplateFormData`.
2. `TestParseServiceFormStructuredPostgres`: POST with `deployment_mode=postgres`, `template_config_mode=structured`, `tpl_health_kind=command`, `tpl_health_command="curl -f http://localhost:8080/health"`, plus `tpl_pg_*` fields → produces valid postgres `deploytemplate.Config` JSON passing `validateServiceForm`.
3. `TestParseServiceFormStructuredInvalidVolumePreservesInput`: POST with `tpl_volumes="badline"` → `form.TemplateError` reports clear volume syntax error (`name:/path`), `form.TemplateForm.Volumes == "badline"`, and `handleServiceCreate` re-renders with error without losing entered structured fields.
4. `TestParseServiceFormLegacyRawJSONUnchanged`: existing tests + POST with `template_config_mode=json` still parse `template_config_single` / `template_config_postgres` / `template_config` directly.
5. `TestParseTemplateFormDataMarksInvalidJSON`: `parseTemplateFormData("{bad")` sets `ParseError: true`.

- [ ] **Step 2: Run new tests to verify they fail**

Run: `go test ./internal/web -run "TestParseServiceFormStructured|TestParseServiceFormLegacyRawJSON|TestParseTemplateFormData" -v`
Expected: FAIL (symbols undefined).

- [ ] **Step 3: Implement `TemplateFormData`, parsing, serialization, and `ServiceFormData` wiring**

- `internal/web/template_config.go`: implement `TemplateFormData`, `defaultTemplateFormData`, `parseTemplateFormData`, summary/open helpers, and `buildTemplateConfigFromForm(mode, f)`:
  - Set `Version: 1`, parse `InternalPort` (reject non-integer if non-empty), `RestartPolicy`, `ServingNetwork`.
  - Parse `Health`: when `HealthKind == "command"` set `Command` (not `URL`), otherwise set `URL` (not `Command`); parse `TimeoutSeconds`.
  - Parse `Volumes`: split lines, skip blank lines, split each on first `:` (`name:/target`) — return actionable error `"volume %q must use name:/container/path format"` if missing `:` or empty name/target.
  - When `ProxyEnabled`: populate `ProxyConfig{Network, Domain, Port, BlueGreen, ACMECompanion}`.
  - When `mode == "postgres"`: populate `PostgresConfig` from `tpl_pg_*`.
  - Marshal to indented or compact JSON via `json.Marshal`.
- `internal/web/forms.go`: add `TemplateForm`, `TemplateConfigMode`, `TemplateError` to `ServiceFormData` and implement `HasOrganization`, `OrganizationSummary`, `HasNetworkingOrHealth`, `NetworkingSummary`.
- `internal/web/server.go`:
  - In `newServiceForm` / `serviceForm`: initialize `TemplateForm` via `defaultTemplateFormData()` (on new) or `parseTemplateFormData(svc.TemplateConfig)` (on edit), and default `TemplateConfigMode = "structured"` (or `"json"` if `TemplateForm.ParseError`).
  - In `parseServiceForm`: always read `tpl_*` into `form.TemplateForm` and `template_config_mode` into `form.TemplateConfigMode`. When `mode` is `single_container` or `postgres` and `template_config_mode == "structured"`, call `buildTemplateConfigFromForm(mode, form.TemplateForm)` to populate `form.TemplateConfig` (recording any error in `form.TemplateError`). Otherwise keep existing raw JSON reading and populate `form.TemplateForm = parseTemplateFormData(form.TemplateConfig)`.
  - In `handleServiceCreate` & `handleServiceUpdate`: if `form.TemplateError != ""`, re-render the form immediately with `form.TemplateError` before calling `normalizedTemplateConfig`.

- [ ] **Step 4: Run all form and publish tests**

Run: `go test ./internal/web -run "TestParse|TestValidate|TestTemplate|TestDashboardCreates|TestPublish|TestRenderTemplate" -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/web/template_config.go internal/web/forms.go internal/web/server.go internal/web/forms_test.go
git commit -m "feat: add structured template form parsing with raw JSON compatibility"
```

---

### Task 4: Redesign Service Form UI & Client Sync

**Files:**
- Modify: `internal/web/service_form.templ`
- Modify: `internal/web/static/template-form.js`
- Modify: `internal/web/static/app.css` (form/template/disclosure tweaks if needed)
- Test: `internal/web/forms_test.go`, `internal/web/self_environment_test.go`, `internal/web/publish_test.go`, `internal/web/feature_layout_test.go`

**Interfaces:**
- Consumes: Task 1 disclosure CSS, Task 3 `ServiceFormData.TemplateForm`, `TemplateConfigMode`, and summary helpers.
- Produces: Reorganized `ServiceFormPage` with Tier 1 (Core + Structured Template Form / Script + `.env`), Tier 2 (`Organization & display`, `Networking & health` / `Health probe` for `IsSelf`), Tier 3 (compact single `Danger zone` disclosure), and updated `template-form.js`.

- [ ] **Step 1: Write failing tests for Service Form hierarchy, `IsSelf` Health URL preservation, and client-side visibility**

- In `internal/web/forms_test.go`:
  - `TestServiceFormRendersStructuredTemplateFieldsAndTieredDisclosures`: renders `ServiceFormPage` for `single_container` and `postgres` and verifies `tpl_internal_port`, `tpl_health_kind` (only `url` and `command`, NO `none`), `tpl_pg_image`, `Organization & display`, `Networking & health`, and collapsed `Advanced: Preview & Raw JSON`.
  - `TestServiceFormSelfRendersHealthProbeWithoutPublishOrDanger`: renders `ServiceFormPage` with `IsSelf: true` and verifies `name="health_url"` is present inside `Health probe`, while `publish_enabled`, `deployment_mode`, and `Delete service` are absent.
- In `internal/web/feature_layout_test.go`:
  - Add a `service-new` layout test case (1280, 960, 390, 320px) that verifies:
    - `cron_expr` field is hidden when `policy` is `manual` or `immediate`, and visible+enabled when `policy` switches to `scheduled` (and hidden again when mode switches to `manual_script`).
    - Switching `deployment_mode` to `single_container` hides script editor and shows structured template fields (`tpl_internal_port`, `tpl_health_kind`), while switching to `postgres` also reveals `tpl_pg_image`.
    - Editing `tpl_internal_port` updates the synced raw JSON textarea; editing the raw JSON textarea switches `template_config_mode` to `json`.
    - Zero horizontal overflow at all 4 widths.

- [ ] **Step 2: Run new tests to verify they fail**

Run: `go test ./internal/web -run "TestServiceFormRenders|TestServiceFormSelfRenders|TestFeatureLayouts/service-new" -v`
Expected: FAIL.

- [ ] **Step 3: Redesign `internal/web/service_form.templ`**

Implement Spec §5.3:
- **Tier 1 — Core panel** (`Basics`):
  - `Service name`, `Deployment mode` (if `!form.IsSelf`), `Watched image` (`hidden?={ form.ManualScript }`), `Deployment policy` (`hidden?={ form.ManualScript }`), `Cron expression` (`data-cron-field hidden?={ form.ManualScript || form.Policy != "scheduled" }`).
- **Tier 1 — Editors** (`.editor-grid`):
  - Left column switches by mode:
    - `Deployment script` (`data-deployment-mode-panel="custom,manual_script"`): slim header with `?` popover for environment variables list instead of long paragraph.
    - **Structured Template panel** (`data-deployment-mode-panel="single_container,postgres"`):
      - Hidden `<input type="hidden" name="template_config_mode" value={ form.TemplateConfigMode } data-template-config-mode/>`.
      - App container grid: `Internal port` (`tpl_internal_port`), `Restart policy` (`tpl_restart_policy`), `Health check` (`tpl_health_kind`: `url` / `command`), conditional `Health check URL` (`tpl_health_url`) / `Health check command` (`tpl_health_command`), and `Timeout (s)` (`tpl_health_timeout`, always visible, min 5, max 300).
      - PostgreSQL section (`data-postgres-fields hidden?={ form.DeploymentMode != "postgres" }`): `Image`, `Database`, `User`, `Password env key`, `Connection URL env key`, `Ready timeout (s)`.
      - Nested `<details class="disclosure-sub">` for `Volumes & serving network` (`open?={ form.TemplateForm.HasNetworkOrVolumes() || strings.Contains(errMsg, "volume") }`) and `Reverse proxy (nginx-proxy)` (`open?={ form.TemplateForm.HasProxy() || strings.Contains(errMsg, "proxy") }`, with blue-green explanation in `?` popover).
      - Nested `<details class="disclosure-sub">` for `Advanced: Preview & Raw JSON` (`open?={ form.TemplateConfigMode == "json" || form.TemplateForm.ParseError }`): optional `TemplatePreview` + single synced raw JSON textarea `name="template_config"` (`data-template-raw-json`).
  - Right column: `Environment file` (`.env`) editor with concise header.
- **Tier 2 — Collapsed disclosures**:
  - `<details class="panel disclosure-panel" open?={ strings.Contains(errMsg, "icon_url") }>` — `Organization & display` (summary pill: `form.OrganizationSummary()`): `Dashboard group`, `Icon URL`, `Description`.
  - `<details class="panel disclosure-panel" open?={ form.HasNetworkingOrHealth() || strings.Contains(errMsg, "health URL") || strings.Contains(errMsg, "publish") }>` — titled `Health probe` if `form.IsSelf`, else `Networking & health` (summary pill: `form.NetworkingSummary()`):
    - If `!form.IsSelf`: `Published HTTP port` controls (compact 1-line note when pool disabled & not enabled, keeping disabled checkbox cleanly; when pool enabled or already published, show checkbox + container port + require Nori login + concise `?` help mentioning `NORI_PUBLISH_NETWORK`, `$NORI_PUBLISH_PORT`, `$NORI_PUBLISH_TARGET_PORT`).
    - Always (both regular and `IsSelf`): `Health URL`.
- **Tier 3 — Danger Zone** (`isEdit && !form.IsSelf`):
  - Single compact `<details class="panel disclosure-panel danger-disclosure">` containing `Convert to Custom` (when template mode) and `Delete service` rows.

- [ ] **Step 4: Update `internal/web/static/template-form.js`**

Extend `template-form.js` to handle:
- `syncMode()`: toggles `data-deployment-mode-panel` (disabling hidden panel controls), toggles `data-postgres-fields` (and disables its inputs when not `postgres`), toggles watched image / policy / manual hidden policy.
- `syncPolicy()`: shows & enables `data-cron-field` (and its input) **only** when `!manualScript && policySelect.value === 'scheduled'`.
- `syncHealthKind()`: shows/enables `tpl_health_url` when `url`, `tpl_health_command` when `command`.
- `syncProxy()`: shows/enables proxy inputs when `tpl_proxy_enabled` is checked.
- `syncPublish()`: mutes/disables `publish_container_port` and `publish_require_auth` visual hint when `publish_enabled` is unchecked (note: keep `publish_require_auth` submittable if checked or follow existing behavior cleanly).
- Bidirectional sync between `tpl_*` fields and `[data-template-raw-json]`:
  - Editing any `tpl_*` input sets `template_config_mode = "structured"` and serializes the JSON preview into `[data-template-raw-json]`.
  - Typing directly into `[data-template-raw-json]` sets `template_config_mode = "json"`; on `blur` if valid JSON object, updates `tpl_*` fields to match.

- [ ] **Step 5: Generate templ and run all service form & layout tests**

Run: `make generate && go test ./internal/web -run "TestServiceForm|TestParse|TestValidate|TestTemplate|TestPublish|TestSelf|TestFeatureLayouts" -v`
Expected: PASS. (Verify `publish_test.go` check for `publish_enabled`, `publish_container_port`, `publish_require_auth`, `NORI_PUBLISH_NETWORK` still passes!)

- [ ] **Step 6: Commit**

```bash
git add internal/web/service_form.templ internal/web/service_form_templ.go internal/web/static/template-form.js internal/web/static/app.css internal/web/forms_test.go internal/web/feature_layout_test.go
git commit -m "ui: redesign service form with structured template fields and tiered disclosures"
```

---

### Task 5: Slim Resources, Backups & Deduplicate Disk Thresholds

**Files:**
- Modify: `internal/web/resources.templ`
- Modify: `internal/web/backup.templ`
- Modify: `internal/web/static/app.css` (compact backups/resources disclosure styles)
- Test: `internal/web/resources_test.go`, `internal/web/backup_test.go`, `internal/web/feature_layout_test.go`

**Interfaces:**
- Consumes: Task 1 `.disclosure-panel` CSS and `disclosure.js` hash-open behavior.
- Produces:
  - `/resources#alerts` as single canonical editable disk + host alert thresholds disclosure (`open?={ data.alertsSaved }`), summary displaying active thresholds.
  - `/services/{name}/resources#thresholds` as collapsible disclosure (`open?={ data.saved }`), summary displaying active limits.
  - `/backups` with History first + inline actions bar (`Browse remote backups`, `Download recovery key`), collapsible `#import-backup` (`open?={ len(data.Jobs) == 0 }`, preserving `csrf_token|identity|archive` order), read-only `#disk-space` with link to `/resources#alerts`, and collapsible `#s3-storage` (`open?={ saved || message != "" }`) with live status badge.
  - `/services/{name}/backups` with `Create backup now` in heading, History first, collapsible `Backup policy` containing `<details class="backup-commands"><summary>Advanced backup commands</summary>`.

- [ ] **Step 1: Write/update tests for deduplicated disk thresholds and collapsible summaries**

- In `internal/web/backup_test.go`: add `TestBackupsPageDeduplicatesDiskThresholdsAndSummarizesS3` verifying `/backups` renders `#disk-space` with link `href="/resources#alerts"` and no `action="/backups/disks"` form inputs, renders `#s3-storage` collapsed when saved/error are empty and open on `/backups?s3_saved=1`, and confirms `POST /backups/disks` still works on the backend.
- In `internal/web/resources_test.go`: add `TestResourcesAlertsDisclosureOpensWhenSaved` verifying `#alerts` renders collapsed on `GET /resources` with threshold summary text (e.g., `CPU` / `Memory`), and renders with `open` on `GET /resources?alerts_saved=1`.
- In `internal/web/feature_layout_test.go`: update `backups` and `resources` probes to verify `#disk-space` and `#s3-storage` gap (`>= 12px`), `form[action="/backups/import"]` field order `csrf_token|identity|archive`, opening `#s3-storage` keeps `[name=read_only]` checkbox `<= 24px` and zero overflow, and navigating/opening `#alerts` fits at all 4 widths.

- [ ] **Step 2: Run targeted tests to verify they fail**

Run: `go test ./internal/web -run "TestBackupsPageDeduplicates|TestResourcesAlertsDisclosure|TestFeatureLayouts/(backups|resources)" -v`
Expected: FAIL.

- [ ] **Step 3: Update `internal/web/resources.templ` and `internal/web/backup.templ`**

- `internal/web/resources.templ`:
  - Add pure helper functions `hostAlertSummary(host resources.HostAlertPolicy, disk backup.DiskPolicy, hasBackups bool) string` and `serviceLimitsSummary(l store.ResourceLimits) string`.
  - Wrap `#alerts` (`resourceAlertSettings`) in `<details class="panel detail-panel resource-panel disclosure-panel" id="alerts" open?={ data.alertsSaved }>` with `<summary class="disclosure-summary">` showing `Alert thresholds` + live summary pill (place `@sectionHelp` at the top of `.disclosure-body` next to the form intro, not inside `<summary>`).
  - Wrap `#thresholds` in `serviceResourcesContent` in `<details class="panel detail-panel resource-panel disclosure-panel" id="thresholds" open?={ data.saved }>` with live summary pill.
- `internal/web/backup.templ`:
  - Add helper `s3StatusLabel(c backup.S3Config) string` (`"Not configured"`, `"Paused"`, `"Read-only · " + c.Bucket`, `"Connected · " + c.Bucket`) and `backupPolicySummary(p store.BackupPolicy) string`.
  - Global `/backups`:
    - Page heading row includes compact inline actions: `Browse remote backups` (if `data.S3.Enabled()`) and inline `Download recovery key` POST form (if `data.KeyAvailable`).
    - Show `@backupHistory(...)` immediately at the top.
    - Wrap `Import a backup` in `<details class="panel settings-panel disclosure-panel" id="import-backup" open?={ len(data.Jobs) == 0 }>` (preserving exact `csrf_token`, `identity`, `archive` input order).
    - Replace `backupDiskSettings` form with read-only `#disk-space` panel showing disk meters, active reserve summary (`Warning {wp}% / {wb} GiB · Critical {cp}% / {cb} GiB`), and `<a class="panel-link" href="/resources#alerts">Edit thresholds in Resources →</a>`.
    - Wrap `backupS3Settings` in `<details class="panel settings-panel disclosure-panel" id="s3-storage" open?={ saved || message != "" }>` with `s3StatusLabel(c)` in summary and shortened field hints.
  - Service `/services/{name}/backups`:
    - Put `Create backup now` POST button in the page heading action row.
    - Show `@backupHistory(...)` before the policy disclosure.
    - Wrap `serviceBackupPolicy` in `<details class="panel form-panel disclosure-panel">` with `backupPolicySummary(p)` in summary, preserving `<details class="backup-commands"><summary>Advanced backup commands</summary>` inside.

- [ ] **Step 4: Generate templ and run resource & backup tests**

Run: `make generate && go test ./internal/web -run "TestResource|TestBackup|TestS3|TestFeatureLayouts/(backups|resources)" -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/web/resources.templ internal/web/resources_templ.go internal/web/backup.templ internal/web/backup_templ.go internal/web/static/app.css internal/web/resources_test.go internal/web/backup_test.go internal/web/feature_layout_test.go
git commit -m "ui: collapse rare backup and resource forms and deduplicate disk thresholds"
```

---

### Task 6: Slim Settings, Compact Terminal & Final Visual Verification

**Files:**
- Modify: `internal/web/settings.templ`
- Modify: `internal/web/terminal.templ`
- Modify: `internal/web/static/app.css` (`.settings-narrow`, compact terminal toolbar & height)
- Test: `internal/web/settings_test.go`, `internal/web/terminal_test.go`, `internal/web/feature_layout_test.go`

**Interfaces:**
- Consumes: Task 1 `.disclosure-panel`, `.settings-narrow`, and flat CSS tokens.
- Produces: Slimmed `/settings` (preserving exact `POST /settings`, `notify_<ch>_<kind>`, MCP/OAuth routes & security guarantees) and single-line compact `/terminal` header.

- [ ] **Step 1: Write/update tests for slimmed Settings and compact Terminal**

- In `internal/web/settings_test.go`: add `TestSettingsSlimLayoutPreservesControlsAndHidesUnconfiguredHelp` verifying `/settings` wraps form in `.settings-narrow`, renders `Published port pool` status concisely inside the Instance section, tucks unconfigured channel env-var instructions inside `<details>`, and preserves all `notify_*` checkboxes and `mcp_enabled` / `mcp_public_url`.
- In `internal/web/terminal_test.go`: verify `/terminal` renders the compact privileged badge/help without the standalone `.terminal-warning` banner box while keeping `"Terminal unavailable"`, `"tmux is not installed"`, `"Persistent workspace"`.
- In `internal/web/feature_layout_test.go`: add a `terminal` layout probe (1280, 960, 390, 320px) verifying `.terminal-host` starts cleanly near the top (no `.terminal-warning` banner) and fits with zero horizontal overflow.

- [ ] **Step 2: Run targeted tests to verify they fail**

Run: `go test ./internal/web -run "TestSettingsSlimLayout|TestTerminalPage|TestFeatureLayouts/(settings|terminal)" -v`
Expected: FAIL.

- [ ] **Step 3: Slim `internal/web/settings.templ`, `internal/web/terminal.templ`, and CSS**

- `internal/web/settings.templ`:
  - Wrap `settingsContent` in `<div class="settings-narrow">`.
  - Merge `Display name` and read-only `Published port pool` into one compact `Instance` panel (Bot name input + inline port pool status pill + `?` popover explaining `--publish-ports` / `NORI_PUBLISH_PORT_RANGE`).
  - In `Notifications`: render compact inline channel status badges (`Twilio SMS`, `Telegram`), keep the 5×2 `notify-matrix` directly below with tighter padding, and when either channel is unconfigured tuck the env-var instructions into `<details class="disclosure-sub"><summary>How to configure channels</summary>...</details>`.
  - In `Agent access (MCP)`: keep `mcp_enabled` + `mcp_public_url` side-by-side, show endpoint URL pill when enabled, condense the 2-paragraph warning to 1 crisp line + `?` popover.
  - Keep `Connected OAuth clients` and compact single-row `Revoke all agent access` danger bar intact.
- `internal/web/terminal.templ`:
  - Remove `.terminal-warning` banner box; merge heading into a single slim `.terminal-toolbar` row containing `<h1>Terminal</h1>`, amber `.terminal-priv-badge` (`privileged`) + `@sectionHelp("help-terminal-priv", "Privileged shell", "Commands run inside Nori with access to its files and Docker socket. The tmux session survives browser disconnects; type exit to end it.")`, connection status, and `Reconnect` button.
- `internal/web/static/app.css`: style `.settings-narrow`, `.instance-status-row`, `.terminal-toolbar`, `.terminal-priv-badge`, and increase `.terminal-host` height to `min(76vh, 800px)`.

- [ ] **Step 4: Generate templ and run the entire test suite**

Run: `make test`
Expected: PASS for all packages (`go test ./...`), including every `TestFeatureLayouts` viewport (`1280`, `960`, `390`, `320`).

- [ ] **Step 5: Capture rendered visual verification screenshots**

Render key pages (`services`, `service-new`, `service-detail`, `resources`, `backups`, `settings`, `terminal`) using headless Chromium at desktop (`1280x900`) and mobile (`390x844`) into the conversation artifact/scratch directory and inspect every screenshot for alignment, symmetry, contrast, and spacing before reporting completion.

- [ ] **Step 6: Commit**

```bash
git add internal/web/settings.templ internal/web/settings_templ.go internal/web/terminal.templ internal/web/terminal_templ.go internal/web/static/app.css internal/web/settings_test.go internal/web/terminal_test.go internal/web/feature_layout_test.go
git commit -m "ui: slim settings layout and compact terminal header"
```
