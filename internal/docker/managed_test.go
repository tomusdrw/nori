package docker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/registry"
	"github.com/docker/docker/client"
)

func TestWaitForExecCompletionWaitsForRunningExec(t *testing.T) {
	calls := 0
	err := waitForExecCompletion(context.Background(), func(context.Context) (container.ExecInspect, error) {
		calls++
		return container.ExecInspect{Running: calls == 1}, nil
	}, "nori-1-app")
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("inspect calls = %d, want 2", calls)
	}
}

func TestFakeEnsureManagedResourceRejectsForeignOwnership(t *testing.T) {
	fake := &Fake{
		Networks: map[string]ManagedResource{
			"nori-1-db": {Name: "nori-1-db", Labels: map[string]string{"nori.service": "other"}},
		},
	}
	want := map[string]string{
		"nori.service": "api", "nori.template": "1", "nori.service-id": "1", "nori.role": "internal-network",
	}
	if err := fake.EnsureNetwork(context.Background(), ManagedResource{Name: "nori-1-db", Labels: want}); !errors.Is(err, ErrOwnershipConflict) {
		t.Fatalf("EnsureNetwork error = %v, want ErrOwnershipConflict", err)
	}
	if len(fake.Operations) != 1 || fake.Operations[0] != "inspect network nori-1-db" {
		t.Fatalf("operations = %v", fake.Operations)
	}
}

func TestFakeManagedContainerLifecycleRecordsSafeOrder(t *testing.T) {
	fake := &Fake{}
	ctx := context.Background()
	spec := ManagedContainerSpec{
		Name: "nori-2-app-candidate", Image: "example/api@sha256:abc",
		Labels:   map[string]string{"nori.service": "api", "nori.template": "1", "nori.service-id": "2", "nori.role": "candidate"},
		Networks: []string{"proxy"}, Env: []string{"PORT=8080"},
	}
	if err := fake.Pull(ctx, spec.Image); err != nil {
		t.Fatal(err)
	}
	if err := fake.CreateContainer(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if err := fake.StartContainer(ctx, spec.Name); err != nil {
		t.Fatal(err)
	}
	got, err := fake.InspectContainer(ctx, spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "running" || got.Image != spec.Image || got.Labels["nori.role"] != "candidate" {
		t.Fatalf("container = %+v", got)
	}
	want := []string{"pull example/api@sha256:abc", "create container nori-2-app-candidate", "start container nori-2-app-candidate"}
	for i, operation := range want {
		if fake.Operations[i] != operation {
			t.Fatalf("operation %d = %q, want %q", i, fake.Operations[i], operation)
		}
	}
}

func TestManagedPullUsesCredentialsForTargetRegistry(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", configDir)
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"auths":{"ghcr.io":{"auth":"dXNlcjpwYXNz"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		image         string
		authenticated bool
	}{
		{"ghcr.io/example/blog@sha256:" + strings.Repeat("a", 64), true},
		{"quay.io/example/blog:latest", false},
	} {
		t.Run(tc.image, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				header := r.Header.Get("X-Registry-Auth")
				if tc.authenticated {
					auth, err := registry.DecodeAuthConfig(header)
					if err != nil || auth.Username != "user" || auth.Password != "pass" {
						t.Error("pull request missing configured GHCR credentials")
					}
				} else if header != "" {
					t.Error("unexpected registry credentials for anonymous pull")
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			cli, err := client.NewClientWithOpts(client.WithHost(server.URL), client.WithVersion("1.47"), client.WithHTTPClient(server.Client()))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			dk := realClient{cli: cli}
			if err := dk.Pull(t.Context(), tc.image); err != nil {
				t.Fatal(err)
			}
		})
	}
}
