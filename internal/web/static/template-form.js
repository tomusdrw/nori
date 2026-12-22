const form = document.querySelector('[data-deployment-form]');
const mode = form?.querySelector('[data-deployment-mode]');
const image = form?.querySelector('[data-watched-image]');
const imageField = form?.querySelector('[data-watched-image-field]');
const policyField = form?.querySelector('[data-policy-field]');
const policySelect = form?.querySelector('[data-policy-select]');
const manualPolicy = form?.querySelector('[data-manual-policy]');
const cronField = form?.querySelector('[data-cron-field]');
const manualScriptHelp = form?.querySelector('[data-manual-script-help]');
const imageScriptHelp = form?.querySelector('[data-image-script-help]');
const postgresFields = form?.querySelector('[data-postgres-fields]');
const healthKind = form?.querySelector('[data-tpl-health-kind]');
const healthURLField = form?.querySelector('[data-tpl-health-url-field]');
const healthCmdField = form?.querySelector('[data-tpl-health-command-field]');
const proxyToggle = form?.querySelector('[data-tpl-proxy-enabled]');
const proxyFields = form ? [...form.querySelectorAll('[data-tpl-proxy-field]')] : [];
const publishToggle = form?.querySelector('[data-publish-enabled]');
const publishDetails = form ? [...form.querySelectorAll('[data-publish-detail]')] : [];
const tplModeInput = form?.querySelector('[data-template-config-mode]');
const rawJsonArea = form?.querySelector('[data-template-raw-json]');
const tplFields = form ? [...form.querySelectorAll('[data-tpl-field]')] : [];

function setFieldEnabled(container, visible) {
  if (!container) return;
  container.hidden = !visible;
  for (const control of container.querySelectorAll('input, select, textarea, button')) {
    control.disabled = !visible;
  }
}

function setStructuredConstraintsActive(active) {
  for (const field of tplFields) {
    for (const attr of ['min', 'max']) {
      const savedKey = attr === 'min' ? 'savedMin' : 'savedMax';
      if (!active) {
        if (field.hasAttribute(attr)) {
          if (field.dataset[savedKey] === undefined) {
            field.dataset[savedKey] = field.getAttribute(attr);
          }
          field.removeAttribute(attr);
        }
      } else if (field.dataset[savedKey] !== undefined) {
        field.setAttribute(attr, field.dataset[savedKey]);
      }
    }
  }
}

function isTemplateMode() {
  return mode && (mode.value === 'single_container' || mode.value === 'postgres');
}

function syncPolicy() {
  if (!form || !policySelect) return;
  const manualScript = mode?.value === 'manual_script';
  const showCron = !manualScript && policySelect.value === 'scheduled';
  setFieldEnabled(cronField, showCron);
}

function syncHealthKind() {
  if (!isTemplateMode() || !healthKind) return;
  const isCmd = healthKind.value === 'command';
  setFieldEnabled(healthURLField, !isCmd);
  setFieldEnabled(healthCmdField, isCmd);
}

function syncProxy() {
  if (!isTemplateMode() || !proxyToggle) return;
  const enabled = proxyToggle.checked;
  for (const field of proxyFields) {
    field.classList.toggle('is-muted', !enabled);
    for (const control of field.querySelectorAll('input, select, textarea')) {
      control.disabled = !enabled;
    }
  }
}

function syncPublish() {
  if (!publishToggle) return;
  const enabled = publishToggle.checked;
  for (const field of publishDetails) {
    field.classList.toggle('is-muted', !enabled);
  }
}

