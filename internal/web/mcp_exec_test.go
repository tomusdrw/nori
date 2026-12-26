package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"nori/internal/docker"
	"nori/internal/mcpauth"
	"nori/internal/store"
)

func mcpExitCode(t *testing.T, sc map[string]any) int64 {
	t.Helper()
	switch v := sc["exit_code"].(type) {
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			t.Fatalf("invalid exit_code number %q: %v", v, err)
		}
		return n
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	default:
		t.Fatalf("unexpected exit_code type %T (%v)", v, v)
		return -1
	}
}

func TestMCPExecValidators(t *testing.T) {
	if err := validateExecCommand(nil); err == nil {
		t.Fatal("accepted nil command")
	}
	if err := validateExecCommand([]string{}); err == nil {
		t.Fatal("accepted empty command")
	}
	if err := validateExecCommand([]string{"   "}); err == nil {
		t.Fatal("accepted blank argv[0]")
	}
	if err := validateExecCommand([]string{"echo", "a\x00b"}); err == nil {
		t.Fatal("accepted NUL byte in arg")
	}
	if err := validateExecCommand(make([]string, mcpExecMaxArgs+1)); err == nil {
		t.Fatal("accepted too many args")
	}
	if err := validateExecCommand([]string{"echo", strings.Repeat("a", mcpExecMaxArgvBytes)}); err == nil {
		t.Fatal("accepted oversized argv")
	}
	if err := validateExecCommand([]string{"echo", "hello"}); err != nil {
		t.Fatalf("rejected valid argv: %v", err)
	}

	if _, err := validateExecReason("   "); err == nil {
		t.Fatal("accepted empty reason")
	}
	if _, err := validateExecReason(strings.Repeat("r", mcpExecMaxReasonLen+1)); err == nil {
		t.Fatal("accepted oversized reason")
	}
	if _, err := validateExecReason("bad\x00reason"); err == nil {
		t.Fatal("accepted NUL byte in reason")
	}
	if got, err := validateExecReason("  inspect workers  "); err != nil || got != "inspect workers" {
		t.Fatalf("reason = %q, %v", got, err)
	}

	if got, err := validateExecTimeout(0); err != nil || got != 30 {
		t.Fatalf("default timeout = %d, %v", got, err)
	}
	if _, err := validateExecTimeout(-1); err == nil {
		t.Fatal("accepted negative timeout")
	}
	if _, err := validateExecTimeout(301); err == nil {
		t.Fatal("accepted timeout > 300")
	}
	if got, err := validateExecTimeout(300); err != nil || got != 300 {
		t.Fatalf("max timeout = %d, %v", got, err)
	}

	if ref, byName, err := validateContainerRef("app-1", "abc123456789"); err != nil || !byName || ref != "app-1" {
		t.Fatalf("expected container_name precedence, got %q %t %v", ref, byName, err)
	}
	if _, _, err := validateContainerRef("", ""); err == nil {
		t.Fatal("accepted missing container ref")
	}
	if _, _, err := validateContainerRef("bad/name", ""); err == nil {
		t.Fatal("accepted slash in container ref")
	}

	svc := &store.Service{ID: 7, Name: "api"}
	good := docker.ExecTarget{
		ID: "abcdef1234567890", Name: "api-1", State: "running", Running: true, User: "1000",
		Labels: map[string]string{docker.ServiceLabel: "api", "nori.service-id": "7"},
	}
	if err := validateExecTargetOwnership(good, svc, "api-1", true, "nori-self"); err != nil {
		t.Fatalf("rejected valid target: %v", err)
	}
	if err := validateExecTargetOwnership(good, svc, "abcdef123456", false, "nori-self"); err != nil {
		t.Fatalf("rejected valid short ID prefix: %v", err)
	}
	for name, tc := range map[string]struct {
		target docker.ExecTarget
		svc    *store.Service
		ref    string
		byName bool
		self   string
	}{
		"foreign label":     {docker.ExecTarget{ID: "id1", Name: "db-1", State: "running", Running: true, Labels: map[string]string{docker.ServiceLabel: "other-db"}}, svc, "db-1", true, ""},
		"stale service-id":  {docker.ExecTarget{ID: "id1", Name: "api-1", State: "running", Running: true, Labels: map[string]string{docker.ServiceLabel: "api", "nori.service-id": "99"}}, svc, "api-1", true, ""},
		"unlabeled":         {docker.ExecTarget{ID: "id1", Name: "api-1", State: "running", Running: true}, svc, "api-1", true, ""},
		"stopped":           {docker.ExecTarget{ID: "id1", Name: "api-1", State: "exited", Running: false, Labels: map[string]string{docker.ServiceLabel: "api"}}, svc, "api-1", true, ""},
		"paused":            {docker.ExecTarget{ID: "id1", Name: "api-1", State: "paused", Running: false, Labels: map[string]string{docker.ServiceLabel: "api"}}, svc, "api-1", true, ""},
		"self service flag": {good, &store.Service{ID: 7, Name: "api", IsSelf: true}, "api-1", true, ""},
		"self label":        {docker.ExecTarget{ID: "id1", Name: "nori", State: "running", Running: true, Labels: map[string]string{docker.ServiceLabel: store.SelfServiceName}}, &store.Service{ID: 9, Name: store.SelfServiceName}, "nori", true, ""},
		"self container id": {good, svc, "api-1", true, "abcdef123456"},
		"self container nm": {good, svc, "api-1", true, "api-1"},
		"name mismatch":     {good, svc, "api-other", true, ""},
	} {
		if err := validateExecTargetOwnership(tc.target, tc.svc, tc.ref, tc.byName, tc.self); err == nil {
			t.Errorf("%s: expected rejection", name)
		}
	}

	if got, err := normalizeImageRef("alpine:3.21"); err != nil || got != "docker.io/library/alpine:3.21" {
		t.Fatalf("normalizeImageRef = %q, %v", got, err)
	}
	if _, err := normalizeImageRef("not an image!!!"); err == nil {
		t.Fatal("accepted invalid image ref")
	}
}

