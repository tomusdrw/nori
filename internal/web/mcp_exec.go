package web

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/distribution/reference"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"nori/internal/docker"
	"nori/internal/envfile"
	"nori/internal/mcpauth"
	"nori/internal/store"
)

const (
	mcpExecDefaultTimeoutSec = 30
	mcpExecMaxTimeoutSec     = 300
	mcpExecMaxReasonLen      = 500
	mcpExecMaxArgs           = 256
	mcpExecMaxArgvBytes      = 64 * 1024
)

type mcpExecContainer struct {
	ServiceID     int64    `json:"service_id" jsonschema:"Service ID owning the target container"`
	ContainerID   string   `json:"container_id,omitempty" jsonschema:"Container ID belonging to this service"`
	ContainerName string   `json:"container_name,omitempty" jsonschema:"Exact container name belonging to this service; takes precedence over container_id"`
	Command       []string `json:"command" jsonschema:"Command and arguments as an argv array executed directly without a shell"`
	TimeoutSec    int      `json:"timeout_sec,omitempty" jsonschema:"Execution timeout in seconds (defaults to 30, maximum 300)"`
	Confirm       bool     `json:"confirm" jsonschema:"Must be true to confirm execution inside the live service container"`
	Reason        string   `json:"reason" jsonschema:"Short non-empty audit reason describing why the command is being run"`
}

type mcpRunOneShot struct {
	ServiceID  int64    `json:"service_id" jsonschema:"Service ID for attribution, auditing, and watched_image matching"`
	Image      string   `json:"image" jsonschema:"Container image already present locally or matching the service watched_image"`
	Command    []string `json:"command" jsonschema:"Command and arguments as an argv array executed directly without a shell"`
	TimeoutSec int      `json:"timeout_sec,omitempty" jsonschema:"Execution timeout in seconds (defaults to 30, maximum 300)"`
	Confirm    bool     `json:"confirm" jsonschema:"Must be true to confirm running the one-shot container"`
	Reason     string   `json:"reason" jsonschema:"Short non-empty audit reason describing why the container is being run"`
}

func validateExecCommand(cmd []string) error {
	if len(cmd) == 0 {
		return errors.New("command must be a non-empty argv array")
	}
	if len(cmd) > mcpExecMaxArgs {
		return fmt.Errorf("command must have at most %d arguments", mcpExecMaxArgs)
	}
	if strings.TrimSpace(cmd[0]) == "" {
		return errors.New("command[0] must not be empty")
	}
	totalBytes := 0
	for i, arg := range cmd {
		if strings.ContainsRune(arg, '\x00') {
			return fmt.Errorf("command[%d] must not contain NUL bytes", i)
		}
		totalBytes += len(arg)
		if totalBytes > mcpExecMaxArgvBytes {
			return fmt.Errorf("command arguments must be at most %d bytes total", mcpExecMaxArgvBytes)
		}
	}
	return nil
}

func validateExecReason(raw string) (string, error) {
	reason := strings.TrimSpace(raw)
	if reason == "" {
		return "", errors.New("reason is required")
	}
	if len(reason) > mcpExecMaxReasonLen {
		return "", fmt.Errorf("reason must be at most %d bytes", mcpExecMaxReasonLen)
	}
	if strings.ContainsRune(reason, '\x00') {
		return "", errors.New("reason must not contain NUL bytes")
	}
	return reason, nil
}

func validateExecTimeout(sec int) (int, error) {
	if sec == 0 {
		return mcpExecDefaultTimeoutSec, nil
	}
	if sec < 0 || sec > mcpExecMaxTimeoutSec {
		return 0, fmt.Errorf("timeout_sec must be 1..%d", mcpExecMaxTimeoutSec)
	}
	return sec, nil
}

func validateContainerRef(name, id string) (ref string, byName bool, err error) {
	if name != "" {
		ref = name
		byName = true
	} else if id != "" {
		ref = id
		byName = false
	} else {
		return "", false, errors.New("container_id or container_name is required")
	}
	if len(ref) > 256 || strings.ContainsAny(ref, "/\x00") || strings.IndexFunc(ref, unicode.IsSpace) >= 0 {
		return "", false, errors.New("invalid container identifier")
	}
	return ref, byName, nil
}

func containerMatchesRef(id, name, ref string) bool {
	if ref == "" {
		return false
	}
	return id == ref || name == ref || (len(ref) >= 12 && strings.HasPrefix(id, ref))
}

func validateExecTargetOwnership(target docker.ExecTarget, svc *store.Service, ref string, byName bool, selfContainer string) error {
	if byName {
		if target.Name != ref {
			return errors.New("container does not belong to this service")
		}
	} else if target.ID != ref && !(len(ref) >= 12 && strings.HasPrefix(target.ID, ref)) {
		return errors.New("container does not belong to this service")
	}
	if svc.IsSelf || target.Labels[docker.ServiceLabel] == store.SelfServiceName {
		return errors.New("executing commands inside the managed Nori self-service container is forbidden")
	}
	if containerMatchesRef(target.ID, target.Name, selfContainer) {
		return errors.New("executing commands inside the Nori container is forbidden")
	}
	if target.Labels[docker.ServiceLabel] != svc.Name {
		return errors.New("container does not belong to this service")
	}
	if idLabel := target.Labels["nori.service-id"]; idLabel != "" && idLabel != strconv.FormatInt(svc.ID, 10) {
		return errors.New("container does not belong to this service")
	}
	if !target.Running || target.State != "running" {
		return errors.New("container is not running")
	}
	return nil
}

