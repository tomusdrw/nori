package web

import (
	"testing"
	"time"

	"nori/internal/docker"
)

func TestRunningForAndDeployedAgo(t *testing.T) {
	now := time.Date(2026, time.July, 16, 12, 0, 0, 0, time.UTC)
	containers := []docker.Container{{State: "running", StartedAt: now.Add(-2*time.Hour - 20*time.Minute)}}
	if got := runningFor(containers, now); got != "2h" {
		t.Errorf("runningFor = %q", got)
	}
	if got := deployedAgo(now.Add(-5*time.Minute), now); got != "5m ago" {
		t.Errorf("deployedAgo = %q", got)
	}
}

func TestSummarizeState(t *testing.T) {
	if summarizeState(nil) != "none" {
		t.Error("nil should be none")
	}
	all := []docker.Container{{State: "running"}, {State: "running"}}
	if summarizeState(all) != "running" {
		t.Error("all running")
	}
	none := []docker.Container{{State: "exited"}, {State: "exited"}}
	if summarizeState(none) != "stopped" {
		t.Error("all stopped")
	}
	mix := []docker.Container{{State: "running"}, {State: "exited"}}
	if summarizeState(mix) != "partial" {
		t.Error("mixed = partial")
	}
}

func TestShortDigest(t *testing.T) {
	if got := shortDigest("sha256:9f3c1a2bdeadbeef"); got != "9f3c1a2bdead" {
		t.Errorf("shortDigest = %q", got)
	}
	if got := shortDigest(""); got != "—" {
		t.Errorf("empty shortDigest = %q, want dash", got)
	}
}
