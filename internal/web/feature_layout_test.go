package web

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"
	"nori/internal/backup"
	"nori/internal/publish"
	"nori/internal/resources"
	"nori/internal/store"
)

func layoutBackups() templ.Component {
	return backupPage(backupPageData{KeyAvailable: true, S3: backup.S3Config{Prefix: "nori"},
		Disks:      []backup.DiskUsage{{Path: "/data/backups", Status: "healthy", Available: 328 * backup.GiB, Total: 462 * backup.GiB}},
		DiskPolicy: backup.DiskPolicy{WarningPercent: 15, CriticalPercent: 5, WarningBytes: 5 * backup.GiB, CriticalBytes: backup.GiB},
	}, "csrf")
}

func layoutResources() templ.Component {
	at := time.Date(2026, 11, 19, 9, 45, 0, 0, time.UTC)
	start := at.Add(-24 * time.Hour)
	var hostHistory []store.ResourceSnapshot
	cpuPattern := []float64{14, 15, 13, 12, 11, 12, 14, 18, 26, 31, 28, 22, 19, 21, 24, 29, 34, 30, 25, 22, 18, 16, 19, 23, 21}
	memPattern := []float64{43, 43, 44, 44, 45, 45, 46, 47, 49, 51, 52, 50, 49, 48, 49, 51, 54, 53, 51, 49, 47, 46, 45, 45, 44}
	const steps = 96
	for i := 0; i <= steps; i++ {
		idx := i * (len(cpuPattern) - 1) / steps
		next := min(idx+1, len(cpuPattern)-1)
		frac := float64(i*(len(cpuPattern)-1)%steps) / float64(steps)
		cpu := cpuPattern[idx]*(1-frac) + cpuPattern[next]*frac
		mem := memPattern[idx]*(1-frac) + memPattern[next]*frac
		hostHistory = append(hostHistory, store.ResourceSnapshot{
			At: start.Add(time.Duration(i) * 15 * time.Minute),
			Readings: []store.ResourceReading{{
				Key: "host:system", Name: "Machine", Kind: "host", State: "available",
				Values: map[string]float64{
					"cpu": cpu, "cpus": 8, "load1": 0.64, "load5": 0.58, "load15": 0.51,
					"memory": mem / 100 * float64(16*backup.GiB), "memory_total": float64(16 * backup.GiB), "memory_percent": mem,
				},
			}},
		})
	}
	data := resourcesOverview{
		period: resourceRange{key: "24h", startLabel: start.UTC().Format("02 Jan 15:04 MST"), endLabel: at.UTC().Format("02 Jan 15:04 MST")},
		disks: toResourceDiskViews([]backup.DiskUsage{
			{Path: "/data/backups", Status: "healthy", Available: 328 * backup.GiB, Total: 462 * backup.GiB},
			{Path: "/var/lib/docker", Status: "warning", Available: 12 * backup.GiB, Total: 100 * backup.GiB},
		}),
		hostPolicy: resources.DefaultHostAlertPolicy(),
		diskPolicy: backup.DefaultDiskPolicy(),
		hasBackups: true,
		services:   resourceTable{title: "Storage by service", first: "Service", columns: storageMetrics},
		sources:    resourceTable{title: "Storage sources", first: "Source", context: "Type · Ownership", columns: storageMetrics},
		runtime:    resourceTable{title: "Runtime by service", first: "Service", columns: runtimeMetrics},
	}
	data.view.host = indexResources(hostHistory[len(hostHistory)-1], at, time.Hour)
	data.view.storage.at = at
	data.view.runtime.at = at
	data.hostSpec = hostSpecSummary(data.view.host)
	data.charts = buildOverviewCharts(hostHistory, data.view.host, data.hostPolicy, "24h", start, at)
	for i, name := range []string{"website-creator-runner-2", "analytics-worker", "api", "web-staging"} {
		row := resourceRow{name: name, url: serviceResourcesURL(name), values: map[string]resourceValue{}}
		for key, value := range map[string]float64{"cpu": 2.8, "bytes": 3.7 * float64(backup.GiB), "memory": 429 << 20, "rx": 7680, "tx": 512, "read": 0, "write": 2048, "pids": 16} {
			row.values[key] = resourceValue{known: true, number: value / float64(i+1)}
		}
		row.values["limit"] = resourceValue{unlimited: true}
		row.values["rx"] = resourceValue{known: true, number: 7680, missing: []string{"logs"}}
		data.services.rows = append(data.services.rows, row)
		data.runtime.rows = append(data.runtime.rows, row)
		data.view.storage.all = append(data.view.storage.all, store.ResourceReading{Values: map[string]float64{"bytes": row.values["bytes"].number}})
		row.url = ""
		row.detail = "Writable layer · " + name
		data.sources.rows = append(data.sources.rows, row)
	}
	for _, table := range []*resourceTable{&data.services, &data.sources, &data.runtime} {
		table.rank("", "")
	}
	return resourcesPage(data, "csrf")
}

