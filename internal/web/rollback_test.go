package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"nori/internal/store"
)

func waitForRollback(t *testing.T, s *Server, id int64, source *store.Deployment) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for s.executor.DeploymentActive(id) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	d, err := s.store.GetDeployment(context.Background(), id)
	if err != nil || d.Status != store.DeploySuccess || d.Trigger != store.TriggerRollback ||
		d.TargetDigest != source.TargetDigest || d.RollbackOf != source.ID || id == source.ID {
		t.Fatalf("rollback result: %+v, %v", d, err)
	}
}

func TestDashboardRollback(t *testing.T) {
	s, st := mcpSettingsServer(t)
	ctx := context.Background()
	svc := &store.Service{Name: "app", WatchedImage: "app:latest", Policy: store.PolicyScheduled, DeployScript: `echo "$TARGET_IMAGE"`}
	if err := st.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	record := func(status, digit string) *store.Deployment {
		t.Helper()
		d := &store.Deployment{ServiceID: svc.ID, Trigger: store.TriggerManual, TargetDigest: "sha256:" + strings.Repeat(digit, 64), Status: status}
		if err := st.CreateDeployment(ctx, d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	cookies, csrf := loginCookiesAndCSRF(t, s)
	page := func() string {
		t.Helper()
		return settingsRequest(t, s, cookies, "GET", "/services/app", "", "").Body.String()
	}
	first := record(store.DeploySuccess, "a")
	if strings.Contains(page(), "/rollback") {
		t.Fatal("only the current image is available")
	}
	second := record(store.DeploySuccess, "b")
	latest := record(store.DeploySuccess, "b")
	path := func(id int64) string { return fmt.Sprintf("/services/app/deployments/%d/rollback", id) }
	body := page()
	if strings.Count(body, path(first.ID)) != 2 || strings.Contains(body, path(second.ID)) || strings.Contains(body, path(latest.ID)) {
		t.Fatalf("did not skip repeated current image: %s", body)
	}
	// A stale browser or a client posting an ID directly must not turn a
	// no-op into a rollback that silently pauses automatic deployments.
	form := url.Values{"csrf_token": {csrf}}.Encode()
	if rr := settingsRequest(t, s, cookies, "POST", path(second.ID), form, ""); rr.Code != http.StatusConflict {
		t.Fatalf("current digest accepted: %d", rr.Code)
	}
	for range 21 {
		record(store.DeploySuccess, "b")
	}
	if strings.Count(page(), path(first.ID)) != 2 {
		t.Fatal("repeated deployments hid the last distinct image")
	}
	record(store.DeploySuccess, "z") // invalid hex must not hide an older image
	latest = record(store.DeploySuccess, "b")
	if strings.Count(page(), path(first.ID)) != 2 {
		t.Fatal("invalid digest hid a valid rollback target")
	}
	failed := record(store.DeployFailed, "c")
	body = page()
	if strings.Count(body, path(latest.ID)) != 2 || strings.Contains(body, path(failed.ID)) || !strings.Contains(body, "does not restore databases") {
		t.Fatalf("missing last successful deployment after failure: %s", body)
	}
	failurePage := fmt.Sprintf("/deployments/%d", failed.ID)
	for _, page := range []string{failurePage, failurePage + "/stream"} {
		body := settingsRequest(t, s, cookies, "GET", page, "", "").Body.String()
		if !strings.Contains(body, path(latest.ID)) || !strings.Contains(body, csrf) {
			t.Fatalf("no rollback action on %s", page)
		}
	}
	if rr := settingsRequest(t, s, cookies, "POST", path(first.ID), "", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("without CSRF: %d", rr.Code)
	}
	if rr := settingsRequest(t, s, cookies, "POST", path(failed.ID), form, ""); rr.Code != http.StatusConflict {
		t.Fatalf("failed deployment accepted: %d", rr.Code)
	}
	rr := settingsRequest(t, s, cookies, "POST", path(first.ID), form, "")
	id, err := strconv.ParseInt(strings.TrimPrefix(rr.Header().Get("Location"), "/deployments/"), 10, 64)
	if rr.Code != http.StatusSeeOther || err != nil {
		t.Fatalf("rollback redirect: %d %v %s", rr.Code, rr.Header(), rr.Body.String())
	}
	waitForRollback(t, s, id, first)
	if body := settingsRequest(t, s, cookies, "GET", failurePage, "", "").Body.String(); strings.Contains(body, "/rollback") {
		t.Fatal("an older failure should not suggest rolling back a newer deployment")
	}
	body = page()
	if !strings.Contains(body, "paused after rollback") || !strings.Contains(body, "Deploy latest") || !strings.Contains(body, path(latest.ID)) {
		t.Fatalf("missing rollback state: %s", body)
	}
}
