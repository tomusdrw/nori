package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"nori/internal/auth"
	"nori/internal/deploytemplate"
	"nori/internal/notify"
	"nori/internal/store"
)

func TestParseServiceFormReadsCompleteEnvFile(t *testing.T) {
	body := "name=app&watched_image=ghcr.io%2Fme%2Fapp%3Alatest&policy=manual&deploy_script=echo+ok&env_file=PORT%3D8080%0ASECRET%3D%22hello+world%22%0A"
	req := httptest.NewRequest("POST", "/services", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := req.ParseForm(); err != nil {
		t.Fatal(err)
	}
	form := parseServiceForm(req)
	if form.EnvFile != "PORT=8080\nSECRET=\"hello world\"\n" {
		t.Fatalf("EnvFile = %q", form.EnvFile)
	}
}

func TestParseServiceFormReadsHealthURL(t *testing.T) {
	body := "name=app&watched_image=ghcr.io%2Fme%2Fapp%3Alatest&policy=manual&deploy_script=echo+ok&env_file=PORT%3D8080%0ASECRET%3D%22hello+world%22%0A&health_url=http%3A%2F%2Fexample.com%2Fhealth"
	req := httptest.NewRequest("POST", "/services", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := req.ParseForm(); err != nil {
		t.Fatal(err)
	}
	form := parseServiceForm(req)
	if form.HealthURL != "http://example.com/health" {
		t.Fatalf("HealthURL = %q", form.HealthURL)
	}
}

func TestParseServiceFormNormalizesCRLFDeployScript(t *testing.T) {
	// Browsers submit <textarea> content with CRLF newlines; the server
	// must store LF so Bash can parse the script.
	body := "name=app&watched_image=img&policy=manual&deploy_script=echo+ok%0D%0Afor+i+in+1+2%3B+do%0D%0A++echo+%24i%0D%0Adone&env_file=PORT%3D8080%0D%0A"
	req := httptest.NewRequest("POST", "/services", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := req.ParseForm(); err != nil {
		t.Fatal(err)
	}
	form := parseServiceForm(req)
	if strings.Contains(form.DeployScript, "\r") {
		t.Fatalf("DeployScript still contains CR: %q", form.DeployScript)
	}
	if form.DeployScript != "echo ok\nfor i in 1 2; do\n  echo $i\ndone" {
		t.Fatalf("DeployScript = %q", form.DeployScript)
	}
	if strings.Contains(form.EnvFile, "\r") {
		t.Fatalf("EnvFile still contains CR: %q", form.EnvFile)
	}
}

func TestValidateServiceFormRejectsInvalidBash(t *testing.T) {
	form := ServiceFormData{EnvFile: "PORT=8080\n", DeployScript: "if true; then\n  echo broken"}
	err := validateServiceForm(context.Background(), form)
	if err == nil || !strings.Contains(err.Error(), "deploy script") {
		t.Fatalf("expected deploy script validation error, got %v", err)
	}
}

func TestValidateServiceFormRejectsInvalidDotenv(t *testing.T) {
	form := ServiceFormData{EnvFile: "NOT VALID", DeployScript: "echo ok"}
	err := validateServiceForm(context.Background(), form)
	if err == nil || !strings.Contains(err.Error(), "environment file") {
		t.Fatalf("expected environment file validation error, got %v", err)
	}
}

func TestValidateServiceFormRejectsInvalidHealthURL(t *testing.T) {
	form := ServiceFormData{EnvFile: "PORT=8080\n", DeployScript: "echo ok", HealthURL: "ftp://bad"}
	err := validateServiceForm(context.Background(), form)
	if err == nil || !strings.Contains(err.Error(), "health URL") {
		t.Fatalf("expected health URL validation error, got %v", err)
	}
}

func TestTemplateServiceFormUsesStructuredConfigWithoutRequiringBash(t *testing.T) {
	values := url.Values{
		"name":            {"api"},
		"watched_image":   {"ghcr.io/acme/api:latest"},
		"policy":          {"manual"},
		"deployment_mode": {"single_container"},
		"template_config": {`{"version":1,"internal_port":8080,"restart_policy":"always","health":{"command":"true","timeout_seconds":5}}`},
		"env_file":        {"PORT=8080\n"},
	}
	req := httptest.NewRequest("POST", "/services", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := req.ParseForm(); err != nil {
		t.Fatal(err)
	}
	form := parseServiceForm(req)
	if form.DeploymentMode != "single_container" {
		t.Fatalf("DeploymentMode = %q", form.DeploymentMode)
	}
	if err := validateServiceForm(context.Background(), form); err != nil {
		t.Fatalf("template form validation: %v", err)
	}
}

func TestValidateServiceFormRejectsInvalidTemplateServiceName(t *testing.T) {
	form := ServiceFormData{
		Name:           strings.Repeat("a", 64),
		EnvFile:        "PORT=8080\n",
		DeploymentMode: "single_container",
		TemplateConfig: `{"version":1,"internal_port":8080,"restart_policy":"always","health":{"command":"true","timeout_seconds":5}}`,
	}
	if err := validateServiceForm(context.Background(), form); err == nil || !strings.Contains(err.Error(), "template service name") {
		t.Fatalf("expected template service name validation error, got %v", err)
	}
}

func TestTemplateServiceFormRejectsInvalidConfigBeforeSaving(t *testing.T) {
	form := ServiceFormData{
		EnvFile:        "PORT=8080\n",
		DeploymentMode: "postgres",
		TemplateConfig: `{"version":1,"internal_port":8080,"restart_policy":"always","health":{"command":"true","timeout_seconds":5},"postgres":{"image":"postgres:latest"}}`,
	}
	err := validateServiceForm(context.Background(), form)
	if err == nil || !strings.Contains(err.Error(), "template configuration") {
		t.Fatalf("expected template configuration validation error, got %v", err)
	}
}

func TestRenderTemplateAsCustomScriptKeepsSecretsOutOfTheGeneratedScript(t *testing.T) {
	svc := &store.Service{
		ID: 1, Name: "api", WatchedImage: "ghcr.io/acme/api:latest",
		DeploymentMode: store.DeploymentModeSingleContainer,
		TemplateConfig: `{"version":1,"internal_port":8080,"restart_policy":"always","health":{"command":"true","timeout_seconds":5}}`,
	}
	script, err := renderTemplateAsCustomScript(svc)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, "$ENV_FILE") || strings.Contains(script, "s3cret") {
		t.Fatalf("generated script must use the secret-safe env-file boundary: %q", script)
	}
}

func TestDashboardCreatesTemplateServiceWithValidatedStructuredConfiguration(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "dashboard-template.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	values := url.Values{
		"name":                   {"api"},
		"watched_image":          {"ghcr.io/acme/api:latest"},
		"policy":                 {"manual"},
		"deployment_mode":        {"single_container"},
		"template_config_single": {`{"version":1,"internal_port":8080,"restart_policy":"always","health":{"command":"true","timeout_seconds":5}}`},
		"env_file":               {"PORT=8080\n"},
	}
	req := httptest.NewRequest(http.MethodPost, "/services", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	(&Server{store: st}).handleServiceCreate(response, req)
	if response.Code != http.StatusSeeOther {
		t.Fatalf("create status = %d, body = %q", response.Code, response.Body.String())
	}
	svc, err := st.GetServiceByName(context.Background(), "api")
	if err != nil {
		t.Fatal(err)
	}
	if svc.DeploymentMode != store.DeploymentModeSingleContainer || !strings.Contains(svc.TemplateConfig, `"restart_policy":"always"`) {
		t.Fatalf("dashboard did not persist the validated template contract: %+v", svc)
	}
}

func TestEditorValidationEndpointReturnsBashDiagnostic(t *testing.T) {
	body := "kind=bash&content=if+true%3B+then%0A++echo+broken"
	req := httptest.NewRequest("POST", "/validate/editor", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	(&Server{}).handleEditorValidate(rr, req)

	var result editorValidation
	if err := json.NewDecoder(rr.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if result.Valid || result.Line == 0 || !strings.Contains(result.Message, "bash syntax") {
		t.Fatalf("unexpected validation result: %+v", result)
	}
}

func TestParseRoutingFormReadsConfiguredChannels(t *testing.T) {
	form := url.Values{
		"notify_twilio_down":            {"1"},
		"notify_telegram_deploy_failed": {"1"},
		"notify_telegram_success":       {"1"},
	}
	routing := parseRoutingForm(Channels{Twilio: true, Telegram: true}, form)
	if !routing.Allowed(notify.ChannelTwilio, notify.KindDown) {
		t.Error("twilio/down must be on")
	}
	if routing.Allowed(notify.ChannelTwilio, notify.KindRecovered) {
		t.Error("absent twilio/recovered checkbox means off")
	}
	if routing.Allowed(notify.ChannelTelegram, notify.KindDown) {
		t.Error("absent telegram/down checkbox means off")
	}
	if !routing.Allowed(notify.ChannelTelegram, notify.KindDeployFailed) {
		t.Error("telegram/deploy_failed must be on independently of down")
	}
	if !routing.Allowed(notify.ChannelTelegram, notify.KindSuccess) {
		t.Error("telegram/success must be on")
	}
}

func TestParseRoutingFormOmitsUnconfiguredChannels(t *testing.T) {
	form := url.Values{"notify_telegram_down": {"1"}}
	routing := parseRoutingForm(Channels{Twilio: false, Telegram: true}, form)
	if _, ok := routing[notify.ChannelTwilio]; ok {
		t.Error("unconfigured channels must get no table entry, so they default on once configured")
	}
	if !routing.Allowed(notify.ChannelTelegram, notify.KindDown) {
		t.Error("configured channel checkbox must be read")
	}
}

func TestParseRoutingFormEmptyMeansAllOff(t *testing.T) {
	routing := parseRoutingForm(Channels{Twilio: true, Telegram: false}, url.Values{})
	for _, kind := range notify.Kinds {
		if routing.Allowed(notify.ChannelTwilio, kind) {
			t.Errorf("empty form must leave %s off", kind)
		}
	}
}

func TestParseServiceFormStructuredSingleContainer(t *testing.T) {
	values := url.Values{
		"name":                 {"api"},
		"watched_image":        {"ghcr.io/acme/api:latest"},
		"policy":               {"manual"},
		"deployment_mode":      {"single_container"},
		"template_config_mode": {"structured"},
		"tpl_internal_port":    {"8080"},
		"tpl_restart_policy":   {"unless-stopped"},
		"tpl_health_kind":      {"command"},
		"tpl_health_command":   {"curl -f http://localhost:8080/health"},
		"tpl_health_timeout":   {"30"},
		"tpl_volumes":          {"data:/var/lib/app\ncache:/tmp/cache"},
		"tpl_proxy_enabled":    {"1"},
		"tpl_proxy_network":    {"proxy"},
		"tpl_proxy_domain":     {"app.example"},
		"tpl_proxy_port":       {"8080"},
		"tpl_proxy_blue_green": {"1"},
		"env_file":             {"PORT=8080\n"},
	}
	req := httptest.NewRequest(http.MethodPost, "/services", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := req.ParseForm(); err != nil {
		t.Fatal(err)
	}
	form := parseServiceForm(req)
	if form.TemplateError != "" {
		t.Fatalf("unexpected TemplateError: %q", form.TemplateError)
	}
	if err := validateServiceForm(context.Background(), form); err != nil {
		t.Fatalf("structured single_container validation failed: %v (json=%s)", err, form.TemplateConfig)
	}
	roundTrip := parseTemplateFormData(form.TemplateConfig)
	if roundTrip.ParseError || roundTrip.InternalPort != "8080" || roundTrip.HealthKind != "command" || !roundTrip.ProxyEnabled || !roundTrip.ProxyBlueGreen || roundTrip.Volumes != "data:/var/lib/app\ncache:/tmp/cache" {
		t.Fatalf("round-trip mismatch: %+v", roundTrip)
	}
}

func TestParseServiceFormStructuredPostgres(t *testing.T) {
	values := url.Values{
		"name":                      {"billing"},
		"watched_image":             {"ghcr.io/acme/billing:1.0"},
		"policy":                    {"immediate"},
		"deployment_mode":           {"postgres"},
		"template_config_mode":      {"structured"},
		"tpl_internal_port":         {"3000"},
		"tpl_restart_policy":        {"always"},
		"tpl_health_kind":           {"url"},
		"tpl_health_url":            {"https://billing.example/health"},
		"tpl_health_timeout":        {"25"},
		"tpl_pg_image":              {"postgres:16.4"},
		"tpl_pg_database":           {"billing"},
		"tpl_pg_user":               {"billing_user"},
		"tpl_pg_password_env":       {"POSTGRES_PASSWORD"},
		"tpl_pg_connection_url_env": {"DATABASE_URL"},
		"tpl_pg_ready_timeout":      {"30"},
		"env_file":                  {"POSTGRES_PASSWORD=secret\nDATABASE_URL=postgres://billing_user:secret@billing-postgres:5432/billing\n"},
	}
	req := httptest.NewRequest(http.MethodPost, "/services", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := req.ParseForm(); err != nil {
		t.Fatal(err)
	}
	form := parseServiceForm(req)
	if form.TemplateError != "" {
		t.Fatalf("unexpected TemplateError: %q", form.TemplateError)
	}
	if err := validateServiceForm(context.Background(), form); err != nil {
		t.Fatalf("structured postgres validation failed: %v (json=%s)", err, form.TemplateConfig)
	}
	roundTrip := parseTemplateFormData(form.TemplateConfig)
	if roundTrip.PostgresImage != "postgres:16.4" || roundTrip.PostgresDatabase != "billing" || roundTrip.HealthKind != "url" {
		t.Fatalf("postgres round-trip mismatch: %+v", roundTrip)
	}
}

func TestParseServiceFormStructuredInvalidVolumePreservesInput(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "invalid-vol.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	values := url.Values{
		"name":                 {"api"},
		"watched_image":        {"ghcr.io/acme/api:latest"},
		"policy":               {"manual"},
		"deployment_mode":      {"single_container"},
		"template_config_mode": {"structured"},
		"tpl_internal_port":    {"8080"},
		"tpl_restart_policy":   {"unless-stopped"},
		"tpl_health_kind":      {"url"},
		"tpl_health_url":       {"https://app.example/health"},
		"tpl_health_timeout":   {"30"},
		"tpl_volumes":          {"badline"},
		"env_file":             {"PORT=8080\n"},
	}
	req := httptest.NewRequest(http.MethodPost, "/services", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := req.ParseForm(); err != nil {
		t.Fatal(err)
	}
	form := parseServiceForm(req)
	if !strings.Contains(form.TemplateError, "name:/container/path") {
		t.Fatalf("expected volume format error, got %q", form.TemplateError)
	}
	if form.TemplateForm.Volumes != "badline" {
		t.Fatalf("Volumes not preserved: %q", form.TemplateForm.Volumes)
	}
	hash, _ := auth.HashPassword("test")
	a, _ := auth.New(hash, make([]byte, 32))
	rr := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/services", strings.NewReader(values.Encode()))
	req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	(&Server{store: st, auth: a}).handleServiceCreate(rr, req2)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "name:/container/path") {
		t.Fatalf("expected form re-render with volume error, got status %d", rr.Code)
	}
}

func TestParseServiceFormLegacyRawJSONUnchanged(t *testing.T) {
	values := url.Values{
		"name":                 {"api"},
		"watched_image":        {"ghcr.io/acme/api:latest"},
		"policy":               {"manual"},
		"deployment_mode":      {"single_container"},
		"template_config_mode": {"json"},
		"template_config":      {`{"version":1,"internal_port":9090,"restart_policy":"always","health":{"command":"true","timeout_seconds":5}}`},
		"env_file":             {"PORT=9090\n"},
	}
	req := httptest.NewRequest(http.MethodPost, "/services", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := req.ParseForm(); err != nil {
		t.Fatal(err)
	}
	form := parseServiceForm(req)
	if form.TemplateError != "" {
		t.Fatalf("unexpected TemplateError: %q", form.TemplateError)
	}
	if !strings.Contains(form.TemplateConfig, `"internal_port":9090`) {
		t.Fatalf("expected raw JSON preserved, got %q", form.TemplateConfig)
	}
	if err := validateServiceForm(context.Background(), form); err != nil {
		t.Fatalf("raw JSON validation failed: %v", err)
	}
}

func TestParseTemplateFormDataMarksInvalidJSON(t *testing.T) {
	parsed := parseTemplateFormData("{bad")
	if !parsed.ParseError {
		t.Fatalf("expected ParseError=true for invalid JSON, got %+v", parsed)
	}
}

func TestServiceFormRendersStructuredTemplateFieldsAndTieredDisclosures(t *testing.T) {
	form := ServiceFormData{
		Name:               "billing",
		Policy:             "manual",
		DeploymentMode:     string(store.DeploymentModePostgres),
		TemplateConfigMode: "structured",
		TemplateForm:       defaultTemplateFormData(),
		PublishPoolEnabled: true,
		PublishPoolRange:   "18000–18049",
	}
	rr := httptest.NewRecorder()
	if err := ServiceFormPage(form, "csrf", true, "/services/billing", "").Render(context.Background(), rr); err != nil {
		t.Fatal(err)
	}
	body := rr.Body.String()
	for _, want := range []string{
		`name="template_config_mode"`,
		`name="tpl_internal_port"`,
		`name="tpl_health_kind"`,
		`name="tpl_pg_image"`,
		"Organization &amp; display",
		"Networking &amp; health",
		"Advanced: Preview &amp; Raw JSON",
		"Danger zone",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("service form missing %q", want)
		}
	}
	if strings.Contains(body, `<option value="none"`) {
		t.Errorf("tpl_health_kind must not offer an invalid 'none' option")
	}
}

func TestServiceFormSelfRendersHealthProbeWithoutPublishOrDanger(t *testing.T) {
	form := ServiceFormData{
		Name:         "nori",
		IsSelf:       true,
		WatchedImage: "ghcr.io/nori/nori:latest",
		Policy:       "manual",
		HealthURL:    "https://nori.example/healthz",
	}
	rr := httptest.NewRecorder()
	if err := ServiceFormPage(form, "csrf", true, "/services/nori", "").Render(context.Background(), rr); err != nil {
		t.Fatal(err)
	}
	body := rr.Body.String()
	for _, want := range []string{"Health probe", `name="health_url"`, "https://nori.example/healthz"} {
		if !strings.Contains(body, want) {
			t.Errorf("self service form missing %q", want)
		}
	}
	for _, unwanted := range []string{`name="publish_enabled"`, `name="deployment_mode"`, "Delete service"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("self service form should not contain %q", unwanted)
		}
	}
}

func TestTemplateFormCoversAllDeployTemplateConfigFields(t *testing.T) {
	original := deploytemplate.Config{
		Version:        1,
		InternalPort:   8080,
		RestartPolicy:  deploytemplate.RestartOnFailure,
		ServingNetwork: "edge",
		Proxy: &deploytemplate.ProxyConfig{
			Network:       "edge",
			Domain:        "app.example.com",
			Port:          8080,
			BlueGreen:     true,
			ACMECompanion: true,
		},
		Volumes: []deploytemplate.VolumeMount{
			{Name: "data", Target: "/var/lib/app"},
			{Name: "uploads", Target: "/srv/uploads"},
		},
		Health: deploytemplate.HealthCheck{
			Command:        "curl -f http://localhost:8080/health",
			TimeoutSeconds: 45,
		},
		Postgres: &deploytemplate.PostgresConfig{
			Image:               "postgres:17.2",
			Database:            "billing",
			User:                "billing_user",
			PasswordEnv:         "PG_PASS",
			ConnectionURLEnv:    "PG_URL",
			ReadyTimeoutSeconds: 40,
		},
	}
	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	parsed := parseTemplateFormData(string(raw))
	if parsed.ParseError {
		t.Fatalf("unexpected ParseError for valid config")
	}
	if !parsed.HasCustomPostgresDefaults() {
		t.Fatalf("expected HasCustomPostgresDefaults=true for custom postgres config")
	}
	if got := parsed.PostgresDefaultsSummary(); got != "postgres:17.2 · PG_URL" {
		t.Fatalf("PostgresDefaultsSummary = %q", got)
	}
	rebuiltJSON, err := buildTemplateConfigFromForm(string(store.DeploymentModePostgres), parsed)
	if err != nil {
		t.Fatalf("buildTemplateConfigFromForm: %v", err)
	}
	var rebuilt deploytemplate.Config
	if err := json.Unmarshal([]byte(rebuiltJSON), &rebuilt); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original, rebuilt) {
		t.Fatalf("structured template round-trip drifted:\nwant: %+v\ngot:  %+v", original, rebuilt)
	}
}

func TestServiceFormTemplateHealthURLErrorDoesNotOpenNetworkingDisclosure(t *testing.T) {
	form := ServiceFormData{
		Name:               "api",
		Policy:             "manual",
		DeploymentMode:     string(store.DeploymentModePostgres),
		TemplateConfigMode: "structured",
		TemplateForm:       defaultTemplateFormData(),
	}
	rr := httptest.NewRecorder()
	if err := ServiceFormPage(form, "csrf", true, "/services/api", `invalid health URL "bad"`).Render(context.Background(), rr); err != nil {
		t.Fatal(err)
	}
	body := rr.Body.String()
	if strings.Contains(body, `<details class="panel disclosure-panel" open><summary class="disclosure-summary"><span class="disclosure-title">Networking &amp; health</span>`) {
		t.Fatalf("template health URL error should not open Tier 2 Networking & health disclosure")
	}
	if !strings.Contains(body, "PostgreSQL defaults") {
		t.Fatalf("expected PostgreSQL defaults disclosure in postgres template mode")
	}
}
