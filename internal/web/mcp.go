package web

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/robfig/cron/v3"
	"nori/internal/deploytemplate"
	"nori/internal/docker"
	"nori/internal/envfile"
	"nori/internal/executor"
	"nori/internal/mcpauth"
	"nori/internal/store"
)

//go:embed nginx-proxy.md
var nginxProxyGuide string

//go:embed deployment-templates.md
var deploymentTemplateGuide string

const templateGuideHint = "Prefer a standard single_container or postgres template when it fits. Call get_deployment_template_guide for selection, configuration, and how to propose a missing reusable template in the Nori GitHub issues."

const nginxProxyGuideHint = "For HTTP services behind nginx-proxy, call get_nginx_proxy_guide for a managed blue-green template or a custom-script maintenance page."

const mcpLogLimit = 256 * 1024

type mcpID struct {
	ServiceID int64 `json:"service_id" jsonschema:"Service ID"`
}
type mcpCreate struct {
	IconURL              string          `json:"icon_url,omitempty" jsonschema:"Optional HTTPS image URL for the dashboard service icon. Do not include credentials or secrets."`
	Group                string          `json:"group,omitempty" jsonschema:"Dashboard group. Reuse a matching group from list_services or supply a new name. Omit or leave blank for Ungrouped."`
	Description          string          `json:"description,omitempty" jsonschema:"Describe the service purpose and deployment-specific context such as environment, domains, dependencies, persistent storage, and operational notes. Do not include secrets."`
	Name                 string          `json:"name"`
	WatchedImage         string          `json:"watched_image,omitempty" jsonschema:"Image reference to track. Omit for manual_script. Required for all other deployment modes."`
	DeployScript         string          `json:"deploy_script,omitempty"`
	DeploymentMode       string          `json:"deployment_mode,omitempty" jsonschema:"custom, manual_script, single_container, or postgres; defaults to custom"`
	TemplateConfig       json.RawMessage `json:"template_config,omitempty" jsonschema:"Required for template modes; structured non-secret deployment configuration. Set proxy.blue_green to true with a container-local health.command for readiness-gated nginx-proxy deployments. Set proxy.acme_companion to true to advertise proxy.domain for certificate renewal on that router."`
	Policy               string          `json:"policy,omitempty"`
	CronExpr             string          `json:"cron_expr,omitempty"`
	HealthURL            string          `json:"health_url,omitempty"`
	PublishEnabled       *bool           `json:"publish_enabled,omitempty" jsonschema:"Opt into exposing an HTTP port through Nori's reverse proxy from the configured publish port pool (check availability with get_publish_pool). Custom/manual scripts must attach the container to $NORI_PUBLISH_NETWORK and listen on 0.0.0.0:$NORI_PUBLISH_TARGET_PORT; managed templates attach automatically."`
	PublishContainerPort *int            `json:"publish_container_port,omitempty" jsonschema:"Container HTTP port (1..65535) to proxy to when publish_enabled is true. For single_container and postgres templates, omitting this defaults to template_config.internal_port."`
	PublishRequireAuth   *bool           `json:"publish_require_auth,omitempty" jsonschema:"Require Nori admin login on the published port (defaults to true). Set false only if the service handles its own authentication or requires unauthenticated access."`
	EnvFile              *string         `json:"env_file,omitempty" jsonschema:"Dotenv template: every value must be [REDACTED]; insert values with set_service_secret"`
}
type mcpUpdate struct {
	IconURL               *string          `json:"icon_url,omitempty" jsonschema:"HTTPS image URL for the dashboard service icon. Omit to preserve it or send an empty string to restore the default initial. Do not include credentials or secrets."`
	Group                 *string          `json:"group,omitempty" jsonschema:"Dashboard group. Omit to preserve the current group. Send an empty string or Ungrouped to return to the default group."`
	Description           *string          `json:"description,omitempty" jsonschema:"Keep the service purpose and deployment-specific context up to date. Do not include secrets. Omit to preserve; send an empty string to clear."`
	ServiceID             int64            `json:"service_id"`
	ExpectedConfigVersion int64            `json:"expected_config_version" jsonschema:"Configuration generation returned by get_service; required for updates"`
	WatchedImage          *string          `json:"watched_image,omitempty"`
	DeployScript          *string          `json:"deploy_script,omitempty"`
	DeploymentMode        *string          `json:"deployment_mode,omitempty" jsonschema:"custom, manual_script, single_container, or postgres"`
	TemplateConfig        *json.RawMessage `json:"template_config,omitempty" jsonschema:"Complete template configuration. Set proxy.blue_green to true with a container-local health.command for readiness-gated nginx-proxy deployments. Set proxy.acme_companion to true to advertise proxy.domain for certificate renewal on that router."`
	Policy                *string          `json:"policy,omitempty"`
	CronExpr              *string          `json:"cron_expr,omitempty"`
	HealthURL             *string          `json:"health_url,omitempty"`
	PublishEnabled        *bool            `json:"publish_enabled,omitempty" jsonschema:"Opt into exposing an HTTP port through Nori's reverse proxy from the configured publish port pool (check availability with get_publish_pool). Omit to preserve; set false to release the assigned port. Custom/manual scripts must attach to $NORI_PUBLISH_NETWORK and listen on 0.0.0.0:$NORI_PUBLISH_TARGET_PORT; managed templates attach automatically."`
	PublishContainerPort  *int             `json:"publish_container_port,omitempty" jsonschema:"Container HTTP port (1..65535) to proxy to when publish_enabled is true. Omit to preserve; for templates, 0 defaults to template_config.internal_port."`
	PublishRequireAuth    *bool            `json:"publish_require_auth,omitempty" jsonschema:"Require Nori admin login on the published port (defaults to true). Omit to preserve; set false only if the service handles its own authentication or requires unauthenticated access."`
	EnvFile               *string          `json:"env_file,omitempty" jsonschema:"Dotenv template: every value must be [REDACTED]; omitted keys are removed; insert values with set_service_secret"`
}
type mcpHistory struct {
	ServiceID int64 `json:"service_id"`
	Limit     int   `json:"limit,omitempty" jsonschema:"Maximum deployments, defaults to 20, at most 100"`
}
type mcpRollback struct {
	ServiceID    int64 `json:"service_id"`
	DeploymentID int64 `json:"deployment_id" jsonschema:"ID from get_service.rollback_target or a list_deployments entry with can_rollback=true"`
}
type mcpDeployment struct {
	DeploymentID int64 `json:"deployment_id"`
	IncludeLogs  bool  `json:"include_logs,omitempty" jsonschema:"Include logs with known dotenv values redacted"`
}
type mcpLogs struct {
	ServiceID     int64  `json:"service_id"`
	ContainerID   string `json:"container_id,omitempty" jsonschema:"Container ID belonging to this service, as returned by get_service"`
	ContainerName string `json:"container_name,omitempty" jsonschema:"Exact container name belonging to this service; takes precedence over container_id"`
	Tail          int    `json:"tail,omitempty" jsonschema:"Lines, defaults to 100, maximum 1000"`
}
type mcpSecret struct {
	ServiceID             int64  `json:"service_id"`
	ExpectedConfigVersion int64  `json:"expected_config_version" jsonschema:"Configuration generation returned by get_service; required for updates"`
	Key                   string `json:"key" jsonschema:"Environment variable name already declared in the service configuration"`
	Value                 string `json:"value" jsonschema:"Literal secret value; never returned"`
}

