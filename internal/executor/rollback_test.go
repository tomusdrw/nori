package executor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"nori/internal/docker"
	"nori/internal/store"
)

func TestRollbackPinsImageAndProtectsItUntilManualSuccess(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	svc := &store.Service{Name: "app", WatchedImage: "registry:5000/org/app:stable", Policy: store.PolicyImmediate,
		DeployScript: `echo "$TARGET_IMAGE $IMAGE $TARGET_DIGEST"`}
	if err := st.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	image := "registry:5000/org/app@" + digest
	// Pre-upgrade history has only the digest.
	source := &store.Deployment{ServiceID: svc.ID, Trigger: store.TriggerManual, TargetDigest: digest, Status: store.DeploySuccess}
	if err := st.CreateDeployment(ctx, source); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateDeployment(ctx, &store.Deployment{ServiceID: svc.ID, Status: store.DeployFailed, TargetDigest: digest}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetManuallyStopped(ctx, svc.ID, true); err != nil {
		t.Fatal(err)
	}
	ex := New(st, OSRunner{}, nil, 0) // Rollback must not resolve the latest tag.
	release, err := ex.BeginServiceOperation(ctx, svc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ex.Rollback(ctx, svc.ID, source.ID); !errors.Is(err, ErrServiceBusy) {
		t.Fatalf("concurrent rollback: %v", err)
	}
	release()
	if err := st.SetEnvFile(ctx, svc.ID, "TARGET_IMAGE=wrong"); err != nil {
		t.Fatal(err)
	}
	if _, err := ex.Rollback(ctx, svc.ID, source.ID); err == nil {
		t.Fatal("allowed dotenv to change the rollback target")
	}
	if err := st.SetEnvFile(ctx, svc.ID, ""); err != nil {
		t.Fatal(err)
	}
	id, err := ex.Rollback(ctx, svc.ID, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	d := waitForDeployment(t, st, id)
	if d.Status != store.DeploySuccess || d.Trigger != store.TriggerRollback || d.RollbackOf != source.ID ||
		d.TargetImage != image || d.TargetDigest != digest || d.Log != image+" "+image+" "+digest+"\n" {
		t.Fatalf("rollback: %+v", d)
	}
	checkState := func(active bool) {
		t.Helper()
		got, err := st.GetService(ctx, svc.ID)
		if err != nil || got.RollbackActive != active || got.ManuallyStopped || got.WatchedImage != svc.WatchedImage || got.Policy != svc.Policy {
			t.Fatalf("service state: %+v, %v", got, err)
		}
	}
	checkState(true)
	ex = New(st, &fakeRunner{err: errors.New("bad release")}, func(context.Context, string) (string, error) {
		return "sha256:" + strings.Repeat("b", 64), nil
	}, 0)
	for _, trigger := range []string{store.TriggerAuto, store.TriggerScheduled} {
		if _, err := ex.Deploy(ctx, svc.ID, trigger); err == nil {
			t.Fatalf("%s overwrote rollback", trigger)
		}
	}
	id, err = ex.Deploy(ctx, svc.ID, store.TriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	waitForFailure(t, st, ctx, id)
	checkState(true)
	ex = New(st, OSRunner{}, ex.latest, 0)
	id, err = ex.Deploy(ctx, svc.ID, store.TriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	waitForSuccess(t, st, ctx, id)
	checkState(false)
}

func TestRollbackTemplateAndInvalidSources(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	svc := &store.Service{Name: "web", WatchedImage: "app:latest", Policy: store.PolicyManual,
		DeploymentMode: store.DeploymentModeSingleContainer,
		TemplateConfig: `{"version":1,"internal_port":8080,"restart_policy":"always","health":{"command":"true","timeout_seconds":5}}`}
	if err := st.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("1", 64)
	dk := &docker.Fake{}
	ex := New(st, nil, nil, 0)
	ex.SetDocker(dk)
	for _, source := range []*store.Deployment{
		{Status: store.DeployFailed, TargetDigest: digest},
		{Status: store.DeployRunning, TargetDigest: digest},
		{Status: store.DeploySuccess},
		{Status: store.DeploySuccess, TargetDigest: "latest"},
		{Status: store.DeploySuccess, TargetDigest: digest, TargetImage: "other@" + digest},
	} {
		source.ServiceID = svc.ID
		if err := st.CreateDeployment(ctx, source); err != nil {
			t.Fatal(err)
		}
		if _, err := ex.Rollback(ctx, svc.ID, source.ID); !errors.Is(err, ErrRollbackTarget) {
			t.Fatalf("source %+v: %v", source, err)
		}
	}
	if _, err := ex.Rollback(ctx, svc.ID, 9999); !errors.Is(err, ErrRollbackTarget) {
		t.Fatalf("unknown source: %v", err)
	}
	source := &store.Deployment{ServiceID: svc.ID, Status: store.DeploySuccess, TargetDigest: digest, TargetImage: "app@" + digest}
	if err := st.CreateDeployment(ctx, source); err != nil {
		t.Fatal(err)
	}
	if _, err := ex.Rollback(ctx, svc.ID, source.ID); !errors.Is(err, ErrRollbackTarget) {
		t.Fatalf("already deployed image: %v", err)
	}
	if err := st.CreateDeployment(ctx, &store.Deployment{ServiceID: svc.ID, Status: store.DeploySuccess, TargetDigest: "sha256:" + strings.Repeat("2", 64)}); err != nil {
		t.Fatal(err)
	}
	id, err := ex.Rollback(ctx, svc.ID, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitForSuccess(t, st, ctx, id)
	if len(dk.Operations) == 0 || dk.Operations[0] != "pull app@"+digest {
		t.Fatalf("expected pinned pull: %v", dk.Operations)
	}
}
