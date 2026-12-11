package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"strings"
	"testing"

	"nori/internal/launcher"
)

type launcherRunner struct{}

func (launcherRunner) Run(context.Context, string, ...string) error { return nil }
func (launcherRunner) Output(context.Context, string, ...string) (string, error) {
	return "", errors.New("not found")
}

func TestRunUpPrefersManagedSelfImageOverGenericImage(t *testing.T) {
	t.Setenv("NORI_SELF_IMAGE", "ghcr.io/acme/nori:self")
	t.Setenv("NORI_IMAGE", "ghcr.io/acme/nori:generic")
	t.Setenv("NORI_ADMIN_HASH", "already-hashed")
	l := &launcher.Launcher{
		ConfigDir: t.TempDir(),
		Runner:    launcherRunner{},
		Random:    bytes.NewReader(bytes.Repeat([]byte{7}, 64)),
	}

	if err := runUp(context.Background(), l, []string{"--no-port"}); err != nil {
		t.Fatal(err)
	}
	spec, err := l.Load()
	if err != nil {
		t.Fatal(err)
	}
	if spec.Image != "ghcr.io/acme/nori:self" {
		t.Fatalf("image = %q, want managed self image", spec.Image)
	}
}

func TestRunUpPublishPortsFlags(t *testing.T) {
	t.Setenv("NORI_ADMIN_HASH", "already-hashed")
	l := &launcher.Launcher{
		ConfigDir: t.TempDir(),
		Runner:    launcherRunner{},
		Random:    bytes.NewReader(bytes.Repeat([]byte{7}, 64)),
	}
	if err := runUp(context.Background(), l, []string{"--image", "ghcr.io/acme/nori:latest", "--publish-ports", "127.0.0.1:18000-18009", "--publish-network", "pub-net"}); err != nil {
		t.Fatal(err)
	}
	spec, err := l.Load()
	if err != nil {
		t.Fatal(err)
	}
	if spec.PublishPortMapping != "127.0.0.1:18000-18009:18000-18009" || spec.PublishNetwork != "pub-net" {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	if err := runUp(context.Background(), l, []string{"--clear-publish-ports"}); err != nil {
		t.Fatal(err)
	}
	spec, err = l.Load()
	if err != nil {
		t.Fatal(err)
	}
	if spec.PublishPortMapping != "" || spec.PublishNetwork != "" {
		t.Fatalf("expected cleared publish spec, got %+v", spec)
	}
}

func TestUpHelpOmitsRuntimeSecrets(t *testing.T) {
	for _, key := range []string{"NORI_ADMIN_HASH", "NORI_SESSION_KEY", "NORI_KEY"} {
		t.Setenv(key, "runtime-secret-"+key)
	}
	output, err := os.CreateTemp(t.TempDir(), "help")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	original := os.Stderr
	os.Stderr = output
	defer func() { os.Stderr = original }()
	if err := runUp(t.Context(), launcher.New(), []string{"--help"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("help: %v", err)
	}
	help, err := os.ReadFile(output.Name())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(help), "runtime-secret-") {
		t.Fatal("help includes an inherited credential")
	}
}