type mcpEnv struct {
	ServiceID             int64  `json:"service_id"`
	ExpectedConfigVersion int64  `json:"expected_config_version" jsonschema:"Configuration generation returned by get_service; required for updates"`
	EnvFile               string `json:"env_file" jsonschema:"Replacement dotenv template: every value must be [REDACTED]; existing values are preserved by name"`
}

// addNoriTool puts authorization before all tool side effects. The OAuth HTTP
// middleware supplies the authenticated principal on every stateless request.
func addNoriTool[I any](s *Server, server *mcp.Server, name, description, scope string, run func(context.Context, I) (any, error)) {
	tool := &mcp.Tool{Name: name, Description: description, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: scope == mcpauth.ScopeRead}}
	if name == "create_service" || name == "update_service" {
		// The template parser consumes the original JSON object. The default
		// schema inference treats RawMessage as a slice of bytes.
		schema, err := jsonschema.For[I](&jsonschema.ForOptions{
			TypeSchemas: map[reflect.Type]*jsonschema.Schema{
				reflect.TypeFor[json.RawMessage](): {Types: []string{"object", "null"}},
			},
		})
		if err != nil {
			panic(err)
		}
		tool.InputSchema = schema
	}
	mcp.AddTool(server, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in I) (*mcp.CallToolResult, any, error) {
		if err := mcpauth.RequireScope(ctx, scope); err != nil {
			return nil, nil, err
		}
		redactor, err := s.mcpRedactor(ctx)
		if err != nil {
			return nil, nil, errors.New("could not safely read environment values for redaction")
		}
		ctx = context.WithValue(ctx, mcpRedactorKey{}, redactor)
		out, err := run(ctx, in)
		if scope == mcpauth.ScopeWrite {
			identity, _ := mcpauth.FromContext(ctx)
			var serviceID int64
			switch v := any(in).(type) {
			case mcpID:
				serviceID = v.ServiceID
			case mcpRollback:
				serviceID = v.ServiceID
			case mcpUpdate:
				serviceID = v.ServiceID
			case mcpEnv:
				serviceID = v.ServiceID
			case mcpSecret:
				serviceID = v.ServiceID
			case mcpBackupUpdate:
				serviceID = v.ServiceID
			case mcpBackupJob:
				serviceID = v.ServiceID
			case mcpResourceUpdate:
				serviceID = v.ServiceID
			case mcpApplyConfigRevision:
				serviceID = v.ServiceID
			case mcpExecContainer:
				serviceID = v.ServiceID
			case mcpRunOneShot:
				serviceID = v.ServiceID
			}
			log.Printf("mcp: client=%q tool=%s service_id=%d success=%t", identity.ClientID, name, serviceID, err == nil)
		}
		if refreshErr := s.refreshMCPRedactor(ctx); refreshErr != nil {
			return nil, nil, refreshErr
		}
		if err != nil {
			return nil, nil, errors.New(redactor.Redact(err.Error()))
		}
		// Dotenv templates contain fixed placeholders. Recovery keys are explicitly
		// retrieved with a dedicated OAuth scope and must remain byte-exact.
		revision, isRevision := any(in).(mcpConfigRevision)
		switch name {
		case "get_nginx_proxy_guide", "get_deployment_template_guide":
			// Static embedded documentation. Preserve examples even if a dotenv
			// value coincides with a sample port, command, or HTTP status code.
			return nil, out, nil
		case "get_service_environment", "get_backup_recovery_key", "get_backup_archive_download", "get_backup_archive_upload", "prepare_backup_restore":
			return nil, out, nil
		}
		if isRevision && revision.Kind == "env" {
			return nil, out, nil
		}
		// Redact decoded strings, not serialized JSON: quotes/newlines in secrets
		// must match in both the SDK's text and structured response representations.
		data, err := json.Marshal(out)
		if err != nil {
			return nil, nil, errors.New("could not encode tool result")
		}
		var safe any
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		if err := decoder.Decode(&safe); err != nil {
			return nil, nil, errors.New("could not encode tool result")
		}
		if name == "list_remote_backups" {
			result := safe.(map[string]any)
			result["keys"] = redactMCPResult(result["keys"], redactor, false)
			return nil, result, nil
		}
		return nil, redactMCPResult(safe, redactor, name == "get_deployment" || name == "get_container_logs" || name == "exec_container_command" || name == "run_one_shot"), nil
	})
}