function serializeTemplateFields() {
  if (!form || !isTemplateMode()) return null;
  const val = (name) => (form.elements.namedItem(name)?.value ?? '').trim();
  const checked = (name) => Boolean(form.elements.namedItem(name)?.checked);
  const cfg = { version: 1 };
  const port = parseInt(val('tpl_internal_port'), 10);
  if (Number.isInteger(port) && port > 0) cfg.internal_port = port;
  const restart = val('tpl_restart_policy');
  if (restart) cfg.restart_policy = restart;
  const net = val('tpl_serving_network');
  if (net) cfg.serving_network = net;

  const health = {};
  if (val('tpl_health_kind') === 'command') {
    const cmd = val('tpl_health_command');
    if (cmd) health.command = cmd;
  } else {
    const u = val('tpl_health_url');
    if (u) health.url = u;
  }
  const timeout = parseInt(val('tpl_health_timeout'), 10);
  if (Number.isInteger(timeout) && timeout > 0) health.timeout_seconds = timeout;
  if (Object.keys(health).length > 0) cfg.health = health;

  const rawVolumes = form.elements.namedItem('tpl_volumes')?.value ?? '';
  const volumes = [];
  for (const rawLine of rawVolumes.split(/\r?\n/)) {
    const line = rawLine.trim();
    if (!line) continue;
    const idx = line.indexOf(':');
    if (idx > 0) {
      const name = line.slice(0, idx).trim();
      const target = line.slice(idx + 1).trim();
      if (name && target) volumes.push({ name, target });
    }
  }
  if (volumes.length > 0) cfg.volumes = volumes;

  if (checked('tpl_proxy_enabled')) {
    const proxy = {};
    if (val('tpl_proxy_network')) proxy.network = val('tpl_proxy_network');
    if (val('tpl_proxy_domain')) proxy.domain = val('tpl_proxy_domain');
    const pPort = parseInt(val('tpl_proxy_port'), 10);
    if (Number.isInteger(pPort) && pPort > 0) {
      proxy.port = pPort;
    } else if (cfg.internal_port) {
      proxy.port = cfg.internal_port;
    }
    if (checked('tpl_proxy_blue_green')) proxy.blue_green = true;
    if (checked('tpl_proxy_acme_companion')) proxy.acme_companion = true;
    cfg.proxy = proxy;
  }

  if (mode.value === 'postgres') {
    const pg = {};
    if (val('tpl_pg_image')) pg.image = val('tpl_pg_image');
    if (val('tpl_pg_database')) pg.database = val('tpl_pg_database');
    if (val('tpl_pg_user')) pg.user = val('tpl_pg_user');
    if (val('tpl_pg_password_env')) pg.password_env = val('tpl_pg_password_env');
    if (val('tpl_pg_connection_url_env')) pg.connection_url_env = val('tpl_pg_connection_url_env');
    const ready = parseInt(val('tpl_pg_ready_timeout'), 10);
    if (Number.isInteger(ready) && ready > 0) pg.ready_timeout_seconds = ready;
    cfg.postgres = pg;
  }
  return cfg;
}

function applyJsonToStructuredFields(raw) {
  if (!form) return;
  let cfg;
  try {
    cfg = JSON.parse(raw);
  } catch {
    return;
  }
  if (!cfg || typeof cfg !== 'object' || Array.isArray(cfg)) return;
  const setVal = (name, value) => {
    const el = form.elements.namedItem(name);
    if (el) el.value = value === undefined || value === null ? '' : String(value);
  };
  const setCheck = (name, value) => {
    const el = form.elements.namedItem(name);
    if (el) el.checked = Boolean(value);
  };

  setVal('tpl_internal_port', cfg.internal_port ?? '');
  setVal('tpl_restart_policy', cfg.restart_policy || 'unless-stopped');
  setVal('tpl_serving_network', cfg.serving_network ?? '');

  if (cfg.health && typeof cfg.health === 'object') {
    if (cfg.health.command) {
      setVal('tpl_health_kind', 'command');
      setVal('tpl_health_command', cfg.health.command);
      setVal('tpl_health_url', '');
    } else {
      setVal('tpl_health_kind', 'url');
      setVal('tpl_health_url', cfg.health.url ?? '');
      setVal('tpl_health_command', '');
    }
    setVal('tpl_health_timeout', cfg.health.timeout_seconds ?? '');
  } else {
    setVal('tpl_health_kind', 'url');
    setVal('tpl_health_url', '');
    setVal('tpl_health_command', '');
    setVal('tpl_health_timeout', '');
  }

  if (Array.isArray(cfg.volumes)) {
    setVal('tpl_volumes', cfg.volumes.map((v) => `${v.name ?? ''}:${v.target ?? ''}`).join('\n'));
  } else {
    setVal('tpl_volumes', '');
  }

  if (cfg.proxy && typeof cfg.proxy === 'object') {
    setCheck('tpl_proxy_enabled', true);
    setVal('tpl_proxy_network', cfg.proxy.network ?? '');
    setVal('tpl_proxy_domain', cfg.proxy.domain ?? '');
    setVal('tpl_proxy_port', cfg.proxy.port ?? '');
    setCheck('tpl_proxy_blue_green', cfg.proxy.blue_green);
    setCheck('tpl_proxy_acme_companion', cfg.proxy.acme_companion);
  } else {
    setCheck('tpl_proxy_enabled', false);
    setVal('tpl_proxy_network', '');
    setVal('tpl_proxy_domain', '');
    setVal('tpl_proxy_port', '');
    setCheck('tpl_proxy_blue_green', false);
    setCheck('tpl_proxy_acme_companion', false);
  }

  if (cfg.postgres && typeof cfg.postgres === 'object') {
    setVal('tpl_pg_image', cfg.postgres.image ?? '');
    setVal('tpl_pg_database', cfg.postgres.database ?? '');
    setVal('tpl_pg_user', cfg.postgres.user ?? '');
    setVal('tpl_pg_password_env', cfg.postgres.password_env ?? '');
    setVal('tpl_pg_connection_url_env', cfg.postgres.connection_url_env ?? '');
    setVal('tpl_pg_ready_timeout', cfg.postgres.ready_timeout_seconds ?? '');
  } else {
    setVal('tpl_pg_image', '');
    setVal('tpl_pg_database', '');
    setVal('tpl_pg_user', '');
    setVal('tpl_pg_password_env', '');
    setVal('tpl_pg_connection_url_env', '');
    setVal('tpl_pg_ready_timeout', '');
  }

  syncHealthKind();
  syncProxy();
}

