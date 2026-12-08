package executor

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"nori/internal/deploytemplate"
	"nori/internal/docker"
	"nori/internal/store"
)

type rolloutDocker struct {
	*docker.Fake
	reachabilityError error
	switchError       error
}

func (d *rolloutDocker) RunProbe(ctx context.Context, probe docker.ManagedProbe) error {
	if d.reachabilityError != nil && strings.HasPrefix(probe.Command, "nc -z") {
		return d.reachabilityError
	}
	if d.switchError != nil && strings.Contains(probe.Command, "kill -HUP") && strings.Contains(probe.Command, "nori-next.conf") {
		return d.switchError
	}
	return d.Fake.RunProbe(ctx, probe)
}

func TestBlueGreenReusesRouterAndDoesNotAdvertiseApplication(t *testing.T) {
	ctx := context.Background()
	fake := &docker.Fake{Networks: map[string]docker.ManagedResource{"edge": {Name: "edge"}}}
	dk := &rolloutDocker{Fake: fake}
	ex := &Executor{managed: dk}
	svc := &store.Service{ID: 1, Name: "app"}
	config := deploytemplate.Config{
		Mode: deploytemplate.ModeSingleContainer, Version: 1, InternalPort: 8080, RestartPolicy: deploytemplate.RestartAlways,
		Health: deploytemplate.HealthCheck{Command: "true", TimeoutSeconds: 5},
		Proxy:  &deploytemplate.ProxyConfig{Network: "edge", Domain: "app.example.test", Port: 8080, BlueGreen: true, ACMECompanion: true},
	}
	deploy := func(image string) error {
		plan, err := deploytemplate.BuildPlan(deploytemplate.Input{ServiceID: 1, ServiceName: "app", TargetImage: image, Config: config})
		if err != nil {
			return err
		}
		return ex.runTemplateDeploy(ctx, svc, plan, []string{"ENV_FILE=", "VIRTUAL_HOST=app.example.test", "LETSENCRYPT_HOST=app.example.test", "ACME_HOST=other.example.test"}, io.Discard)
	}

	if err := deploy("app@sha256:first"); err != nil {
		t.Fatal(err)
	}
	router := fake.ManagedContainers["nori-1-router"]
	if router.State != "running" || !slices.Contains(router.Env, "VIRTUAL_HOST=app.example.test") {
		t.Fatalf("router did not own production routing: %+v", router.Env)
	}

	if !slices.Contains(router.Env, "LETSENCRYPT_HOST=app.example.test") {
		t.Fatalf("router lacks acme-companion domain: %v", router.Env)
	}

	current := fake.ManagedContainers["nori-1-app"]
	if !slices.Contains(current.Env, "LETSENCRYPT_HOST=") || !slices.Contains(current.Env, "ACME_HOST=") {
		t.Fatal("candidate did not override certificate discovery from the image or environment")
	}
	config.Proxy.ACMECompanion = false
	if err := deploy("app@sha256:disabled"); err == nil || !strings.Contains(err.Error(), "acme-companion") {
		t.Fatalf("expected a router configuration conflict, got %v", err)
	}
	if active := fake.ManagedContainers["nori-1-app"]; active.Image != current.Image || active.State != "running" {
		t.Fatal("conflicting router configuration displaced the current application")
	}
	config.Proxy.ACMECompanion = true
	if current.Image != "app@sha256:first" || !slices.Contains(current.Env, "VIRTUAL_HOST=") || current.PublishedPort != 0 {
		t.Fatalf("active app promoted with unexpected routing: %s %v", current.Image, current.Env)
	}

	dk.reachabilityError = errors.New("connection refused")
	if err := deploy("app@sha256:unreachable"); !errors.Is(err, dk.reachabilityError) {
		t.Fatalf("network probe failure after local readiness: %v", err)
	}
	if _, exists := fake.ManagedContainers["nori-1-app-candidate"]; exists {
		t.Fatal("unreachable candidate was retained")
	}
	if active := fake.ManagedContainers["nori-1-app"]; active.Image != current.Image || active.State != "running" {
		t.Fatal("unreachable candidate displaced the current app")
	}
	dk.reachabilityError = nil

	dk.switchError = errors.New("reload failed")
	if err := deploy("app@sha256:second"); err == nil {
		t.Fatal("deployment succeeded without a verified route switch")
	}
	if current := fake.ManagedContainers["nori-1-app"]; current.State != "running" || current.Image != "app@sha256:first" {
		t.Fatalf("failed switch changed the live app: %s %s", current.State, current.Image)
	}

	dk.switchError = nil
	if err := deploy("app@sha256:third"); err != nil {
		t.Fatal(err)
	}
	if got := fake.ManagedContainers["nori-1-app"].Image; got != "app@sha256:third" {
		t.Fatalf("current image = %q", got)
	}
	if slices.Contains(fake.Operations, "remove container nori-1-router") {
		t.Fatal("redeploy replaced the stable router")
	}
	if err := fake.RemoveContainer(ctx, "nori-1-app"); err != nil {
		t.Fatal(err)
	}
	if err := deploy("app@sha256:recovered"); err != nil {
		t.Fatalf("recover a router whose backend was removed: %v", err)
	}
}