func TestMCPExecAndOneShotTools(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "mcp-exec.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	api := &store.Service{Name: "api", WatchedImage: "docker.io/library/alpine:3.21", Policy: store.PolicyManual}
	other := &store.Service{Name: "other", WatchedImage: "docker.io/library/alpine:3.21", Policy: store.PolicyManual}
	stoppedSvc := &store.Service{Name: "paused-svc", WatchedImage: "docker.io/library/alpine:3.21", Policy: store.PolicyManual}
	for _, svc := range []*store.Service{api, other, stoppedSvc} {
		if err := st.CreateService(ctx, svc); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetManuallyStopped(ctx, stoppedSvc.ID, true); err != nil {
		t.Fatal(err)
	}
	selfSvc, err := st.EnsureSelfService(ctx, "ghcr.io/tomusdrw/nori:latest")
	if err != nil {
		t.Fatal(err)
	}
	const secretVal = "super-secret-value-123"
	const otherSecret = "other-service-secret-456"
	const multiSecret = "multi-line-a\nmulti-line-b"
	if err := st.SetEnvFile(ctx, api.ID, "DB_PASS="+secretVal+"\nMULTI='"+multiSecret+"'\n"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetEnvFile(ctx, other.ID, "OTHER_TOKEN="+otherSecret+"\nSUB=REDACT\n"); err != nil {
		t.Fatal(err)
	}

	dk := &docker.Fake{
		ExecTargets: map[string]docker.ExecTarget{
			"api-web": {
				ID: "111111111111abcdef", Name: "api-web", State: "running", Running: true, User: "node",
				Labels: map[string]string{docker.ServiceLabel: "api", "nori.service-id": "1"},
			},
			"other-db": {
				ID: "222222222222abcdef", Name: "other-db", State: "running", Running: true, User: "postgres",
				Labels: map[string]string{docker.ServiceLabel: "other", "nori.service-id": "2"},
			},
			"api-stopped": {
				ID: "333333333333abcdef", Name: "api-stopped", State: "exited", Running: false,
				Labels: map[string]string{docker.ServiceLabel: "api"},
			},
			"nori-real": {
				ID: "444444444444abcdef", Name: "nori-real", State: "running", Running: true,
				Labels: map[string]string{docker.ServiceLabel: "api"},
			},
			"paused-web": {
				ID: "555555555555abcdef", Name: "paused-web", State: "running", Running: true,
				Labels: map[string]string{docker.ServiceLabel: "paused-svc"},
			},
		},
		LocalImages: map[string]bool{
			"docker.io/library/busybox:1.36": true,
		},
	}

	s := &Server{store: st, docker: dk}
	s.SetSelfContainer("444444444444")
	handler := s.newMCPHandler()

	var scopes atomic.Value
	scopes.Store(mcpauth.ScopeWrite)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(mcpauth.WithIdentity(r.Context(), mcpauth.Identity{ClientID: "agent-1", Scope: scopes.Load().(string)})))
	}))
	defer srv.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	call := func(name string, args map[string]any, wantErr bool) *mcp.CallToolResult {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError != wantErr {
			t.Fatalf("%s error=%t want=%t result=%+v", name, res.IsError, wantErr, res)
		}
		return res
	}

	// Scope checks: only nori:write works (not nori:read or nori:secrets).
	baseExec := map[string]any{
		"service_id": api.ID, "container_name": "api-web",
		"command": []string{"echo", "ok"}, "confirm": true, "reason": "health check",
	}
	for _, deniedScope := range []string{mcpauth.ScopeRead, mcpauth.ScopeRead + " " + mcpauth.ScopeSecrets} {
		scopes.Store(deniedScope)
		call("exec_container_command", baseExec, true)
		call("run_one_shot", map[string]any{
			"service_id": api.ID, "image": "busybox:1.36",
			"command": []string{"echo", "ok"}, "confirm": true, "reason": "check",
		}, true)
	}
	scopes.Store(mcpauth.ScopeWrite)

	// Input validation, ownership, self-service, and manually_stopped guards.
	call("exec_container_command", map[string]any{
		"service_id": api.ID, "container_name": "api-web", "command": "echo hi", "confirm": true, "reason": "shell string",
	}, true)
	call("exec_container_command", map[string]any{
		"service_id": api.ID, "container_name": "api-web", "command": []string{}, "confirm": true, "reason": "empty",
	}, true)
	call("exec_container_command", map[string]any{
		"service_id": api.ID, "container_name": "api-web", "command": []string{"echo", "ok"}, "confirm": false, "reason": "no confirm",
	}, true)
	call("exec_container_command", map[string]any{
		"service_id": api.ID, "container_name": "api-web", "command": []string{"echo", "ok"}, "confirm": true, "reason": "   ",
	}, true)
	call("exec_container_command", map[string]any{
		"service_id": api.ID, "container_name": "api-web", "command": []string{"echo", "ok"}, "confirm": true, "reason": "bad timeout", "timeout_sec": 301,
	}, true)
	call("exec_container_command", map[string]any{
		"service_id": api.ID, "container_name": "other-db", "command": []string{"psql"}, "confirm": true, "reason": "foreign db",
	}, true)
	call("exec_container_command", map[string]any{
		"service_id": api.ID, "container_name": "api-stopped", "command": []string{"echo"}, "confirm": true, "reason": "stopped",
	}, true)
	call("exec_container_command", map[string]any{
		"service_id": stoppedSvc.ID, "container_name": "paused-web", "command": []string{"echo"}, "confirm": true, "reason": "manually stopped",
	}, true)
	call("exec_container_command", map[string]any{
		"service_id": api.ID, "container_name": "nori-real", "command": []string{"echo"}, "confirm": true, "reason": "self container",
	}, true)
	call("exec_container_command", map[string]any{
		"service_id": selfSvc.ID, "container_name": "nori-real", "command": []string{"echo"}, "confirm": true, "reason": "is self",
	}, true)
	call("run_one_shot", map[string]any{
		"service_id": selfSvc.ID, "image": "busybox:1.36", "command": []string{"echo"}, "confirm": true, "reason": "is self",
	}, true)

	// container_name precedence + redaction of service, cross-service, and multiline secrets + default user.
	dk.ExecResult = docker.ExecResult{
		ExitCode: 0,
		Stdout:   "val=" + secretVal + " multi=" + multiSecret + "\n",
		Stderr:   "other=" + otherSecret + "\n",
		Duration: 15 * time.Millisecond,
	}
	res := call("exec_container_command", map[string]any{
		"service_id":     api.ID,
		"container_id":   "222222222222abcdef",
		"container_name": "api-web",
		"command":        []string{"echo", secretVal},
		"confirm":        true,
		"reason":         "check with " + secretVal,
	}, false)
	redactTest := func(s string) string {
		for _, secret := range []string{secretVal, otherSecret, "multi-line-a", "multi-line-b"} {
			s = strings.ReplaceAll(s, secret, "[REDACTED]")
		}
		return s
	}
	raw, _ := json.Marshal(res)
	for _, secret := range []string{secretVal, otherSecret, "multi-line-a", "multi-line-b"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("exec output leaked secret: %s", redactTest(string(raw)))
		}
	}
	sc := res.StructuredContent.(map[string]any)
	if mcpExitCode(t, sc) != 0 || sc["truncated"].(bool) {
		t.Fatalf("unexpected exec response: %+v", sc)
	}
	if !strings.Contains(sc["stdout"].(string), "[REDACTED]") || !strings.Contains(sc["stderr"].(string), "[REDACTED]") {
		t.Fatalf("missing redaction markers: %+v", sc)
	}
	if strings.Contains(sc["stdout"].(string), "[[REDACTED]") {
		t.Fatalf("double-redaction corrupted stdout: %q", sc["stdout"])
	}
	lastReq := dk.ExecRequests[len(dk.ExecRequests)-1]
	if lastReq.ContainerID != "111111111111abcdef" || lastReq.User != "node" {
		t.Fatalf("unexpected exec request: %+v", lastReq)
	}

	// Secret crossing 256 KiB truncation boundary is redacted and capped.
	boundary := strings.Repeat("x", mcpLogLimit-4) + secretVal
	dk.ExecResult = docker.ExecResult{
		ExitCode:      0,
		Stdout:        boundary,
		StdoutVisible: mcpLogLimit,
		Truncated:     true,
		Duration:      20 * time.Millisecond,
	}
	res = call("exec_container_command", baseExec, false)
	sc = res.StructuredContent.(map[string]any)
	out := sc["stdout"].(string)
	if !sc["truncated"].(bool) || len(out) > mcpLogLimit || strings.Contains(out, secretVal[:4]) {
		// Note: "x"..."supe" ends at mcpLogLimit; redaction replaces the overlapping secret prefix.
		tail := out[max(0, len(out)-20):]
		t.Fatalf("boundary redaction failed: len=%d trunc=%t tail=%q", len(out), sc["truncated"], redactTest(tail))
	}

	// Longer secret written during truncated execution fails closed.
	longer := strings.Repeat("long-secret-", 30)
	dk.ExecFunc = func(context.Context, docker.ExecRequest) (docker.ExecResult, error) {
		if err := st.SetEnvFile(ctx, api.ID, "DB_PASS="+secretVal+"\nLONG="+longer+"\n"); err != nil {
			return docker.ExecResult{}, err
		}
		return docker.ExecResult{
			Stdout: strings.Repeat("y", mcpLogLimit) + longer, StdoutVisible: mcpLogLimit, Truncated: true,
		}, nil
	}
	call("exec_container_command", baseExec, true)
	dk.ExecFunc = nil

	// Timeout error + audit persistence.
	dk.ExecErr = docker.ErrExecTimeout
	timeoutRes := call("exec_container_command", map[string]any{
		"service_id": api.ID, "container_name": "api-web",
		"command": []string{"sleep", "30"}, "timeout_sec": 1, "confirm": true, "reason": "timeout test",
	}, true)
	timeoutRaw, _ := json.Marshal(timeoutRes)
	if !bytes.Contains(timeoutRaw, []byte("timed out after 1s")) || !bytes.Contains(timeoutRaw, []byte("may still be running")) {
		t.Fatalf("expected timeout message, got %s", timeoutRaw)
	}
	dk.ExecErr = nil

	// run_one_shot: local image runs without Pull; non-local watched_image pulls; arbitrary non-local rejected.
	dk.Operations = nil
	dk.OneShotResult = docker.ExecResult{ExitCode: 0, Stdout: "oneshot\n", Duration: 10 * time.Millisecond}
	res = call("run_one_shot", map[string]any{
		"service_id": api.ID, "image": "busybox:1.36",
		"command": []string{"echo", "hi"}, "confirm": true, "reason": "local tool",
	}, false)
	if len(dk.Operations) != 0 {
		t.Fatalf("local image should not pull, ops=%v", dk.Operations)
	}
	if res.StructuredContent.(map[string]any)["stdout"] != "oneshot\n" {
		t.Fatalf("unexpected one-shot output: %+v", res.StructuredContent)
	}

	// Non-local watched_image pulls first then runs.
	dk.Operations = nil
	call("run_one_shot", map[string]any{
		"service_id": api.ID, "image": "alpine:3.21",
		"command": []string{"echo", "watched"}, "confirm": true, "reason": "watched image",
	}, false)
	if !slices.Equal(dk.Operations, []string{"pull docker.io/library/alpine:3.21"}) {
		t.Fatalf("expected pull of watched_image, ops=%v", dk.Operations)
	}

	// Non-local watched_image pull failure must still be audited and warned.
	dk.Operations = nil
	dk.ManagedErr = errors.New("registry down")
	call("run_one_shot", map[string]any{
		"service_id": api.ID, "image": "alpine:3.21",
		"command": []string{"echo", "pull-fail"}, "confirm": true, "reason": "pull failure audit",
	}, true)
	dk.ManagedErr = nil

	// Non-local unrelated image rejected without pull.
	dk.Operations = nil
	call("run_one_shot", map[string]any{
		"service_id": api.ID, "image": "evil.example/tool:1",
		"command": []string{"echo", "no"}, "confirm": true, "reason": "untrusted",
	}, true)
	if len(dk.Operations) != 0 {
		t.Fatalf("unrelated image must not pull, ops=%v", dk.Operations)
	}

	// Verify SQLite exec_audit rows and redacted WARNING logs.
	audits, err := st.ListExecAudits(ctx, api.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(audits) < 6 {
		t.Fatalf("expected >=6 audit rows, got %d", len(audits))
	}
	hasTimeout := false
	hasOneShot := false
	hasPullFailure := false
	for _, a := range audits {
		if a.TimedOut && a.ExitCode == -1 {
			hasTimeout = true
		}
		if a.Tool == "run_one_shot" {
			hasOneShot = true
		}
		if a.Tool == "run_one_shot" && a.Reason == "pull failure audit" && a.ExitCode == -1 {
			hasPullFailure = true
		}
		if strings.Contains(a.Reason, secretVal) || strings.Contains(strings.Join(a.Command, " "), secretVal) {
			t.Fatalf("secret leaked into exec_audit id=%d", a.ID)
		}
	}
	if !hasTimeout || !hasOneShot || !hasPullFailure {
		t.Fatalf("missing expected audit rows (timeout=%t oneshot=%t pullFailure=%t count=%d)", hasTimeout, hasOneShot, hasPullFailure, len(audits))
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "WARNING: mcp exec_container_command") || !strings.Contains(logs, "WARNING: mcp run_one_shot") || !strings.Contains(logs, "pull failure audit") {
		t.Fatalf("missing WARNING audit log lines: %s", redactTest(logs))
	}
	if strings.Contains(logs, secretVal) || strings.Contains(logs, otherSecret) {
		t.Fatalf("secret leaked into server logs: %s", redactTest(logs))
	}
}
