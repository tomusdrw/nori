package web

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"nori/internal/deploytemplate"
	"nori/internal/store"
)

// TemplateFormData holds the user-facing structured inputs for single_container
// and postgres deployment templates. It round-trips cleanly with
// deploytemplate.Config JSON while preserving invalid user edits on re-render.
type TemplateFormData struct {
	InternalPort             string
	RestartPolicy            string
	ServingNetwork           string
	HealthKind               string // "url" or "command"
	HealthURL                string
	HealthCommand            string
	HealthTimeout            string
	Volumes                  string // newline-separated name:/target
	ProxyEnabled             bool
	ProxyNetwork             string
	ProxyDomain              string
	ProxyPort                string
	ProxyBlueGreen           bool
	ProxyACMECompanion       bool
	PostgresImage            string
	PostgresDatabase         string
	PostgresUser             string
	PostgresPasswordEnv      string
	PostgresConnectionURLEnv string
	PostgresReadyTimeout     string
	ParseError               bool
}

func defaultTemplateFormData() TemplateFormData {
	return TemplateFormData{
		RestartPolicy:            string(deploytemplate.RestartUnlessStopped),
		HealthKind:               "url",
		HealthTimeout:            "30",
		PostgresImage:            "postgres:16.4",
		PostgresPasswordEnv:      "POSTGRES_PASSWORD",
		PostgresConnectionURLEnv: "DATABASE_URL",
		PostgresReadyTimeout:     "30",
	}
}

func parseTemplateFormData(raw string) TemplateFormData {
	f := defaultTemplateFormData()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return f
	}
	var cfg deploytemplate.Config
	if err := json.Unmarshal([]byte(trimmed), &cfg); err != nil {
		f.ParseError = true
		return f
	}
	if cfg.InternalPort > 0 {
		f.InternalPort = strconv.Itoa(cfg.InternalPort)
	}
	if cfg.RestartPolicy != "" {
		f.RestartPolicy = string(cfg.RestartPolicy)
	}
	f.ServingNetwork = cfg.ServingNetwork
	if cfg.Health.Command != "" {
		f.HealthKind = "command"
		f.HealthCommand = cfg.Health.Command
	} else {
		f.HealthKind = "url"
		f.HealthURL = cfg.Health.URL
	}
	if cfg.Health.TimeoutSeconds > 0 {
		f.HealthTimeout = strconv.Itoa(cfg.Health.TimeoutSeconds)
	}
	if len(cfg.Volumes) > 0 {
		lines := make([]string, 0, len(cfg.Volumes))
		for _, v := range cfg.Volumes {
			lines = append(lines, v.Name+":"+v.Target)
		}
		f.Volumes = strings.Join(lines, "\n")
	}
	if cfg.Proxy != nil {
		f.ProxyEnabled = true
		f.ProxyNetwork = cfg.Proxy.Network
		f.ProxyDomain = cfg.Proxy.Domain
		if cfg.Proxy.Port > 0 {
			f.ProxyPort = strconv.Itoa(cfg.Proxy.Port)
		}
		f.ProxyBlueGreen = cfg.Proxy.BlueGreen
		f.ProxyACMECompanion = cfg.Proxy.ACMECompanion
	}
	if cfg.Postgres != nil {
		if cfg.Postgres.Image != "" {
			f.PostgresImage = cfg.Postgres.Image
		}
		f.PostgresDatabase = cfg.Postgres.Database
		f.PostgresUser = cfg.Postgres.User
		if cfg.Postgres.PasswordEnv != "" {
			f.PostgresPasswordEnv = cfg.Postgres.PasswordEnv
		}
		if cfg.Postgres.ConnectionURLEnv != "" {
			f.PostgresConnectionURLEnv = cfg.Postgres.ConnectionURLEnv
		}
		if cfg.Postgres.ReadyTimeoutSeconds > 0 {
			f.PostgresReadyTimeout = strconv.Itoa(cfg.Postgres.ReadyTimeoutSeconds)
		}
	}
	return f
}

