package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"nori/internal/auth"
	"nori/internal/config"
	"nori/internal/docker"
	"nori/internal/executor"
	"nori/internal/mcpauth"
	"nori/internal/poller"
	"nori/internal/publish"
	"nori/internal/store"
)

type stubPublisher struct {
	cfg            config.PublishConfig
	store          *store.Store
	reconcileCount int
}

func (p *stubPublisher) Reconcile(context.Context) error {
	p.reconcileCount++
	return nil
}

func (p *stubPublisher) ServiceStatus(svc *store.Service) string {
	if svc == nil || !svc.PublishEnabled || svc.PublishPort == nil {
		return "disabled"
	}
	if !p.cfg.Enabled() {
		return "pool_disabled"
	}
	if !p.cfg.Contains(*svc.PublishPort) {
		return "out_of_range"
	}
	return "active"
}

func (p *stubPublisher) PoolSnapshot(ctx context.Context) (publish.PoolSnapshot, error) {
	svcs, err := p.store.ListServices(ctx)
	if err != nil {
		return publish.PoolSnapshot{}, err
	}
	snap := publish.PoolSnapshot{
		Enabled:     p.cfg.Enabled(),
		RangeStart:  p.cfg.RangeStart,
		RangeEnd:    p.cfg.RangeEnd,
		Bind:        p.cfg.Bind,
		Scheme:      p.cfg.Scheme,
		Network:     p.cfg.Network,
		TotalPorts:  p.cfg.Size(),
		Assignments: []publish.PoolAssignment{},
	}
	inPool := 0
	for _, svc := range svcs {
		if !svc.PublishEnabled || svc.PublishPort == nil {
			continue
		}
		status := p.ServiceStatus(svc)
		if p.cfg.Contains(*svc.PublishPort) {
			inPool++
		}
		snap.Assignments = append(snap.Assignments, publish.PoolAssignment{
			ServiceID:     svc.ID,
			ServiceName:   svc.Name,
			Port:          *svc.PublishPort,
			ContainerPort: svc.PublishContainerPort,
			RequireAuth:   svc.PublishRequireAuth,
			Active:        status == "active",
			Status:        status,
		})
	}
	if snap.TotalPorts >= inPool {
		snap.AvailablePorts = snap.TotalPorts - inPool
	}
	return snap, nil
}

