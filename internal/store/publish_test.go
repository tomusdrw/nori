package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func TestPublishPortAllocationLifecycle(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, 32)
	dbPath := filepath.Join(t.TempDir(), "nori.db")
	st, err := Open(dbPath, key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. Enabling publish when pool is not set returns ErrPublishPoolDisabled.
	disabledSvc := &Service{
		Name:                 "svc-disabled",
		WatchedImage:         "ghcr.io/acme/a:latest",
		Policy:               PolicyManual,
		DeployScript:         "echo hi",
		PublishEnabled:       true,
		PublishContainerPort: 8765,
		PublishRequireAuth:   true,
	}
	if err := st.SaveServiceConfig(ctx, disabledSvc, nil, nil); !errors.Is(err, ErrPublishPoolDisabled) {
		t.Fatalf("SaveServiceConfig without pool = %v, want ErrPublishPoolDisabled", err)
	}

	// 2. Pool 18000..18001 allocates lowest free ports sequentially.
	st.SetPublishPool(18000, 18001)
	svc1 := &Service{
		Name:                 "svc1",
		WatchedImage:         "ghcr.io/acme/a:latest",
		Policy:               PolicyManual,
		DeployScript:         "echo hi",
		PublishEnabled:       true,
		PublishContainerPort: 8765,
		PublishRequireAuth:   true,
	}
	if err := st.SaveServiceConfig(ctx, svc1, nil, nil); err != nil {
		t.Fatalf("create svc1: %v", err)
	}
	if svc1.PublishPort == nil || *svc1.PublishPort != 18000 {
		t.Fatalf("svc1.PublishPort = %v, want 18000", svc1.PublishPort)
	}

	svc2 := &Service{
		Name:                 "svc2",
		WatchedImage:         "ghcr.io/acme/b:latest",
		Policy:               PolicyManual,
		DeployScript:         "echo hi",
		PublishEnabled:       true,
		PublishContainerPort: 8080,
		PublishRequireAuth:   false,
	}
	if err := st.SaveServiceConfig(ctx, svc2, nil, nil); err != nil {
		t.Fatalf("create svc2: %v", err)
	}
	if svc2.PublishPort == nil || *svc2.PublishPort != 18001 {
		t.Fatalf("svc2.PublishPort = %v, want 18001", svc2.PublishPort)
	}

	// 3. Exhaustion returns ErrPublishPoolExhausted and leaves DB unchanged.
	svc3 := &Service{
		Name:                 "svc3",
		WatchedImage:         "ghcr.io/acme/c:latest",
		Policy:               PolicyManual,
		DeployScript:         "echo hi",
		PublishEnabled:       true,
		PublishContainerPort: 3000,
		PublishRequireAuth:   true,
	}
	if err := st.SaveServiceConfig(ctx, svc3, nil, nil); !errors.Is(err, ErrPublishPoolExhausted) {
		t.Fatalf("create svc3 = %v, want ErrPublishPoolExhausted", err)
	}
	if _, err := st.GetServiceByName(ctx, "svc3"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("svc3 should not exist after exhaustion, got err=%v", err)
	}

	// 4. Updating svc1 preserves port 18000 (no port drift).
	prev1, err := st.GetService(ctx, svc1.ID)
	if err != nil {
		t.Fatal(err)
	}
	upd1 := *prev1
	upd1.Description = "updated"
	upd1.PublishContainerPort = 9000
	if err := st.SaveServiceConfig(ctx, &upd1, nil, prev1); err != nil {
		t.Fatalf("update svc1: %v", err)
	}
	if upd1.PublishPort == nil || *upd1.PublishPort != 18000 {
		t.Fatalf("upd1.PublishPort = %v, want 18000", upd1.PublishPort)
	}

	// 5. Disabling publish clears PublishContainerPort and PublishPort and frees 18000.
	prev1b, err := st.GetService(ctx, svc1.ID)
	if err != nil {
		t.Fatal(err)
	}
	disable1 := *prev1b
	disable1.PublishEnabled = false
	if err := st.SaveServiceConfig(ctx, &disable1, nil, prev1b); err != nil {
		t.Fatalf("disable svc1: %v", err)
	}
	if disable1.PublishContainerPort != 0 || disable1.PublishPort != nil {
		t.Fatalf("disabled svc1 = containerPort:%d port:%v, want 0/nil", disable1.PublishContainerPort, disable1.PublishPort)
	}
	if err := st.SaveServiceConfig(ctx, svc3, nil, nil); err != nil {
		t.Fatalf("create svc3 after release: %v", err)
	}
	if svc3.PublishPort == nil || *svc3.PublishPort != 18000 {
		t.Fatalf("svc3.PublishPort = %v, want 18000", svc3.PublishPort)
	}

	// 6. Deleting svc2 frees 18001.
	if err := st.DeleteService(ctx, svc2.ID); err != nil {
		t.Fatal(err)
	}
	svc4 := &Service{
		Name:                 "svc4",
		WatchedImage:         "ghcr.io/acme/d:latest",
		Policy:               PolicyManual,
		DeployScript:         "echo hi",
		PublishEnabled:       true,
		PublishContainerPort: 4000,
		PublishRequireAuth:   true,
	}
	if err := st.SaveServiceConfig(ctx, svc4, nil, nil); err != nil {
		t.Fatalf("create svc4: %v", err)
	}
	if svc4.PublishPort == nil || *svc4.PublishPort != 18001 {
		t.Fatalf("svc4.PublishPort = %v, want 18001", svc4.PublishPort)
	}

	// 7. Review Focus #4: Shrunk pool keeps out-of-range DB assignment intact; re-save reallocates in-pool port.
	st.SetPublishPool(18040, 18045)
	svcOut := &Service{
		Name:                 "svc-out",
		WatchedImage:         "ghcr.io/acme/e:latest",
		Policy:               PolicyManual,
		DeployScript:         "echo hi",
		PublishEnabled:       true,
		PublishContainerPort: 5000,
		PublishRequireAuth:   true,
	}
	if err := st.SaveServiceConfig(ctx, svcOut, nil, nil); err != nil {
		t.Fatal(err)
	}
	if svcOut.PublishPort == nil || *svcOut.PublishPort != 18040 {
		t.Fatalf("svcOut.PublishPort = %v, want 18040", svcOut.PublishPort)
	}
	// Simulate restart with shrunk pool 18000..18010.
	st.SetPublishPool(18000, 18010)
	reloaded, err := st.GetService(ctx, svcOut.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.PublishPort == nil || *reloaded.PublishPort != 18040 {
		t.Fatalf("reloaded out-of-range port = %v, want 18040 preserved", reloaded.PublishPort)
	}
	resaved := *reloaded
	if err := st.SaveServiceConfig(ctx, &resaved, nil, reloaded); err != nil {
		t.Fatalf("re-save out-of-range service: %v", err)
	}
	if resaved.PublishPort == nil || *resaved.PublishPort != 18002 {
		t.Fatalf("resaved.PublishPort = %v, want 18002 (lowest free in 18000..18010)", resaved.PublishPort)
	}

	// 8. Migration test on pre-existing DB lacking publish_* columns.
	legacyPath := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open("sqlite", dsn(legacyPath))
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.Exec(`CREATE TABLE service (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		watched_image TEXT NOT NULL,
		policy TEXT NOT NULL,
		cron_expr TEXT NOT NULL DEFAULT '',
		deploy_script TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	INSERT INTO service (name, watched_image, policy, created_at, updated_at) VALUES ('old', 'nginx:latest', 'manual', 1, 1);`)
	if err != nil {
		t.Fatal(err)
	}
	rawDB.Close()

	migrated, err := Open(legacyPath, key)
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	defer migrated.Close()
	oldSvc, err := migrated.GetServiceByName(ctx, "old")
	if err != nil {
		t.Fatalf("GetServiceByName(old): %v", err)
	}
	if oldSvc.PublishEnabled || oldSvc.PublishContainerPort != 0 || oldSvc.PublishPort != nil || !oldSvc.PublishRequireAuth {
		t.Fatalf("unexpected migrated defaults: %+v", oldSvc)
	}
}
