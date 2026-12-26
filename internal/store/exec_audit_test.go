package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestExecAuditPersistenceAndServiceDeletion(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "audit.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	svcA := &Service{Name: "api", WatchedImage: "nginx:1", Policy: PolicyManual}
	svcB := &Service{Name: "worker", WatchedImage: "nginx:1", Policy: PolicyManual}
	if err := st.CreateService(ctx, svcA); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateService(ctx, svcB); err != nil {
		t.Fatal(err)
	}

	t0 := time.Unix(1700000000, 0).UTC()
	first := &ExecAudit{
		ServiceID:   svcA.ID,
		ServiceName: svcA.Name,
		Tool:        "exec_container_command",
		ClientID:    "cli-1",
		Target:      "api-1",
		Command:     []string{"psql", "-Atc", "SELECT 1"},
		Reason:      "check db",
		ExitCode:    0,
		Truncated:   false,
		StartedAt:   t0,
		DurationMS:  42,
	}
	second := &ExecAudit{
		ServiceID:   svcA.ID,
		ServiceName: svcA.Name,
		Tool:        "run_one_shot",
		ClientID:    "cli-2",
		Target:      "docker.io/library/alpine:3.21",
		Command:     []string{"sleep", "30"},
		Reason:      "timeout check",
		ExitCode:    -1,
		TimedOut:    true,
		Truncated:   true,
		Error:       "command timed out after 1s",
		StartedAt:   t0.Add(10 * time.Second),
		DurationMS:  1005,
	}
	other := &ExecAudit{
		ServiceID:   svcB.ID,
		ServiceName: svcB.Name,
		Tool:        "exec_container_command",
		ClientID:    "cli-1",
		Target:      "worker-1",
		Command:     []string{"id"},
		Reason:      "inspect user",
		ExitCode:    0,
		StartedAt:   t0.Add(5 * time.Second),
		DurationMS:  7,
	}
	for _, entry := range []*ExecAudit{first, other, second} {
		if err := st.RecordExecAudit(ctx, entry); err != nil {
			t.Fatal(err)
		}
		if entry.ID <= 0 {
			t.Fatalf("expected positive audit ID, got %d", entry.ID)
		}
	}

	listA, err := st.ListExecAudits(ctx, svcA.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(listA) != 2 {
		t.Fatalf("len(listA) = %d, want 2", len(listA))
	}
	if listA[0].ID != second.ID || !listA[0].TimedOut || !listA[0].Truncated || listA[0].ExitCode != -1 || listA[0].Error != second.Error {
		t.Fatalf("unexpected newest entry: %+v", listA[0])
	}
	if !slices.Equal(listA[1].Command, first.Command) || listA[1].Reason != first.Reason || listA[1].ClientID != first.ClientID {
		t.Fatalf("unexpected older entry: %+v", listA[1])
	}

	all, err := st.ListExecAudits(ctx, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].ID != second.ID || all[1].ID != other.ID {
		t.Fatalf("unexpected limited global list: %+v", all)
	}

	// Deleting the service must preserve the audit trail.
	if err := st.DeleteService(ctx, svcA.ID); err != nil {
		t.Fatal(err)
	}
	retained, err := st.ListExecAudits(ctx, svcA.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(retained) != 2 {
		t.Fatalf("audit rows lost after service deletion: got %d", len(retained))
	}
}
