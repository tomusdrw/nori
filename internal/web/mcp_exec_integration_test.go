package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/strslice"
	"github.com/docker/docker/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"nori/internal/docker"
	"nori/internal/mcpauth"
	"nori/internal/store"
)

// Requires a running Docker-compatible daemon with postgres:16-alpine cached locally.
// Run with: NORI_EXEC_TEST_DOCKER=unix:///run/user/1000/podman/podman.sock go test -v -run TestMCPExecIntegration ./internal/web/
func TestMCPExecIntegration(t *testing.T) {
	host := os.Getenv("NORI_EXEC_TEST_DOCKER")
	if host == "" {
		t.Skip("set NORI_EXEC_TEST_DOCKER to a Docker-compatible daemon socket")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dk, err := docker.New(host)
	if err != nil {
		t.Fatal(err)
	}
	rawCli, err := client.NewClientWithOpts(client.WithHost(host), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer rawCli.Close()

	const imageRef = "postgres:16-alpine"
	const dbSecret = "nori-it-pg-secret-987654"
	suffix := strings.ToLower(rand.Text()[:8])
	svcName := "exec-it-" + suffix
	otherSvcName := "exec-it-other-" + suffix
	pgName := "nori-it-pg-" + suffix
	foreignName := "nori-it-foreign-" + suffix

	st, err := store.Open(filepath.Join(t.TempDir(), "exec-it.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	svc := &store.Service{Name: svcName, WatchedImage: imageRef, Policy: store.PolicyManual}
	if err := st.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	if err := st.SetEnvFile(ctx, svc.ID, "POSTGRES_PASSWORD="+dbSecret+"\n"); err != nil {
		t.Fatal(err)
	}

	removeContainer := func(name string) {
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer ccancel()
		_ = rawCli.ContainerRemove(cctx, name, container.RemoveOptions{Force: true})
	}
	t.Cleanup(func() {
		removeContainer(pgName)
		removeContainer(foreignName)
	})

	pgResp, err := rawCli.ContainerCreate(ctx, &container.Config{
		Image: imageRef,
		Env: []string{
			"POSTGRES_PASSWORD=" + dbSecret,
			"POSTGRES_DB=testdb",
			"POSTGRES_USER=postgres",
		},
		Labels: map[string]string{
			docker.ServiceLabel: svcName,
			"nori.service-id":   strconv.FormatInt(svc.ID, 10),
		},
	}, &container.HostConfig{NetworkMode: "none"}, nil, nil, pgName)
	if err != nil {
		t.Fatalf("create postgres container: %v", err)
	}
	if err := rawCli.ContainerStart(ctx, pgResp.ID, container.StartOptions{}); err != nil {
		t.Fatalf("start postgres container: %v", err)
	}

	foreignResp, err := rawCli.ContainerCreate(ctx, &container.Config{
		Image:      imageRef,
		Entrypoint: strslice.StrSlice{"sleep", "120"},
		Labels: map[string]string{
			docker.ServiceLabel: otherSvcName,
		},
	}, &container.HostConfig{NetworkMode: "none"}, nil, nil, foreignName)
	if err != nil {
		t.Fatalf("create foreign container: %v", err)
	}
	if err := rawCli.ContainerStart(ctx, foreignResp.ID, container.StartOptions{}); err != nil {
		t.Fatalf("start foreign container: %v", err)
	}

	// Wait until PostgreSQL accepts TCP connections (the temporary initdb server
	// listens only on the Unix socket and shuts down before the real server starts).
	ready := false
	deadline := time.Now().Add(40 * time.Second)
	for time.Now().Before(deadline) {
		res, execErr := dk.ExecContainer(ctx, docker.ExecRequest{
			ContainerID: pgResp.ID,
			Command:     []string{"pg_isready", "-h", "127.0.0.1", "-U", "postgres", "-d", "testdb"},
			OutputLimit: 4096,
			Lookahead:   16,
		})
		if execErr == nil && res.ExitCode == 0 {
			ready = true
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !ready {
		t.Fatal("postgres container did not become ready in time")
	}

	s := &Server{store: st, docker: dk}
	handler := s.newMCPHandler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(mcpauth.WithIdentity(r.Context(), mcpauth.Identity{
			ClientID: "integration-test",
			Scope:    mcpauth.ScopeWrite,
		})))
	}))
	defer srv.Close()

	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "it", Version: "1"}, nil)
	session, err := mcpClient.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL}, nil)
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

	// 1. echo in service container.
	res := call("exec_container_command", map[string]any{
		"service_id": svc.ID, "container_name": pgName,
		"command": []string{"echo", "hello-nori"}, "confirm": true, "reason": "integration echo",
	}, false)
	sc := res.StructuredContent.(map[string]any)
	if mcpExitCode(t, sc) != 0 || sc["stdout"] != "hello-nori\n" || sc["stderr"] != "" {
		t.Fatalf("echo result = %+v", sc)
	}

	// 2. read-only psql query.
	res = call("exec_container_command", map[string]any{
		"service_id": svc.ID, "container_name": pgName,
		"command": []string{"psql", "-U", "postgres", "-d", "testdb", "-Atc", "SELECT 1"},
		"confirm": true, "reason": "integration psql",
	}, false)
	sc = res.StructuredContent.(map[string]any)
	if mcpExitCode(t, sc) != 0 || sc["stdout"] != "1\n" {
		t.Fatalf("psql result = %+v", sc)
	}

	// 3. secret from .env is never returned.
	res = call("exec_container_command", map[string]any{
		"service_id": svc.ID, "container_name": pgName,
		"command": []string{"printenv", "POSTGRES_PASSWORD"},
		"confirm": true, "reason": "integration redaction",
	}, false)
	raw, _ := json.Marshal(res)
	if bytes.Contains(raw, []byte(dbSecret)) {
		t.Fatalf("secret leaked in exec response: %s", bytes.ReplaceAll(raw, []byte(dbSecret), []byte("[REDACTED]")))
	}
	if res.StructuredContent.(map[string]any)["stdout"] != "[REDACTED]\n" {
		t.Fatalf("expected redacted stdout, got %+v", res.StructuredContent)
	}

	// 4. foreign container and missing confirm rejected.
	call("exec_container_command", map[string]any{
		"service_id": svc.ID, "container_name": foreignName,
		"command": []string{"echo", "nope"}, "confirm": true, "reason": "foreign test",
	}, true)
	call("exec_container_command", map[string]any{
		"service_id": svc.ID, "container_name": pgName,
		"command": []string{"echo", "nope"}, "confirm": false, "reason": "no confirm",
	}, true)

	// 5. exec timeout returns promptly.
	start := time.Now()
	call("exec_container_command", map[string]any{
		"service_id": svc.ID, "container_name": pgName,
		"command": []string{"sleep", "30"}, "timeout_sec": 1,
		"confirm": true, "reason": "exec timeout",
	}, true)
	if time.Since(start) > 5*time.Second {
		t.Fatalf("exec timeout took too long: %s", time.Since(start))
	}

	// 6. run_one_shot echo, user 1000, read-only, network none, no service env.
	res = call("run_one_shot", map[string]any{
		"service_id": svc.ID, "image": imageRef,
		"command": []string{"echo", "oneshot-ok"}, "confirm": true, "reason": "oneshot echo",
	}, false)
	sc = res.StructuredContent.(map[string]any)
	if mcpExitCode(t, sc) != 0 || sc["stdout"] != "oneshot-ok\n" {
		t.Fatalf("oneshot echo = %+v", sc)
	}

	res = call("run_one_shot", map[string]any{
		"service_id": svc.ID, "image": imageRef,
		"command": []string{"id", "-u"}, "confirm": true, "reason": "oneshot uid",
	}, false)
	if sc := res.StructuredContent.(map[string]any); mcpExitCode(t, sc) != 0 || sc["stdout"] != "1000\n" {
		t.Fatalf("oneshot uid = %+v", sc)
	}

	// Check "/" rather than "/tmp": rootless Podman auto-mounts a writable tmpfs
	// on /tmp when --read-only is set, while the root filesystem itself is ro.
	res = call("run_one_shot", map[string]any{
		"service_id": svc.ID, "image": imageRef,
		"command": []string{"touch", "/readonly-check"}, "confirm": true, "reason": "oneshot readonly",
	}, false)
	ro := res.StructuredContent.(map[string]any)
	if mcpExitCode(t, ro) == 0 || !strings.Contains(ro["stderr"].(string), "Read-only file system") {
		t.Fatalf("expected read-only failure, got %+v", ro)
	}

	// Verify image-declared VOLUME (/var/lib/postgresql/data) is masked read-only.
	res = call("run_one_shot", map[string]any{
		"service_id": svc.ID, "image": imageRef,
		"command": []string{"touch", "/var/lib/postgresql/data/leak"}, "confirm": true, "reason": "oneshot volume mask",
	}, false)
	vol := res.StructuredContent.(map[string]any)
	volErr := vol["stderr"].(string)
	if mcpExitCode(t, vol) == 0 || (!strings.Contains(volErr, "Read-only file system") && !strings.Contains(volErr, "Permission denied")) {
		t.Fatalf("expected masked volume write failure, got %+v", vol)
	}

	res = call("run_one_shot", map[string]any{
		"service_id": svc.ID, "image": imageRef,
		"command": []string{"cat", "/proc/net/route"}, "confirm": true, "reason": "oneshot network none",
	}, false)
	routeLines := strings.Split(strings.TrimSpace(res.StructuredContent.(map[string]any)["stdout"].(string)), "\n")
	if len(routeLines) != 1 {
		t.Fatalf("expected only header line in /proc/net/route, got %q", routeLines)
	}

	res = call("run_one_shot", map[string]any{
		"service_id": svc.ID, "image": imageRef,
		"command": []string{"env"}, "confirm": true, "reason": "oneshot env isolation",
	}, false)
	envRaw, _ := json.Marshal(res)
	if bytes.Contains(envRaw, []byte(dbSecret)) || bytes.Contains(envRaw, []byte("POSTGRES_PASSWORD")) {
		t.Fatalf("service env leaked into one-shot container: %s", bytes.ReplaceAll(envRaw, []byte(dbSecret), []byte("[REDACTED]")))
	}

	// 7. run_one_shot timeout kills and removes container promptly.
	start = time.Now()
	call("run_one_shot", map[string]any{
		"service_id": svc.ID, "image": imageRef,
		"command": []string{"sleep", "30"}, "timeout_sec": 1,
		"confirm": true, "reason": "oneshot timeout",
	}, true)
	if time.Since(start) > 5*time.Second {
		t.Fatalf("oneshot timeout took too long: %s", time.Since(start))
	}
	leftover, err := rawCli.ContainerList(ctx, container.ListOptions{
		All:     true,
		Limit:   1,
		Filters: filters.NewArgs(filters.Arg("label", "nori.one-shot-service="+svcName)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(leftover) != 0 {
		t.Fatalf("leftover one-shot containers found: %+v", leftover)
	}

	// 8. audit rows persisted and contain no secret.
	audits, err := st.ListExecAudits(ctx, svc.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(audits) != 11 {
		t.Fatalf("audit count = %d, want 11", len(audits))
	}
	for _, a := range audits {
		rawAudit, _ := json.Marshal(a)
		if bytes.Contains(rawAudit, []byte(dbSecret)) {
			t.Fatalf("secret leaked in audit record: %s", bytes.ReplaceAll(rawAudit, []byte(dbSecret), []byte("[REDACTED]")))
		}
	}
}