func loginCookiesAndCSRF(t *testing.T, srv *Server) ([]*http.Cookie, string) {
	t.Helper()
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("password=test"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	srv.ServeHTTP(rr, req)
	cookies := rr.Result().Cookies()
	var csrf string
	for _, c := range cookies {
		if c.Name == auth.CSRFCookie {
			csrf = c.Value
		}
	}
	if csrf == "" {
		t.Fatal("missing CSRF cookie after login")
	}
	return cookies, csrf
}

func TestWebPublishFormDetailAndReconcile(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "web.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	pubCfg := config.PublishConfig{RangeStart: 18000, RangeEnd: 18009, Bind: "0.0.0.0", Network: "nori-publish", Scheme: "http"}
	st.SetPublishPool(pubCfg.RangeStart, pubCfg.RangeEnd)

	dk := &docker.Fake{}
	latest := func(context.Context, string) (string, error) { return "", nil }
	ex := executor.New(st, &executor.OSRunner{}, latest, 0)
	pl := poller.New(st, latest, ex, 0)
	hash, _ := auth.HashPassword("test")
	a, _ := auth.New(hash, make([]byte, 32))
	srv := NewServer(st, dk, ex, pl, a, Channels{})
	pub := &stubPublisher{cfg: pubCfg, store: st}
	srv.SetPublisher(pub)

	cookies, csrf := loginCookiesAndCSRF(t, srv)
	doPost := func(path string, form url.Values) *httptest.ResponseRecorder {
		form.Set("csrf_token", csrf)
		req := httptest.NewRequest(http.MethodPost, "http://nori-local.ts.net:8080"+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}
	doGet := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://nori-local.ts.net:8080"+path, nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// 1. Create service with publish enabled -> assigns 18000, reconciles, renders Open link + dashboard badge.
	createRR := doPost("/services", url.Values{
		"name":                   {"sadoc"},
		"watched_image":          {"ghcr.io/tomusdrw/sadoc:main"},
		"policy":                 {"manual"},
		"deployment_mode":        {"custom"},
		"deploy_script":          {"echo deploy"},
		"publish_enabled":        {"1"},
		"publish_container_port": {"8765"},
		"publish_require_auth":   {"1"},
	})
	if createRR.Code != http.StatusSeeOther {
		t.Fatalf("create status = %d body=%s", createRR.Code, createRR.Body.String())
	}
	if pub.reconcileCount != 1 {
		t.Fatalf("reconcileCount = %d, want 1", pub.reconcileCount)
	}
	svc, err := st.GetServiceByName(ctx, "sadoc")
	if err != nil || !svc.PublishEnabled || svc.PublishPort == nil || *svc.PublishPort != 18000 || !svc.PublishRequireAuth {
		t.Fatalf("unexpected saved service: %+v err=%v", svc, err)
	}

	detailRR := doGet("/services/sadoc")
	if detailRR.Code != http.StatusOK || !strings.Contains(detailRR.Body.String(), "http://nori-local.ts.net:18000") {
		t.Fatalf("detail missing published URL: status=%d body=%s", detailRR.Code, detailRR.Body.String())
	}
	dashRR := doGet("/")
	if dashRR.Code != http.StatusOK || !strings.Contains(dashRR.Body.String(), ":18000") {
		t.Fatalf("dashboard missing :18000 badge: status=%d", dashRR.Code)
	}

	// 2. Template service with publish_enabled=1 and empty publish_container_port defaults to template InternalPort.
	tplRR := doPost("/services", url.Values{
		"name":                   {"api"},
		"watched_image":          {"ghcr.io/acme/api:latest"},
		"policy":                 {"manual"},
		"deployment_mode":        {"single_container"},
		"template_config_single": {`{"version":1,"internal_port":4321,"restart_policy":"unless-stopped","health":{"command":"true","timeout_seconds":30}}`},
		"publish_enabled":        {"1"},
		"publish_container_port": {""},
		"publish_require_auth":   {"1"},
	})
	if tplRR.Code != http.StatusSeeOther {
		t.Fatalf("template create status = %d body=%s", tplRR.Code, tplRR.Body.String())
	}
	apiSvc, err := st.GetServiceByName(ctx, "api")
	if err != nil || apiSvc.PublishContainerPort != 4321 || apiSvc.PublishPort == nil || *apiSvc.PublishPort != 18001 {
		t.Fatalf("template publish default failed: %+v err=%v", apiSvc, err)
	}

	// 5. Settings page renders read-only publish pool summary.
	settingsRR := doGet("/settings")
	if settingsRR.Code != http.StatusOK {
		t.Fatalf("settings status = %d", settingsRR.Code)
	}
	settingsBody := settingsRR.Body.String()
	for _, want := range []string{"18000–18009", "nori-publish", "2 / 10"} {
		if !strings.Contains(settingsBody, want) {
			t.Errorf("settings missing %q", want)
		}
	}

	// 6. Review Focus #4: out-of-range assignment renders warning on service detail and edit pages.
	pub.cfg.RangeStart, pub.cfg.RangeEnd = 18005, 18009
	outRR := doGet("/services/sadoc")
	if !strings.Contains(strings.ToLower(outRR.Body.String()), "out of range") {
		t.Fatalf("expected out-of-range warning on service detail page")
	}
	outEditRR := doGet("/services/sadoc/edit")
	if outEditRR.Code != http.StatusOK || !strings.Contains(strings.ToLower(outEditRR.Body.String()), "out of range") {
		t.Fatalf("expected out-of-range hint on service edit page: status=%d", outEditRR.Code)
	}
	pub.cfg.RangeStart, pub.cfg.RangeEnd = 18000, 18009

	// 3. Disabling publish via edit form clears PublishPort and reconciles.
	prevReconciles := pub.reconcileCount
	updRR := doPost("/services/sadoc", url.Values{
		"expected_config_version": {fmt.Sprintf("%d", svc.ConfigVersion)},
		"watched_image":           {"ghcr.io/tomusdrw/sadoc:main"},
		"policy":                  {"manual"},
		"deployment_mode":         {"custom"},
		"deploy_script":           {"echo deploy"},
	})
	if updRR.Code != http.StatusSeeOther {
		t.Fatalf("update status = %d body=%s", updRR.Code, updRR.Body.String())
	}
	svcAfter, _ := st.GetServiceByName(ctx, "sadoc")
	if svcAfter.PublishEnabled || svcAfter.PublishPort != nil || pub.reconcileCount != prevReconciles+1 {
		t.Fatalf("disable publish failed: svc=%+v reconciles=%d", svcAfter, pub.reconcileCount)
	}

	// 4. Deleting published service reconciles.
	prevReconciles = pub.reconcileCount
	delRR := doPost("/services/api/delete", url.Values{})
	if delRR.Code != http.StatusSeeOther || pub.reconcileCount != prevReconciles+1 {
		t.Fatalf("delete status=%d reconciles=%d", delRR.Code, pub.reconcileCount)
	}
}

func TestMCPPublishToolsAndSchema(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "mcp-pub.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pubCfg := config.PublishConfig{RangeStart: 18000, RangeEnd: 18005, Bind: "0.0.0.0", Network: "nori-publish", Scheme: "http"}
	st.SetPublishPool(pubCfg.RangeStart, pubCfg.RangeEnd)

	dk := &docker.Fake{}
	s := &Server{store: st, docker: dk}
	pub := &stubPublisher{cfg: pubCfg, store: st}
	s.SetPublisher(pub)

	handler := s.newMCPHandler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(mcpauth.WithIdentity(r.Context(), mcpauth.Identity{ClientID: "agent", Scope: "nori:read nori:write nori:secrets"})))
	}))
	defer srv.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	// 1. tools/list advertises get_publish_pool (readOnlyHint=true) and publish fields with NORI_PUBLISH_NETWORK guidance.
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	foundPool := false
	for _, tool := range listed.Tools {
		if tool.Name == "get_publish_pool" {
			foundPool = true
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
				t.Fatal("get_publish_pool must be ReadOnlyHint=true")
			}
		}
		if tool.Name == "create_service" || tool.Name == "update_service" {
			raw, _ := json.Marshal(tool.InputSchema)
			for _, want := range []string{"publish_enabled", "publish_container_port", "publish_require_auth", "NORI_PUBLISH_NETWORK"} {
				if !bytes.Contains(raw, []byte(want)) {
					t.Errorf("%s schema missing %q: %s", tool.Name, want, raw)
				}
			}
		}
	}
	if !foundPool {
		t.Fatal("get_publish_pool tool missing from tools/list")
	}

	// 3. create_service with publish_enabled=true assigns port, defaults publish_require_auth=true, reconciles.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "create_service",
		Arguments: map[string]any{
			"name":                   "sadoc",
			"watched_image":          "ghcr.io/tomusdrw/sadoc:main",
			"deploy_script":          "echo deploy",
			"publish_enabled":        true,
			"publish_container_port": 8765,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("create_service failed: err=%v res=%+v", err, res)
	}
	svc, err := st.GetServiceByName(ctx, "sadoc")
	if err != nil || svc.PublishPort == nil || *svc.PublishPort != 18000 || !svc.PublishRequireAuth || pub.reconcileCount != 1 {
		t.Fatalf("unexpected MCP created service: %+v reconciles=%d", svc, pub.reconcileCount)
	}

	// 2. get_publish_pool returns pool config, available count, and active assignments.
	poolRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_publish_pool", Arguments: map[string]any{}})
	if err != nil || poolRes.IsError {
		t.Fatalf("get_publish_pool failed: err=%v res=%+v", err, poolRes)
	}
	poolJSON, _ := json.Marshal(poolRes.StructuredContent)
	if !strings.Contains(string(poolJSON), `"available_ports":5`) || !strings.Contains(string(poolJSON), `"port":18000`) {
		t.Fatalf("unexpected get_publish_pool output: %s", poolJSON)
	}

	// get_service includes publish_status="active".
	getRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_service", Arguments: map[string]any{"service_id": svc.ID}})
	if err != nil || getRes.IsError {
		t.Fatalf("get_service failed: err=%v", err)
	}
	getJSON, _ := json.Marshal(getRes.StructuredContent)
	if !strings.Contains(string(getJSON), `"publish_status":"active"`) {
		t.Fatalf("get_service missing publish_status=active: %s", getJSON)
	}

	// 6. Review Focus #4: out_of_range reflected in get_service.
	pub.cfg.RangeStart, pub.cfg.RangeEnd = 18003, 18005
	getOutRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_service", Arguments: map[string]any{"service_id": svc.ID}})
	if err != nil || getOutRes.IsError {
		t.Fatalf("get_service out_of_range failed: %v", err)
	}
	getOutJSON, _ := json.Marshal(getOutRes.StructuredContent)
	if !strings.Contains(string(getOutJSON), `"publish_status":"out_of_range"`) {
		t.Fatalf("get_service missing publish_status=out_of_range: %s", getOutJSON)
	}
	pub.cfg.RangeStart, pub.cfg.RangeEnd = 18000, 18005

	// 5. Template create_service with publish_enabled=true and omitted publish_container_port defaults to internal_port.
	tplRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "create_service",
		Arguments: map[string]any{
			"name":            "tpl-app",
			"watched_image":   "ghcr.io/acme/app:latest",
			"deployment_mode": "single_container",
			"template_config": map[string]any{
				"version":        1,
				"internal_port":  5050,
				"restart_policy": "unless-stopped",
				"health":         map[string]any{"command": "true", "timeout_seconds": 30},
			},
			"publish_enabled": true,
		},
	})
	if err != nil || tplRes.IsError {
		t.Fatalf("template create_service failed: err=%v res=%+v", err, tplRes)
	}
	tplSvc, _ := st.GetServiceByName(ctx, "tpl-app")
	if tplSvc == nil || tplSvc.PublishContainerPort != 5050 || tplSvc.PublishPort == nil || *tplSvc.PublishPort != 18001 {
		t.Fatalf("unexpected template service: %+v", tplSvc)
	}

	// 4. update_service with publish_enabled=false releases port and reconciles.
	prevReconciles := pub.reconcileCount
	updRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "update_service",
		Arguments: map[string]any{
			"service_id":              svc.ID,
			"expected_config_version": svc.ConfigVersion,
			"publish_enabled":         false,
		},
	})
	if err != nil || updRes.IsError {
		t.Fatalf("update_service disable publish failed: err=%v res=%+v", err, updRes)
	}
	svcUpdated, _ := st.GetService(ctx, svc.ID)
	if svcUpdated.PublishEnabled || svcUpdated.PublishPort != nil || pub.reconcileCount != prevReconciles+1 {
		t.Fatalf("update_service disable publish did not release port: %+v reconciles=%d", svcUpdated, pub.reconcileCount)
	}
}