func (f TemplateFormData) HasNetworkOrVolumes() bool {
	return strings.TrimSpace(f.ServingNetwork) != "" || strings.TrimSpace(f.Volumes) != ""
}

func (f TemplateFormData) HasProxy() bool {
	return f.ProxyEnabled || strings.TrimSpace(f.ProxyDomain) != "" || strings.TrimSpace(f.ProxyNetwork) != ""
}

func (f TemplateFormData) NetworkVolumesSummary() string {
	var parts []string
	if net := strings.TrimSpace(f.ServingNetwork); net != "" {
		parts = append(parts, net)
	}
	volCount := 0
	for _, line := range strings.Split(f.Volumes, "\n") {
		if strings.TrimSpace(line) != "" {
			volCount++
		}
	}
	if volCount == 1 {
		parts = append(parts, "1 volume")
	} else if volCount > 1 {
		parts = append(parts, fmt.Sprintf("%d volumes", volCount))
	}
	if len(parts) == 0 {
		return "None"
	}
	return strings.Join(parts, " · ")
}

func (f TemplateFormData) ProxySummary() string {
	if !f.ProxyEnabled {
		return "Off"
	}
	domain := strings.TrimSpace(f.ProxyDomain)
	if domain == "" {
		domain = "Enabled"
	}
	if f.ProxyBlueGreen {
		return domain + " · blue-green"
	}
	return domain
}

func (f TemplateFormData) HasCustomPostgresDefaults() bool {
	def := defaultTemplateFormData()
	return strings.TrimSpace(f.PostgresImage) != def.PostgresImage ||
		strings.TrimSpace(f.PostgresPasswordEnv) != def.PostgresPasswordEnv ||
		strings.TrimSpace(f.PostgresConnectionURLEnv) != def.PostgresConnectionURLEnv ||
		strings.TrimSpace(f.PostgresReadyTimeout) != def.PostgresReadyTimeout
}

func (f TemplateFormData) PostgresDefaultsSummary() string {
	img := strings.TrimSpace(f.PostgresImage)
	if img == "" {
		img = "postgres:16.4"
	}
	urlEnv := strings.TrimSpace(f.PostgresConnectionURLEnv)
	if urlEnv == "" {
		urlEnv = "DATABASE_URL"
	}
	return img + " · " + urlEnv
}

