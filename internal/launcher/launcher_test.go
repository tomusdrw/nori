package launcher

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

type fakeRunner struct {
	calls   [][]string
	outputs map[string]string
	err     error
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) error {
	f.calls = append(f.calls, append([]string{name}, args...))
	return f.err
}

func (f *fakeRunner) Output(_ context.Context, name string, args ...string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.outputs[strings.Join(append([]string{name}, args...), " ")], nil
}

func TestUpBootstrapsOnceAndReusesExistingSecrets(t *testing.T) {
	runner := &fakeRunner{}
	prompts := 0
	l := &Launcher{
		ConfigDir: t.TempDir(),
		Runner:    runner,
		Random:    bytes.NewReader(bytes.Repeat([]byte{7}, 64)),
		PromptPassword: func() (string, error) {
			prompts++
			return "admin-password", nil
		},
	}
	opts := UpOptions{Image: "ghcr.io/acme/nori:latest"}
	if err := l.Up(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if prompts != 1 {
		t.Fatalf("prompt count = %d, want 1", prompts)
	}
	spec, err := l.Load()
	if err != nil {
		t.Fatal(err)
	}
	if spec.ConfigVolume != DefaultConfigVolume || spec.ContainerName != DefaultContainer {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	env, err := os.ReadFile(l.envPath())
	if err != nil {
		t.Fatal(err)
	}
	values := dotenvValues(t, string(env))
	key, err := base64.StdEncoding.DecodeString(values["NORI_KEY"])
	if err != nil || len(key) != 32 {
		t.Fatalf("NORI_KEY = %q, decoded=%d, err=%v", values["NORI_KEY"], len(key), err)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(values["NORI_ADMIN_HASH"]), []byte("admin-password")); err != nil {
		t.Fatalf("admin hash did not match prompted password: %v", err)
	}
	before := string(env)

	// An existing config must neither prompt nor consume a new random source.
	l.PromptPassword = func() (string, error) {
		t.Fatal("existing config must not prompt")
		return "", nil
	}
	l.Random = strings.NewReader("")
	if err := l.Up(context.Background(), UpOptions{}); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(l.envPath())
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != before {
		t.Fatal("existing launcher environment was regenerated")
	}
	if len(runner.calls) != 4 { // rm/run for first boot, then rm/run again
		t.Fatalf("docker calls = %v", runner.calls)
	}
	assertContainsArgs(t, runner.calls[1], "NORI_SELF_IMAGE=ghcr.io/acme/nori:latest")
	assertContainsArgs(t, runner.calls[1], "nori-config:/config")
}

func TestUpdateSwapsToDigestAndRecordsPrevious(t *testing.T) {
	runner := &fakeRunner{}
	l := &Launcher{ConfigDir: t.TempDir(), Runner: runner}
	writeTestConfig(t, l, RunSpec{
		Image:              "ghcr.io/acme/nori:latest",
		ContainerName:      "nori",
		Ports:              []string{"8080:8080"},
		Volumes:            []string{"/var/run/docker.sock:/var/run/docker.sock", "nori-data:/data", "nori-config:/config"},
		Labels:             map[string]string{"nori.service": "nori"},
		Restart:            "unless-stopped",
		ConfigVolume:       "nori-config",
		CurrentImageDigest: "sha256:old",
	})
	if err := l.Update(context.Background(), "sha256:new"); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 4 {
		t.Fatalf("calls = %v", runner.calls)
	}
	wantPrefixes := [][]string{
		{"docker", "pull", "ghcr.io/acme/nori:latest@sha256:new"},
		{"docker", "stop", "-t", "645", "nori"},
		{"docker", "rm", "nori"},
		{"docker", "run", "-d", "--name", "nori"},
	}
	for i, want := range wantPrefixes {
		if got := runner.calls[i]; len(got) < len(want) || !equal(got[:len(want)], want) {
			t.Fatalf("call %d = %v, want prefix %v", i, got, want)
		}
	}
	assertContainsArgs(t, runner.calls[3], "ghcr.io/acme/nori:latest@sha256:new")
	spec, err := l.Load()
	if err != nil {
		t.Fatal(err)
	}
	if spec.CurrentImageDigest != "sha256:new" || spec.PreviousImageDigest != "sha256:old" {
		t.Fatalf("digest state = current %q, previous %q", spec.CurrentImageDigest, spec.PreviousImageDigest)
	}
}

func TestUpdateDiscoversPreviousDigestOnFirstSwap(t *testing.T) {
	runner := &fakeRunner{outputs: map[string]string{
		"docker inspect --format {{.Image}} nori":                                "sha256:image-id\n",
		"docker image inspect --format {{index .RepoDigests 0}} sha256:image-id": "ghcr.io/acme/nori@sha256:old\n",
	}}
	l := &Launcher{ConfigDir: t.TempDir(), Runner: runner}
	writeTestConfig(t, l, testRunSpec())

	if err := l.Update(context.Background(), "sha256:new"); err != nil {
		t.Fatal(err)
	}
	spec, err := l.Load()
	if err != nil {
		t.Fatal(err)
	}
	if spec.CurrentImageDigest != "sha256:new" || spec.PreviousImageDigest != "sha256:old" {
		t.Fatalf("digest state = current %q, previous %q", spec.CurrentImageDigest, spec.PreviousImageDigest)
	}
}

func TestUpPreservesExplicitMigrationKeys(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	sessionKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	hash, err := bcrypt.GenerateFromPassword([]byte("admin-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	l := &Launcher{
		ConfigDir: t.TempDir(),
		Runner:    &fakeRunner{},
		Random:    strings.NewReader(""), // supplied keys must avoid random generation
		PromptPassword: func() (string, error) {
			t.Fatal("a supplied password hash must avoid prompting")
			return "", nil
		},
	}
	if err := l.Up(context.Background(), UpOptions{
		Image:             "ghcr.io/acme/nori:latest",
		EncryptionKey:     key,
		SessionKey:        sessionKey,
		AdminPasswordHash: string(hash),
	}); err != nil {
		t.Fatal(err)
	}
	env, err := os.ReadFile(l.envPath())
	if err != nil {
		t.Fatal(err)
	}
	values := dotenvValues(t, string(env))
	if values["NORI_KEY"] != key || values["NORI_SESSION_KEY"] != sessionKey || values["NORI_ADMIN_HASH"] != string(hash) {
		t.Fatalf("migration values were not preserved: %+v", values)
	}
}

func TestUpSupportsAndPersistsReverseProxyConfiguration(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	sessionKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	runner := &fakeRunner{}
	l := &Launcher{ConfigDir: t.TempDir(), Runner: runner, Random: strings.NewReader("")}
	if err := l.Up(context.Background(), UpOptions{
		Image:             "ghcr.io/acme/nori:latest",
		NoPort:            true,
		Network:           "proxy",
		Environment:       []string{"VIRTUAL_HOST=deploy.example.com", "VIRTUAL_PORT=8080"},
		EncryptionKey:     key,
		SessionKey:        sessionKey,
		AdminPasswordHash: "already-hashed",
	}); err != nil {
		t.Fatal(err)
	}
	spec, err := l.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.Ports) != 0 || spec.Network != "proxy" {
		t.Fatalf("proxy run spec = %+v", spec)
	}
	assertContainsArgs(t, runner.calls[1], "--network")
	assertContainsArgs(t, runner.calls[1], "proxy")
	for _, arg := range runner.calls[1] {
		if arg == "-p" {
			t.Fatalf("reverse-proxy deployment must not publish a host port: %v", runner.calls[1])
		}
	}
	env, err := os.ReadFile(l.envPath())
	if err != nil {
		t.Fatal(err)
	}
	values := dotenvValues(t, string(env))
	if values["VIRTUAL_HOST"] != "deploy.example.com" || values["VIRTUAL_PORT"] != "8080" {
		t.Fatalf("reverse-proxy environment = %+v", values)
	}
}

func TestUpRepairsExistingConfigurationWithoutRegeneratingSecrets(t *testing.T) {
	runner := &fakeRunner{}
	l := &Launcher{ConfigDir: t.TempDir(), Runner: runner}
	spec := testRunSpec()
	writeTestConfig(t, l, spec)
	adminHash, err := bcrypt.GenerateFromPassword([]byte("admin-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.envPath(), []byte("NORI_KEY=test\nNORI_ADMIN_HASH="+string(adminHash)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(l.envPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Up(context.Background(), UpOptions{
		NoPort:      true,
		Network:     "proxy",
		Environment: []string{"VIRTUAL_HOST=deploy.example.com", "VIRTUAL_PORT=8080"},
	}); err != nil {
		t.Fatal(err)
	}
	afterSpec, err := l.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(afterSpec.Ports) != 0 || afterSpec.Network != "proxy" {
		t.Fatalf("updated run spec = %+v", afterSpec)
	}
	env, err := os.ReadFile(l.envPath())
	if err != nil {
		t.Fatal(err)
	}
	values := dotenvValues(t, string(env))
	if values["NORI_KEY"] != "test" || values["NORI_ADMIN_HASH"] != string(adminHash) || values["VIRTUAL_HOST"] != "deploy.example.com" || values["VIRTUAL_PORT"] != "8080" {
		t.Fatalf("updated environment = %+v", values)
	}
	if string(before) == string(env) {
		t.Fatal("expected reverse-proxy settings to be added")
	}
}

func TestUpBootstrapsWithExtraVolumes(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	sessionKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	runner := &fakeRunner{}
	l := &Launcher{ConfigDir: t.TempDir(), Runner: runner, Random: strings.NewReader("")}
	mount := "/home/me/.docker/config.json:/root/.docker/config.json:ro"
	if err := l.Up(context.Background(), UpOptions{
		Image:             "ghcr.io/acme/nori:latest",
		Volumes:           []string{mount},
		EncryptionKey:     key,
		SessionKey:        sessionKey,
		AdminPasswordHash: "already-hashed",
	}); err != nil {
		t.Fatal(err)
	}
	spec, err := l.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !contains(spec.Volumes, mount) {
		t.Fatalf("extra volume not persisted: %+v", spec.Volumes)
	}
	if !contains(spec.Volumes, "/var/run/docker.sock:/var/run/docker.sock") ||
		!contains(spec.Volumes, "nori-config:/config") ||
		!contains(spec.Volumes, "nori-data:/data") {
		t.Fatalf("mandatory mounts dropped: %+v", spec.Volumes)
	}
	assertContainsArgs(t, runner.calls[1], mount)
}

func TestUpAddsExtraVolumeToExistingConfig(t *testing.T) {
	runner := &fakeRunner{}
	l := &Launcher{ConfigDir: t.TempDir(), Runner: runner}
	writeTestConfig(t, l, testRunSpec())
	mount := "/etc/foo:/root/foo:ro"
	if err := l.Up(context.Background(), UpOptions{Volumes: []string{mount}}); err != nil {
		t.Fatal(err)
	}
	spec, err := l.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !contains(spec.Volumes, mount) {
		t.Fatalf("extra volume not added to existing config: %+v", spec.Volumes)
	}
	if !contains(spec.Volumes, "nori-config:/config") {
		t.Fatalf("mandatory config mount dropped: %+v", spec.Volumes)
	}
	assertContainsArgs(t, runner.calls[1], mount)
}

func TestUpDeduplicatesRepeatedVolumeOverride(t *testing.T) {
	l := &Launcher{ConfigDir: t.TempDir(), Runner: &fakeRunner{}}
	writeTestConfig(t, l, testRunSpec())
	mount := "/etc/foo:/root/foo:ro"
	for i := 0; i < 2; i++ {
		if err := l.Up(context.Background(), UpOptions{Volumes: []string{mount}}); err != nil {
			t.Fatal(err)
		}
	}
	spec, err := l.Load()
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, v := range spec.Volumes {
		if v == mount {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("volume %q appears %d times, want 1: %+v", mount, count, spec.Volumes)
	}
}

func TestUpdatePreservesExtraVolumes(t *testing.T) {
	runner := &fakeRunner{}
	l := &Launcher{ConfigDir: t.TempDir(), Runner: runner}
	spec := testRunSpec()
	mount := "/etc/foo:/root/foo:ro"
	spec.Volumes = append(spec.Volumes, mount)
	spec.CurrentImageDigest = "sha256:old"
	writeTestConfig(t, l, spec)
	if err := l.Update(context.Background(), "sha256:new"); err != nil {
		t.Fatal(err)
	}
	assertContainsArgs(t, runner.calls[3], mount)
}

func TestUpRejectsInvalidVolume(t *testing.T) {
	l := &Launcher{ConfigDir: t.TempDir(), Runner: &fakeRunner{}, Random: strings.NewReader("")}
	err := l.Up(context.Background(), UpOptions{
		Image:             "ghcr.io/acme/nori:latest",
		Volumes:           []string{"  "},
		AdminPasswordHash: "already-hashed",
	})
	if err == nil || !strings.Contains(err.Error(), "volume") {
		t.Fatalf("Up error = %v, want invalid volume error", err)
	}
	if _, err := os.Stat(l.runSpecPath()); !os.IsNotExist(err) {
		t.Fatalf("run spec must not be written after rejected volume: %v", err)
	}
}

func TestUpRejectsPortAndNoPortTogether(t *testing.T) {
	l := &Launcher{ConfigDir: t.TempDir(), Runner: &fakeRunner{}}
	err := l.Up(context.Background(), UpOptions{
		Image:  "ghcr.io/acme/nori:latest",
		Ports:  []string{"8080:8080"},
		NoPort: true,
	})
	if err == nil || !strings.Contains(err.Error(), "--no-port cannot be combined with --port") {
		t.Fatalf("Up error = %v, want conflicting port options error", err)
	}
	if _, err := os.Stat(l.runSpecPath()); !os.IsNotExist(err) {
		t.Fatalf("run spec must not be written after rejected options: %v", err)
	}
}

func TestUpdateKeepsReverseProxyConfiguration(t *testing.T) {
	runner := &fakeRunner{}
	l := &Launcher{ConfigDir: t.TempDir(), Runner: runner}
	spec := testRunSpec()
	spec.Ports = nil
	spec.Network = "proxy"
	spec.CurrentImageDigest = "sha256:old"
	writeTestConfig(t, l, spec)
	if err := os.WriteFile(l.envPath(), []byte("NORI_KEY=test\nVIRTUAL_HOST=deploy.example.com\nVIRTUAL_PORT=8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(l.envPath())
	if err != nil {
		t.Fatal(err)
	}

	if err := l.Update(context.Background(), "sha256:new"); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 4 {
		t.Fatalf("docker calls = %v", runner.calls)
	}
	run := runner.calls[3]
	assertContainsArgs(t, run, "--network")
	assertContainsArgs(t, run, "proxy")
	for _, arg := range run {
		if arg == "-p" {
			t.Fatalf("self-update must preserve no host-port publishing: %v", run)
		}
	}
	after, err := os.ReadFile(l.envPath())
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("self-update must not modify the persisted proxy environment")
	}
	values := dotenvValues(t, string(after))
	if values["VIRTUAL_HOST"] != "deploy.example.com" || values["VIRTUAL_PORT"] != "8080" {
		t.Fatalf("self-update proxy environment = %+v", values)
	}
}

func TestEditableEnvironmentHidesLauncherManagedValues(t *testing.T) {
	l := &Launcher{ConfigDir: t.TempDir()}
	if err := os.WriteFile(l.envPath(), []byte(
		"NORI_KEY=encryption-secret\n"+
			"NORI_SESSION_KEY=session-secret\n"+
			"NORI_ADMIN_HASH=admin-secret\n"+
			"NORI_CONFIG_VOLUME=config-volume\n"+
			"NORI_SELF_CONTAINER=nori\n"+
			"NORI_SELF_IMAGE=ghcr.io/acme/nori:latest\n"+
			"NORI_PUBLISH_PORT_RANGE=18000-18049\n"+
			"NORI_PUBLISH_NETWORK=nori-publish\n"+
			"NORI_POLL_INTERVAL=30s\n"+
			"VIRTUAL_HOST=nori.example.com\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}

	content, err := l.EditableEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	for _, hidden := range []string{
		"NORI_KEY",
		"NORI_SESSION_KEY",
		"NORI_ADMIN_HASH",
		"NORI_CONFIG_VOLUME",
		"NORI_SELF_CONTAINER",
		"NORI_SELF_IMAGE",
		"NORI_PUBLISH_PORT_RANGE",
		"NORI_PUBLISH_NETWORK",
	} {
		if strings.Contains(content, hidden) {
			t.Errorf("editable environment exposes protected key %s: %q", hidden, content)
		}
	}
	for _, visible := range []string{"NORI_POLL_INTERVAL=30s", "VIRTUAL_HOST=nori.example.com"} {
		if !strings.Contains(content, visible) {
			t.Errorf("editable environment missing %q: %q", visible, content)
		}
	}
}

func TestReplaceEditableEnvironmentPreservesProtectedAndReplacesUserValues(t *testing.T) {
	l := &Launcher{ConfigDir: t.TempDir()}
	if err := os.WriteFile(l.envPath(), []byte(
		"NORI_KEY=encryption-secret\n"+
			"NORI_SESSION_KEY=session-secret\n"+
			"NORI_ADMIN_HASH=admin-secret\n"+
			"NORI_CONFIG_VOLUME=config-volume\n"+
			"NORI_SELF_CONTAINER=nori\n"+
			"NORI_SELF_IMAGE=ghcr.io/acme/nori:latest\n"+
			"NORI_POLL_INTERVAL=60s\n"+
			"OLD_CUSTOM=value\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := l.ReplaceEditableEnvironment(
		"NORI_POLL_INTERVAL=15s\nVIRTUAL_HOST=nori.example.com\n",
	); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(l.envPath())
	if err != nil {
		t.Fatal(err)
	}
	values := dotenvValues(t, string(data))
	for key, want := range map[string]string{
		"NORI_KEY":            "encryption-secret",
		"NORI_SESSION_KEY":    "session-secret",
		"NORI_ADMIN_HASH":     "admin-secret",
		"NORI_CONFIG_VOLUME":  "config-volume",
		"NORI_SELF_CONTAINER": "nori",
		"NORI_SELF_IMAGE":     "ghcr.io/acme/nori:latest",
		"NORI_POLL_INTERVAL":  "15s",
		"VIRTUAL_HOST":        "nori.example.com",
	} {
		if values[key] != want {
			t.Errorf("%s = %q, want %q", key, values[key], want)
		}
	}
	if _, ok := values["OLD_CUSTOM"]; ok {
		t.Errorf("omitted editable value was not removed: %+v", values)
	}
	info, err := os.Stat(l.envPath())
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("environment mode = %o, want 600", got)
	}
}

func TestReplaceEditableEnvironmentRejectsProtectedValuesWithoutChangingFile(t *testing.T) {
	for _, protected := range []string{
		"NORI_KEY",
		"NORI_SESSION_KEY",
		"NORI_ADMIN_HASH",
		"NORI_CONFIG_VOLUME",
		"NORI_SELF_CONTAINER",
		"NORI_SELF_IMAGE",
		"NORI_PUBLISH_PORT_RANGE",
		"NORI_PUBLISH_NETWORK",
	} {
		t.Run(protected, func(t *testing.T) {
			l := &Launcher{ConfigDir: t.TempDir()}
			const original = "NORI_KEY=encryption-secret\nNORI_POLL_INTERVAL=60s\n"
			if err := os.WriteFile(l.envPath(), []byte(original), 0o600); err != nil {
				t.Fatal(err)
			}

			err := l.ReplaceEditableEnvironment(protected + "=replaced\n")
			if err == nil || !strings.Contains(err.Error(), "launcher-managed") {
				t.Fatalf("ReplaceEditableEnvironment error = %v, want launcher-managed rejection", err)
			}
			data, readErr := os.ReadFile(l.envPath())
			if readErr != nil {
				t.Fatal(readErr)
			}
			if string(data) != original {
				t.Fatalf("rejected edit changed environment:\n%s", data)
			}
		})
	}
}

func TestReplaceEditableEnvironmentEmptyPreservesAllProtectedValues(t *testing.T) {
	l := &Launcher{ConfigDir: t.TempDir()}
	const original = "NORI_KEY=encryption-secret\n" +
		"NORI_SESSION_KEY=session-secret\n" +
		"NORI_ADMIN_HASH=admin-secret\n" +
		"NORI_CONFIG_VOLUME=config-volume\n" +
		"NORI_SELF_CONTAINER=nori\n" +
		"NORI_SELF_IMAGE=ghcr.io/acme/nori:latest\n" +
		"NORI_PUBLISH_PORT_RANGE=18000-18049\n" +
		"NORI_PUBLISH_NETWORK=nori-publish\n" +
		"VIRTUAL_HOST=nori.example.com\n"
	if err := os.WriteFile(l.envPath(), []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := l.ReplaceEditableEnvironment(""); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(l.envPath())
	if err != nil {
		t.Fatal(err)
	}
	values := dotenvValues(t, string(data))
	for key, want := range map[string]string{
		"NORI_KEY":                "encryption-secret",
		"NORI_SESSION_KEY":        "session-secret",
		"NORI_ADMIN_HASH":         "admin-secret",
		"NORI_CONFIG_VOLUME":      "config-volume",
		"NORI_SELF_CONTAINER":     "nori",
		"NORI_SELF_IMAGE":         "ghcr.io/acme/nori:latest",
		"NORI_PUBLISH_PORT_RANGE": "18000-18049",
		"NORI_PUBLISH_NETWORK":    "nori-publish",
	} {
		if values[key] != want {
			t.Errorf("%s = %q, want %q", key, values[key], want)
		}
	}
	if _, ok := values["VIRTUAL_HOST"]; ok {
		t.Errorf("empty replacement retained editable value: %+v", values)
	}
}

func TestReplaceEditableEnvironmentRejectsInvalidRuntimeValuesWithoutChangingFile(t *testing.T) {
	tests := map[string]string{
		"invalid duration": "NORI_POLL_INTERVAL=soon\n",
		"zero duration":    "NORI_MONITOR_INTERVAL=0s\n",
		"partial Twilio":   "NORI_TWILIO_ACCOUNT_SID=AC123\n",
	}
	for name, replacement := range tests {
		t.Run(name, func(t *testing.T) {
			l := &Launcher{ConfigDir: t.TempDir()}
			const original = "NORI_KEY=encryption-secret\nNORI_POLL_INTERVAL=60s\n"
			if err := os.WriteFile(l.envPath(), []byte(original), 0o600); err != nil {
				t.Fatal(err)
			}

			if err := l.ReplaceEditableEnvironment(replacement); err == nil {
				t.Fatal("ReplaceEditableEnvironment error = nil, want semantic validation error")
			}
			data, err := os.ReadFile(l.envPath())
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != original {
				t.Fatalf("rejected edit changed environment:\n%s", data)
			}
		})
	}
}

func TestUpdateUsesReplacedEditableEnvironmentFile(t *testing.T) {
	runner := &fakeRunner{}
	l := &Launcher{ConfigDir: t.TempDir(), Runner: runner}
	spec := testRunSpec()
	spec.CurrentImageDigest = "sha256:old"
	writeTestConfig(t, l, spec)

	if err := l.ReplaceEditableEnvironment("VIRTUAL_HOST=new.nori.example.com\n"); err != nil {
		t.Fatal(err)
	}
	if err := l.Update(context.Background(), "sha256:new"); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(l.envPath())
	if err != nil {
		t.Fatal(err)
	}
	values := dotenvValues(t, string(data))
	if values["VIRTUAL_HOST"] != "new.nori.example.com" {
		t.Fatalf("VIRTUAL_HOST = %q, want updated value", values["VIRTUAL_HOST"])
	}
	if len(runner.calls) != 4 {
		t.Fatalf("docker calls = %v", runner.calls)
	}
	assertContainsArgPair(t, runner.calls[3], "--env-file", l.envPath())
}

func TestReplaceEditableEnvironmentDoesNotRewriteUnchangedValues(t *testing.T) {
	l := &Launcher{ConfigDir: t.TempDir()}
	const original = "# existing operator note\nVIRTUAL_HOST=nori.example.com\nNORI_KEY=encryption-secret\n"
	if err := os.WriteFile(l.envPath(), []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := l.ReplaceEditableEnvironment("VIRTUAL_HOST=nori.example.com\n"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(l.envPath())
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != original {
		t.Fatalf("unchanged values rewrote launcher environment:\n%s", data)
	}
}

func testRunSpec() RunSpec {
	return RunSpec{
		Image:         "ghcr.io/acme/nori:latest",
		ContainerName: "nori",
		Ports:         []string{"8080:8080"},
		Volumes:       []string{"/var/run/docker.sock:/var/run/docker.sock", "nori-data:/data", "nori-config:/config"},
		Labels:        map[string]string{"nori.service": "nori"},
		Restart:       "unless-stopped",
		ConfigVolume:  "nori-config",
	}
}

func writeTestConfig(t *testing.T, l *Launcher, spec RunSpec) {
	t.Helper()
	if err := os.WriteFile(l.envPath(), []byte("NORI_KEY=test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.writeSpec(spec); err != nil {
		t.Fatal(err)
	}
}

func dotenvValues(t *testing.T, content string) map[string]string {
	t.Helper()
	values, err := parseEnvironment(content)
	if err != nil {
		t.Fatalf("parse dotenv: %v", err)
	}
	return values
}

func assertContainsArgs(t *testing.T, args []string, want string) {
	t.Helper()
	for _, arg := range args {
		if arg == want {
			return
		}
	}
	t.Fatalf("args %v do not contain %q", args, want)
}

func assertContainsArgPair(t *testing.T, args []string, first, second string) {
	t.Helper()
	for i := 0; i+1 < len(args); i++ {
		if args[i] == first && args[i+1] == second {
			return
		}
	}
	t.Fatalf("args %v do not contain pair %q, %q", args, first, second)
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type scriptRunner struct {
	calls       [][]string
	inspectErrs map[string]error
	outputs     map[string]string
}

func (s *scriptRunner) Run(_ context.Context, name string, args ...string) error {
	call := append([]string{name}, args...)
	s.calls = append(s.calls, call)
	return nil
}

func (s *scriptRunner) Output(_ context.Context, name string, args ...string) (string, error) {
	key := strings.Join(append([]string{name}, args...), " ")
	if err, ok := s.inspectErrs[key]; ok {
		return "", err
	}
	return s.outputs[key], nil
}

func TestLauncherUpPublishPortsBootstrapAndUpdate(t *testing.T) {
	t.Run("bootstrap default network and range", func(t *testing.T) {
		runner := &scriptRunner{
			inspectErrs: map[string]error{
				"docker container inspect --format {{.Id}} nori": os.ErrNotExist,
				"docker network inspect nori-publish":            os.ErrNotExist,
			},
		}
		l := &Launcher{
			ConfigDir: t.TempDir(),
			Runner:    runner,
			Random:    bytes.NewReader(bytes.Repeat([]byte{7}, 64)),
		}
		err := l.Up(context.Background(), UpOptions{
			Image:             "ghcr.io/acme/nori:latest",
			AdminPasswordHash: "hashed",
			PublishPorts:      "18000-18049",
		})
		if err != nil {
			t.Fatal(err)
		}
		spec, err := l.Load()
		if err != nil {
			t.Fatal(err)
		}
		if spec.PublishPortMapping != "18000-18049:18000-18049" || spec.PublishNetwork != "nori-publish" {
			t.Fatalf("unexpected publish spec: %+v", spec)
		}
		envData, err := os.ReadFile(l.envPath())
		if err != nil {
			t.Fatal(err)
		}
		values := dotenvValues(t, string(envData))
		if values["NORI_PUBLISH_PORT_RANGE"] != "18000-18049" {
			t.Fatalf("NORI_PUBLISH_PORT_RANGE = %q, want 18000-18049", values["NORI_PUBLISH_PORT_RANGE"])
		}
		if len(runner.calls) != 2 {
			t.Fatalf("calls = %v, want network create + docker run", runner.calls)
		}
		assertContainsArgPair(t, runner.calls[0], "--label", "nori.managed=true")
		assertContainsArgPair(t, runner.calls[0], "--label", "nori.role=publish")
		assertContainsArgs(t, runner.calls[0], "nori-publish")
		assertContainsArgPair(t, runner.calls[1], "-p", "8080:8080")
		assertContainsArgPair(t, runner.calls[1], "-p", "18000-18049:18000-18049")
		assertContainsArgPair(t, runner.calls[1], "--network", "nori-publish")
	})

	t.Run("host ip prefix with existing custom network uses create connect start", func(t *testing.T) {
		runner := &scriptRunner{
			inspectErrs: map[string]error{
				"docker container inspect --format {{.Id}} nori": os.ErrNotExist,
				"docker network inspect custom-pub":              os.ErrNotExist,
			},
		}
		l := &Launcher{
			ConfigDir: t.TempDir(),
			Runner:    runner,
			Random:    bytes.NewReader(bytes.Repeat([]byte{7}, 64)),
		}
		err := l.Up(context.Background(), UpOptions{
			Image:             "ghcr.io/acme/nori:latest",
			AdminPasswordHash: "hashed",
			Network:           "proxy-net",
			PublishPorts:      "127.0.0.1:18000-18009",
			PublishNetwork:    "custom-pub",
		})
		if err != nil {
			t.Fatal(err)
		}
		spec, err := l.Load()
		if err != nil {
			t.Fatal(err)
		}
		if spec.PublishPortMapping != "127.0.0.1:18000-18009:18000-18009" || spec.PublishNetwork != "custom-pub" {
			t.Fatalf("unexpected spec: %+v", spec)
		}
		envData, err := os.ReadFile(l.envPath())
		if err != nil {
			t.Fatal(err)
		}
		values := dotenvValues(t, string(envData))
		if values["NORI_PUBLISH_PORT_RANGE"] != "18000-18009" || values["NORI_PUBLISH_NETWORK"] != "custom-pub" {
			t.Fatalf("unexpected env: %+v", values)
		}
		if len(runner.calls) != 4 {
			t.Fatalf("calls = %v, want network create + create + connect + start", runner.calls)
		}
		if runner.calls[1][1] != "create" {
			t.Fatalf("expected docker create, got %v", runner.calls[1])
		}
		assertContainsArgPair(t, runner.calls[1], "--network", "proxy-net")
		assertContainsArgPair(t, runner.calls[1], "-p", "127.0.0.1:18000-18009:18000-18009")
		if !equal(runner.calls[2], []string{"docker", "network", "connect", "custom-pub", "nori"}) {
			t.Fatalf("connect call = %v", runner.calls[2])
		}
		if !equal(runner.calls[3], []string{"docker", "start", "nori"}) {
			t.Fatalf("start call = %v", runner.calls[3])
		}

		// Update preserves publish mapping and network across self-updates.
		runner.calls = nil
		if err := l.Update(context.Background(), "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"); err != nil {
			t.Fatal(err)
		}
		foundCreate := false
		for _, c := range runner.calls {
			if len(c) > 1 && c[1] == "create" {
				foundCreate = true
				assertContainsArgPair(t, c, "-p", "127.0.0.1:18000-18009:18000-18009")
			}
		}
		if !foundCreate {
			t.Fatalf("Update did not preserve publish create/connect flow: %v", runner.calls)
		}

		// Clearing publish ports removes spec fields and env keys.
		runner.calls = nil
		if err := l.Up(context.Background(), UpOptions{ClearPublishPorts: true}); err != nil {
			t.Fatal(err)
		}
		spec, err = l.Load()
		if err != nil {
			t.Fatal(err)
		}
		if spec.PublishPortMapping != "" || spec.PublishNetwork != "" {
			t.Fatalf("publish fields not cleared: %+v", spec)
		}
		envData, err = os.ReadFile(l.envPath())
		if err != nil {
			t.Fatal(err)
		}
		values = dotenvValues(t, string(envData))
		if _, ok := values["NORI_PUBLISH_PORT_RANGE"]; ok {
			t.Fatalf("NORI_PUBLISH_PORT_RANGE should be removed")
		}
		if _, ok := values["NORI_PUBLISH_NETWORK"]; ok {
			t.Fatalf("NORI_PUBLISH_NETWORK should be removed")
		}
	})

	t.Run("rejects host network with publish ports", func(t *testing.T) {
		l := &Launcher{
			ConfigDir: t.TempDir(),
			Runner:    &fakeRunner{},
			Random:    bytes.NewReader(bytes.Repeat([]byte{7}, 64)),
		}
		err := l.Up(context.Background(), UpOptions{
			Image:             "ghcr.io/acme/nori:latest",
			AdminPasswordHash: "hashed",
			Network:           "host",
			PublishPorts:      "18000-18009",
		})
		if err == nil {
			t.Fatal("expected error combining --network host with --publish-ports")
		}
	})
}

func TestRootlessSocketSurvivesUpdate(t *testing.T) {
	runner := &fakeRunner{}
	l := &Launcher{ConfigDir: t.TempDir(), Runner: runner}
	mount := "/run/user/1000/podman/podman.sock:/var/run/docker.sock"
	opts := UpOptions{Image: "ghcr.io/acme/nori:latest", AdminPasswordHash: "existing", Volumes: []string{mount}}
	if err := l.Up(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	if err := l.Update(t.Context(), "sha256:new"); err != nil {
		t.Fatal(err)
	}
	args := runner.calls[len(runner.calls)-1]
	assertContainsArgs(t, args, mount)
	assertContainsArgs(t, args, "NORI_DOCKER_SOCKET=/run/user/1000/podman/podman.sock")
	for _, arg := range args {
		if arg == "/var/run/docker.sock:/var/run/docker.sock" {
			t.Fatal("replacement also mounts the system socket")
		}
	}
}
