package store

import (
	"context"
	"strings"
	"testing"
)

func TestDeploymentBoundedReads(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	svc := &Service{Name: "app", WatchedImage: "nginx", Policy: PolicyManual}
	if err := st.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	d := &Deployment{ServiceID: svc.ID, Trigger: TriggerManual, Status: DeploySuccess, Log: strings.Repeat("large-output", 100000) + "tail"}
	if err := st.CreateDeployment(ctx, d); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{0, 4, 100} {
		got, err := st.GetDeploymentWithLogLimit(ctx, d.ID, limit)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Log) != limit || got.Log != d.Log[len(d.Log)-limit:] {
			t.Fatalf("log not limited to %d bytes", limit)
		}
	}
	rows, err := st.ListDeploymentSummaries(ctx, svc.ID, 10)
	if err != nil || len(rows) != 1 || rows[0].Log != "" || rows[0].ID != d.ID {
		t.Fatalf("summaries: %+v %v", rows, err)
	}
}

func TestDeploymentRollbackMigration(t *testing.T) {
	ctx := context.Background()
	path, key := t.TempDir()+"/legacy.db", make([]byte, 32)
	st, err := Open(path, key)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Name: "app", WatchedImage: "app:latest", Policy: PolicyScheduled}
	if err := st.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	source := &Deployment{ServiceID: svc.ID, Status: DeploySuccess, TargetDigest: "sha256:" + strings.Repeat("a", 64)}
	if err := st.CreateDeployment(ctx, source); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec("ALTER TABLE deployment DROP COLUMN target_image; ALTER TABLE deployment DROP COLUMN rollback_of"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, err = Open(path, key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	got, err := st.GetDeployment(ctx, source.ID)
	if err != nil || got.TargetDigest != source.TargetDigest || got.RollbackOf != 0 || got.TargetImage != "" {
		t.Fatalf("legacy deployment: %+v, %v", got, err)
	}
}