func layoutDashboard() templ.Component {
	api := ServiceView{Name: "gateway", State: "running", RunningFor: "3 days", LastDeploy: "3 days ago", Managed: true,
		RunningVersion: "da4f810", LatestVersion: "e83b7c1", UpdateAvailable: true, RecentLogs: "GET /health 200  2ms\nGET /api/projects 200  18ms"}
	worker := ServiceView{Name: "website-creator-background-worker", State: "running", RunningFor: "18 hours", LastDeploy: "Yesterday",
		RunningVersion: "918acfd", LatestVersion: "918acfd", RecentLogs: "Worker ready\nCompleted render job #1842"}
	batch := ServiceView{Name: "nightly-export", State: "none", ManualScript: true, RunningFor: "—", LastDeploy: "4 hours ago", RecentLogs: "No container logs yet."}
	return Page(dashboardView{Count: 4, Groups: []dashboardGroup{
		{ServiceGroup: store.ServiceGroup{ID: 2, Name: "Production"}, Services: []ServiceView{api, worker}},
		{ServiceGroup: store.ServiceGroup{ID: 3, Name: "Scheduled jobs"}, Services: []ServiceView{batch}},
		{ServiceGroup: store.ServiceGroup{ID: 1, Name: "Ungrouped", Collapsed: true}, Services: []ServiceView{{Name: "preview", State: "stopped"}}},
	}}, "csrf")
}