func normalizeImageRef(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 512 {
		return "", errors.New("image is required and must be at most 512 bytes")
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return "", errors.New("invalid image reference")
	}
	named, err := reference.ParseNormalizedNamed(trimmed)
	if err != nil {
		return "", errors.New("invalid image reference")
	}
	return reference.TagNameOnly(named).String(), nil
}

func redactCommand(cmd []string, r *envfile.Redactor) []string {
	out := make([]string, len(cmd))
	for i, arg := range cmd {
		out[i] = r.Redact(arg)
	}
	return out
}

func (s *Server) recordExecAudit(ctx context.Context, entry *store.ExecAudit) error {
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	log.Printf("WARNING: mcp %s client=%q service=%q service_id=%d target=%q command=%q reason=%q exit_code=%d timed_out=%t duration_ms=%d",
		entry.Tool, entry.ClientID, entry.ServiceName, entry.ServiceID, entry.Target,
		entry.Command, entry.Reason, entry.ExitCode, entry.TimedOut, entry.DurationMS)
	if err := s.store.RecordExecAudit(auditCtx, entry); err != nil {
		log.Printf("WARNING: mcp %s audit write failed service_id=%d: %v", entry.Tool, entry.ServiceID, err)
		return err
	}
	return nil
}

func formatExecResponse(res docker.ExecResult, redactor *envfile.Redactor) map[string]any {
	outVis := min(max(0, res.StdoutVisible), len(res.Stdout))
	errVis := min(max(0, res.StderrVisible), len(res.Stderr))
	stdout := redactor.Window(res.Stdout, 0, outVis)
	stderr := redactor.Window(res.Stderr, 0, errVis)
	truncated := res.Truncated
	if len(stdout) > mcpLogLimit {
		stdout = stdout[:mcpLogLimit]
		truncated = true
	}
	if len(stdout)+len(stderr) > mcpLogLimit {
		stderr = stderr[:mcpLogLimit-len(stdout)]
		truncated = true
	}
	return map[string]any{
		"exit_code":   res.ExitCode,
		"stdout":      stdout,
		"stderr":      stderr,
		"duration_ms": res.Duration.Milliseconds(),
		"truncated":   truncated,
	}
}

func (s *Server) finalizeExecResult(ctx context.Context, tool string, svc *store.Service, target string, cmd []string, reason string, timeoutSec int, previousMax int, startedAt time.Time, res docker.ExecResult, execErr error) (any, error) {
	refreshErr := s.refreshMCPRedactor(ctx)
	redactor := mcpLogRedactor(ctx)
	identity, _ := mcpauth.FromContext(ctx)
	timedOut := errors.Is(execErr, docker.ErrExecTimeout)
	exitCode := res.ExitCode
	errMsg := ""
	if execErr != nil {
		exitCode = -1
		if timedOut {
			if tool == "exec_container_command" {
				errMsg = fmt.Sprintf("command timed out after %ds (exec process may still be running in the container)", timeoutSec)
			} else {
				errMsg = fmt.Sprintf("command timed out after %ds", timeoutSec)
			}
		} else {
			errMsg = redactor.Redact(execErr.Error())
		}
	}
	auditEntry := &store.ExecAudit{
		ServiceID:   svc.ID,
		ServiceName: svc.Name,
		Tool:        tool,
		ClientID:    identity.ClientID,
		Target:      target,
		Command:     redactCommand(cmd, redactor),
		Reason:      redactor.Redact(reason),
		ExitCode:    exitCode,
		TimedOut:    timedOut,
		Truncated:   res.Truncated,
		Error:       errMsg,
		StartedAt:   startedAt,
		DurationMS:  res.Duration.Milliseconds(),
	}
	auditErr := s.recordExecAudit(ctx, auditEntry)
	if execErr != nil {
		if timedOut {
			return nil, errors.New(errMsg)
		}
		if tool == "run_one_shot" {
			return nil, errors.New("could not run one-shot container")
		}
		return nil, errors.New("could not execute command in container")
	}
	if refreshErr != nil {
		return nil, refreshErr
	}
	if res.Truncated && redactor.MaxLen > previousMax {
		return nil, errors.New("environment changed during command execution; retry")
	}
	if auditErr != nil {
		return nil, errors.New("could not record execution audit entry")
	}
	return formatExecResponse(res, redactor), nil
}