func TestConvertPublishedTemplateToCustomScript(t *testing.T) {
	port := 18000
	svc := &store.Service{
		ID:                   5,
		Name:                 "webapp",
		WatchedImage:         "ghcr.io/acme/webapp:latest",
		Policy:               store.PolicyManual,
		DeploymentMode:       store.DeploymentModePostgres,
		TemplateConfig:       `{"version":1,"internal_port":3000,"restart_policy":"unless-stopped","health":{"command":"true","timeout_seconds":30},"postgres":{"image":"postgres:16.4","database":"app","user":"app","password_env":"POSTGRES_PASSWORD","connection_url_env":"DATABASE_URL","ready_timeout_seconds":30}}`,
		PublishEnabled:       true,
		PublishContainerPort: 3000,
		PublishPort:          &port,
		PublishRequireAuth:   true,
	}
	script, err := renderTemplateAsCustomScript(svc)
	if err != nil {
		t.Fatalf("renderTemplateAsCustomScript: %v", err)
	}
	if strings.Contains(script, "-p 3000:3000") {
		t.Fatalf("published converted script must not bind -p 3000:3000:\n%s", script)
	}
	if strings.Contains(script, `docker network connect "$NORI_PUBLISH_NETWORK" "$SERVICE"`) {
		t.Fatalf("converted script must not connect nonexistent $SERVICE container:\n%s", script)
	}
	if !strings.Contains(script, "NORI_PUBLISH_NETWORK") || !strings.Contains(script, "nori-5-app-candidate") {
		t.Fatalf("converted script missing publish network attachment on candidate:\n%s", script)
	}
	if err := executor.ValidateScript(context.Background(), script); err != nil {
		t.Fatalf("converted script failed bash -n: %v\n%s", err, script)
	}
}
