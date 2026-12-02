package docker

import (
	"context"
	"testing"
)

func TestFake_ImplementsClient(t *testing.T) {
	var c Client = &Fake{Containers: map[string][]Container{
		// Populate with a Health state and ExitCode for the test coverage of new fields
		"blog": {{Name: "blog-web", State: "running", Digest: "sha256:abc", Health: "healthy", ExitCode: 0}},
	}}
	got, err := c.ListByService(context.Background(), "blog")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].State != "running" {
		t.Fatalf("unexpected: %+v", got)
	}
	// Ensure new fields are present and populated in the fake path
	if got[0].Health != "healthy" {
		t.Fatalf("expected Health to be 'healthy', got %q", got[0].Health)
	}
	if got[0].ExitCode != 0 {
		t.Fatalf("expected ExitCode to be 0, got %d", got[0].ExitCode)
	}
}

func TestFakePublishNetworkOperations(t *testing.T) {
	ctx := context.Background()
	f := &Fake{
		Containers: map[string][]Container{
			"sadoc": {{
				Name:       "sadoc",
				State:      "running",
				Labels:     map[string]string{"nori.service": "sadoc", "nori.role": "app"},
				NetworkIPs: map[string]string{"nori-publish": "172.25.0.4"},
			}},
		},
	}
	// 1. EnsurePublishNetwork creates a non-internal bridge network labeled nori.managed=true, nori.role=publish; idempotent on second call.
	if err := f.EnsurePublishNetwork(ctx, "nori-publish"); err != nil {
		t.Fatalf("EnsurePublishNetwork: %v", err)
	}
	if err := f.EnsurePublishNetwork(ctx, "nori-publish"); err != nil {
		t.Fatalf("EnsurePublishNetwork second call: %v", err)
	}
	netRes, ok := f.Networks["nori-publish"]
	if !ok || netRes.Labels["nori.managed"] != "true" || netRes.Labels["nori.role"] != "publish" {
		t.Fatalf("unexpected publish network resource: %+v", netRes)
	}

	// 2. EnsurePublishNetwork rejects an existing internal network.
	f.InternalNetworks = map[string]bool{"isolated": true}
	if err := f.EnsurePublishNetwork(ctx, "isolated"); err == nil {
		t.Fatal("expected error for existing internal network")
	}

	// 3. ConnectSelfToNetwork attaches selfContainer and SelfNetworks returns it.
	if err := f.ConnectSelfToNetwork(ctx, "nori", "nori-publish"); err != nil {
		t.Fatalf("ConnectSelfToNetwork: %v", err)
	}
	nets, err := f.SelfNetworks(ctx, "nori")
	if err != nil {
		t.Fatalf("SelfNetworks: %v", err)
	}
	if len(nets) != 1 || nets[0] != "nori-publish" {
		t.Fatalf("SelfNetworks = %v, want [nori-publish]", nets)
	}

	// 4. ListByService preserves Labels and NetworkIPs.
	got, err := f.ListByService(ctx, "sadoc")
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Labels["nori.role"] != "app" || got[0].NetworkIPs["nori-publish"] != "172.25.0.4" {
		t.Fatalf("unexpected container metadata: %+v", got[0])
	}
}