func (s *Server) newMCPHandler() http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "nori", Version: "1.0.0"}, &mcp.ServerOptions{
		Instructions: "When creating or updating a service, use its optional description to explain the service's purpose and relevant deployment-specific information, such as its environment, domains, dependencies, persistent storage, and operational notes. Keep it accurate as deployments change, preserve relevant existing context, and never include secrets or credentials. Dashboard groups are for organizing services. Honor the user's group choice. Otherwise use list_services to find established group names and match services that belong to the same application, stack, project, or environment when the relationship is clear. For example, place an application's API and worker together. A shared image or container network alone is insufficient. Reuse the exact existing name where possible. Leave unrelated or ambiguous services in Ungrouped, preserve existing assignments unless a move is intended, and never include secrets in a group name. For exposing a service's HTTP UI or API through Nori's port pool, call get_publish_pool first to check whether publishing is configured and ports are available; set publish_enabled and publish_container_port on create_service/update_service (publish_require_auth defaults to true). Managed templates join the publish network automatically; custom/manual scripts receive NORI_PUBLISH_NETWORK, NORI_PUBLISH_PORT, and NORI_PUBLISH_TARGET_PORT and should attach the container to $NORI_PUBLISH_NETWORK and listen on 0.0.0.0:$NORI_PUBLISH_TARGET_PORT. " + mcpBackupInstructions + " " + templateGuideHint + " " + nginxProxyGuideHint,
	})
	addNoriTool(s, server, "get_nginx_proxy_guide", "Read setup examples for managed blue-green deployments and HTTPS maintenance pages on an external nginx-proxy for custom-script services.", mcpauth.ScopeRead, func(context.Context, struct{}) (any, error) {
		return map[string]string{"guide": nginxProxyGuide}, nil
	})
	addNoriTool(s, server, "get_deployment_template_guide", "Choose a standard deployment template, configure and preview it, or propose a missing template for a reusable deployment pattern.", mcpauth.ScopeRead, func(context.Context, struct{}) (any, error) {
		return map[string]string{"guide": deploymentTemplateGuide}, nil
	})
	s.addMCPBackupTools(server)
	s.addMCPBackupAdministration(server)
	s.addMCPBackupRecovery(server)
	s.addMCPServiceDiagnostics(server)
	s.addMCPExecTools(server)
	addNoriTool(s, server, "get_publish_pool", "Inspect Nori's pre-registered HTTP publish port pool, shared publish network, available capacity, and current per-service port assignments. Services that opt in via publish_enabled receive a persistent HTTP reverse-proxy port routed over the publish network; custom deploy scripts receive NORI_PUBLISH_NETWORK, NORI_PUBLISH_PORT, and NORI_PUBLISH_TARGET_PORT.", mcpauth.ScopeRead, func(ctx context.Context, _ struct{}) (any, error) {
		if s.publisher == nil {
			return s.publishPoolSnapshot(ctx), nil
		}
		return s.publisher.PoolSnapshot(ctx)
	})
	addNoriTool(s, server, "list_services", "List service configurations, rollback_active and manually_stopped state, dashboard group names, icon URLs, and publish settings without environment values.", mcpauth.ScopeRead, func(ctx context.Context, _ struct{}) (any, error) { return s.store.ListServices(ctx) })
	addNoriTool(s, server, "get_service", "Get a service configuration, including rollback_active, the suggested rollback_target from full history, manually_stopped, its dashboard icon URL, publish settings and live publish_status, and its containers; environment values are redacted except when they are substrings of container IDs, names or digests.", mcpauth.ScopeRead, func(ctx context.Context, in mcpID) (any, error) {
		svc, err := s.mcpService(ctx, in.ServiceID, false)
		if err != nil {
			return nil, err
		}
		containers, err := s.docker.ListByService(ctx, svc.Name)
		if err != nil {
			return nil, err
		}
		recent, err := s.store.ListDeploymentSummaries(ctx, svc.ID, 1)
		if err != nil {
			return nil, err
		}
		target, err := executor.PreviousImage(ctx, s.store, svc, recent)
		if err != nil {
			return nil, err
		}
		return map[string]any{"service": svc, "containers": containers, "publish_status": s.publishStatus(svc), "rollback_target": target}, nil
	})
	addNoriTool(s, server, "create_service", "Create a Custom-script, manual_script, or structured template service. manual_script runs only when explicitly requested and does not require a watched image. Template configuration never includes environment values. Optionally opt into Nori's HTTP publish port pool via publish_enabled and publish_container_port (see get_publish_pool). Review backups with get_service_backup_policy after creating a service with persistent data. "+templateGuideHint+" "+nginxProxyGuideHint, mcpauth.ScopeWrite, func(ctx context.Context, in mcpCreate) (any, error) {
		if in.Policy == "" {
			in.Policy = string(store.PolicyManual)
		}
		requireAuth := true
		if in.PublishRequireAuth != nil {
			requireAuth = *in.PublishRequireAuth
		}
		publishEnabled := in.PublishEnabled != nil && *in.PublishEnabled
		publishContainerPort := 0
		if in.PublishContainerPort != nil {
			publishContainerPort = *in.PublishContainerPort
		}
		svc := &store.Service{
			Name: in.Name, Description: in.Description, IconURL: in.IconURL, Group: in.Group,
			WatchedImage: in.WatchedImage, DeployScript: in.DeployScript, Policy: store.Policy(in.Policy),
			CronExpr: in.CronExpr, HealthURL: in.HealthURL,
			PublishEnabled: publishEnabled, PublishContainerPort: publishContainerPort, PublishRequireAuth: requireAuth,
		}
		if err := setMCPDeploymentTemplate(svc, in.DeploymentMode, in.TemplateConfig); err != nil {
			return nil, err
		}
		if err := normalizeServicePublishConfig(svc); err != nil {
			return nil, err
		}
		if err := validateMCPService(ctx, svc, in.EnvFile); err != nil {
			return nil, err
		}
		if err := s.store.SaveServiceConfigTemplate(ctx, svc, in.EnvFile, nil); err != nil {
			if errors.Is(err, store.ErrPublishPoolDisabled) || errors.Is(err, store.ErrPublishPoolExhausted) {
				return nil, err
			}
			return nil, errors.New("could not create service; check that its name is unique")
		}
		s.reconcilePublish(ctx)
		return svc, nil
	})
	addNoriTool(s, server, "update_service", "Update supplied service fields. Names are immutable and omitted fields are preserved. Selecting manual_script sets the policy to manual and clears the watched image and schedule. Review the backup policy when persistent storage changes. "+templateGuideHint+" "+nginxProxyGuideHint, mcpauth.ScopeWrite, func(ctx context.Context, in mcpUpdate) (any, error) {
		if in.ExpectedConfigVersion <= 0 {
			return nil, errors.New("expected_config_version is required")
		}
		svc, err := s.mcpService(ctx, in.ServiceID, true)
		if err != nil {
			return nil, err
		}
		expected := &store.Service{ID: svc.ID, Name: svc.Name, ConfigVersion: in.ExpectedConfigVersion}
		if in.Description != nil {
			svc.Description = *in.Description
		}
		if in.IconURL != nil {
			svc.IconURL = *in.IconURL
		}
		if in.Group != nil {
			svc.Group = *in.Group
		}
		if in.WatchedImage != nil {
			svc.WatchedImage = *in.WatchedImage
		}
		if in.DeployScript != nil {
			svc.DeployScript = *in.DeployScript
		}
		mode := ""
		if in.DeploymentMode != nil {
			mode = *in.DeploymentMode
		}
		var rawConfig json.RawMessage
		if in.TemplateConfig != nil {
			rawConfig = *in.TemplateConfig
		}
		if err := setMCPDeploymentTemplate(svc, mode, rawConfig); err != nil {
			return nil, err
		}
		if in.Policy != nil {
			svc.Policy = store.Policy(*in.Policy)
		} else if in.DeploymentMode != nil && svc.DeploymentMode == store.DeploymentModeManualScript {
			svc.Policy = store.PolicyManual
		}
		if in.CronExpr != nil {
			svc.CronExpr = *in.CronExpr
		}
		if in.HealthURL != nil {
			svc.HealthURL = *in.HealthURL
		}
		if in.PublishEnabled != nil {
			svc.PublishEnabled = *in.PublishEnabled
		}
		if in.PublishContainerPort != nil {
			svc.PublishContainerPort = *in.PublishContainerPort
		}
		if in.PublishRequireAuth != nil {
			svc.PublishRequireAuth = *in.PublishRequireAuth
		}
		if _, err := s.saveOrdinaryService(ctx, ordinaryWrite{Service: svc, Previous: expected, Environment: in.EnvFile, EnvironmentMode: templateEnvironment}); err != nil {
			if errors.Is(err, store.ErrServiceConflict) {
				return nil, errors.New("configuration changed; read it again and retry")
			}
			if errors.Is(err, errManualScriptPolicy) {
				return nil, errManualScriptPolicy
			}
			if errors.Is(err, errServiceIconURL) {
				return nil, errServiceIconURL
			}
			if errors.Is(err, store.ErrPublishPoolDisabled) || errors.Is(err, store.ErrPublishPoolExhausted) {
				return nil, err
			}
			var validationErr *ordinaryValidationError
			if errors.As(err, &validationErr) {
				return nil, errors.New("invalid service configuration; check the image, policy, schedule, script, health URL, publish settings, and environment format")
			}
			return nil, errors.New("could not update service")
		}
		return svc, nil
	})
	addNoriTool(s, server, "preview_service_template", "Preview the secret-free Docker actions and managed resources for a template service, including traffic switching and draining when proxy.blue_green is enabled.", mcpauth.ScopeRead, func(ctx context.Context, in mcpID) (any, error) {
		svc, err := s.mcpService(ctx, in.ServiceID, false)
		if err != nil {
			return nil, err
		}
		plan, err := templatePlan(svc)
		if err != nil {
			return nil, err
		}
		if plan == nil {
			return nil, errors.New("service does not use a structured deployment template")
		}
		return plan, nil
	})
	addNoriTool(s, server, "convert_service_to_custom", "Explicitly materialize a template as an inspectable Custom Bash script. This leaves structured template management.", mcpauth.ScopeWrite, func(ctx context.Context, in mcpID) (any, error) {
		svc, err := s.mcpService(ctx, in.ServiceID, true)
		if err != nil {
			return nil, err
		}
		script, err := renderTemplateAsCustomScript(svc)
		if err != nil {
			return nil, err
		}
		previous := *svc
		svc.DeployScript = script
		svc.DeploymentMode = store.DeploymentModeCustom
		svc.TemplateConfig = "{}"
		if err := s.store.SaveServiceConfigTemplate(ctx, svc, nil, &previous); err != nil {
			return nil, err
		}
		return svc, nil
	})
	for _, action := range []string{"delete", "start", "stop", "deploy"} {
		addNoriTool(s, server, action+"_service", map[string]string{
			"delete": "Delete service configuration and deployment history; does not remove containers.",
			"start":  "Start existing service containers and resume monitoring. Automatic deployments resume unless rollback_active is set.",
			"stop":   "Stop service containers and persist manually_stopped to suspend outage alerts, update startup checks, and automatic deployments until start_service or deploy_service.",
			"deploy": "Deploy the latest watched image or run a manual script asynchronously. Success clears rollback_active and resumes the configured policy. Use rollback_service for a previous image. Accepting the deployment resumes a manually stopped service and returns the deployment ID. Blue-green templates switch traffic after the candidate passes readiness checks.",
		}[action], mcpauth.ScopeWrite, func(ctx context.Context, in mcpID) (any, error) {
			svc, err := s.mcpService(ctx, in.ServiceID, true)
			if err != nil {
				return nil, err
			}
			switch action {
			case "delete":
				err = s.store.DeleteService(ctx, svc.ID)
				if err == nil {
					s.reconcilePublish(ctx)
				}
			case "start", "stop":
				_, err = s.controlContainers(ctx, svc, action == "stop")
			case "deploy":
				id, e := s.executor.Deploy(ctx, svc.ID, store.TriggerManual)
				if e != nil {
					return nil, errors.New("deployment could not start")
				}
				return map[string]any{"deployment_id": id}, nil
			}
			if err != nil {
				return nil, fmt.Errorf("could not %s service", action)
			}
			return map[string]any{"service_id": svc.ID, "success": true}, nil
		})
	}
	addNoriTool(s, server, "rollback_service", "Deploy a previous successful image from get_service.rollback_target or list_deployments (can_rollback=true). Uses the current environment and template or script. Scripts must honor the supplied image. No data restore. Acceptance resumes monitoring. Success pauses automatic and scheduled deploys until deploy_service succeeds. Returns a new deployment_id for get_deployment.", mcpauth.ScopeWrite, func(ctx context.Context, in mcpRollback) (any, error) {
		svc, err := s.mcpService(ctx, in.ServiceID, true)
		if err != nil {
			return nil, err
		}
		id, err := s.executor.Rollback(ctx, svc.ID, in.DeploymentID)
		if err != nil {
			return nil, rollbackError(err)
		}
		return map[string]any{"deployment_id": id}, nil
	})
	addNoriTool(s, server, "list_deployments", "Recent deployments, newest first, without logs. Use the ID of a previous image marked can_rollback with rollback_service. rollback_of identifies the original deployment.", mcpauth.ScopeRead, func(ctx context.Context, in mcpHistory) (any, error) {
		svc, err := s.mcpService(ctx, in.ServiceID, false)
		if err != nil {
			return nil, err
		}
		if in.Limit == 0 {
			in.Limit = 20
		}
		if in.Limit < 1 || in.Limit > 100 {
			return nil, errors.New("limit must be 1..100")
		}
		rows, err := s.store.ListDeploymentSummaries(ctx, in.ServiceID, in.Limit)
		if err != nil {
			return nil, err
		}
		type summary struct {
			*store.Deployment
			CanRollback bool `json:"can_rollback"`
		}
		result := make([]summary, 0, len(rows))
		for _, d := range rows {
			result = append(result, summary{d, executor.RollbackImage(svc, d, rows[0]) != ""})
		}
		return result, nil
	})
	addNoriTool(s, server, "get_deployment", "Deployment details; optional logs redact known dotenv values and are limited to 256 KiB.", mcpauth.ScopeRead, func(ctx context.Context, in mcpDeployment) (any, error) {
		if in.DeploymentID <= 0 {
			return nil, errors.New("invalid deployment_id")
		}
		limit := 0
		if in.IncludeLogs {
			limit = mcpLogLimit + max(1, mcpLogRedactor(ctx).MaxLen)
		}
		d, err := s.store.GetDeploymentWithLogLimit(ctx, in.DeploymentID, limit)
		if err != nil {
			return nil, err
		}
		if in.IncludeLogs {
			previousMax := mcpLogRedactor(ctx).MaxLen
			if err := s.refreshMCPRedactor(ctx); err != nil {
				return nil, err
			}
			if mcpLogRedactor(ctx).MaxLen > previousMax && len(d.Log) == limit {
				return nil, errors.New("environment changed during log read; retry")
			}
		}
		truncated := false
		if !in.IncludeLogs {
			d.Log = ""
		} else {
			truncated = len(d.Log) > mcpLogLimit
			d.Log = mcpLogRedactor(ctx).Window(d.Log, max(0, len(d.Log)-mcpLogLimit), len(d.Log))
			if len(d.Log) > mcpLogLimit {
				d.Log = d.Log[len(d.Log)-mcpLogLimit:]
				truncated = true
			}
		}
		return map[string]any{"deployment": d, "logs_truncated": truncated}, nil
	})
	addNoriTool(s, server, "get_container_logs", "Read bounded container logs with known dotenv values redacted. Identify the container with container_name or container_id. Maximum 1000 lines and 256 KiB.", mcpauth.ScopeRead, func(ctx context.Context, in mcpLogs) (any, error) {
		svc, err := s.mcpService(ctx, in.ServiceID, false)
		if err != nil {
			return nil, err
		}
		if in.Tail == 0 {
			in.Tail = 100
		}
		if in.Tail < 1 || in.Tail > 1000 {
			return nil, errors.New("tail must be 1..1000")
		}
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		cs, err := s.docker.ListByService(ctx, svc.Name)
		if err != nil {
			return nil, errors.New("could not list containers")
		}
		var id string
		switch {
		case in.ContainerName != "":
			for _, c := range cs {
				if c.Name == in.ContainerName {
					id = c.ID
					break
				}
			}
		case in.ContainerID != "":
			for _, c := range cs {
				if c.ID == in.ContainerID {
					id = c.ID
					break
				}
			}
		default:
			return nil, errors.New("container_id or container_name is required")
		}
		if id == "" {
			return nil, errors.New("container does not belong to this service")
		}
		rc, err := s.docker.Logs(ctx, id, in.Tail)
		if err != nil {
			return nil, errors.New("could not read container logs")
		}
		defer rc.Close()
		output, truncated, err := docker.ReadLogsBounded(rc, mcpLogLimit+max(1, mcpLogRedactor(ctx).MaxLen))
		if err != nil {
			return nil, errors.New("could not decode container logs")
		}
		previousMax := mcpLogRedactor(ctx).MaxLen
		if err := s.refreshMCPRedactor(ctx); err != nil {
			return nil, err
		}
		if truncated && mcpLogRedactor(ctx).MaxLen > previousMax {
			return nil, errors.New("environment changed during log read; retry")
		}
		truncated = truncated || len(output) > mcpLogLimit
		output = mcpLogRedactor(ctx).Window(output, 0, min(len(output), mcpLogLimit))
		if len(output) > mcpLogLimit {
			output = output[:mcpLogLimit]
			truncated = true
		}
		return map[string]any{"logs": output, "truncated": truncated}, nil
	})
	addNoriTool(s, server, "get_service_environment", "Read the service dotenv structure with [REDACTED] placeholders for all values. Comments are omitted. Never returns secrets.", mcpauth.ScopeRead, func(ctx context.Context, in mcpID) (any, error) {
		svc, err := s.mcpService(ctx, in.ServiceID, false)
		if err != nil {
			return nil, err
		}
		if svc.IsSelf {
			return nil, errors.New("managed self-service environment is unavailable through MCP")
		}
		env, err := s.store.GetEnvFile(ctx, svc.ID)
		if err != nil {
			return nil, errors.New("could not read environment")
		}
		template, err := envfile.Template(env)
		if err != nil {
			return nil, errors.New("could not read environment structure")
		}
		return map[string]any{"env_file": template}, nil
	})
	addNoriTool(s, server, "set_service_environment", "Replace the dotenv structure using [REDACTED] for every value. Preserves existing values by name; new keys start empty; omitted keys are removed. Use set_service_secret to insert values.", mcpauth.ScopeWrite, func(ctx context.Context, in mcpEnv) (any, error) {
		if in.ExpectedConfigVersion <= 0 {
			return nil, errors.New("expected_config_version is required")
		}
		svc, err := s.mcpService(ctx, in.ServiceID, true)
		if err != nil {
			return nil, err
		}
		in.EnvFile = executor.NormalizeNewlines(in.EnvFile)
		if len(in.EnvFile) > 128*1024 {
			return nil, errors.New("environment must be at most 128 KiB")
		}
		if _, err := envfile.ResolveTemplate("", in.EnvFile); err != nil {
			return nil, err
		}
		version, err := s.store.SetEnvTemplateAtVersion(ctx, svc.ID, in.ExpectedConfigVersion, in.EnvFile)
		if err != nil {
			if errors.Is(err, store.ErrServiceConflict) {
				return nil, errors.New("configuration changed; read it again and retry")
			}
			return nil, errors.New("could not save environment")
		}
		return map[string]any{"service_id": svc.ID, "config_version": version, "success": true}, nil
	})

	addNoriTool(s, server, "set_service_secret", "Set a literal value for an environment variable already declared in the service configuration. Write-only: never reads or returns values. Requires nori:write and nori:secrets.", mcpauth.ScopeWrite, func(ctx context.Context, in mcpSecret) (any, error) {
		if in.ExpectedConfigVersion <= 0 {
			return nil, errors.New("expected_config_version is required")
		}
		if err := mcpauth.RequireScope(ctx, mcpauth.ScopeSecrets); err != nil {
			return nil, err
		}
		svc, err := s.mcpService(ctx, in.ServiceID, true)
		if err != nil {
			return nil, err
		}
		if len(in.Value) > envfile.MaxSize {
			return nil, errors.New("environment value must be at most 128 KiB")
		}
		version, err := s.store.SetEnvSecretAtVersion(ctx, svc.ID, in.ExpectedConfigVersion, in.Key, in.Value)
		if err != nil {
			if errors.Is(err, store.ErrServiceConflict) {
				return nil, errors.New("configuration changed; read it again and retry")
			}
			return nil, errors.New("could not set secret; check the variable exists, its value is valid dotenv, and the environment is at most 128 KiB")
		}
		return map[string]any{"service_id": svc.ID, "config_version": version, "success": true}, nil
	})
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 1 << 20})
}

