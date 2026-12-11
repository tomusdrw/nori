package docker

import "testing"

func TestDigestForImage(t *testing.T) {
	containers := []Container{
		{Image: "postgres:16", Digest: "sha256:db"},
		{Image: "localhost:5000/me/app:latest", Digest: "sha256:app"},
	}
	for _, ref := range []string{"localhost:5000/me/app", "localhost:5000/me/app:v1", "localhost:5000/me/app@sha256:abc"} {
		if got := DigestForImage(containers, ref); got != "sha256:app" {
			t.Errorf("DigestForImage(%q) = %q, want sha256:app", ref, got)
		}
	}
	if got := DigestForImage(containers, "ghcr.io/me/other:latest"); got != "" {
		t.Errorf("unexpected digest for unrelated image: %q", got)
	}
}

func TestDigestForImageDuringManagedRollout(t *testing.T) {
	// All containers can use the same nginx image repository. Docker preserves
	// the candidate role label when Nori renames the promoted container.
	containers := []Container{}
	for _, item := range []struct{ name, role, digest string }{
		{"nori-7-router", "router", "sha256:router"},
		{"nori-7-app-candidate", "candidate", "sha256:next"},
		{"nori-7-app-rollback", "candidate", "sha256:previous"},
		{"nori-7-app", "candidate", "sha256:current"},
	} {
		containers = append(containers, Container{
			Name: item.name, Image: "nginx:stable-alpine", Digest: item.digest,
			Labels: map[string]string{"nori.template": "1", "nori.service-id": "7", "nori.role": item.role},
		})
	}
	if got := DigestForImage(containers, "nginx:stable-alpine"); got != "sha256:current" {
		t.Errorf("rollout digest = %q, want sha256:current", got)
	}
}

func TestDigestForImagePrefersRunningManifestPin(t *testing.T) {
	cs := []Container{{Image: "ghcr.io/acme/app@sha256:index", Digest: "sha256:platform"}}
	if got := DigestForImage(cs, "ghcr.io/acme/app:latest"); got != "sha256:index" {
		t.Fatalf("got %q, want running index", got)
	}
}
