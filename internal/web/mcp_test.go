package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"nori/internal/docker"
	"nori/internal/executor"
	"nori/internal/mcpauth"
	"nori/internal/store"
)

func TestValidateMCPServiceRejectsInvalidTemplateServiceName(t *testing.T) {
	svc := &store.Service{
		Name:           strings.Repeat("a", 64),
		WatchedImage:   "ghcr.io/acme/api:latest",
		Policy:         store.PolicyManual,
		DeploymentMode: store.DeploymentModeSingleContainer,
		TemplateConfig: `{"version":1,"internal_port":8080,"restart_policy":"always","health":{"command":"true","timeout_seconds":5}}`,
	}
	env := ""
	if err := validateMCPService(context.Background(), svc, &env); err == nil || !strings.Contains(err.Error(), "template service name") {
		t.Fatalf("expected template service name validation error, got %v", err)
	}
}

func TestMCPServiceLifecycleAndScopes(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "mcp.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	dk := &docker.Fake{Containers: map[string][]docker.Container{"app": {{ID: "c1", State: "running"}}}}
	s := &Server{store: st, docker: dk, executor: executor.New(st, executor.OSRunner{}, nil, 0)}
	handler := s.newMCPHandler()
	var scopes atomic.Value
	scopes.Store("nori:read nori:write nori:secrets")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(mcpauth.WithIdentity(r.Context(), mcpauth.Identity{ClientID: "test", Scope: scopes.Load().(string)})))
	}))
	defer srv.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Tools) != 47 {
		t.Fatalf("tools=%d", len(listed.Tools))
	}
	if !strings.Contains(session.InitializeResult().Instructions, templateGuideHint) || !strings.Contains(session.InitializeResult().Instructions, "get_nginx_proxy_guide") {
		t.Fatal("a new MCP session cannot discover the deployment guides")
	}
	for _, tool := range listed.Tools {
		if tool.Name != "create_service" && tool.Name != "update_service" {
			continue
		}
		if !strings.Contains(tool.Description, templateGuideHint) || !strings.Contains(tool.Description, "get_nginx_proxy_guide") {
			t.Errorf("%s omits deployment guidance", tool.Name)
		}
		schema, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var input struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(schema, &input); err != nil {
			t.Fatal(err)
		}
		if icon := input.Properties["icon_url"]; !bytes.Contains(icon, []byte("HTTPS")) {
			t.Errorf("%s does not advertise an HTTPS icon URL: %s", tool.Name, icon)
		}
		if config := input.Properties["template_config"]; !bytes.Contains(config, []byte(`"object"`)) || bytes.Contains(config, []byte(`"array"`)) {
			t.Errorf("%s advertises an invalid template_config schema: %s", tool.Name, config)
		}
	}
	call := func(name string, args map[string]any, wantError bool) *mcp.CallToolResult {
		t.Helper()
		if (name == "update_service" || name == "set_service_environment" || name == "set_service_secret") && args["expected_config_version"] == nil {
			id, ok := args["service_id"].(int64)
			if !ok {
				t.Fatalf("%s service_id type = %T, want int64", name, args["service_id"])
			}
			svc, err := st.GetService(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			withVersion := make(map[string]any, len(args)+1)
			for key, value := range args {
				withVersion[key] = value
			}
			withVersion["expected_config_version"] = svc.ConfigVersion
			args = withVersion
		}
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError != wantError {
			t.Fatalf("%s error=%t result=%+v", name, res.IsError, res)
		}
		return res
	}
	iconArgs := map[string]any{"name": "inventory", "deployment_mode": "manual_script", "deploy_script": "docker ps", "icon_url": "javascript:alert(1)"}
	call("create_service", iconArgs, true)
	iconArgs["icon_url"] = "https://assets.example.org/inventory.png"
	call("create_service", iconArgs, false)
	inventory, err := st.GetServiceByName(ctx, "inventory")
	if err != nil {
		t.Fatal(err)
	}
	if inventory.Policy != store.PolicyManual || inventory.WatchedImage != "" || inventory.DeploymentMode != store.DeploymentModeManualScript {
		t.Fatalf("unexpected configuration for manual service: %+v", inventory)
	}
	call("create_service", map[string]any{"name": "nightly", "deploy_script": "true", "watched_image": "nginx:stable", "policy": "scheduled", "cron_expr": "0 3 * * *"}, false)
	nightly, err := st.GetServiceByName(ctx, "nightly")
	if err != nil {
		t.Fatal(err)
	}
	bad := call("update_service", map[string]any{"service_id": nightly.ID, "deployment_mode": "manual_script", "policy": "immediate"}, true)
	message, _ := json.Marshal(bad.Content)
	if !bytes.Contains(message, []byte("manual_script requires")) {
		t.Fatalf("expected specific policy error, got %s", message)
	}
	call("update_service", map[string]any{"service_id": nightly.ID, "expected_config_version": nightly.ConfigVersion, "deployment_mode": "manual_script"}, false)
	converted, err := st.GetService(ctx, nightly.ID)
	if err != nil {
		t.Fatal(err)
	}
	if converted.DeploymentMode != store.DeploymentModeManualScript || converted.Policy != store.PolicyManual || converted.WatchedImage != "" || converted.CronExpr != "" {
		t.Fatalf("converted service: %+v", converted)
	}
	call("delete_service", map[string]any{"service_id": nightly.ID}, false)
	call("create_service", map[string]any{"name": "app", "description": "Public API; production behind Caddy", "group": "Publishing", "watched_image": "nginx:latest", "deploy_script": "echo ok", "env_file": "SECRET='[REDACTED]'"}, false)
	call("create_service", map[string]any{
		"name": "strict-template", "watched_image": "nginx:latest", "deployment_mode": "single_container",
		"template_config": map[string]any{
			"version": 1, "internal_port": 8080, "restart_policy": "always",
			"health": map[string]any{"command": "true", "timeout_seconds": 5}, "volums": []any{},
		},
		"env_file": "PORT='[REDACTED]'",
	}, true)
	// Exercise the example a fresh MCP-only client actually receives.
	if err := st.SetEnvFile(ctx, inventory.ID, "HEADER=Retry-After"); err != nil {
		t.Fatal(err)
	}
	scopes.Store("nori:read")
	templateGuide := call("get_deployment_template_guide", map[string]any{}, false).StructuredContent.(map[string]any)["guide"].(string)
	if !strings.Contains(templateGuide, "https://github.com/tomusdrw/nori/issues") {
		t.Fatal("template guide omits the proposal destination")
	}
	guideResult := call("get_nginx_proxy_guide", map[string]any{}, false)
	guide := guideResult.StructuredContent.(map[string]any)["guide"].(string)
	if !strings.Contains(guide, "/etc/nginx/vhost.d/") || !strings.Contains(guide, "Retry-After") {
		t.Fatal("guide omitted the custom-script fallback configuration")
	}
	_, example, found := strings.Cut(guide, "```json\n")
	example, _, closed := strings.Cut(example, "\n```")
	var createArgs map[string]any
	if !found || !closed || json.Unmarshal([]byte(example), &createArgs) != nil {
		t.Fatal("guide has no usable create_service example")
	}
	call("create_service", createArgs, true)
	scopes.Store("nori:write")
	call("get_nginx_proxy_guide", map[string]any{}, true)
	call("get_deployment_template_guide", map[string]any{}, true)
	scopes.Store("nori:read nori:write nori:secrets")
	call("create_service", createArgs, false)
	blocks := strings.Split(templateGuide, "```json\n")
	if len(blocks) != 3 {
		t.Fatal("expected a single-container example and PostgreSQL settings")
	}
	readExample := func(block string) map[string]any {
		t.Helper()
		example, _, closed := strings.Cut(block, "\n```")
		var args map[string]any
		if !closed || json.Unmarshal([]byte(example), &args) != nil {
			t.Fatal("invalid deployment template example")
		}
		return args
	}
	standard := readExample(blocks[1])
	call("create_service", standard, false)
	standard["name"] = "example-postgres"
	standard["deployment_mode"] = "postgres"
	standard["template_config"].(map[string]any)["postgres"] = readExample(blocks[2])
	call("create_service", standard, false)
	templateConfig := createArgs["template_config"].(map[string]any)
	templateService, err := st.GetServiceByName(ctx, createArgs["name"].(string))
	if err != nil {
		t.Fatal(err)
	}
	createdPreview, _ := json.Marshal(call("preview_service_template", map[string]any{"service_id": templateService.ID}, false).StructuredContent)
	if !bytes.Contains(createdPreview, []byte("Switch traffic")) {
		t.Fatal("documented creation example did not enable blue-green routing")
	}
	templateConfig["internal_port"] = 8081
	templateConfig["proxy"] = map[string]any{"network": "edge", "domain": "app.example.test", "port": 8081, "blue_green": true, "acme_companion": true}
	scopes.Store("nori:write")
	call("update_service", map[string]any{"service_id": templateService.ID, "template_config": templateConfig}, false)
	scopes.Store("nori:read")
	acmePreview, _ := json.Marshal(call("preview_service_template", map[string]any{"service_id": templateService.ID}, false).StructuredContent)
	if !bytes.Contains(acmePreview, []byte("LETSENCRYPT_HOST")) {
		t.Fatal("template preview omitted the router's acme-companion configuration")
	}
	scopes.Store("nori:read nori:write nori:secrets")
	templateService, err = st.GetService(ctx, templateService.ID)
	if err != nil || !strings.Contains(templateService.TemplateConfig, `"internal_port":8081`) {
		t.Fatalf("updated template configuration was not persisted: %+v, %v", templateService, err)
	}
	svc, err := st.GetServiceByName(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	invalid := call("update_service", map[string]any{"service_id": svc.ID, "health_url": "ftp://bad"}, true)
	invalidData, _ := json.Marshal(invalid)
	if !bytes.Contains(invalidData, []byte("invalid service configuration")) || bytes.Contains(invalidData, []byte("could not update service")) {
		t.Fatalf("invalid update error = %s", invalidData)
	}
	args := map[string]any{"service_id": svc.ID}
	if err := st.SaveResourceSnapshot(ctx, "runtime", store.ResourceSnapshot{
		At: time.Now(), Readings: []store.ResourceReading{
			{Key: "app-container", Services: []int64{svc.ID}, Values: map[string]float64{"cpu": 42}},
			{Key: "outside-container", Services: []int64{svc.ID + 1}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	call("update_service_resource_settings", map[string]any{"service_id": svc.ID, "usage_bytes": 1024}, false)
	call("update_service_resource_settings", map[string]any{"service_id": svc.ID, "runtime": map[string]float64{"cpu": 75}}, false)
	call("update_service_resource_settings", map[string]any{"service_id": svc.ID, "usage_bytes": -1}, true)
	resources := call("get_service_resources", args, false)
	resourceData, _ := json.Marshal(resources.StructuredContent)
	for _, expected := range []string{`"usage_bytes":1024`, `"cpu":75`, `"cpu":42`} {
		if !bytes.Contains(resourceData, []byte(expected)) {
			t.Errorf("resource response is missing %s: %s", expected, resourceData)
		}
	}
	if bytes.Contains(resourceData, []byte("outside-container")) {
		t.Fatal("resource response contains another service's reading")
	}
	revisions := call("list_service_config_revisions", map[string]any{"service_id": svc.ID, "kind": "script"}, false)
	revisionData, _ := json.Marshal(revisions.StructuredContent)
	if !bytes.Contains(revisionData, []byte(`"version":1`)) || bytes.Contains(revisionData, []byte("echo ok")) {
		t.Fatalf("expected revision metadata only: %s", revisionData)
	}
	revision := call("get_service_config_revision", map[string]any{"service_id": svc.ID, "kind": "script", "version": 1}, false)
	revisionData, _ = json.Marshal(revision.StructuredContent)
	if !bytes.Contains(revisionData, []byte("echo ok")) {
		t.Fatalf("expected saved deployment script: %s", revisionData)
	}
	if err := st.SaveResourceSnapshot(ctx, "host", store.ResourceSnapshot{
		At: time.Now(), Readings: []store.ResourceReading{{
			Key: "host:system", Name: "Machine", Kind: "host", State: "available",
			Values: map[string]float64{"cpu": 18.5, "cpus": 4, "load1": 0.4, "load5": 0.3, "load15": 0.2, "memory": 4 << 30, "memory_total": 16 << 30, "memory_percent": 25},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	historicalResources := call("get_service_resource_history", map[string]any{"service_id": svc.ID, "range": "1h"}, false)
	resourceData, _ = json.Marshal(historicalResources.StructuredContent)
	if !bytes.Contains(resourceData, []byte(`"cpu":42`)) || bytes.Contains(resourceData, []byte("outside-container")) {
		t.Fatalf("expected saved service-specific measurement: %s", resourceData)
	}
	instanceResources := call("get_instance_resources", map[string]any{}, false)
	instanceData, _ := json.Marshal(instanceResources.StructuredContent)
	for _, expected := range []string{`"host"`, `"cpu":{"partial":false,"unlimited":false,"value":18.5}`, `"host_status"`, `"host_alert_policy"`, `"disks"`, `"used_percent"`} {
		if !bytes.Contains(instanceData, []byte(expected)) {
			t.Fatalf("get_instance_resources missing %s: %s", expected, instanceData)
		}
	}
	hostAlerts := call("get_host_resource_alerts", map[string]any{}, false)
	hostAlertData, _ := json.Marshal(hostAlerts.StructuredContent)
	if !bytes.Contains(hostAlertData, []byte(`"cpu_warning_percent":80`)) {
		t.Fatalf("get_host_resource_alerts missing defaults: %s", hostAlertData)
	}
	updatedHostAlerts := call("update_host_resource_alerts", map[string]any{"cpu_warning_percent": 70, "sustained_minutes": 4}, false)
	updatedHostAlertData, _ := json.Marshal(updatedHostAlerts.StructuredContent)
	if !bytes.Contains(updatedHostAlertData, []byte(`"cpu_warning_percent":70`)) || !bytes.Contains(updatedHostAlertData, []byte(`"cpu_critical_percent":95`)) || !bytes.Contains(updatedHostAlertData, []byte(`"sustained_minutes":4`)) {
		t.Fatalf("update_host_resource_alerts did not preserve/update fields: %s", updatedHostAlertData)
	}
	call("update_host_resource_alerts", map[string]any{"cpu_warning_percent": 98, "cpu_critical_percent": 90}, true)
	instanceHistory := call("get_instance_resource_history", map[string]any{"range": "1h"}, false)
	instanceHistoryData, _ := json.Marshal(instanceHistory.StructuredContent)
	for _, expected := range []string{`"average":18.5`, `"peak":18.5`, `"memory_percent"`, `"host:system"`} {
		if !bytes.Contains(instanceHistoryData, []byte(expected)) {
			t.Fatalf("get_instance_resource_history missing %s: %s", expected, instanceHistoryData)
		}
	}
	call("get_instance_resource_history", map[string]any{"range": "invalid"}, true)
	staleVersion := svc.ConfigVersion
	call("set_service_secret", map[string]any{"service_id": svc.ID, "expected_config_version": staleVersion, "key": "SECRET", "value": "unlisted"}, false)
	stale := call("set_service_secret", map[string]any{"service_id": svc.ID, "expected_config_version": staleVersion, "key": "SECRET", "value": "must-not-appear"}, true)
	staleData, _ := json.Marshal(stale)
	if bytes.Contains(staleData, []byte("must-not-appear")) || !bytes.Contains(staleData, []byte("configuration changed")) {
		t.Fatalf("stale MCP secret result = %s", staleData)
	}
	call("set_service_secret", map[string]any{"service_id": svc.ID, "key": "UNKNOWN", "value": "never-echo"}, true)
	call("update_service", map[string]any{"service_id": svc.ID, "env_file": "SECRET=plaintext"}, true)
	call("set_service_environment", map[string]any{"service_id": svc.ID, "env_file": "SECRET=plaintext"}, true)
	for _, name := range []string{"list_services", "get_service"} {
		a := args
		if name == "list_services" {
			a = map[string]any{}
		}
		res := call(name, a, false)
		data, _ := json.Marshal(res)
		if !bytes.Contains(data, []byte("Public API; production behind Caddy")) {
			t.Fatalf("%s omitted service description: %s", name, data)
		}
		if !bytes.Contains(data, []byte("Publishing")) {
			t.Fatalf("%s omitted dashboard group: %s", name, data)
		}
		if bytes.Contains(data, []byte("unlisted")) {
			t.Fatal("environment leaked")
		}
	}
	call("update_service", map[string]any{"service_id": svc.ID, "health_url": "https://example.com/health"}, false)
	got, _ := st.GetService(ctx, svc.ID)
	if got.Group != "Publishing" || got.Description != "Public API; production behind Caddy" || got.DeployScript != "echo ok" || got.WatchedImage != "nginx:latest" {
		t.Fatal("partial update lost fields")
	}
	for _, group := range []string{"Platform", ""} {
		call("update_service", map[string]any{"service_id": svc.ID, "group": group}, false)
		current, err := st.GetService(ctx, svc.ID)
		want := group
		if want == "" {
			want = store.DefaultServiceGroup
		}
		if err != nil || current.Group != want {
			t.Fatalf("updated group = %+v, %v, want %q", current, err, want)
		}
	}
	env, _ := st.GetEnvFile(ctx, svc.ID)
	if env != "SECRET=\"unlisted\"\n" {
		t.Fatal("partial update lost environment")
	}
	versions, err := st.ListConfigRevisions(ctx, svc.ID, "env")
	if err != nil || len(versions) == 0 {
		t.Fatalf("missing saved environment revision: %v", err)
	}
	archiveVersion := versions[0].Version
	call("set_service_secret", map[string]any{"service_id": svc.ID, "key": "SECRET", "value": "rotated-secret"}, false)
	oldEnv := call("get_service_config_revision", map[string]any{"service_id": svc.ID, "kind": "env", "version": archiveVersion}, false)
	oldEnvJSON, _ := json.Marshal(oldEnv.StructuredContent)
	if bytes.Contains(oldEnvJSON, []byte("unlisted")) || !bytes.Contains(oldEnvJSON, []byte("[REDACTED]")) {
		t.Fatal("environment revision returned historical plaintext")
	}
	current, err := st.GetService(ctx, svc.ID)
	if err != nil {
		t.Fatal(err)
	}
	restoreEnv := map[string]any{"service_id": svc.ID, "kind": "env", "version": archiveVersion, "expected_config_version": current.ConfigVersion}
	scopes.Store("nori:read nori:write")
	call("apply_service_config_revision", restoreEnv, true)
	scopes.Store("nori:read nori:write nori:secrets")
	call("apply_service_config_revision", restoreEnv, false)
	call("apply_service_config_revision", restoreEnv, true)
	env, err = st.GetEnvFile(ctx, svc.ID)
	if err != nil || env != "SECRET=\"unlisted\"\n" {
		t.Fatal("applying an environment revision did not restore its archived value")
	}
	for _, description := range []string{"Internal API; staging on port 8080", ""} {
		call("update_service", map[string]any{"service_id": svc.ID, "description": description}, false)
		// An unrelated update must preserve the description, including a cleared one.
		call("update_service", map[string]any{"service_id": svc.ID, "policy": "manual"}, false)
		result := call("get_service", args, false)
		data, _ := json.Marshal(result.StructuredContent)
		var decoded struct {
			Service struct{ Description *string }
		}
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.Service.Description == nil || *decoded.Service.Description != description {
			t.Fatalf("description after partial update = %s, want %q", data, description)
		}
	}
	scopes.Store("nori:read")
	call("stop_service", args, true)
	scopes.Store("nori:read nori:write")
	call("stop_service", args, false)
	checkStopped := func(want bool) {
		t.Helper()
		result := call("get_service", args, false)
		data, _ := json.Marshal(result.StructuredContent)
		var decoded struct {
			Service struct {
				Stopped *bool `json:"manually_stopped"`
			}
		}
		if err := json.Unmarshal(data, &decoded); err != nil || decoded.Service.Stopped == nil || *decoded.Service.Stopped != want {
			t.Fatalf("expected manually_stopped=%t in get_service", want)
		}
	}
	scopes.Store("nori:read")
	checkStopped(true)
	call("start_service", args, true)
	checkStopped(true)
	scopes.Store("nori:read nori:write nori:secrets")
	if dk.Containers["app"][0].State != "exited" {
		t.Fatal("container not stopped")
	}
	dk.Err = io.ErrUnexpectedEOF
	call("start_service", args, true)
	dk.Err = nil
	checkStopped(true)
	call("start_service", args, false)
	checkStopped(false)
	if dk.Containers["app"][0].State != "running" {
		t.Fatal("container not started")
	}
	call("start_service", map[string]any{"service_id": 999}, true)
	call("get_container_logs", map[string]any{"service_id": svc.ID, "container_id": "another-service"}, true)
	d := &store.Deployment{ServiceID: svc.ID, Trigger: store.TriggerManual, Status: store.DeployRunning, Log: "sensitive-log-output unlisted"}
	if err := st.CreateDeployment(ctx, d); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"list_deployments", "get_deployment"} {
		a := args
		if name == "get_deployment" {
			a = map[string]any{"deployment_id": d.ID}
		}
		res := call(name, a, false)
		data, _ := json.Marshal(res)
		if bytes.Contains(data, []byte("sensitive-log-output")) {
			t.Fatal("logs returned without explicit request")
		}
	}
	logResult := call("get_deployment", map[string]any{"deployment_id": d.ID, "include_logs": true}, false)
	logJSON, _ := json.Marshal(logResult)
	if bytes.Contains(logJSON, []byte("unlisted")) || !bytes.Contains(logJSON, []byte("[REDACTED]")) {
		t.Fatal("deployment log exposed secret")
	}
	if !bytes.Contains(logJSON, []byte("sensitive-log-output")) {
		t.Fatal("explicit logs missing")
	}

	// Both text and structured content must be redacted, including values from
	// other services and secrets split by the byte limit.
	other := &store.Service{Name: "other", WatchedImage: "nginx", Policy: store.PolicyManual}
	if err := st.CreateService(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := st.SetEnvFile(ctx, other.ID, "TOKEN=cross-service-secret"); err != nil {
		t.Fatal(err)
	}
	dk.LogData = map[string]string{"c1": "unlisted cross-service-secret"}
	res := call("get_container_logs", map[string]any{"service_id": svc.ID, "container_id": "c1"}, false)
	raw, _ := json.Marshal(res)
	if bytes.Contains(raw, []byte("unlisted")) || bytes.Contains(raw, []byte("cross-service-secret")) || !bytes.Contains(raw, []byte("[REDACTED]")) {
		t.Fatal("container logs leaked values")
	}
	if err := st.SetEnvFile(ctx, other.ID, "TOKEN=cross-service-secret\nMULTILINE='first-line\nsecond-line'"); err != nil {
		t.Fatal(err)
	}
	// Model Docker's tail=1 response: the preceding secret line is already gone.
	dk.LogData["c1"] = "second-line\n"
	res = call("get_container_logs", map[string]any{"service_id": svc.ID, "container_id": "c1", "tail": 1}, false)
	raw, _ = json.Marshal(res)
	if bytes.Contains(raw, []byte("second-line")) {
		t.Fatal("Docker line tail exposed multiline secret suffix")
	}
	dk.LogData["c1"] = strings.Repeat("x", mcpLogLimit-3) + "unlisted suffix"
	res = call("get_container_logs", map[string]any{"service_id": svc.ID, "container_id": "c1"}, false)
	structured := res.StructuredContent.(map[string]any)
	if strings.Contains(structured["logs"].(string), "unl") || len(structured["logs"].(string)) > mcpLogLimit || structured["truncated"] != true {
		t.Fatal("container log truncation leaked secret prefix")
	}
	boundary := &store.Deployment{ServiceID: svc.ID, Trigger: store.TriggerManual, Status: store.DeployRunning, Log: "unlisted" + strings.Repeat("x", mcpLogLimit-3)}
	if err := st.CreateDeployment(ctx, boundary); err != nil {
		t.Fatal(err)
	}
	res = call("get_deployment", map[string]any{"deployment_id": boundary.ID, "include_logs": true}, false)
	structured = res.StructuredContent.(map[string]any)
	logText := structured["deployment"].(map[string]any)["Log"].(string)
	if strings.Contains(logText, "ted") || len(logText) > mcpLogLimit || structured["logs_truncated"] != true {
		t.Fatal("deployment log truncation leaked secret suffix")
	}
	// Unknown values are not heuristically censored; the guarantee is known
	// dotenv values. If decryption fails, fail closed instead of exposing logs.
	dk.LogData["c1"] = "unlisted"
	if err := st.SetEnvFile(ctx, other.ID, "INVALID"); err != nil {
		t.Fatal(err)
	}
	call("get_container_logs", map[string]any{"service_id": svc.ID, "container_id": "c1"}, true)
	if err := st.SetEnvFile(ctx, other.ID, "TOKEN=cross-service-secret"); err != nil {
		t.Fatal(err)
	}

	dk.LogData["c1"] = "newly-rotated-secret"
	s.docker = &mcpUpdatingDocker{Fake: dk, beforeLogs: func() error {
		return st.SetEnvSecret(ctx, svc.ID, "SECRET", "newly-rotated-secret")
	}}
	res = call("get_container_logs", map[string]any{"service_id": svc.ID, "container_id": "c1"}, false)
	raw, _ = json.Marshal(res)
	if bytes.Contains(raw, []byte("newly-rotated-secret")) {
		t.Fatal("secret rotated during log read leaked")
	}
	if err := st.SetEnvSecret(ctx, svc.ID, "SECRET", "unlisted"); err != nil {
		t.Fatal(err)
	}
	longer := strings.Repeat("long-new-secret", 10)
	dk.LogData["c1"] = strings.Repeat("x", mcpLogLimit-3) + longer
	s.docker = &mcpUpdatingDocker{Fake: dk, beforeLogs: func() error {
		return st.SetEnvSecret(ctx, svc.ID, "SECRET", longer)
	}}
	call("get_container_logs", map[string]any{"service_id": svc.ID, "container_id": "c1"}, true)
	s.docker = dk
	if err := st.SetEnvSecret(ctx, svc.ID, "SECRET", "unlisted"); err != nil {
		t.Fatal(err)
	}

	scopes.Store("nori:read nori:write")
	const updatedIcon = "https://assets.example.org/new.png"
	inventoryArgs := map[string]any{"service_id": inventory.ID}
	call("update_service", map[string]any{"service_id": inventory.ID, "icon_url": updatedIcon}, false)
	call("update_service", map[string]any{"service_id": inventory.ID, "description": "Inventory"}, false)
	call("update_service", map[string]any{"service_id": inventory.ID, "icon_url": "http://assets.example.org/new.png"}, true)
	scopes.Store("nori:read")
	call("update_service", map[string]any{"service_id": inventory.ID, "icon_url": ""}, true)
	for name, args := range map[string]map[string]any{"get_service": inventoryArgs, "list_services": {}} {
		data, _ := json.Marshal(call(name, args, false).StructuredContent)
		if !bytes.Contains(data, []byte(updatedIcon)) {
			t.Fatalf("%s omitted updated service icon: %s", name, data)
		}
	}
	scopes.Store("nori:read nori:write")
	call("update_service", map[string]any{"service_id": inventory.ID, "icon_url": ""}, false)
	data, _ := json.Marshal(call("get_service", inventoryArgs, false).StructuredContent)
	if !bytes.Contains(data, []byte(`"icon_url":""`)) {
		t.Fatalf("get_service did not return cleared icon: %s", data)
	}
	scopes.Store("nori:read")
	templateArgs := map[string]any{"service_id": templateService.ID}
	configJSON, _ := json.Marshal(call("get_service", templateArgs, false).StructuredContent)
	if !bytes.Contains(configJSON, []byte(`\"blue_green\":true`)) {
		t.Fatalf("get_service omitted blue-green configuration: %s", configJSON)
	}
	previewJSON, _ := json.Marshal(call("preview_service_template", templateArgs, false).StructuredContent)
	if !bytes.Contains(previewJSON, []byte("Switch traffic")) || !bytes.Contains(previewJSON, []byte("-router")) {
		t.Fatalf("preview_service_template omitted blue-green routing: %s", previewJSON)
	}
	call("update_service", map[string]any{"service_id": templateService.ID, "template_config": templateConfig}, true)
	call("get_service_environment", args, false)
	call("get_service_resources", args, false)
	call("get_instance_resources", map[string]any{}, false)
	call("get_instance_resource_history", map[string]any{"range": "24h"}, false)
	call("get_host_resource_alerts", map[string]any{}, false)
	call("update_host_resource_alerts", map[string]any{"cpu_warning_percent": 75}, true)
	call("update_service_resource_settings", map[string]any{"service_id": svc.ID, "usage_bytes": 10}, true)
	call("set_service_secret", map[string]any{"service_id": svc.ID, "key": "SECRET", "value": "forbidden"}, true)
	call("delete_service", args, true)
	scopes.Store("nori:read nori:secrets")
	res = call("get_service_environment", args, false)
	data, _ = json.Marshal(res)
	if bytes.Contains(data, []byte("unlisted")) || !bytes.Contains(data, []byte("[REDACTED]")) {
		t.Fatal("environment must only expose placeholders")
	}
	scopes.Store("nori:read nori:write")
	call("set_service_secret", map[string]any{"service_id": svc.ID, "key": "SECRET", "value": "forbidden"}, true)
	scopes.Store("nori:read nori:write nori:secrets")
	self, err := st.EnsureSelfService(ctx, "nginx:latest")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"delete_service", "start_service", "stop_service", "deploy_service"} {
		call(name, map[string]any{"service_id": self.ID}, true)
	}
	call("set_service_secret", map[string]any{"service_id": self.ID, "key": "SECRET", "value": "forbidden"}, true)
	call("get_service_environment", map[string]any{"service_id": self.ID}, true)
	call("update_service", map[string]any{"service_id": self.ID, "deploy_script": "echo unsafe"}, true)
	call("set_service_environment", map[string]any{"service_id": self.ID, "env_file": "A=B"}, true)
	call("set_service_environment", map[string]any{"service_id": svc.ID, "env_file": "NEW='[REDACTED]'"}, false)
	source := &store.Deployment{ServiceID: svc.ID, Status: store.DeploySuccess, TargetDigest: "sha256:" + strings.Repeat("a", 64)}
	if err := st.CreateDeployment(ctx, source); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateDeployment(ctx, &store.Deployment{ServiceID: svc.ID, Status: store.DeployFailed}); err != nil {
		t.Fatal(err)
	}
	rollbackArgs := map[string]any{"service_id": svc.ID, "deployment_id": source.ID}
	scopes.Store("nori:read")
	suggestion := call("get_service", args, false).StructuredContent.(map[string]any)["rollback_target"]
	if suggestion == nil || suggestion.(map[string]any)["TargetDigest"] != source.TargetDigest {
		t.Fatalf("rollback suggestion: %v", suggestion)
	}
	history, _ := json.Marshal(call("list_deployments", args, false).StructuredContent)
	if !bytes.Contains(history, []byte(`"can_rollback":true`)) || !bytes.Contains(history, []byte(`"can_rollback":false`)) {
		t.Fatalf("rollback eligibility: %s", history)
	}
	call("rollback_service", rollbackArgs, true)
	scopes.Store("nori:write")
	call("list_deployments", args, true)
	for _, id := range []int64{templateService.ID, self.ID, inventory.ID} {
		call("rollback_service", map[string]any{"service_id": id, "deployment_id": source.ID}, true)
	}
	call("rollback_service", map[string]any{"service_id": svc.ID, "deployment_id": d.ID}, true)
	result := call("rollback_service", rollbackArgs, false)
	var started struct {
		ID int64 `json:"deployment_id"`
	}
	payload, _ := json.Marshal(result.StructuredContent)
	if err := json.Unmarshal(payload, &started); err != nil {
		t.Fatal(err)
	}
	waitForRollback(t, s, started.ID, source)
	call("rollback_service", rollbackArgs, true)
	scopes.Store("nori:read nori:write")
	state, _ := json.Marshal(call("get_service", args, false).StructuredContent)
	if !bytes.Contains(state, []byte(`"rollback_active":true`)) {
		t.Fatalf("rollback state: %s", state)
	}
	call("delete_service", args, false)
	if _, err := st.GetService(ctx, svc.ID); err != store.ErrNotFound {
		t.Fatalf("not deleted: %v", err)
	}
}

func TestMCPTemplateConfigurationUsesSharedValidation(t *testing.T) {
	svc := &store.Service{Name: "api", WatchedImage: "ghcr.io/acme/api:latest", Policy: store.PolicyManual}
	config := json.RawMessage(`{"version":1,"internal_port":8080,"restart_policy":"always","health":{"command":"true","timeout_seconds":5}}`)
	if err := setMCPDeploymentTemplate(svc, string(store.DeploymentModeSingleContainer), config); err != nil {
		t.Fatal(err)
	}
	env := "PORT='[REDACTED]'\n"
	if err := validateMCPService(context.Background(), svc, &env); err != nil {
		t.Fatalf("valid template MCP input rejected: %v", err)
	}
	if svc.DeploymentMode != store.DeploymentModeSingleContainer || !strings.Contains(svc.TemplateConfig, `"internal_port":8080`) {
		t.Fatalf("template configuration was not normalized: %+v", svc)
	}
	if svc.DeployScript != "" {
		t.Fatalf("template service should not require a Custom script, got %q", svc.DeployScript)
	}
	if err := setMCPDeploymentTemplate(svc, string(store.DeploymentModeCustom), config); err == nil {
		t.Fatal("template configuration must not be accepted for Custom deployment mode")
	}

	if err := setMCPDeploymentTemplate(svc, string(store.DeploymentModePostgres), json.RawMessage(`{"version":1,"internal_port":8080,"restart_policy":"always","health":{"command":"true","timeout_seconds":5},"postgres":{"image":"postgres:latest"}}`)); err == nil {
		t.Fatal("mutable PostgreSQL image must be rejected through MCP too")
	}
}

// A short dotenv value occurring inside a container ID must not destroy the
// identifiers clients need to request logs, and get_container_logs must accept
// an exact container name resolved against the service's own containers.
func TestMCPContainerLogsIdentification(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "mcp-ident.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	app := &store.Service{Name: "abc-app", WatchedImage: "nginx", Policy: store.PolicyManual}
	if err := st.CreateService(ctx, app); err != nil {
		t.Fatal(err)
	}
	if err := st.SetEnvFile(ctx, app.ID, "TOKEN=abc"); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateService(ctx, &store.Service{Name: "other", WatchedImage: "nginx", Policy: store.PolicyManual}); err != nil {
		t.Fatal(err)
	}
	dk := &docker.Fake{
		Containers: map[string][]docker.Container{
			"abc-app": {
				{ID: "abc123fullid", Name: "abc-web", Image: "registry.example/abc-image:1", State: "running"},
				{ID: "worker456id", Name: "plain-worker", State: "running"},
			},
			"other": {{ID: "zzz999zzz", Name: "other-web", State: "running"}},
		},
		LogData: map[string]string{
			"abc123fullid": "hello abc world",
			"worker456id":  "worker log",
			"zzz999zzz":    "other log",
		},
	}
	s := &Server{store: st, docker: dk}
	handler := s.newMCPHandler()
	var scopes atomic.Value
	scopes.Store("nori:read")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(mcpauth.WithIdentity(r.Context(), mcpauth.Identity{ClientID: "test", Scope: scopes.Load().(string)})))
	}))
	defer srv.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(name string, args map[string]any) (*mcp.CallToolResult, bool) {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return res, res.IsError
	}

	res, isErr := call("get_service", map[string]any{"service_id": app.ID})
	if isErr {
		t.Fatalf("get_service: %+v", res)
	}
	containers := res.StructuredContent.(map[string]any)["containers"].([]any)
	first := containers[0].(map[string]any)
	if first["ID"] != "abc123fullid" || first["Name"] != "abc-web" {
		t.Fatalf("container identifiers redacted: %+v", first)
	}
	// The exemption covers only container ID/Name/Digest: other container
	// fields and the service itself stay redacted.
	if first["Image"] != "registry.example/[REDACTED]-image:1" {
		t.Fatalf("container image not redacted: %+v", first)
	}
	service := res.StructuredContent.(map[string]any)["service"].(map[string]any)
	if service["Name"] != "[REDACTED]-app" {
		t.Fatalf("service name not redacted: %+v", service)
	}

	res, isErr = call("get_container_logs", map[string]any{"service_id": app.ID, "container_name": "plain-worker"})
	if isErr {
		t.Fatalf("logs by container name: %+v", res)
	}
	if logs := res.StructuredContent.(map[string]any)["logs"]; logs != "worker log" {
		t.Fatalf("wrong container logs: %q", logs)
	}
	res, isErr = call("get_container_logs", map[string]any{"service_id": app.ID, "container_name": "abc-web"})
	if isErr {
		t.Fatalf("logs by redacted-value name: %+v", res)
	}
	logs := res.StructuredContent.(map[string]any)["logs"].(string)
	if strings.Contains(logs, "abc") || !strings.Contains(logs, "[REDACTED]") || !strings.Contains(logs, "hello") {
		t.Fatalf("logs by name exposed env value: %q", logs)
	}

	if _, isErr := call("get_container_logs", map[string]any{"service_id": app.ID, "container_name": "other-web", "container_id": "abc123fullid"}); !isErr {
		t.Fatal("foreign container name accepted")
	}
	if _, isErr := call("get_container_logs", map[string]any{"service_id": app.ID, "container_name": "no-such"}); !isErr {
		t.Fatal("unknown container name accepted")
	}
	if _, isErr := call("get_container_logs", map[string]any{"service_id": app.ID}); !isErr {
		t.Fatal("missing container identifier accepted")
	}
	res, isErr = call("get_container_logs", map[string]any{"service_id": app.ID, "container_id": "abc123fullid"})
	if isErr {
		t.Fatalf("logs by container id: %+v", res)
	}
	logs = res.StructuredContent.(map[string]any)["logs"].(string)
	if strings.Contains(logs, "abc") || !strings.Contains(logs, "[REDACTED]") {
		t.Fatalf("logs by id exposed env value: %q", logs)
	}
}

func TestValidateMCPService(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*store.Service)
	}{
		{"name", func(s *store.Service) { s.Name = "../bad" }},
		{"reserved", func(s *store.Service) { s.Name = store.SelfServiceName }},
		{"image", func(s *store.Service) { s.WatchedImage = "not an image" }},
		{"policy", func(s *store.Service) { s.Policy = "unknown" }},
		{"cron", func(s *store.Service) { s.Policy = store.PolicyScheduled; s.CronExpr = "bad" }},
		{"script", func(s *store.Service) { s.DeployScript = "if" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &store.Service{Name: "app", WatchedImage: "nginx", Policy: store.PolicyManual, DeployScript: "true"}
			tc.change(svc)
			if err := validateMCPService(context.Background(), svc, nil); err == nil {
				t.Fatal("accepted invalid config")
			}
		})
	}
}

// Mutate between the tool's initial snapshot and receipt of external log data.
type mcpUpdatingDocker struct {
	*docker.Fake
	beforeLogs func() error
}

func (d *mcpUpdatingDocker) Logs(ctx context.Context, id string, tail int) (io.ReadCloser, error) {
	if err := d.beforeLogs(); err != nil {
		return nil, err
	}
	return d.Fake.Logs(ctx, id, tail)
}