func TestFeatureLayouts(t *testing.T) {
	browser := layoutTestBrowser(t)
	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		t.Fatal(err)
	}
	rollback := newRollbackAction(&store.Service{Name: "website-creator-background-worker"}, &store.Deployment{ID: 183, TargetDigest: "sha256:0123456789ab"})
	for _, page := range []struct {
		name, section string
		component     templ.Component
		probe         string
	}{
		{"settings", "Settings", SettingsPage("Test", "csrf", "", false, store.MCPConfig{}, mcpSettingsView{}, Channels{}, nil, publish.PoolSnapshot{}), `
			const matrix = document.querySelector('.notify-matrix-wrap');
			checkLayout(matrix.scrollWidth <= matrix.clientWidth + 1, 'notification controls fit');
		`},
		{"terminal", "Terminal", TerminalPage("csrf", ""), `
			checkLayout(!document.querySelector('.terminal-warning'), 'no bulky terminal warning banner');
			const host = document.querySelector('.terminal-host');
			checkLayout(host && rect(host).width > 0 && rect(host).top < 260, 'terminal host starts near top');
		`},
		{"failed-deployment", "Services", DeploymentPage(deploymentProgressView{
			ID: 184, ServiceName: rollback.ServiceName, Status: store.DeployFailed, Elapsed: "1m12s", Rollback: rollback, Log: "Candidate failed",
		}, "csrf"), `
			const action = document.querySelector('.deployment-log-meta form[action$="/rollback"] button');
			checkLayout(action && rect(action).width > 0 && rect(action).right <= document.documentElement.clientWidth, 'recovery action visible');
		`},
		{"service-detail", "Services", ServiceDetailPage(ServiceDetailData{
			Service: ServiceFormData{Name: "website-creator-background-worker", WatchedImage: "ghcr.io/smallbeast/website-creator-background-worker:stable"},
			State:   "running", UpdateAvail: true, Containers: []ContainerView{{Name: "website-creator-background-worker-1", Image: "ghcr.io/smallbeast/website-creator-background-worker:stable", State: "running"}},
			Previous: rollback, RollbackActive: true,
			Deployments: []DeploymentView{
				{ID: 184, Trigger: "rollback", RollbackOf: 182, Status: "success", StartedAt: "2026-11-19T09:45:00Z"},
				{ID: 183, Trigger: "scheduled", Rollback: rollback, TargetDigest: "sha256:0123456789ab", Status: "success", StartedAt: "2026-11-19T09:40:00Z"},
			},
		}, "csrf"), `
			const actions = document.querySelectorAll('form[action$="/rollback"] button');
			checkLayout(actions.length === 2 && [...actions].every(b => rect(b).width > 0 && rect(b).right <= document.documentElement.clientWidth), 'rollback controls visible');
			const rollback = document.querySelector('.detail-heading form[action$="/rollback"] button');
			const deploy = document.querySelector('.detail-heading form[action$="/deploy"] button');
			const fontSize = button => parseFloat(getComputedStyle(button).fontSize);
			checkLayout(rect(rollback).height < rect(deploy).height && fontSize(rollback) < fontSize(deploy), 'smaller rollback action');
			checkLayout(rect(rollback).right < rect(deploy).left, 'separate deployment actions on one row');
			checkLayout(rollback.innerText.includes('#183'), 'rollback target visible');
			let confirmation = '';
			window.confirm = text => { confirmation = text; return false; };
			const canceled = !rollback.form.dispatchEvent(new Event('submit', { cancelable: true }));
			checkLayout(canceled && confirmation.includes('#183') && confirmation.includes('does not restore databases'), 'confirm target and cancel rollback');
			for (const table of document.querySelectorAll('.table-wrap')) {
				checkLayout(table.scrollWidth <= table.clientWidth + 1, 'service table overflow');
			}
		`},
		{"service-new", "Services", ServiceFormPage(ServiceFormData{
			Policy: "manual", DeploymentMode: string(store.DeploymentModeCustom),
			TemplateConfigMode: "structured", TemplateForm: defaultTemplateFormData(),
			PublishPoolEnabled: true, PublishPoolRange: "18000–18049", PublishRequireAuth: true,
		}, "csrf", false, "/services", ""), `
			const mode = document.querySelector('[data-deployment-mode]');
			const policy = document.querySelector('[data-policy-select]');
			const cron = document.querySelector('[data-cron-field]');
			checkLayout(cron && cron.hidden, 'cron hidden when manual');
			policy.value = 'immediate';
			policy.dispatchEvent(new Event('change'));
			checkLayout(cron.hidden, 'cron hidden when immediate');
			policy.value = 'scheduled';
			policy.dispatchEvent(new Event('change'));
			checkLayout(!cron.hidden && !cron.querySelector('input').disabled, 'cron visible when scheduled');
			mode.value = 'manual_script';
			mode.dispatchEvent(new Event('change'));
			checkLayout(cron.hidden, 'cron hidden for manual_script');
			mode.value = 'single_container';
			mode.dispatchEvent(new Event('change'));
			const portInput = document.querySelector('[name="tpl_internal_port"]');
			const pgFields = document.querySelector('[data-postgres-fields]');
			const rawJson = document.querySelector('[data-template-raw-json]');
			checkLayout(portInput && !portInput.disabled && pgFields && pgFields.hidden, 'single_container shows app fields without postgres');
			checkLayout(rawJson && rawJson.value.includes('"version": 1'), 'switching to single_container populates raw json');
			portInput.value = '8080';
			portInput.dispatchEvent(new Event('input', { bubbles: true }));
			checkLayout(rawJson && rawJson.value.includes('"internal_port": 8080'), 'structured input syncs raw json');
			mode.value = 'postgres';
			mode.dispatchEvent(new Event('change'));
			checkLayout(!pgFields.hidden && !document.querySelector('[name="tpl_pg_image"]').disabled, 'postgres shows db fields');
			checkLayout(rawJson.value.includes('"postgres"'), 'switching to postgres syncs postgres block into raw json');
			// Editing raw JSON to remove volumes and set out-of-range port must clear old volumes on blur and not block submission via closed-disclosure structured constraints.
			const volInput = document.querySelector('[name="tpl_volumes"]');
			volInput.value = 'data:/var/lib/app';
			volInput.dispatchEvent(new Event('input', { bubbles: true }));
			rawJson.value = '{"version":1,"internal_port":9000,"restart_policy":"always","health":{"command":"true","timeout_seconds":10},"proxy":{"network":"p","domain":"a.example","port":70000}}';
			rawJson.dispatchEvent(new Event('input', { bubbles: true }));
			checkLayout(document.querySelector('[data-template-config-mode]').value === 'json', 'raw json edit switches mode to json');
			rawJson.dispatchEvent(new Event('blur'));
			checkLayout(volInput.value === '', 'raw json omitting volumes clears structured volumes');
			const proxyPort = document.querySelector('[name="tpl_proxy_port"]');
			checkLayout(proxyPort.checkValidity(), 'json mode does not let structured min/max block raw json submit');
			// Triggering invalid on a field inside a closed disclosure opens the disclosure.
			const iconInput = document.querySelector('[name="icon_url"]');
			const orgDetails = iconInput.closest('details');
			orgDetails.open = false;
			iconInput.value = 'not-a-url';
			iconInput.checkValidity();
			checkLayout(orgDetails.open, 'invalid event opens closed ancestor disclosure');
		`},
		{"services", "Services", layoutDashboard(), `
			const updateCard = document.querySelector('.service-card');
			const version = rect(updateCard.querySelector('.version-summary'));
			const avatar = rect(updateCard.querySelector('.service-avatar'));
			const card = rect(updateCard);
			checkLayout(version.left >= avatar.right && version.top === avatar.top && card.right - version.right < 20, 'image digests at top right');
			checkLayout(updateCard.querySelector('button').innerText === 'update', 'lowercase update action');
			checkLayout(updateCard.querySelector('.service-detail-link').innerText === 'details', 'lowercase details link');
			checkLayout(updateCard.querySelector('.service-logs-link') && updateCard.querySelector('.service-logs-link').innerText === 'logs', 'lowercase logs link');
			checkLayout(!updateCard.querySelector('.dashboard-log-preview'), 'no inline log box on dashboard');
			const totals = [...document.querySelectorAll('.dashboard-summary dd')].map(item => item.textContent);
			checkLayout(totals.join('|') === '4|2|1', 'live service totals');
			const name = document.querySelectorAll('.service-name')[1];
			checkLayout(name.scrollWidth <= name.clientWidth + 1, 'full service name');
			const folded = document.querySelector('[aria-expanded="false"]');
			checkLayout(document.getElementById(folded.getAttribute('aria-controls')).hidden, 'folded group');
			const cards = document.querySelectorAll('.service-card');
			const first = rect(cards[0]), second = rect(cards[1]);
			checkLayout(innerWidth >= 960 ? second.left >= first.right && second.top === first.top : second.top >= first.bottom, 'responsive service tiles');
			for (const card of cards) {
				checkLayout(card.scrollWidth <= card.clientWidth + 1, 'service tile overflow');
			}
		`},
		{"backups", "Backups", layoutBackups(), `
			const form = document.querySelector('form[action="/backups/import"]');
			checkLayout([...new FormData(form).keys()].join('|') === 'csrf_token|identity|archive', 'streaming upload field order');
			const panel = document.querySelector('.backup-history');
			const heading = panel.querySelector('h2');
			checkLayout(rect(heading).left - rect(panel).left >= 16, 'heading inset');
			const disk = document.querySelector('#disk-space'), s3 = document.querySelector('#s3-storage');
			checkLayout(rect(s3).top - rect(disk).bottom >= 12, 'vertical panel gap');
			checkLayout(s3.tagName === 'DETAILS' && !s3.open, 's3 collapsed by default');
			s3.open = true;
			const check = document.querySelector('[name=read_only]');
			checkLayout(rect(check).width > 0 && rect(check).width <= 24 && rect(check).height <= 24, 'checkbox size');
			checkLayout(document.documentElement.scrollWidth <= document.documentElement.clientWidth, 's3 open overflow');
		`},
		{"resources", "Resources", layoutResources(), `
			const charts = [...document.querySelectorAll('.overview-chart')];
			checkLayout(charts.length === 2, 'machine overview charts');
			for (const chart of charts) {
				const svg = chart.querySelector('.overview-plot');
				checkLayout(svg && rect(svg).width > 0 && rect(svg).height >= 100 && rect(chart).right <= document.documentElement.clientWidth + 1, 'overview chart visible');
			}
			const meters = [...document.querySelectorAll('.resource-disk-item meter')];
			checkLayout(meters.length === 2, 'disk usage progress bars');
			for (const meter of meters) {
				checkLayout(rect(meter).width > 0 && rect(meter).height > 0 && rect(meter).right <= document.documentElement.clientWidth + 1, 'disk meter visible');
			}
			const tabs = [...document.querySelectorAll('[role=tab]')];
			checkLayout(tabs.length === 3, 'resource categories are tabs');
			if (tabs.length === 3) {
				checkLayout(tabs[0].getAttribute('aria-selected') === 'true', 'default tab selected');
				tabs[0].focus();
				tabs[0].dispatchEvent(new KeyboardEvent('keydown', {key:'ArrowRight', bubbles:true}));
				checkLayout(document.activeElement === tabs[1] && tabs[1].getAttribute('aria-selected') === 'true', 'keyboard switches tabs');
				for (const tab of tabs) {
					tab.click();
					const panels = [...document.querySelectorAll('[role=tabpanel]:not([hidden])')];
					checkLayout(panels.length === 1 && panels[0].id === tab.getAttribute('aria-controls'), 'one active resource category');
					const panel = panels[0];
					if (!panel) continue;
					const wrap = panel.querySelector('.table-wrap');
					checkLayout(wrap.scrollWidth <= wrap.clientWidth + 1, 'columns overflow');
					checkLayout([...panel.querySelectorAll('tbody td')].every(td => rect(td).width > 0 && rect(td).right <= document.documentElement.clientWidth), 'metrics visible');
					checkLayout(panel.querySelector('th[aria-sort] a').hash === tab.hash, 'sort link keeps selected category');
				}
				tabs[0].click();
			}
			const alerts = document.querySelector('#alerts');
			checkLayout(alerts && alerts.tagName === 'DETAILS' && !alerts.open, 'alerts disclosure collapsed');
			alerts.open = true;
			checkLayout(document.documentElement.scrollWidth <= document.documentElement.clientWidth, 'alerts open overflow');
		`},
	} {
		var buf bytes.Buffer
		if err := page.component.Render(context.Background(), &buf); err != nil {
			t.Fatal(err)
		}
		probe := `<script>window.addEventListener('load',()=>{const rect=e=>e.getBoundingClientRect();const errors=[];const checkLayout=(ok,msg)=>{if(!ok)errors.push(msg)};` + page.probe + `
			checkLayout(document.documentElement.scrollWidth <= document.documentElement.clientWidth, 'page overflow');
			const links = [...document.querySelectorAll('nav[aria-label="Main navigation"] a')];
			checkLayout(links.map(a => a.innerText.trim()).join('|') === 'services|resources|terminal|backups|settings', 'section labels');
			checkLayout(links.every(a => rect(a).width > 0 && rect(a).right <= document.documentElement.clientWidth), 'visible navigation');
			const active = links.filter(a => a.hasAttribute('aria-current'));
			checkLayout(active.length === 1 && active[0].textContent === ` + fmt.Sprintf("%q", page.section) + `, 'current section');
			const tips = [...document.querySelectorAll('button.help-trigger')].filter(tip => !tip.closest('[hidden]') && !tip.closest('details:not([open])'));
			if (` + fmt.Sprint(page.name == "services" || page.name == "backups" || page.name == "resources") + `) checkLayout(tips.length > 0, 'section help available');
			for (const tip of tips) {
				tip.scrollIntoView({block:'center'});
				tip.click();
				const pop = tip.popoverTargetElement;
				checkLayout(pop && pop.matches(':popover-open'), 'help opens');
				if (!pop) continue;
				const box = rect(pop);
				checkLayout(box.left >= 0 && box.right <= document.documentElement.clientWidth + 1 && box.top >= 0 && box.bottom <= innerHeight + 1, 'help fits viewport');
				tip.click();
				checkLayout(!pop.matches(':popover-open'), 'help closes');
			}
			checkLayout(innerWidth === Number(location.search.slice(1)), 'viewport width');
			parent.document.body.dataset.layout=errors.join(',') || 'ok';
		})</script>`
		html := strings.Replace(buf.String(), "</body>", probe+"</body>", 1)
		mux := http.NewServeMux()
		mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))
		mux.HandleFunc("/view", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, html) })
		// Chromium clamps top-level windows to a minimum width. An iframe gives
		// these probes the exact CSS viewport even on narrow phone screens.
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `<iframe width="%s" height="900" src="/view?%s"></iframe>`, url.QueryEscape(r.URL.RawQuery), url.QueryEscape(r.URL.RawQuery))
		})
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		for _, width := range []int{1280, 960, 390, 320} {
			t.Run(fmt.Sprintf("%s-%d", page.name, width), func(t *testing.T) {
				dom, err := exec.Command(browser, "--headless=new", "--no-sandbox", "--disable-gpu", "--user-data-dir="+t.TempDir(), "--dump-dom", "--window-size=1366,1000", fmt.Sprintf("%s/?%d", server.URL, width)).Output()
				if err != nil {
					t.Fatal(err)
				}
				_, result, _ := strings.Cut(string(dom), `data-layout="`)
				result, _, _ = strings.Cut(result, `"`)
				if result != "ok" {
					t.Fatalf("layout probe: %q", result)
				}
			})
		}
	}
}