func (s *Server) addMCPExecTools(server *mcp.Server) {
	addNoriTool(s, server, "exec_container_command",
		"Execute a command directly (argv array, no shell) inside a running container belonging to the selected service for debugging or one-shot repairs. Runs as the container's default user without --privileged, extra env vars, or new mounts. Requires nori:write, confirm: true, and a non-empty reason. Every execution is recorded in the audit log and emits a warning. Output is capped at 256 KiB and known dotenv values are redacted.",
		mcpauth.ScopeWrite, func(ctx context.Context, in mcpExecContainer) (any, error) {
			if !in.Confirm {
				return nil, errors.New("confirm must be true")
			}
			reason, err := validateExecReason(in.Reason)
			if err != nil {
				return nil, err
			}
			if err := validateExecCommand(in.Command); err != nil {
				return nil, err
			}
			timeoutSec, err := validateExecTimeout(in.TimeoutSec)
			if err != nil {
				return nil, err
			}
			ref, byName, err := validateContainerRef(in.ContainerName, in.ContainerID)
			if err != nil {
				return nil, err
			}
			svc, err := s.mcpService(ctx, in.ServiceID, true)
			if err != nil {
				return nil, err
			}
			if svc.ManuallyStopped {
				return nil, errors.New("service is manually stopped")
			}
			inspectCtx, inspectCancel := context.WithTimeout(ctx, 10*time.Second)
			target, err := s.docker.InspectContainerForExec(inspectCtx, ref)
			inspectCancel()
			if err != nil {
				return nil, errors.New("container not found or could not be inspected")
			}
			if err := validateExecTargetOwnership(target, svc, ref, byName, s.selfContainer); err != nil {
				return nil, err
			}
			previousMax := mcpLogRedactor(ctx).MaxLen
			startedAt := time.Now().UTC()
			runCtx, runCancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
			defer runCancel()
			res, execErr := s.docker.ExecContainer(runCtx, docker.ExecRequest{
				ContainerID: target.ID,
				User:        target.User,
				Command:     append([]string(nil), in.Command...),
				OutputLimit: mcpLogLimit,
				Lookahead:   max(1, previousMax),
			})
			targetLabel := target.Name
			if targetLabel == "" {
				targetLabel = target.ID
			}
			return s.finalizeExecResult(ctx, "exec_container_command", svc, targetLabel, in.Command, reason, timeoutSec, previousMax, startedAt, res, execErr)
		})

	addNoriTool(s, server, "run_one_shot",
		"Run an ephemeral hardened container (--rm, --network none, --read-only, --user 1000:1000, --cap-drop ALL, --security-opt no-new-privileges, --memory 512m, --pids-limit 64, no mounts, no service environment) using an argv array without a shell. Only locally present images or the service's watched_image are allowed. Requires nori:write, confirm: true, and a non-empty reason. Every execution is recorded in the audit log and emits a warning. Output is capped at 256 KiB and known dotenv values are redacted.",
		mcpauth.ScopeWrite, func(ctx context.Context, in mcpRunOneShot) (any, error) {
			if !in.Confirm {
				return nil, errors.New("confirm must be true")
			}
			reason, err := validateExecReason(in.Reason)
			if err != nil {
				return nil, err
			}
			if err := validateExecCommand(in.Command); err != nil {
				return nil, err
			}
			timeoutSec, err := validateExecTimeout(in.TimeoutSec)
			if err != nil {
				return nil, err
			}
			image, err := normalizeImageRef(in.Image)
			if err != nil {
				return nil, err
			}
			svc, err := s.mcpService(ctx, in.ServiceID, true)
			if err != nil {
				return nil, err
			}
			checkCtx, checkCancel := context.WithTimeout(ctx, 10*time.Second)
			exists, err := s.docker.ImageExistsLocally(checkCtx, image)
			checkCancel()
			if err != nil {
				return nil, errors.New("could not inspect local images")
			}
			execImage := image
			runCtx, runCancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
			defer runCancel()
			previousMax := mcpLogRedactor(ctx).MaxLen
			startedAt := time.Now().UTC()
			if !exists {
				watchedNorm := ""
				if svc.WatchedImage != "" {
					watchedNorm, _ = normalizeImageRef(svc.WatchedImage)
				}
				if watchedNorm == "" || watchedNorm != image {
					return nil, errors.New("image is not present locally and does not match the service watched_image")
				}
				if err := s.docker.Pull(runCtx, svc.WatchedImage); err != nil {
					if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
						err = fmt.Errorf("%w: %v", docker.ErrExecTimeout, runCtx.Err())
					}
					return s.finalizeExecResult(ctx, "run_one_shot", svc, svc.WatchedImage, in.Command, reason, timeoutSec, previousMax, startedAt, docker.ExecResult{Duration: time.Since(startedAt)}, err)
				}
				execImage = svc.WatchedImage
			}
			res, execErr := s.docker.RunOneShot(runCtx, docker.OneShotRequest{
				ServiceName: svc.Name,
				Image:       execImage,
				Command:     append([]string(nil), in.Command...),
				OutputLimit: mcpLogLimit,
				Lookahead:   max(1, previousMax),
			})
			return s.finalizeExecResult(ctx, "run_one_shot", svc, execImage, in.Command, reason, timeoutSec, previousMax, startedAt, res, execErr)
		})
}
