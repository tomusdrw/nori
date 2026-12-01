package resources

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"nori/internal/store"
)

func TestHostAlertPolicyValidationAndPersistence(t *testing.T) {
	st, _ := resourceTestStore(t)
	ctx := t.Context()

	got, err := LoadHostAlertPolicy(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	if got != DefaultHostAlertPolicy() {
		t.Fatalf("default policy = %+v, want %+v", got, DefaultHostAlertPolicy())
	}

	for _, bad := range []HostAlertPolicy{
		{CPUWarningPercent: -1, SustainedMinutes: 3},
		{CPUWarningPercent: 101, SustainedMinutes: 3},
		{CPUWarningPercent: 90, CPUCriticalPercent: 80, SustainedMinutes: 3},
		{MemoryWarningPercent: 85, MemoryCriticalPercent: 70, SustainedMinutes: 3},
		{CPUWarningPercent: 80, SustainedMinutes: 0},
		{CPUWarningPercent: 80, SustainedMinutes: 61},
	} {
		if err := SaveHostAlertPolicy(ctx, st, bad); err == nil {
			t.Errorf("expected validation error for %+v", bad)
		}
	}

	custom := HostAlertPolicy{
		CPUWarningPercent:     75,
		CPUCriticalPercent:    90,
		MemoryWarningPercent:  82,
		MemoryCriticalPercent: 0, // disabled
		SustainedMinutes:      5,
	}
	if err := SaveHostAlertPolicy(ctx, st, custom); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadHostAlertPolicy(ctx, st)
	if err != nil || reloaded != custom {
		t.Fatalf("reloaded = %+v (err=%v), want %+v", reloaded, err, custom)
	}
}

func TestHostAlertsSustainedEscalationRecoveryAndRetry(t *testing.T) {
	st, _ := resourceTestStore(t)
	ctx := t.Context()
	if err := SaveHostAlertPolicy(ctx, st, HostAlertPolicy{
		CPUWarningPercent:     80,
		CPUCriticalPercent:    95,
		MemoryWarningPercent:  85,
		MemoryCriticalPercent: 95,
		SustainedMinutes:      2,
	}); err != nil {
		t.Fatal(err)
	}

	var messages []string
	var failNext bool
	send := func(_ context.Context, msg, path string) error {
		if path != "/resources" {
			t.Fatalf("unexpected alert path %q", path)
		}
		if failNext {
			failNext = false
			return errors.New("twilio temporary outage")
		}
		messages = append(messages, msg)
		return nil
	}
	m := NewMonitor(st, nil, send)
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	tick := func(offset time.Duration, cpu, mem float64) error {
		return m.checkHostAlerts(ctx, store.ResourceSnapshot{
			At: base.Add(offset),
			Readings: []store.ResourceReading{{
				Key:   "host:system",
				Name:  "Machine",
				Kind:  "host",
				State: "available",
				Values: map[string]float64{
					"cpu":            cpu,
					"memory":         mem / 100 * float64(16<<30),
					"memory_total":   float64(16 << 30),
					"memory_percent": mem,
				},
			}},
		})
	}

	// Single brief spike must not alert (SustainedMinutes = 2).
	if err := tick(0, 85, 50); err != nil {
		t.Fatal(err)
	}
	if err := tick(time.Minute, 40, 50); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 0 {
		t.Fatalf("brief spike alerted: %v", messages)
	}

	// Two consecutive minutes above 80% fires CPU warning; delivery failure retries next tick.
	if err := tick(2*time.Minute, 84, 50); err != nil {
		t.Fatal(err)
	}
	failNext = true
	if err := tick(3*time.Minute, 86, 50); err == nil {
		t.Fatal("expected delivery error to propagate")
	}
	if err := tick(4*time.Minute, 87, 50); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || !strings.Contains(messages[0], "host CPU warning") {
		t.Fatalf("expected CPU warning after retry, got %v", messages)
	}

	// Staying in warning within 24h must not spam.
	if err := tick(5*time.Minute, 88, 50); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 {
		t.Fatalf("duplicate warning sent: %v", messages)
	}

	// Escalating to critical for 2 consecutive minutes sends a critical alert.
	if err := tick(6*time.Minute, 96, 50); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 {
		t.Fatalf("1-minute critical escalated too early: %v", messages)
	}
	if err := tick(7*time.Minute, 97, 50); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 || !strings.Contains(messages[1], "host CPU critical") {
		t.Fatalf("expected CPU critical escalation, got %v", messages)
	}

	// Cooling down from critical to warning does not send an extra warning SMS.
	if err := tick(8*time.Minute, 85, 50); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 {
		t.Fatalf("cooldown warning spammed: %v", messages)
	}

	// A restarted monitor remembers the active critical state and sends recovery once healthy.
	m = NewMonitor(st, nil, send)
	if err := tick(9*time.Minute, 35, 50); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 3 || !strings.Contains(messages[2], "host CPU recovered") {
		t.Fatalf("expected CPU recovery after restart, got %v", messages)
	}

	// Memory warning fires independently with memory size details.
	if err := tick(10*time.Minute, 30, 88); err != nil {
		t.Fatal(err)
	}
	if err := tick(11*time.Minute, 30, 89); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 4 || !strings.Contains(messages[3], "host memory warning") || !strings.Contains(messages[3], "of 16.0 GiB") {
		t.Fatalf("expected memory warning with size detail, got %v", messages)
	}

	// Persistent warning after 24h sends a reminder.
	if err := tick(25*time.Hour, 30, 89); err != nil {
		t.Fatal(err)
	}
	if len(messages) != 5 || !strings.Contains(messages[4], "host memory warning") {
		t.Fatalf("expected 24h memory reminder, got %v", messages)
	}
}