func TestDisclosureHashOpensDetails(t *testing.T) {
	browser := layoutTestBrowser(t)
	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		t.Fatal(err)
	}
	content := templ.ComponentFunc(func(_ context.Context, w io.Writer) error {
		_, err := io.WriteString(w, `<details id="target-section" class="panel disclosure-panel"><summary class="disclosure-summary"><span class="disclosure-title">Section</span><span class="disclosure-status">Off</span></summary><div class="disclosure-body"><p>Body</p></div></details>`)
		return err
	})
	var buf bytes.Buffer
	if err := Layout("Test", "Settings", "csrf", content).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	probe := `<script>window.addEventListener('load',()=>{const errors=[];const check=(ok,msg)=>{if(!ok)errors.push(msg)};const d=document.getElementById('target-section');check(Boolean(d && d.open),'hash opens disclosure');check(document.documentElement.scrollWidth<=document.documentElement.clientWidth,'page overflow');parent.document.body.dataset.layout=errors.join(',')||'ok';})</script>`
	html := strings.Replace(buf.String(), "</body>", probe+"</body>", 1)
	mux := http.NewServeMux()
	mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))
	mux.HandleFunc("/view", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, html) })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<iframe width="%s" height="900" src="/view?%s#target-section"></iframe>`, url.QueryEscape(r.URL.RawQuery), url.QueryEscape(r.URL.RawQuery))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	for _, width := range []int{1280, 320} {
		t.Run(fmt.Sprintf("width-%d", width), func(t *testing.T) {
			dom, err := exec.Command(browser, "--headless=new", "--no-sandbox", "--disable-gpu", "--user-data-dir="+t.TempDir(), "--dump-dom", "--window-size=1366,1000", fmt.Sprintf("%s/?%d", server.URL, width)).Output()
			if err != nil {
				t.Fatal(err)
			}
			_, result, _ := strings.Cut(string(dom), `data-layout="`)
			result, _, _ = strings.Cut(result, `"`)
			if result != "ok" {
				t.Fatalf("disclosure probe: %q", result)
			}
		})
	}
}