func buildTemplateConfigFromForm(mode string, f TemplateFormData) (string, error) {
	cfg := deploytemplate.Config{
		Version:        1,
		RestartPolicy:  deploytemplate.RestartPolicy(strings.TrimSpace(f.RestartPolicy)),
		ServingNetwork: strings.TrimSpace(f.ServingNetwork),
	}
	if rawPort := strings.TrimSpace(f.InternalPort); rawPort != "" {
		port, err := strconv.Atoi(rawPort)
		if err != nil {
			return "", fmt.Errorf("internal port %q must be a number", rawPort)
		}
		cfg.InternalPort = port
	}
	if rawTimeout := strings.TrimSpace(f.HealthTimeout); rawTimeout != "" {
		timeout, err := strconv.Atoi(rawTimeout)
		if err != nil {
			return "", fmt.Errorf("health timeout %q must be a number", rawTimeout)
		}
		cfg.Health.TimeoutSeconds = timeout
	}
	if strings.TrimSpace(f.HealthKind) == "command" {
		cfg.Health.Command = strings.TrimSpace(f.HealthCommand)
	} else {
		cfg.Health.URL = strings.TrimSpace(f.HealthURL)
	}
	for _, line := range strings.Split(f.Volumes, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		name, target, ok := strings.Cut(line, ":")
		name = strings.TrimSpace(name)
		target = strings.TrimSpace(target)
		if !ok || name == "" || target == "" {
			return "", fmt.Errorf("volume %q must use name:/container/path format", line)
		}
		cfg.Volumes = append(cfg.Volumes, deploytemplate.VolumeMount{Name: name, Target: target})
	}
	if f.ProxyEnabled {
		proxyPort := cfg.InternalPort
		if rawProxyPort := strings.TrimSpace(f.ProxyPort); rawProxyPort != "" {
			p, err := strconv.Atoi(rawProxyPort)
			if err != nil {
				return "", fmt.Errorf("proxy port %q must be a number", rawProxyPort)
			}
			proxyPort = p
		}
		cfg.Proxy = &deploytemplate.ProxyConfig{
			Network:       strings.TrimSpace(f.ProxyNetwork),
			Domain:        strings.TrimSpace(f.ProxyDomain),
			Port:          proxyPort,
			BlueGreen:     f.ProxyBlueGreen,
			ACMECompanion: f.ProxyACMECompanion,
		}
	}
	if mode == string(store.DeploymentModePostgres) {
		readyTimeout := 0
		if rawReady := strings.TrimSpace(f.PostgresReadyTimeout); rawReady != "" {
			t, err := strconv.Atoi(rawReady)
			if err != nil {
				return "", fmt.Errorf("postgres ready timeout %q must be a number", rawReady)
			}
			readyTimeout = t
		}
		cfg.Postgres = &deploytemplate.PostgresConfig{
			Image:               strings.TrimSpace(f.PostgresImage),
			Database:            strings.TrimSpace(f.PostgresDatabase),
			User:                strings.TrimSpace(f.PostgresUser),
			PasswordEnv:         strings.TrimSpace(f.PostgresPasswordEnv),
			ConnectionURLEnv:    strings.TrimSpace(f.PostgresConnectionURLEnv),
			ReadyTimeoutSeconds: readyTimeout,
		}
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("encode template configuration: %w", err)
	}
	return string(encoded), nil
}

func normalizedTemplateConfig(rawMode, rawConfig string) (store.DeploymentMode, string, error) {
	mode := store.DeploymentMode(strings.TrimSpace(rawMode))
	if mode == "" {
		mode = store.DeploymentModeCustom
	}
	switch mode {
	case store.DeploymentModeCustom, store.DeploymentModeManualScript:
		return mode, "{}", nil
	case store.DeploymentModeSingleContainer, store.DeploymentModePostgres:
	default:
		return "", "", fmt.Errorf("unsupported deployment mode %q", rawMode)
	}
	config, err := deploytemplate.ParseConfig(deploytemplate.Mode(mode), rawConfig)
	if err != nil {
		return "", "", err
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		return "", "", fmt.Errorf("encode template configuration: %w", err)
	}
	return mode, string(encoded), nil
}

func templatePreview(svc *store.Service) (string, error) {
	plan, err := templatePlan(svc)
	if err != nil {
		return "", err
	}
	if plan == nil {
		return "", nil
	}
	return plan.Preview(), nil
}

func renderTemplateAsCustomScript(svc *store.Service) (string, error) {
	plan, err := templatePlan(svc)
	if err != nil {
		return "", err
	}
	if plan == nil {
		return "", fmt.Errorf("service already uses a Custom deployment script")
	}
	plan.Published = svc.PublishEnabled
	return plan.RenderCustomScript()
}

func templatePlan(svc *store.Service) (*deploytemplate.Plan, error) {
	mode, config, err := normalizedTemplateConfig(string(svc.DeploymentMode), svc.TemplateConfig)
	if err != nil {
		return nil, err
	}
	if mode == store.DeploymentModeCustom || mode == store.DeploymentModeManualScript {
		return nil, nil
	}
	parsed, err := deploytemplate.ParseConfig(deploytemplate.Mode(mode), config)
	if err != nil {
		return nil, err
	}
	targetImage := svc.WatchedImage
	if !strings.Contains(targetImage, "@sha256:") {
		targetImage += "@sha256:preview"
	}
	plan, err := deploytemplate.BuildPlan(deploytemplate.Input{
		ServiceID: svc.ID, ServiceName: svc.Name,
		TargetImage: targetImage, Config: parsed,
	})
	if err != nil {
		return nil, err
	}
	return &plan, nil
}