type mcpRedactorKey struct{}

func mcpLogRedactor(ctx context.Context) *envfile.Redactor {
	return ctx.Value(mcpRedactorKey{}).(*envfile.Redactor)
}

func (s *Server) refreshMCPRedactor(ctx context.Context) error {
	current, err := s.mcpRedactor(ctx)
	if err != nil {
		return errors.New("could not safely read environment values for redaction")
	}
	mcpLogRedactor(ctx).Merge(current)
	return nil
}

// Snapshot before mutations so deleted/replaced values cannot leak in a result.
// Include all services: scripts can print another service's environment.
func (s *Server) mcpRedactor(ctx context.Context) (*envfile.Redactor, error) {
	services, err := s.store.ListServices(ctx)
	if err != nil {
		return nil, err
	}
	r := &envfile.Redactor{}
	for _, svc := range services {
		content, err := s.store.GetEnvFile(ctx, svc.ID)
		if err != nil {
			return nil, err
		}
		if err := r.Add(content); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func redactMCPResult(value any, r *envfile.Redactor, logsRedacted bool) any {
	return redactMCPValue(value, r, logsRedacted, false)
}

func redactMCPValue(value any, r *envfile.Redactor, logsRedacted, containers bool) any {
	switch v := value.(type) {
	case string:
		return r.Redact(v)
	case []any:
		for i := range v {
			v[i] = redactMCPValue(v[i], r, logsRedacted, containers)
		}
	case map[string]any:
		for key := range v {
			// Logs have already been redacted with their truncation context.
			if logsRedacted && (key == "Log" || key == "logs" || key == "stdout" || key == "stderr") {
				continue
			}
			// Container IDs, names and digests are structural, not secret:
			// redacting them leaves clients unable to address the container in
			// get_container_logs, so they pass through verbatim. Accepted
			// trade-off: an env value that is a substring of an identifier
			// becomes visible inside get_service output.
			if containers && (key == "ID" || key == "Name" || key == "Digest") {
				continue
			}
			v[key] = redactMCPValue(v[key], r, logsRedacted, key == "containers")
		}
	}
	return value
}

func (s *Server) mcpService(ctx context.Context, id int64, mutation bool) (*store.Service, error) {
	if id <= 0 {
		return nil, errors.New("invalid service_id")
	}
	svc, err := s.store.GetService(ctx, id)
	if err != nil {
		return nil, err
	}
	if mutation && svc.IsSelf {
		return nil, errors.New("managed self-service cannot be changed through MCP; use instance settings")
	}
	return svc, nil
}

var errManualScriptPolicy = errors.New("manual_script requires policy to be manual")

var mcpServiceName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

func validateMCPService(ctx context.Context, svc *store.Service, env *string) error {
	mode, config, err := normalizedTemplateConfig(string(svc.DeploymentMode), svc.TemplateConfig)
	if err != nil {
		return fmt.Errorf("invalid template configuration: %w", err)
	}
	svc.DeploymentMode, svc.TemplateConfig = mode, config
	if (mode == store.DeploymentModeSingleContainer || mode == store.DeploymentModePostgres) && !deploytemplate.ValidServiceName(svc.Name) {
		return errors.New("template service name must match [A-Za-z0-9][A-Za-z0-9_.-]{0,62}")
	}
	return validateOrdinaryService(ctx, svc, env, true, true)
}

func validateOrdinaryService(ctx context.Context, svc *store.Service, env *string, template, validateName bool) error {
	if validateName && (!mcpServiceName.MatchString(svc.Name) || svc.Name == store.SelfServiceName) {
		return errors.New("invalid or reserved service name")
	}
	manualScript := svc.DeploymentMode == store.DeploymentModeManualScript
	if manualScript && svc.Policy != store.PolicyManual {
		return errManualScriptPolicy
	}
	if !manualScript || svc.WatchedImage != "" {
		if strings.TrimSpace(svc.WatchedImage) == "" || len(svc.WatchedImage) > 512 {
			return errors.New("watched_image is required and must be at most 512 bytes")
		}
		if _, err := reference.ParseNormalizedNamed(svc.WatchedImage); err != nil {
			return errors.New("invalid watched_image reference")
		}
	}
	switch svc.Policy {
	case store.PolicyManual, store.PolicyImmediate:
	case store.PolicyScheduled:
		if _, err := cron.ParseStandard(svc.CronExpr); err != nil {
			return errors.New("invalid cron expression")
		}
	default:
		return errors.New("policy must be manual, immediate or scheduled")
	}
	if svc.DeploymentMode == store.DeploymentModeCustom || manualScript {
		if strings.TrimSpace(svc.DeployScript) == "" || len(svc.DeployScript) > 128*1024 {
			return errors.New("deploy_script is required and must be at most 128 KiB")
		}
		svc.DeployScript = executor.NormalizeNewlines(svc.DeployScript)
	}
	form := serviceForm(svc)
	if env != nil {
		if len(*env) > 128*1024 {
			return errors.New("environment must be at most 128 KiB")
		}
		*env = executor.NormalizeNewlines(*env)
		if template {
			if _, err := envfile.ResolveTemplate("", *env); err != nil {
				return err
			}
		}
		form.EnvFile = *env
	}
	if err := validateServiceForm(ctx, form); err != nil {
		return err
	}
	return nil
}

func setMCPDeploymentTemplate(svc *store.Service, rawMode string, rawConfig json.RawMessage) error {
	mode := rawMode
	if mode == "" {
		mode = string(svc.DeploymentMode)
	}
	if mode == "" {
		mode = string(store.DeploymentModeCustom)
	}
	if rawConfig != nil && (store.DeploymentMode(mode) == store.DeploymentModeCustom || store.DeploymentMode(mode) == store.DeploymentModeManualScript) {
		return errors.New("template_config requires deployment_mode single_container or postgres")
	}
	persistedConfig := svc.TemplateConfig
	if rawConfig != nil {
		persistedConfig = string(rawConfig)
	}
	normalizedMode, normalizedConfig, err := normalizedTemplateConfig(mode, persistedConfig)
	if err != nil {
		return fmt.Errorf("invalid template configuration: %w", err)
	}
	svc.DeploymentMode, svc.TemplateConfig = normalizedMode, normalizedConfig
	return nil
}