function syncStructuredToJson() {
  if (!rawJsonArea || !tplModeInput) return;
  tplModeInput.value = 'structured';
  setStructuredConstraintsActive(true);
  const cfg = serializeTemplateFields();
  if (cfg) rawJsonArea.value = JSON.stringify(cfg, null, 2);
}

function syncMode(userChanged = false) {
  if (!form) return;
  if (mode) {
    for (const panel of form.querySelectorAll('[data-deployment-mode-panel]')) {
      panel.hidden = !panel.dataset.deploymentModePanel.split(',').includes(mode.value);
      for (const control of panel.querySelectorAll('input, select, textarea, button')) {
        control.disabled = panel.hidden;
      }
    }
    const manualScript = mode.value === 'manual_script';
    if (manualScriptHelp) manualScriptHelp.hidden = !manualScript;
    if (imageScriptHelp) imageScriptHelp.hidden = manualScript;
    if (policyField) policyField.hidden = manualScript;
    if (policySelect) policySelect.disabled = manualScript;
    if (manualPolicy) manualPolicy.disabled = !manualScript;
    if (imageField) imageField.hidden = manualScript;
    if (image) {
      image.disabled = manualScript;
      image.required = !manualScript;
    }
    setFieldEnabled(postgresFields, mode.value === 'postgres');
  }
  syncPolicy();
  syncHealthKind();
  syncProxy();
  syncPublish();
  if (isTemplateMode()) {
    const inJsonMode = tplModeInput?.value === 'json';
    setStructuredConstraintsActive(!inJsonMode);
    if (!inJsonMode && (userChanged || !rawJsonArea?.value.trim())) {
      syncStructuredToJson();
    }
  }
}

form?.addEventListener('invalid', (event) => {
  let node = event.target instanceof Element ? event.target.parentElement : null;
  while (node) {
    if (node.tagName === 'DETAILS') node.open = true;
    node = node.parentElement;
  }
}, true);

mode?.addEventListener('change', () => syncMode(true));
policySelect?.addEventListener('change', syncPolicy);
healthKind?.addEventListener('change', () => {
  syncHealthKind();
  syncStructuredToJson();
});
proxyToggle?.addEventListener('change', () => {
  syncProxy();
  syncStructuredToJson();
});
publishToggle?.addEventListener('change', syncPublish);

for (const field of tplFields) {
  field.addEventListener('input', syncStructuredToJson);
  field.addEventListener('change', syncStructuredToJson);
}

rawJsonArea?.addEventListener('input', () => {
  if (tplModeInput) tplModeInput.value = 'json';
  setStructuredConstraintsActive(false);
});
rawJsonArea?.addEventListener('blur', () => {
  if (rawJsonArea.value.trim()) applyJsonToStructuredFields(rawJsonArea.value);
});

syncMode(false);
